package agents

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/libraryport"
	"github.com/tikhonp/shelf/internal/platform/db"
)

var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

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
	return map[string]any{"id": e.ID, "at": stamp(e.At), "kind": e.Kind, "proposal_id": e.Proposal, "revision": e.Revision,
		"acceptance_id": e.Acceptance, "memory_id": e.Memory, "actor_kind": e.ActorKind, "actor": e.Actor, "body": e.Body, "data": json.RawMessage(e.Data)}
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
		set[f.CoverBefore], set[f.CoverAfter] = true, true
	}
	for _, f := range p.Folder {
		set[f.Before], set[f.After] = true, true
	}
	delete(set, "")
	ids := make([]string, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	slices.Sort(ids)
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
	headOps, headBase := r.ops(), r.base()
	opMeta, inHead := make(map[string]Op, len(headOps)), make(map[string]bool, len(headOps))
	for _, op := range headOps {
		opMeta[op.ID], inHead[op.ID] = op, true
	}
	missingMeta := 0
	for id := range rows {
		if _, ok := opMeta[id]; !ok {
			missingMeta++
		}
	}
	if missingMeta > 0 {
		var priorOps []string
		if err := m.db.R.SelectContext(ctx, &priorOps, `SELECT ops FROM agents_revisions WHERE proposal_id=? AND revision<? ORDER BY revision DESC`, id, p.Head); err != nil {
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
	counts := map[string]int{"pending": 0, "accepted": 0, "declined": 0, "superseded": 0}
	keys := make([]string, 0, len(rows))
	for id := range rows {
		keys = append(keys, id)
	}
	slices.Sort(keys)
	ops, pending := make([]map[string]any, 0, len(keys)), []string{}
	for _, opID := range keys {
		o := rows[opID]
		counts[o.Decision]++
		if o.Decision == "pending" {
			pending = append(pending, opID)
		}
		entry := map[string]any{"id": o.OpID, "type": o.Type, "decision": o.Decision,
			"decided_rev": nullableInt(o.DecidedRev.Int64, o.DecidedRev.Valid),
			"acceptance":  nullableInt(o.AcceptanceID.Int64, o.AcceptanceID.Valid),
			"decided_by":  o.DecidedBy.String, "decided_at": optStamp(o.DecidedAt)}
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
	if err := m.db.R.SelectContext(ctx, &revisions, `SELECT revision, author_kind, author, created_at FROM agents_revisions WHERE proposal_id=? ORDER BY revision`, id); err != nil {
		return nil, err
	}
	as, err := getAcceptances(ctx, m.db.R, id)
	if err != nil {
		return nil, err
	}
	acceptances, retryAcc := make([]map[string]any, 0, len(as)), map[int64]acceptanceRow{}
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
	var retryOps []string
	if !p.withdrawn() {
		for _, opID := range keys {
			if o := rows[opID]; o.Decision == "accepted" && o.AcceptanceID.Valid && inHead[opID] {
				if _, ok := retryAcc[o.AcceptanceID.Int64]; ok {
					retryOps = append(retryOps, opID)
				}
			}
		}
	}
	var events []eventRow
	if err := m.db.R.SelectContext(ctx, &events, `SELECT `+eventCols+` FROM agents_events WHERE proposal_id=? ORDER BY id`, id); err != nil {
		return nil, err
	}
	es := make([]map[string]any, len(events))
	for i, e := range events {
		es[i] = e.json()
	}
	var currentID int64
	var coverV string
	lib := m.library()
	if lib != nil {
		if currentID, err = resolveCurrentAlbumID(ctx, lib, headOps, headBase, rows); err != nil {
			return nil, err
		}
		if currentID != 0 {
			if covs, e := lib.AlbumCovers(ctx, []int64{currentID}); e == nil {
				coverV = covs[currentID]
			}
		}
	}
	albumObj := map[string]any{"id": p.AlbumID, "current_id": currentID, "folder": p.Folder, "title": p.Title, "artist": p.Artist}
	if coverV != "" {
		albumObj["cover_v"] = coverV
	}
	out := map[string]any{
		"id": p.ID, "url": base + itoa(id), "state": p.state(), "changes_requested": !p.ChangesRequestedAt.IsZero(),
		"connection": map[string]any{"id": conn.ID, "name": conn.Name}, "run_id": p.RunID, "album": albumObj,
		"group": p.GroupKey, "follow_up_of": nullableInt(p.FollowUpOf.Int64, p.FollowUpOf.Valid), "head": p.Head,
		"revisions": revisions,
		"current": map[string]any{"title": r.Title, "reason": r.Reason, "uncertainties": r.Uncertainties,
			"confidence": nullableInt(r.Confidence.Int64, r.Confidence.Valid), "evidence": r.evidence(),
			"base": headBase, "ops": headOps, "preview": r.preview()},
		"ops": ops, "summary": counts, "acceptances": acceptances, "events": es, "updated_at": stamp(p.UpdatedAt),
	}
	if live {
		stale, noop := map[string]bool{}, map[string]bool{}
		var pv, refusal any
		var checkedRetries []string
		if lib == nil {
			refusal = &libraryport.Refusal{Reason: "unavailable", Error: "the library is not available"}
		} else {
			if currentID == 0 {
				refusal = &libraryport.Refusal{Reason: "regrouped", Error: "the proposal's files are no longer on one album"}
			} else if len(pending) > 0 {
				plans, err := planPending(ctx, lib, headOps, pending, headBase)
				if err != nil {
					return nil, err
				}
				if plans[0].Refusal != nil {
					refusal = plans[0].Refusal
				} else if err := checkAlbumTargets(ctx, lib, currentID, pick(headOps, pending), headBase); err != nil {
					var ae *apiError
					if !errors.As(err, &ae) {
						return nil, err
					}
					refusal = &libraryport.Refusal{Reason: "stale_base", Error: "a target file left the index; revise the proposal"}
				} else {
					pv = plans[0].Preview
				}
				digests := r.digests()
				for i, opID := range pending {
					digest, same := digestOf(plans[i+1])
					noop[opID] = same
					stale[opID] = !same && (digest == "" || digest != digests[opID])
				}
			}
			if len(retryOps) > 0 {
				firstRev, opChanges := firstAcceptedRev(as), opChangeIDs(as)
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
						ar, err := getRevision(ctx, m.db.R, id, rev)
						if err != nil {
							return nil, err
						}
						accBase = ar.base()
						revBases[rev] = accBase
					}
					op := opMeta[opID]
					if err := validateTargets(ctx, lib, []Op{op}, accBase); err != nil {
						var ae *apiError
						if errors.As(err, &ae) {
							noop[opID] = false
							continue
						}
						return nil, err
					}
					checkedRetries = append(checkedRetries, opID)
					matchReqs = append(matchReqs, withCoverHistory(requestWithBase([]Op{op}, nil, accBase), []Op{op}, opChanges))
				}
				if len(matchReqs) > 0 {
					matched, err := lib.Matches(ctx, matchReqs)
					if err != nil {
						return nil, err
					}
					for i, opID := range checkedRetries {
						noop[opID] = matched[i]
					}
				}
			}
		}
		before := map[string]map[int64][]string{}
		beforeOps := slices.Clone(pending)
		for _, opID := range checkedRetries {
			if !noop[opID] {
				beforeOps = append(beforeOps, opID)
			}
		}
		pickedBefore := pick(headOps, beforeOps)
		if lib != nil && currentID != 0 && slices.ContainsFunc(pickedBefore, func(o Op) bool { return o.Type == "tag" }) {
			if al, err := lib.Album(ctx, currentID); err == nil {
				before = beforeValues(al, pickedBefore)
				if al.CoverV != "" {
					albumObj["cover_v"] = al.CoverV
				} else {
					delete(albumObj, "cover_v")
				}
			} else if ctx.Err() == nil {
				m.log.Warn("agents: read the album for the values now", "album", currentID, "error", err)
			}
		}
		out["live"] = map[string]any{"preview": pv, "refusal": refusal, "op_stale": stale, "op_unchanged": noop, "before": before}
	}
	return out, nil
}

func checkAlbumTargets(ctx context.Context, lib libraryport.Port, albumID int64, ops []Op, base []BaseTrack) error {
	byID := make(map[int64]string, len(base))
	for _, b := range base {
		byID[b.TrackID] = b.Path
	}
	needed := map[int64]string{}
	for _, o := range ops {
		if o.Type == "cover" {
			for _, b := range base {
				needed[b.TrackID] = b.Path
			}
			continue
		}
		for _, t := range o.Tracks {
			p, ok := byID[t.TrackID]
			if !ok {
				return conflict("stale_base", "missing base track")
			}
			needed[t.TrackID] = p
		}
	}
	if len(needed) == 0 {
		return nil
	}
	actual, err := lib.AlbumTrackPaths(ctx, albumID)
	if errors.Is(err, libraryport.ErrNotFound) {
		return conflict("stale_base", "album gone")
	}
	if err != nil {
		return err
	}
	for tid, p := range needed {
		if actual[tid] != p {
			return conflict("stale_base", "track moved")
		}
	}
	return nil
}

func nullableInt(n int64, valid bool) any {
	if valid {
		return n
	}
	return nil
}

func (m *Module) getDetail(c *echo.Context) error {
	id, err := idParam(c, "id")
	if err != nil {
		return err
	}
	d, err := m.detail(c.Request().Context(), id, m.reviewBase(c), current(c).ID == 0)
	if err != nil {
		return err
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
	limit, err := intQuery(c, "limit", 50, 1, 50)
	if err != nil {
		return err
	}
	after, err := intQuery(c, "after", 0, 0, 1<<62)
	if err != nil {
		return err
	}
	before, err := intQuery(c, "before", 0, 0, 1<<62)
	if err != nil {
		return err
	}
	state := c.QueryParam("state")
	q := `SELECT p.id, p.connection_id, p.run_id, p.album_id, p.folder, p.title, p.artist,
		p.group_key, p.follow_up_of, p.head, p.pending, p.changes_requested_at, p.withdrawn_at,
		p.created_at, p.updated_at, r.title AS rev_title, r.confidence AS rev_confidence, r.ops AS rev_ops, r.base AS rev_base, c.name AS conn_name
		FROM agents_proposals p JOIN agents_revisions r ON r.proposal_id = p.id AND r.revision = p.head JOIN agents_connections c ON c.id = p.connection_id WHERE 1=1`
	var args []any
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
		n, err := intQuery(c, filter.name, 0, 0, 1<<62)
		if err != nil {
			return err
		}
		if n > 0 {
			q += ` AND ` + filter.col + `=?`
			args = append(args, n)
		}
	}
	if kind := c.QueryParam("kind"); kind != "" {
		if kind != "tag" && kind != "cover" {
			return invalid("kind is tag or cover")
		}
		if state == "" || state == "pending" || state == "reviewed" {
			q += ` AND EXISTS(SELECT 1 FROM agents_ops o WHERE o.proposal_id=p.id AND o.type=? AND o.decision!='superseded')`
			args = append(args, kind)
		} else {
			q += ` AND ((p.withdrawn_at IS NULL AND EXISTS(SELECT 1 FROM agents_ops o WHERE o.proposal_id=p.id AND o.type=? AND o.decision!='superseded'))` +
				` OR (p.withdrawn_at IS NOT NULL AND EXISTS(SELECT 1 FROM json_each(r.ops) j WHERE json_extract(j.value, '$.type')=?)))`
			args = append(args, kind, kind)
		}
	}
	if search := strings.TrimSpace(c.QueryParam("q")); search != "" {
		terms := strings.Fields(search)
		if len(terms) > 20 {
			terms = terms[:20]
		}
		for _, w := range terms {
			pat := "%" + likeEscaper.Replace(w) + "%"
			q += ` AND (p.title LIKE ? ESCAPE '\' OR p.artist LIKE ? ESCAPE '\' OR p.folder LIKE ? ESCAPE '\' OR r.title LIKE ? ESCAPE '\' OR c.name LIKE ? ESCAPE '\'` +
				` OR EXISTS(SELECT 1 FROM json_each(r.ops) op WHERE json_extract(op.value, '$.field') LIKE ? ESCAPE '\'` +
				` OR json_extract(op.value, '$.tag_key') LIKE ? ESCAPE '\'` +
				` OR json_extract(op.value, '$.action') LIKE ? ESCAPE '\'` +
				` OR (json_type(op.value, '$.tracks')='array' AND EXISTS(SELECT 1 FROM json_each(op.value, '$.tracks') tr` +
				` WHERE json_type(tr.value, '$.values')='array' AND EXISTS(SELECT 1 FROM json_each(tr.value, '$.values') val` +
				` WHERE val.type='text' AND val.value LIKE ? ESCAPE '\')))))`
			args = append(args, pat, pat, pat, pat, pat, pat, pat, pat, pat)
		}
	}
	if current(c).ID != 0 {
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
	var rows []listProposalRow
	if err := m.db.R.SelectContext(ctx, &rows, q+` LIMIT ?`, append(args, limit+1)...); err != nil {
		return err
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
	opQ, opArgs, err := sqlx.In(`SELECT proposal_id, op_id, decision FROM agents_ops WHERE proposal_id IN (?)`, ids)
	if err != nil {
		return err
	}
	var opRows []struct {
		ProposalID int64  `db:"proposal_id"`
		OpID       string `db:"op_id"`
		Decision   string `db:"decision"`
	}
	if err := m.db.R.SelectContext(ctx, &opRows, opQ, opArgs...); err != nil {
		return err
	}
	countsByProp, decByProp := make(map[int64]map[string]int, len(rows)), make(map[int64]map[string]string, len(rows))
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
		if albumsByPath, err = lib.AlbumsOf(ctx, allPaths); err != nil {
			return err
		}
	}
	currentIDs := make([]int64, len(rows))
	var coverLookupIDs []int64
	if lib != nil {
		for i := range rows {
			if cid := resolveAlbumFromMap(propPaths[i], albumsByPath); cid != 0 {
				currentIDs[i] = cid
				coverLookupIDs = append(coverLookupIDs, cid)
			}
		}
	}
	var coverVs map[int64]string
	if lib != nil && len(coverLookupIDs) > 0 {
		coverVs, _ = lib.AlbumCovers(ctx, coverLookupIDs)
	}
	ps := make([]map[string]any, len(rows))
	for i, row := range rows {
		kinds := []string{}
		fields := make([]Op, len(decodedOps[i]))
		for j, op := range decodedOps[i] {
			if !slices.Contains(kinds, op.Type) {
				kinds = append(kinds, op.Type)
			}
			fields[j] = Op{ID: op.ID, Type: op.Type, Field: op.Field, TagKey: op.TagKey, Action: op.Action}
		}
		albumObj := map[string]any{"id": row.AlbumID, "current_id": currentIDs[i], "folder": row.Folder, "title": row.Title, "artist": row.Artist}
		if cv := coverVs[currentIDs[i]]; cv != "" {
			albumObj["cover_v"] = cv
		}
		ps[i] = map[string]any{
			"id": row.ID, "state": row.state(), "changes_requested": !row.ChangesRequestedAt.IsZero(),
			"title": row.RevTitle, "album": albumObj, "connection": map[string]any{"id": row.ConnectionID, "name": row.ConnName},
			"kinds": kinds, "fields": fields, "confidence": nullableInt(row.RevConfidence.Int64, row.RevConfidence.Valid),
			"summary": countsByProp[row.ID], "updated_at": stamp(row.UpdatedAt), "stale": false,
		}
	}
	return c.JSON(200, map[string]any{"proposals": ps, "next": next})
}

func (m *Module) getEvents(c *echo.Context) error {
	ctx := c.Request().Context()
	after, err := intQuery(c, "after", 0, 0, 1<<62)
	if err != nil {
		return err
	}
	limit, err := intQuery(c, "limit", 100, 1, 100)
	if err != nil {
		return err
	}
	proposal, err := intQuery(c, "proposal", 0, 0, 1<<62)
	if err != nil {
		return err
	}
	q, args := `SELECT `+eventCols+` FROM agents_events WHERE id>?`, []any{after}
	if proposal > 0 {
		q += ` AND proposal_id=?`
		args = append(args, proposal)
	}
	var rs []eventRow
	if err := m.db.R.SelectContext(ctx, &rs, q+` ORDER BY id LIMIT ?`, append(args, limit)...); err != nil {
		return err
	}
	next, events := after, make([]map[string]any, len(rs))
	for i, r := range rs {
		events[i], next = r.json(), r.ID
	}
	var highest int64
	if err := m.db.R.GetContext(ctx, &highest, `SELECT coalesce(max(id),0) FROM agents_events`); err != nil {
		return err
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

func beforeValues(al libraryport.Album, ops []Op) map[string]map[int64][]string {
	out := map[string]map[int64][]string{}
	tracks := make(map[int64]libraryport.Track, len(al.Tracks))
	for _, t := range al.Tracks {
		tracks[t.ID] = t
	}
	for _, o := range ops {
		if o.Type != "tag" {
			continue
		}
		vals := map[int64][]string{}
		for _, ot := range o.Tracks {
			if t, ok := tracks[ot.TrackID]; ok && t.Error == "" {
				vals[ot.TrackID] = tagValues(t, o)
			}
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
