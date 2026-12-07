package agents

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/shelf/internal/libraryport"
	"github.com/tikhonp/shelf/internal/platform/db"
	"github.com/tikhonp/shelf/internal/platform/identity"
)

const (
	maxOps       = 100
	maxEdits     = 2000
	maxValues    = 200
	maxValueLen  = 4096
	maxLyricsLen = 128 << 10
	maxEvidence  = 20
	maxRequires  = 100

	proposalCols   = `id, connection_id, run_id, album_id, folder, title, artist, group_key, follow_up_of, head, pending, changes_requested_at, withdrawn_at, created_at, updated_at`
	revisionCols   = `proposal_id, revision, author_kind, connection_id, run_id, author_id, author, title, reason, uncertainties, confidence, evidence, base, ops, preview, op_digests, created_at`
	opCols         = `proposal_id, op_id, type, fingerprint, decision, decided_rev, acceptance_id, decided_at, decided_by_id, decided_by`
	acceptanceCols = `id, proposal_id, revision, op_ids, idem_key, attempt, digest, preview, confirm, change_id, author_id, author, created_at, outcome, final, via_save`
)

var (
	opIDPattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,47}$`)
	hashPattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	fieldPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
)

type querier interface {
	GetContext(ctx context.Context, dest any, query string, args ...any) error
	SelectContext(ctx context.Context, dest any, query string, args ...any) error
}

func decodeJSON[T any](s string, def T) T {
	out := def
	_ = json.Unmarshal([]byte(s), &out)
	return out
}

type proposalRow struct {
	ID                 int64         `db:"id"`
	ConnectionID       int64         `db:"connection_id"`
	RunID              int64         `db:"run_id"`
	AlbumID            int64         `db:"album_id"`
	Folder             string        `db:"folder"`
	Title              string        `db:"title"`
	Artist             string        `db:"artist"`
	GroupKey           string        `db:"group_key"`
	FollowUpOf         sql.NullInt64 `db:"follow_up_of"`
	Head               int           `db:"head"`
	Pending            int           `db:"pending"`
	ChangesRequestedAt db.Time       `db:"changes_requested_at"`
	WithdrawnAt        db.Time       `db:"withdrawn_at"`
	CreatedAt          db.Time       `db:"created_at"`
	UpdatedAt          db.Time       `db:"updated_at"`
}

func (p proposalRow) withdrawn() bool { return !p.WithdrawnAt.IsZero() }
func (p proposalRow) state() string   { return proposalState(p.Pending, p.withdrawn()) }

func proposalState(pending int, withdrawn bool) string {
	switch {
	case withdrawn:
		return "withdrawn"
	case pending > 0:
		return "pending"
	}
	return "reviewed"
}

type revisionRow struct {
	ProposalID    int64         `db:"proposal_id"`
	Revision      int           `db:"revision"`
	AuthorKind    string        `db:"author_kind"`
	ConnectionID  sql.NullInt64 `db:"connection_id"`
	RunID         sql.NullInt64 `db:"run_id"`
	AuthorID      string        `db:"author_id"`
	Author        string        `db:"author"`
	Title         string        `db:"title"`
	Reason        string        `db:"reason"`
	Uncertainties string        `db:"uncertainties"`
	Confidence    sql.NullInt64 `db:"confidence"`
	Evidence      string        `db:"evidence"`
	Base          string        `db:"base"`
	Ops           string        `db:"ops"`
	Preview       string        `db:"preview"`
	OpDigests     string        `db:"op_digests"`
	CreatedAt     db.Time       `db:"created_at"`
}

func (r revisionRow) ops() []Op                    { return decodeOps(r.Ops) }
func (r revisionRow) base() []BaseTrack            { return decodeJSON(r.Base, []BaseTrack{}) }
func (r revisionRow) evidence() []Evidence         { return decodeJSON(r.Evidence, []Evidence{}) }
func (r revisionRow) digests() map[string]string   { return decodeJSON(r.OpDigests, map[string]string{}) }
func (r revisionRow) preview() libraryport.Preview { return decodeJSON(r.Preview, emptyPreview()) }

type opRow struct {
	ProposalID   int64          `db:"proposal_id"`
	OpID         string         `db:"op_id"`
	Type         string         `db:"type"`
	Fingerprint  string         `db:"fingerprint"`
	Decision     string         `db:"decision"`
	DecidedRev   sql.NullInt64  `db:"decided_rev"`
	AcceptanceID sql.NullInt64  `db:"acceptance_id"`
	DecidedAt    db.Time        `db:"decided_at"`
	DecidedByID  sql.NullString `db:"decided_by_id"`
	DecidedBy    sql.NullString `db:"decided_by"`
}

type acceptanceRow struct {
	ID         int64   `db:"id"`
	ProposalID int64   `db:"proposal_id"`
	Revision   int     `db:"revision"`
	OpIDs      string  `db:"op_ids"`
	IdemKey    string  `db:"idem_key"`
	Attempt    int     `db:"attempt"`
	Digest     string  `db:"digest"`
	Preview    string  `db:"preview"`
	Confirm    string  `db:"confirm"`
	ChangeID   int64   `db:"change_id"`
	AuthorID   string  `db:"author_id"`
	Author     string  `db:"author"`
	CreatedAt  db.Time `db:"created_at"`
	Outcome    string  `db:"outcome"`
	Final      bool    `db:"final"`
	ViaSave    bool    `db:"via_save"`
}

func (a acceptanceRow) ops() []string     { return decodeJSON(a.OpIDs, []string{}) }
func (a acceptanceRow) confirm() []string { return decodeJSON(a.Confirm, []string{}) }
func (a acceptanceRow) outcome() outcome {
	o := decodeJSON(a.Outcome, outcome{})
	if o.State == "" {
		o.State = "queued"
	}
	return o
}

type outcome struct {
	State   string `json:"state"`
	Reason  string `json:"reason,omitempty"`
	Error   string `json:"error,omitempty"`
	Undone  bool   `json:"undone"`
	Written int    `json:"written"`
	Files   int    `json:"files"`
	Expired bool   `json:"expired,omitempty"`
}

func outcomeOf(s libraryport.ChangeStatus) outcome {
	return outcome{State: s.State, Reason: s.Reason, Error: s.Error, Undone: s.Undone, Written: s.Written, Files: s.Files}
}

func (o outcome) retryable() bool {
	return !o.Expired && !o.Undone && (o.State == "partial" || o.State == "failed" && o.Written == 0)
}

func getProposal(ctx context.Context, q querier, id int64) (proposalRow, error) {
	var p proposalRow
	err := q.GetContext(ctx, &p, `SELECT `+proposalCols+` FROM agents_proposals WHERE id = ?`, id)
	if errors.Is(err, sql.ErrNoRows) {
		return p, notFound("proposal")
	}
	return p, err
}

func getRevision(ctx context.Context, q querier, id int64, rev int) (revisionRow, error) {
	var r revisionRow
	err := q.GetContext(ctx, &r, `SELECT `+revisionCols+` FROM agents_revisions WHERE proposal_id = ? AND revision = ?`, id, rev)
	if errors.Is(err, sql.ErrNoRows) {
		return r, notFound("revision")
	}
	return r, err
}

func getOps(ctx context.Context, q querier, id int64) (map[string]opRow, error) {
	var rows []opRow
	if err := q.SelectContext(ctx, &rows, `SELECT `+opCols+` FROM agents_ops WHERE proposal_id = ? ORDER BY rowid`, id); err != nil {
		return nil, err
	}
	out := make(map[string]opRow, len(rows))
	for _, r := range rows {
		out[r.OpID] = r
	}
	return out, nil
}

func getAcceptances(ctx context.Context, q querier, proposal int64) ([]acceptanceRow, error) {
	var rows []acceptanceRow
	err := q.SelectContext(ctx, &rows, `SELECT `+acceptanceCols+` FROM agents_acceptances WHERE proposal_id = ? ORDER BY id`, proposal)
	return rows, err
}

type snapshot struct {
	head      int
	decisions map[string]string
	accepted  map[string]int64
}

func snap(p proposalRow, ops map[string]opRow) snapshot {
	s := snapshot{head: p.Head, decisions: make(map[string]string, len(ops)), accepted: make(map[string]int64, len(ops))}
	for id, o := range ops {
		s.decisions[id], s.accepted[id] = o.Decision, o.AcceptanceID.Int64
	}
	return s
}

func recheck(ctx context.Context, tx *sqlx.Tx, id int64, s snapshot) (proposalRow, error) {
	p, err := getProposal(ctx, tx, id)
	if err != nil {
		return p, err
	}
	if p.withdrawn() {
		return p, conflict("decided_op", "the proposal was withdrawn")
	}
	if p.Head != s.head {
		return p, staleRevision(p.Head)
	}
	ops, err := getOps(ctx, tx, id)
	if err != nil {
		return p, err
	}
	now := snap(p, ops)
	for opID, d := range s.decisions {
		if now.decisions[opID] != d || now.accepted[opID] != s.accepted[opID] {
			return p, conflict("decided_op", "op "+opID+" was decided meanwhile; reload the proposal", "op", opID)
		}
	}
	return p, nil
}

func staleRevision(head int) *apiError {
	return conflict("stale_revision", "the proposal has a newer revision", "head", head)
}

type event struct {
	Kind       string
	Proposal   int64
	Revision   int
	Acceptance int64
	Memory     int64
	ActorKind  string
	ActorID    string
	Actor      string
	Connection int64
	Run        int64
	Body       string
	Data       any
}

func nz(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

func (m *Module) insertEvent(ctx context.Context, tx *sqlx.Tx, e event) (int64, error) {
	data := "{}"
	if e.Data != nil {
		data = mustJSON(e.Data)
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO agents_events (at, kind, proposal_id, revision, acceptance_id, memory_id, actor_kind, actor_id, actor,
		connection_id, run_id, body, data) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.now(), e.Kind, nz(e.Proposal), nz(int64(e.Revision)), nz(e.Acceptance), nz(e.Memory), e.ActorKind, e.ActorID, e.Actor,
		nz(e.Connection), nz(e.Run), e.Body, data)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func userActor(ctx context.Context) identity.Author {
	a := identity.From(ctx)
	if a.ID == "" {
		a = identity.Author{ID: "anonymous", Name: "Anonymous"}
	}
	a.Name = a.Label()
	return a
}

func agentEvent(conn Connection, run int64, kind string) event {
	return event{Kind: kind, ActorKind: "agent", ActorID: agentID(conn.ID), Actor: conn.Name, Connection: conn.ID, Run: run}
}

func userEvent(a identity.Author, kind string) event {
	return event{Kind: kind, ActorKind: "user", ActorID: a.ID, Actor: a.Name}
}

func agentID(id int64) string { return "agent:" + itoa(id) }

func setPending(ctx context.Context, tx *sqlx.Tx, id int64, now db.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE agents_proposals SET pending = (SELECT count(*) FROM agents_ops WHERE proposal_id = ? AND decision = 'pending'),
		updated_at = ? WHERE id = ?`, id, now, id)
	return err
}

func checkRunOwner(ctx context.Context, q querier, conn Connection, run int64) error {
	var owner int64
	err := q.GetContext(ctx, &owner, `SELECT connection_id FROM agents_runs WHERE id = ?`, run)
	if errors.Is(err, sql.ErrNoRows) || err == nil && owner != conn.ID {
		return fail(http.StatusNotFound, "not_found", "run not found for this connection; start one with POST /runs")
	}
	return err
}

func (m *Module) checkRun(ctx context.Context, tx *sqlx.Tx, conn Connection, run int64) error {
	if err := checkRunOwner(ctx, tx, conn, run); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE agents_runs SET last_seen_at = ? WHERE id = ?`, m.now(), run)
	return err
}

func (m *Module) checkRunRead(ctx context.Context, conn Connection, run int64) error {
	return checkRunOwner(ctx, m.db.R, conn, run)
}

func day(t time.Time) string { return t.UTC().Format("2006-01-02") }
func itoa(n int64) string    { return strconv.FormatInt(n, 10) }

type Op struct {
	ID         string    `json:"id"`
	Type       string    `json:"type"`
	Field      string    `json:"field,omitempty"`
	TagKey     string    `json:"tag_key,omitempty"`
	Tracks     []OpTrack `json:"tracks,omitempty"`
	Anchor     string    `json:"anchor,omitempty"`
	Action     string    `json:"action,omitempty"`
	Image      string    `json:"image,omitempty"`
	EveryTrack bool      `json:"every_track,omitempty"`
	Requires   []string  `json:"requires,omitempty"`
}

type OpTrack struct {
	TrackID int64    `json:"track_id"`
	Values  []string `json:"values"`
}

type BaseTrack struct {
	TrackID  int64  `json:"track_id"`
	Path     string `json:"path,omitempty"`
	Revision string `json:"revision"`
}

type Evidence struct {
	Kind   string `json:"kind"`
	Source string `json:"source,omitempty"`
	Field  string `json:"field,omitempty"`
	Anchor string `json:"anchor,omitempty"`
	Key    string `json:"key,omitempty"`
	Change int64  `json:"change,omitempty"`
	Event  int64  `json:"event,omitempty"`
	Text   string `json:"text,omitempty"`
	URL    string `json:"url,omitempty"`
}

func isLyrics(o Op) bool {
	return strings.Contains(strings.ToLower(o.Field), "lyrics") || strings.Contains(strings.ToUpper(o.TagKey), "LYRICS")
}

func (o Op) slot() string {
	if o.Field != "" {
		return "field:" + o.Field
	}
	return "key:" + strings.ToUpper(o.TagKey)
}

func normalize(ops []Op) {
	for i := range ops {
		for j := range ops[i].Tracks {
			if ops[i].Tracks[j].Values == nil {
				ops[i].Tracks[j].Values = []string{}
			}
		}
	}
}

func checkEvidence(ev []Evidence) error {
	if len(ev) > maxEvidence {
		return invalid("at most %d evidence items", maxEvidence)
	}
	for i, e := range ev {
		switch e.Kind {
		case "suggestion", "memory", "change", "event", "note", "link":
		default:
			return invalid("evidence %d: kind is suggestion, memory, change, event, note or link", i)
		}
		for _, s := range []string{e.Source, e.Field, e.Anchor, e.Key, e.Text, e.URL} {
			if len(s) > 2000 {
				return invalid("evidence %d: a value over 2000 bytes", i)
			}
		}
	}
	return nil
}

func checkOps(ops []Op, tracks map[int64]libraryport.Track) error {
	if len(ops) == 0 {
		return invalid("a proposal needs at least one op")
	}
	if len(ops) > maxOps {
		return invalid("at most %d ops in a revision", maxOps)
	}
	ids, slots := map[string]bool{}, map[string]string{}
	edits, covers := 0, 0
	for _, o := range ops {
		if !opIDPattern.MatchString(o.ID) {
			return invalid("op id %q must match %s", o.ID, opIDPattern)
		}
		if ids[o.ID] {
			return invalid("op id %q is used twice", o.ID)
		}
		ids[o.ID] = true
		switch o.Type {
		case "tag":
			if (o.Field == "") == (o.TagKey == "") {
				return invalid("op %q needs exactly one of field and tag_key", o.ID)
			}
			if o.Field != "" && !fieldPattern.MatchString(o.Field) {
				return invalid("op %q: field %q is not a field name", o.ID, o.Field)
			}
			if o.TagKey != "" && (len(o.TagKey) > 128 || strings.ContainsAny(o.TagKey, "=\x00\n")) {
				return invalid("op %q: tag_key %q is not a tag key", o.ID, o.TagKey)
			}
			if o.Action != "" || o.Image != "" || o.EveryTrack {
				return invalid("op %q: a tag op has no action, image or every_track", o.ID)
			}
			if len(o.Anchor) > 64 {
				return invalid("op %q: anchor is a MusicBrainz release ID", o.ID)
			}
			if len(o.Tracks) == 0 {
				return invalid("op %q needs at least one track", o.ID)
			}
			limit := maxValueLen
			if isLyrics(o) {
				limit = maxLyricsLen
			}
			for _, t := range o.Tracks {
				if _, ok := tracks[t.TrackID]; !ok {
					return conflict("stale_base", fmt.Sprintf("op %q: track %d is not on the album", o.ID, t.TrackID))
				}
				slot := fmt.Sprintf("%d/%s", t.TrackID, o.slot())
				if other, ok := slots[slot]; ok {
					return invalid("ops %q and %q both change %s of track %d", other, o.ID, strings.TrimPrefix(strings.TrimPrefix(o.slot(), "field:"), "key:"), t.TrackID)
				}
				slots[slot] = o.ID
				if len(t.Values) > maxValues {
					return invalid("op %q: at most %d values per track", o.ID, maxValues)
				}
				for _, v := range t.Values {
					if !utf8.ValidString(v) || len(v) > limit {
						return invalid("op %q: a value over %d bytes or not UTF-8", o.ID, limit)
					}
				}
				edits++
			}
		case "cover":
			if covers++; covers > 1 {
				return invalid("at most one cover op")
			}
			if o.Field != "" || o.TagKey != "" || len(o.Tracks) > 0 || o.Anchor != "" {
				return invalid("op %q: a cover op has no field, tag_key, tracks or anchor", o.ID)
			}
			switch o.Action {
			case "replace":
				if !hashPattern.MatchString(o.Image) {
					return invalid("op %q: image is the cover ID an upload or offer returned", o.ID)
				}
			case "remove":
				if o.Image != "" || o.EveryTrack {
					return invalid("op %q: a removal has no image or every_track", o.ID)
				}
			default:
				return invalid("op %q: action is replace or remove", o.ID)
			}
		default:
			return invalid("op %q: type is tag or cover", o.ID)
		}
	}
	if edits > maxEdits {
		return invalid("at most %d track edits in a revision", maxEdits)
	}
	return checkRequires(ops)
}

func checkRequires(ops []Op) error {
	byID := make(map[string]Op, len(ops))
	ids := make([]string, len(ops))
	for i, o := range ops {
		byID[o.ID], ids[i] = o, o.ID
	}
	for _, o := range ops {
		if len(o.Requires) > maxRequires {
			return invalid("op %q: too many requires", o.ID)
		}
		seen := map[string]bool{}
		for _, r := range o.Requires {
			if r == o.ID {
				return invalid("op %q requires itself", o.ID)
			}
			if _, ok := byID[r]; !ok {
				return invalid("op %q requires %q, which is not in this revision", o.ID, r)
			}
			if seen[r] {
				return invalid("op %q requires %q twice", o.ID, r)
			}
			seen[r] = true
		}
	}
	state := map[string]int{}
	var visit func(id string, path []string) error
	visit = func(id string, path []string) error {
		switch state[id] {
		case 1:
			return invalid("requires form a cycle: %s", strings.Join(append(path, id), " -> "))
		case 2:
			return nil
		}
		state[id] = 1
		for _, r := range byID[id].Requires {
			if err := visit(r, append(path, id)); err != nil {
				return err
			}
		}
		state[id] = 2
		return nil
	}
	slices.Sort(ids)
	for _, id := range ids {
		if err := visit(id, nil); err != nil {
			return err
		}
	}
	return nil
}

func closure(ops []Op, ids []string) []string {
	byID := make(map[string]Op, len(ops))
	for _, o := range ops {
		byID[o.ID] = o
	}
	seen := map[string]bool{}
	var walk func(string)
	walk = func(id string) {
		if seen[id] {
			return
		}
		seen[id] = true
		for _, r := range byID[id].Requires {
			walk(r)
		}
	}
	for _, id := range ids {
		walk(id)
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

func planRequest(ops []Op, confirm []string) libraryport.PlanRequest {
	r := libraryport.PlanRequest{Confirm: slices.Clone(confirm)}
	idx := map[int64]int{}
	for _, o := range ops {
		switch o.Type {
		case "tag":
			for _, t := range o.Tracks {
				i, ok := idx[t.TrackID]
				if !ok {
					i = len(r.Files)
					idx[t.TrackID] = i
					r.Files = append(r.Files, libraryport.PlanFile{TrackID: t.TrackID})
				}
				e := libraryport.Edit{Values: slices.Clone(t.Values), Anchor: o.Anchor}
				if o.Field != "" {
					e.Field = o.Field
				} else {
					e.Key = o.TagKey
				}
				r.Files[i].Edits = append(r.Files[i].Edits, e)
			}
		case "cover":
			r.Cover = &libraryport.PlanCover{Image: o.Image, Remove: o.Action == "remove", EveryTrack: o.EveryTrack}
		}
	}
	return r
}

func pick(ops []Op, ids []string) []Op {
	out := []Op{}
	for _, o := range ops {
		if slices.Contains(ids, o.ID) {
			out = append(out, o)
		}
	}
	return out
}

func opByID(ops []Op, id string) (Op, bool) {
	if i := slices.IndexFunc(ops, func(o Op) bool { return o.ID == id }); i >= 0 {
		return ops[i], true
	}
	return Op{}, false
}

func fingerprint(o Op, paths map[int64]string) string {
	type tr struct {
		Path   string   `json:"path"`
		Values []string `json:"values"`
	}
	v := struct {
		Type       string `json:"type"`
		Slot       string `json:"slot"`
		Image      string `json:"image"`
		EveryTrack bool   `json:"every_track"`
		Tracks     []tr   `json:"tracks"`
	}{Type: o.Type, Slot: o.slot(), Image: o.Image, EveryTrack: o.EveryTrack, Tracks: []tr{}}
	if o.Type == "cover" {
		v.Slot = "action:" + o.Action
		for _, p := range paths {
			v.Tracks = append(v.Tracks, tr{p, []string{}})
		}
	}
	for _, t := range o.Tracks {
		vals := t.Values
		if vals == nil {
			vals = []string{}
		}
		v.Tracks = append(v.Tracks, tr{paths[t.TrackID], vals})
	}
	slices.SortFunc(v.Tracks, func(a, b tr) int { return strings.Compare(a.Path, b.Path) })
	h := sha256.Sum256([]byte(mustJSON(v)))
	return hex.EncodeToString(h[:])
}

func sameOp(a, b Op) bool {
	normalize([]Op{a, b})
	return mustJSON(a) == mustJSON(b)
}

func emptyPreview() libraryport.Preview {
	return libraryport.Preview{Files: []libraryport.PreviewFile{}, Folder: []libraryport.PreviewCover{}, Warnings: []libraryport.Warning{}}
}

func refused(r *libraryport.Refusal) *apiError {
	return fail(http.StatusUnprocessableEntity, "refused", r.Error, "refusal", r)
}

func decodeOps(s string) []Op {
	var ops []Op
	_ = json.Unmarshal([]byte(s), &ops)
	normalize(ops)
	return ops
}

func requestWithBase(ops []Op, confirm []string, base []BaseTrack) libraryport.PlanRequest {
	r := planRequest(ops, confirm)
	if r.Cover != nil && len(r.Files) == 0 && len(base) > 0 {
		r.Files = []libraryport.PlanFile{{TrackID: base[0].TrackID}}
	}
	return r
}
