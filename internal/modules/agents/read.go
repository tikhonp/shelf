package agents

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/libraryport"
	"github.com/tikhonp/shelf/internal/platform/db"
)

type eventRow struct {
	ID         int64   `db:"id"`
	At         db.Time `db:"at"`
	Kind       string  `db:"kind"`
	Proposal   *int64  `db:"proposal_id"`
	Revision   *int    `db:"revision"`
	Acceptance *int64  `db:"acceptance_id"`
	Memory     *int64  `db:"memory_id"`
	ActorKind  string  `db:"actor_kind"`
	ActorID    string  `db:"actor_id"`
	Actor      string  `db:"actor"`
	Connection *int64  `db:"connection_id"`
	Run        *int64  `db:"run_id"`
	Body       string  `db:"body"`
	Data       string  `db:"data"`
}

const eventCols = `id, at, kind, proposal_id, revision, acceptance_id, memory_id, actor_kind, actor_id, actor, connection_id, run_id, body, data`

func (e eventRow) json() map[string]any {
	return map[string]any{"id": e.ID, "at": stamp(e.At), "kind": e.Kind, "proposal_id": e.Proposal, "revision": e.Revision, "acceptance_id": e.Acceptance, "memory_id": e.Memory, "actor_kind": e.ActorKind, "actor": e.Actor, "body": e.Body, "data": json.RawMessage(e.Data)}
}
func (m *Module) serverOrigin(c *echo.Context) string {
	if m.public != nil {
		return strings.TrimSuffix(m.public.String(), "/")
	}
	scheme := "http"
	if c.Request().TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + c.Request().Host
}
func (m *Module) reviewBase(c *echo.Context) string { return m.serverOrigin(c) + "/inbox/" }
func previewImages(p libraryport.Preview) []string {
	set := map[string]bool{}
	for _, f := range p.Files {
		set[f.CoverBefore] = true
		set[f.CoverAfter] = true
	}
	for _, f := range p.Folder {
		set[f.Before] = true
		set[f.After] = true
	}
	delete(set, "")
	ids := []string{}
	for id := range set {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}
func acceptanceJSON(a acceptanceRow) map[string]any {
	return map[string]any{"id": a.ID, "revision": a.Revision, "ops": a.ops(), "change_id": a.ChangeID, "author": a.Author, "created_at": stamp(a.CreatedAt), "outcome": a.outcome()}
}
func (m *Module) detail(ctx context.Context, id int64, base string, live bool) (map[string]any, error) {
	p, err := getProposal(ctx, m.db.R, id)
	if err != nil {
		return nil, err
	}
	r, err := getRevision(ctx, m.db.R, id, p.Head)
	if err != nil {
		return nil, err
	}
	conn, err := m.connection(ctx, p.ConnectionID)
	if err != nil {
		return nil, err
	}
	rows, err := getOps(ctx, m.db.R, id)
	if err != nil {
		return nil, err
	}
	headOps := r.ops()
	headBase := r.base()
	opMeta := map[string]Op{}
	inHead := map[string]bool{}
	for _, op := range headOps {
		opMeta[op.ID] = op
		inHead[op.ID] = true
	}
	missingMeta := 0
	for id := range rows {
		if _, ok := opMeta[id]; !ok {
			missingMeta++
		}
	}
	if missingMeta > 0 {
		priorOps := []string{}
		if err = m.db.R.SelectContext(ctx, &priorOps, `SELECT ops FROM agents_revisions WHERE proposal_id=? AND revision<? ORDER BY revision DESC`, id, p.Head); err != nil {
			return nil, err
		}
		for _, raw := range priorOps {
			for _, op := range decodeOps(raw) {
				if _, wanted := rows[op.ID]; wanted {
					if _, have := opMeta[op.ID]; !have {
						opMeta[op.ID] = op
						missingMeta--
					}
				}
			}
			if missingMeta == 0 {
				break
			}
		}
	}
	ops := []map[string]any{}
	counts := map[string]int{"pending": 0, "accepted": 0, "declined": 0, "superseded": 0}
	pending := []string{}
	keys := []string{}
	for id := range rows {
		keys = append(keys, id)
	}
	sort.Strings(keys)
	for _, id := range keys {
		o := rows[id]
		counts[o.Decision]++
		if o.Decision == "pending" {
			pending = append(pending, id)
		}
		entry := map[string]any{"id": o.OpID, "type": o.Type, "decision": o.Decision, "decided_rev": nullableInt(o.DecidedRev.Int64, o.DecidedRev.Valid), "acceptance": nullableInt(o.AcceptanceID.Int64, o.AcceptanceID.Valid), "decided_by": o.DecidedBy.String, "decided_at": optStamp(o.DecidedAt)}
		if meta, ok := opMeta[o.OpID]; ok {
			if meta.Field != "" {
				entry["field"] = meta.Field
			}
			if meta.TagKey != "" {
				entry["tag_key"] = meta.TagKey
			}
			if meta.Action != "" {
				entry["action"] = meta.Action
			}
		}
		ops = append(ops, entry)
	}
	revisions := []struct {
		Revision   int    `db:"revision" json:"revision"`
		AuthorKind string `db:"author_kind" json:"author_kind"`
		Author     string `db:"author" json:"author"`
		CreatedAt  string `db:"created_at" json:"created_at"`
	}{}
	if err = m.db.R.SelectContext(ctx, &revisions, `SELECT revision, author_kind, author, created_at FROM agents_revisions WHERE proposal_id=? ORDER BY revision`, id); err != nil {
		return nil, err
	}
	as, err := getAcceptances(ctx, m.db.R, id)
	if err != nil {
		return nil, err
	}
	acceptances := []map[string]any{}
	retryAcc := map[int64]acceptanceRow{}
	for _, a := range as {
		if !a.ViaSave && a.outcome().retryable() {
			retryAcc[a.ID] = a
		}
		record := acceptanceJSON(a)
		if live {
			record["via_save"] = a.ViaSave
			if !a.ViaSave {
				record["preview"] = json.RawMessage(a.Preview)
			} else {
				var preview savePreview
				if json.Unmarshal([]byte(a.Preview), &preview) == nil && preview.ProposalFieldsOnly {
					record["preview"] = preview.Preview
				}
			}
		}
		acceptances = append(acceptances, record)
	}
	retryOps := []string{}
	if !p.withdrawn() {
		for _, opID := range keys {
			o := rows[opID]
			if o.Decision == "accepted" && o.AcceptanceID.Valid && inHead[opID] {
				if _, ok := retryAcc[o.AcceptanceID.Int64]; ok {
					retryOps = append(retryOps, opID)
				}
			}
		}
	}
	events := []eventRow{}
	if err = m.db.R.SelectContext(ctx, &events, `SELECT `+eventCols+` FROM agents_events WHERE proposal_id=? ORDER BY id`, id); err != nil {
		return nil, err
	}
	es := []map[string]any{}
	for _, e := range events {
		es = append(es, e.json())
	}
	var currentID int64
	var coverV string
	lib := m.library()
	if lib != nil {
		currentID, err = resolveCurrentAlbumID(ctx, lib, headOps, headBase, rows)
		if err != nil {
			return nil, err
		}
		if currentID != 0 {
			if covs, e := lib.AlbumCovers(ctx, []int64{currentID}); e == nil {
				coverV = covs[currentID]
			}
		}
	}
	var conf any
	if r.Confidence.Valid {
		conf = r.Confidence.Int64
	}
	albumObj := map[string]any{"id": p.AlbumID, "current_id": currentID, "folder": p.Folder, "title": p.Title, "artist": p.Artist}
	if coverV != "" {
		albumObj["cover_v"] = coverV
	}
	out := map[string]any{"id": p.ID, "url": base + itoa(id), "state": p.state(), "changes_requested": !p.ChangesRequestedAt.IsZero(), "connection": map[string]any{"id": conn.ID, "name": conn.Name}, "run_id": p.RunID, "album": albumObj, "group": p.GroupKey, "follow_up_of": nullableInt(p.FollowUpOf.Int64, p.FollowUpOf.Valid), "head": p.Head, "revisions": revisions, "current": map[string]any{"title": r.Title, "reason": r.Reason, "uncertainties": r.Uncertainties, "confidence": conf, "evidence": r.evidence(), "base": headBase, "ops": headOps, "preview": r.preview()}, "ops": ops, "summary": counts, "acceptances": acceptances, "events": es, "updated_at": stamp(p.UpdatedAt)}
	if live {
		stale := map[string]bool{}
		noop := map[string]bool{}
		var pv any
		var refusal any
		checkedRetries := []string{}
		if lib == nil {
			refusal = &libraryport.Refusal{Reason: "unavailable", Error: "the library is not available"}
		} else {
			if currentID == 0 {
				refusal = &libraryport.Refusal{Reason: "regrouped", Error: "the proposal's files are no longer on one album"}
			} else if len(pending) > 0 {
				plans, e := planPending(ctx, lib, headOps, pending, headBase)
				if e != nil {
					return nil, e
				}
				if plans[0].Refusal != nil {
					refusal = plans[0].Refusal
				} else {
					pickedPending := pick(headOps, pending)
					byID := make(map[int64]string, len(headBase))
					for _, b := range headBase {
						byID[b.TrackID] = b.Path
					}
					needed := map[int64]string{}
					staleTarget := false
					for _, o := range pickedPending {
						if o.Type == "cover" {
							for _, b := range headBase {
								needed[b.TrackID] = b.Path
							}
							continue
						}
						for _, t := range o.Tracks {
							p, ok := byID[t.TrackID]
							if !ok {
								staleTarget = true
								break
							}
							needed[t.TrackID] = p
						}
						if staleTarget {
							break
						}
					}
					if !staleTarget && len(needed) > 0 {
						actual, ae := lib.AlbumTrackPaths(ctx, currentID)
						if errors.Is(ae, libraryport.ErrNotFound) {
							staleTarget = true
						} else if ae != nil {
							return nil, ae
						} else {
							for tid, expectedPath := range needed {
								if actual[tid] != expectedPath {
									staleTarget = true
									break
								}
							}
						}
					}
					if staleTarget {
						refusal = &libraryport.Refusal{Reason: "stale_base", Error: "a target file left the index; revise the proposal"}
					} else {
						pv = plans[0].Preview
					}
				}
				digests := r.digests()
				for i, opID := range pending {
					digest, same := digestOf(plans[i+1])
					// An op the files already hold isn't stale, even when it was a
					// no-op when proposed and so has no digest to compare.
					noop[opID] = same
					stale[opID] = !same && (digest == "" || digest != digests[opID])
				}
			}
			// Evaluate retry ops per op even when the proposal as a whole has
			// regrouped, matching preview/accept's per-selection target check.
			if len(retryOps) > 0 {
				firstRev := firstAcceptedRev(as)
				opChanges := opChangeIDs(as)
				revBases := map[int][]BaseTrack{r.Revision: headBase}
				matchReqs := make([]libraryport.PlanRequest, 0, len(retryOps))
				for _, opID := range retryOps {
					acc := retryAcc[rows[opID].AcceptanceID.Int64]
					rev := firstRev[opID]
					if rev == 0 {
						rev = acc.Revision
					}
					accBase, ok := revBases[rev]
					if !ok {
						ar, e := getRevision(ctx, m.db.R, id, rev)
						if e != nil {
							return nil, e
						}
						accBase = ar.base()
						revBases[rev] = accBase
					}
					op := opMeta[opID]
					if e := validateTargets(ctx, lib, []Op{op}, accBase); e != nil {
						var ae *apiError
						if errors.As(e, &ae) {
							noop[opID] = false
							continue
						}
						return nil, e
					}
					checkedRetries = append(checkedRetries, opID)
					matchReqs = append(matchReqs, withCoverHistory(requestWithBase([]Op{op}, nil, accBase), []Op{op}, opChanges))
				}
				if len(matchReqs) > 0 {
					matched, e := lib.Matches(ctx, matchReqs)
					if e != nil {
						return nil, e
					}
					for i, opID := range checkedRetries {
						noop[opID] = matched[i]
					}
				}
			}
		}
		// before is each pending or retryable tag field's values in the files now,
		// for the Inbox's "Was ..." line. A failed read only leaves the line out.
		before := map[string]map[int64][]string{}
		beforeOps := slices.Clone(pending)
		for _, opID := range checkedRetries {
			if !noop[opID] {
				beforeOps = append(beforeOps, opID)
			}
		}
		pickedBefore := pick(headOps, beforeOps)
		hasTagBefore := slices.ContainsFunc(pickedBefore, func(o Op) bool { return o.Type == "tag" })
		if lib != nil && currentID != 0 && hasTagBefore {
			if al, e := lib.Album(ctx, currentID); e == nil {
				before = beforeValues(al, pickedBefore)
				if al.CoverV != "" {
					albumObj["cover_v"] = al.CoverV
				} else {
					delete(albumObj, "cover_v")
				}
			} else if ctx.Err() == nil {
				m.log.Warn("agents: read the album for the values now", "album", currentID, "error", e)
			}
		}
		out["live"] = map[string]any{"preview": pv, "refusal": refusal, "op_stale": stale, "op_unchanged": noop, "before": before}
	}
	return out, nil
}
func nullableInt(n int64, valid bool) any {
	if valid {
		return n
	}
	return nil
}
func (m *Module) getDetail(c *echo.Context) error {
	id, e := idParam(c, "id")
	if e != nil {
		return e
	}
	d, e := m.detail(c.Request().Context(), id, m.reviewBase(c), current(c).ID == 0)
	if e != nil {
		return e
	}
	return c.JSON(200, d)
}

type listProposalRow struct {
	proposalRow
	RevTitle      string        `db:"rev_title"`
	RevConfidence sql.NullInt64 `db:"rev_confidence"`
	RevOps        string        `db:"rev_ops"`
	RevBase       string        `db:"rev_base"`
	ConnName      string        `db:"conn_name"`
}

func (m *Module) listProposals(c *echo.Context) error {
	ctx := c.Request().Context()
	limit, e := intQuery(c, "limit", 50, 1, 50)
	if e != nil {
		return e
	}
	after, e := intQuery(c, "after", 0, 0, 1<<62)
	if e != nil {
		return e
	}
	before, e := intQuery(c, "before", 0, 0, 1<<62)
	if e != nil {
		return e
	}
	state := c.QueryParam("state")
	q := `SELECT p.id, p.connection_id, p.run_id, p.album_id, p.folder, p.title, p.artist,
		p.group_key, p.follow_up_of, p.head, p.pending, p.changes_requested_at, p.withdrawn_at,
		p.created_at, p.updated_at,
		r.title AS rev_title, r.confidence AS rev_confidence, r.ops AS rev_ops, r.base AS rev_base,
		c.name AS conn_name
		FROM agents_proposals p
		JOIN agents_revisions r ON r.proposal_id = p.id AND r.revision = p.head
		JOIN agents_connections c ON c.id = p.connection_id
		WHERE 1=1`
	args := []any{}
	switch state {
	case "", "pending":
		q += ` AND p.pending>0 AND p.withdrawn_at IS NULL`
	case "reviewed":
		q += ` AND p.pending=0 AND p.withdrawn_at IS NULL`
	case "withdrawn":
		q += ` AND p.withdrawn_at IS NOT NULL`
	case "all":
	default:
		return invalid("unknown proposal state")
	}
	for _, filter := range []struct{ name, col string }{{"connection", "p.connection_id"}, {"album", "p.album_id"}} {
		n, e := intQuery(c, filter.name, 0, 0, 1<<62)
		if e != nil {
			return e
		}
		if n > 0 {
			q += ` AND ` + filter.col + `=?`
			args = append(args, n)
		}
	}
	kind := c.QueryParam("kind")
	if kind != "" {
		if kind != "tag" && kind != "cover" {
			return invalid("kind is tag or cover")
		}
		if state == "" || state == "pending" || state == "reviewed" {
			// On non-withdrawn proposals, every non-superseded op in agents_ops
			// is present in the head revision (decided ops cannot be dropped and
			// dropped pending ops are marked superseded).
			q += ` AND EXISTS(SELECT 1 FROM agents_ops o WHERE o.proposal_id=p.id AND o.type=? AND o.decision!='superseded')`
			args = append(args, kind)
		} else {
			q += ` AND ((p.withdrawn_at IS NULL AND EXISTS(SELECT 1 FROM agents_ops o WHERE o.proposal_id=p.id AND o.type=? AND o.decision!='superseded'))` +
				` OR (p.withdrawn_at IS NOT NULL AND EXISTS(SELECT 1 FROM json_each(r.ops) j WHERE json_extract(j.value, '$.type')=?)))`
			args = append(args, kind, kind)
		}
	}
	machine := current(c).ID != 0
	if machine {
		if after > 0 {
			q += ` AND p.id>?`
			args = append(args, after)
		}
		q += ` ORDER BY p.id`
	} else {
		if before > 0 {
			q += ` AND p.id<?`
			args = append(args, before)
		}
		q += ` ORDER BY p.id DESC`
	}
	q += ` LIMIT ?`
	args = append(args, limit+1)
	rows := []listProposalRow{}
	if e = m.db.R.SelectContext(ctx, &rows, q, args...); e != nil {
		return e
	}
	var next any
	if int64(len(rows)) > limit {
		rows = rows[:limit]
		next = rows[len(rows)-1].ID
	}
	if len(rows) == 0 {
		return c.JSON(200, map[string]any{"proposals": []map[string]any{}, "next": next})
	}

	ids := make([]int64, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}
	opQ, opArgs, e := sqlx.In(`SELECT proposal_id, op_id, decision FROM agents_ops WHERE proposal_id IN (?)`, ids)
	if e != nil {
		return e
	}
	var opRows []struct {
		ProposalID int64  `db:"proposal_id"`
		OpID       string `db:"op_id"`
		Decision   string `db:"decision"`
	}
	if e = m.db.R.SelectContext(ctx, &opRows, opQ, opArgs...); e != nil {
		return e
	}
	countsByProp := make(map[int64]map[string]int, len(rows))
	decByProp := make(map[int64]map[string]string, len(rows))
	for _, id := range ids {
		countsByProp[id] = map[string]int{"pending": 0, "accepted": 0, "declined": 0, "superseded": 0}
		decByProp[id] = map[string]string{}
	}
	for _, o := range opRows {
		countsByProp[o.ProposalID][o.Decision]++
		decByProp[o.ProposalID][o.OpID] = o.Decision
	}

	type listOp struct {
		ID     string `json:"id"`
		Type   string `json:"type"`
		Field  string `json:"field,omitempty"`
		TagKey string `json:"tag_key,omitempty"`
		Action string `json:"action,omitempty"`
		Tracks []struct {
			TrackID int64 `json:"track_id"`
		} `json:"tracks,omitempty"`
	}
	type listBaseTrack struct {
		TrackID int64  `json:"track_id"`
		Path    string `json:"path"`
	}

	decodedOps := make([][]listOp, len(rows))
	propPaths := make([][]string, len(rows))
	allPaths := make([]string, 0, len(rows)*10)
	for i, row := range rows {
		var ops []listOp
		_ = json.Unmarshal([]byte(row.RevOps), &ops)
		decodedOps[i] = ops
		var base []listBaseTrack
		_ = json.Unmarshal([]byte(row.RevBase), &base)
		var paths []string
		if row.Pending == 0 {
			paths = make([]string, len(base))
			for j, b := range base {
				paths[j] = b.Path
			}
		} else {
			decisions := decByProp[row.ID]
			wanted := map[int64]bool{}
			all := false
			for _, o := range ops {
				if decisions[o.ID] != "pending" {
					continue
				}
				if o.Type == "cover" {
					all = true
				}
				for _, t := range o.Tracks {
					wanted[t.TrackID] = true
				}
			}
			paths = make([]string, 0, len(base))
			for _, b := range base {
				if all || len(wanted) == 0 || wanted[b.TrackID] {
					paths = append(paths, b.Path)
				}
			}
		}
		propPaths[i] = paths
		allPaths = append(allPaths, paths...)
	}

	var albumsByPath map[string]int64
	lib := m.library()
	if lib != nil && len(allPaths) > 0 {
		albumsByPath, e = lib.AlbumsOf(ctx, allPaths)
		if e != nil {
			return e
		}
	}
	currentIDs := make([]int64, len(rows))
	var coverLookupIDs []int64
	if lib != nil {
		for i := range rows {
			cid := resolveAlbumFromMap(propPaths[i], albumsByPath)
			currentIDs[i] = cid
			if cid != 0 {
				coverLookupIDs = append(coverLookupIDs, cid)
			}
		}
	}
	var coverVs map[int64]string
	if lib != nil && len(coverLookupIDs) > 0 {
		coverVs, _ = lib.AlbumCovers(ctx, coverLookupIDs)
	}

	ps := make([]map[string]any, 0, len(rows))
	for i, row := range rows {
		kinds := []string{}
		// fields names what each op changes without its values, so a list row can say "Genre, Mood" and stay small.
		fields := make([]Op, 0, len(decodedOps[i]))
		for _, op := range decodedOps[i] {
			if !slices.Contains(kinds, op.Type) {
				kinds = append(kinds, op.Type)
			}
			fields = append(fields, Op{ID: op.ID, Type: op.Type, Field: op.Field, TagKey: op.TagKey, Action: op.Action})
		}
		var conf any
		if row.RevConfidence.Valid {
			conf = row.RevConfidence.Int64
		}
		albumObj := map[string]any{"id": row.AlbumID, "current_id": currentIDs[i], "folder": row.Folder, "title": row.Title, "artist": row.Artist}
		if cv := coverVs[currentIDs[i]]; cv != "" {
			albumObj["cover_v"] = cv
		}
		ps = append(ps, map[string]any{
			"id":                row.ID,
			"state":             row.state(),
			"changes_requested": !row.ChangesRequestedAt.IsZero(),
			"title":             row.RevTitle,
			"album":             albumObj,
			"connection":        map[string]any{"id": row.ConnectionID, "name": row.ConnName},
			"kinds":             kinds,
			"fields":            fields,
			"confidence":        conf,
			"summary":           countsByProp[row.ID],
			"updated_at":        stamp(row.UpdatedAt),
			"stale":             false,
		})
	}
	return c.JSON(200, map[string]any{"proposals": ps, "next": next})
}
func (m *Module) getEvents(c *echo.Context) error {
	ctx := c.Request().Context()
	after, e := intQuery(c, "after", 0, 0, 1<<62)
	if e != nil {
		return e
	}
	limit, e := intQuery(c, "limit", 100, 1, 100)
	if e != nil {
		return e
	}
	proposal, e := intQuery(c, "proposal", 0, 0, 1<<62)
	if e != nil {
		return e
	}
	q := `SELECT ` + eventCols + ` FROM agents_events WHERE id>?`
	args := []any{after}
	if proposal > 0 {
		q += ` AND proposal_id=?`
		args = append(args, proposal)
	}
	args = append(args, limit)
	rs := []eventRow{}
	if e = m.db.R.SelectContext(ctx, &rs, q+` ORDER BY id LIMIT ?`, args...); e != nil {
		return e
	}
	next := after
	events := []map[string]any{}
	for _, r := range rs {
		events = append(events, r.json())
		next = r.ID
	}
	var highest int64
	if e = m.db.R.GetContext(ctx, &highest, `SELECT coalesce(max(id),0) FROM agents_events`); e != nil {
		return e
	}
	return c.JSON(200, map[string]any{"events": events, "next": next, "highest": highest})
}
func (m *Module) libraryError(err error) error {
	if errors.Is(err, libraryport.ErrNotFound) {
		return notFound("library item")
	}
	if errors.Is(err, libraryport.ErrRefused) {
		return fail(http.StatusUnprocessableEntity, "refused", "the library refused this request")
	}
	return err
}

// beforeValues gives each tag op the values its tracks hold now. It reads the
// raw key of a tag_key op, or the key that feeds the op's field, as the
// editor does.
func beforeValues(al libraryport.Album, ops []Op) map[string]map[int64][]string {
	out := map[string]map[int64][]string{}
	tracks := map[int64]libraryport.Track{}
	for _, t := range al.Tracks {
		tracks[t.ID] = t
	}
	for _, o := range ops {
		if o.Type != "tag" {
			continue
		}
		vals := map[int64][]string{}
		for _, ot := range o.Tracks {
			t, ok := tracks[ot.TrackID]
			if !ok || t.Error != "" {
				continue
			}
			vals[ot.TrackID] = tagValues(t, o)
		}
		out[o.ID] = vals
	}
	return out
}

func tagValues(t libraryport.Track, o Op) []string {
	for _, tag := range t.Tags {
		if (o.TagKey != "" && strings.EqualFold(tag.Key, o.TagKey)) || (o.Field != "" && !tag.Extended && slices.Contains(tag.Fields, o.Field)) {
			if tag.Values == nil {
				return []string{}
			}
			return tag.Values
		}
	}
	return []string{}
}
