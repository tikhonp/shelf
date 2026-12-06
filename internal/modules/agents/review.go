package agents

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/libraryport"
)

type selectionBody struct {
	Revision int      `json:"revision"`
	Ops      []string `json:"ops"`
}
type acceptBody struct {
	selectionBody
	Digest    string   `json:"digest"`
	Confirm   []string `json:"confirm"`
	RequestID string   `json:"request_id"`
}

type depSource struct {
	by         string
	acceptance acceptanceRow
	live       bool
}

type selectedPlan struct {
	prop         proposalRow
	rev          revisionRow
	rows         map[string]opRow
	ops          []Op
	planBase     []BaseTrack
	opChanges    map[string][]int64
	retrySources map[string]acceptanceRow
	depSources   map[string]depSource
}

func selectedOps(r revisionRow, rows map[string]opRow, ids []string, maxOps int, retry, satisfied, checkLive map[int64]bool) ([]Op, map[string]string, map[string]string, error) {
	revOps := r.ops()
	limit := max(maxOps, len(revOps))
	if len(ids) == 0 || len(ids) > limit {
		return nil, nil, nil, invalid("select 1 to %d operations", limit)
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			return nil, nil, nil, invalid("operation selected twice")
		}
		seen[id] = true
		o, ok := rows[id]
		if !ok {
			return nil, nil, nil, invalid("unknown operation %q", id)
		}
		if o.Decision != "pending" && (o.Decision != "accepted" || !retry[o.AcceptanceID.Int64]) {
			return nil, nil, nil, conflict("decided_op", "operation already decided", "op", id)
		}
	}
	ops := pick(revOps, ids)
	if len(ops) != len(ids) {
		return nil, nil, nil, invalid("selection is not in this revision")
	}
	// checkDeps maps a required op from a partial or zero-write failed
	// acceptance to the first selected op that depends on it, so selection can
	// verify whether its files already hold the accepted values.
	checkDeps := map[string]string{}
	satisfiedDeps := map[string]string{}
	for _, o := range ops {
		for _, dep := range closure(r.ops(), o.Requires) {
			if seen[dep] {
				continue
			}
			row := rows[dep]
			if row.Decision == "accepted" && satisfied[row.AcceptanceID.Int64] {
				if _, exists := satisfiedDeps[dep]; !exists {
					satisfiedDeps[dep] = o.ID
				}
				continue
			}
			if row.Decision == "accepted" && checkLive[row.AcceptanceID.Int64] {
				if _, exists := checkDeps[dep]; !exists {
					checkDeps[dep] = o.ID
				}
				continue
			}
			return nil, nil, nil, fail(422, "refused", "operation "+o.ID+" requires "+dep)
		}
	}
	return ops, checkDeps, satisfiedDeps, nil
}
func (m *Module) selection(ctx context.Context, id int64, b selectionBody, allowRetry bool) (selectedPlan, error) {
	var out selectedPlan
	p, e := getProposal(ctx, m.db.R, id)
	if e != nil {
		return out, e
	}
	out.prop = p
	if p.Head != b.Revision {
		return out, staleRevision(p.Head)
	}
	if p.withdrawn() {
		return out, conflict("decided_op", "proposal withdrawn")
	}
	r, e := getRevision(ctx, m.db.R, id, p.Head)
	if e != nil {
		return out, e
	}
	out.rev = r
	rows, e := getOps(ctx, m.db.R, id)
	if e != nil {
		return out, e
	}
	out.rows = rows
	retry := map[int64]bool{}
	checkLive := map[int64]bool{}
	satisfied := map[int64]bool{}
	accByID := map[int64]acceptanceRow{}
	var firstRev map[string]int
	var opChanges map[string][]int64
	lib, e := m.lib()
	if e != nil {
		return out, e
	}
	{
		as, e := getAcceptances(ctx, m.db.R, id)
		if e != nil {
			return out, e
		}
		firstRev = firstAcceptedRev(as)
		opChanges = opChangeIDs(as)
		ids := []int64{}
		for _, a := range as {
			accByID[a.ID] = a
			ids = append(ids, a.ChangeID)
		}
		status, e := lib.Changes(ctx, ids)
		if e != nil {
			return out, e
		}
		for _, a := range as {
			// A change trimmed from the history can no longer be undone, so its
			// last recorded outcome stands; without it a done dependency would
			// block its dependents for good.
			o := a.outcome()
			undoing := false
			if s, ok := status[a.ChangeID]; ok {
				o = outcomeOf(s)
				undoing = s.Undoing
				retry[a.ID] = allowRetry && !a.ViaSave && !undoing && o.retryable()
			}
			checkLive[a.ID] = !a.ViaSave && !o.Undone && !undoing && (o.State == "partial" || o.State == "failed" && o.Written == 0)
			satisfied[a.ID] = !o.Undone && !undoing && (slices.Contains([]string{"queued", "writing", "done"}, o.State) || a.ViaSave && o.State == "partial")
		}
	}
	ops, checkDeps, satisfiedDeps, e := selectedOps(r, rows, b.Ops, m.limits.MaxOps, retry, satisfied, checkLive)
	if e != nil {
		return out, e
	}
	out.ops = ops
	out.opChanges = opChanges
	out.retrySources = map[string]acceptanceRow{}
	out.depSources = map[string]depSource{}

	revBases := map[int][]BaseTrack{r.Revision: r.base()}
	baseFor := func(rev int) ([]BaseTrack, error) {
		if base, ok := revBases[rev]; ok {
			return base, nil
		}
		ar, err := getRevision(ctx, m.db.R, id, rev)
		if err != nil {
			return nil, err
		}
		base := ar.base()
		revBases[rev] = base
		return base, nil
	}
	acceptedBase := func(opID string, acc acceptanceRow) ([]BaseTrack, error) {
		rev := firstRev[opID]
		if rev == 0 {
			rev = acc.Revision
		}
		return baseFor(rev)
	}

	opBases := map[string][]BaseTrack{}
	retryIDs := []string{}
	for _, o := range ops {
		if rows[o.ID].Decision == "accepted" {
			acc := accByID[rows[o.ID].AcceptanceID.Int64]
			base, err := acceptedBase(o.ID, acc)
			if err != nil {
				return out, err
			}
			opBases[o.ID] = base
			out.retrySources[o.ID] = acc
			retryIDs = append(retryIDs, o.ID)
		} else {
			opBases[o.ID] = r.base()
		}
	}
	slices.Sort(retryIDs)

	planBase, e := validateSelectedTargets(ctx, lib, ops, opBases)
	if e != nil {
		return out, e
	}
	out.planBase = planBase

	depIDs := make([]string, 0, len(checkDeps))
	for dep := range checkDeps {
		depIDs = append(depIDs, dep)
	}
	slices.Sort(depIDs)

	for dep, by := range satisfiedDeps {
		out.depSources[dep] = depSource{by: by, acceptance: accByID[rows[dep].AcceptanceID.Int64], live: false}
	}

	matchReqs := make([]libraryport.PlanRequest, 0, len(depIDs)+len(retryIDs))
	for _, dep := range depIDs {
		depOp, ok := opByID(r.ops(), dep)
		if !ok {
			return out, fail(422, "refused", "operation "+checkDeps[dep]+" requires "+dep)
		}
		acc := accByID[rows[dep].AcceptanceID.Int64]
		depBase, err := acceptedBase(dep, acc)
		if err != nil {
			return out, err
		}
		if err := validateTargets(ctx, lib, []Op{depOp}, depBase); err != nil {
			var ae *apiError
			if errors.As(err, &ae) {
				return out, fail(422, "refused", "operation "+checkDeps[dep]+" requires "+dep)
			}
			return out, err
		}
		matchReqs = append(matchReqs, withCoverHistory(requestWithBase([]Op{depOp}, nil, depBase), []Op{depOp}, opChanges))
		out.depSources[dep] = depSource{by: checkDeps[dep], acceptance: acc, live: true}
	}
	for _, rid := range retryIDs {
		rop, _ := opByID(ops, rid)
		matchReqs = append(matchReqs, withCoverHistory(requestWithBase([]Op{rop}, nil, opBases[rid]), []Op{rop}, opChanges))
	}
	if len(matchReqs) > 0 {
		matched, err := lib.Matches(ctx, matchReqs)
		if err != nil {
			return out, err
		}
		for i, dep := range depIDs {
			if !matched[i] {
				return out, fail(422, "refused", "operation "+checkDeps[dep]+" requires "+dep)
			}
		}
		alreadyWritten := []string{}
		for j, rid := range retryIDs {
			if matched[len(depIDs)+j] {
				alreadyWritten = append(alreadyWritten, rid)
			}
		}
		if len(alreadyWritten) > 0 {
			return out, unchanged(alreadyWritten)
		}
	}
	return out, nil
}
func (m *Module) previewSelection(c *echo.Context) error {
	id, e := idParam(c, "id")
	if e != nil {
		return e
	}
	var b selectionBody
	if e = decode(c, 1<<20, &b); e != nil {
		return e
	}
	ctx := c.Request().Context()
	sel, e := m.selection(ctx, id, b, true)
	if e != nil {
		return e
	}
	lib, e := m.lib()
	if e != nil {
		return e
	}
	p, e := lib.Plan(ctx, withCoverHistory(requestWithBase(sel.ops, nil, sel.planBase), sel.ops, sel.opChanges))
	if e != nil {
		return e
	}
	return c.JSON(200, map[string]any{"preview": p.Preview, "refusal": p.Refusal, "missing": p.Missing})
}
func sameAcceptance(a acceptanceRow, id int64, b acceptBody) bool {
	ops := slices.Clone(b.Ops)
	confirm := slices.Clone(b.Confirm)
	slices.Sort(ops)
	slices.Sort(confirm)
	old := a.ops()
	cs := a.confirm()
	slices.Sort(old)
	slices.Sort(cs)
	return a.ProposalID == id && a.Revision == b.Revision && a.Digest == b.Digest && slices.Equal(ops, old) && slices.Equal(confirm, cs)
}
func (m *Module) replay(ctx context.Context, key string, id int64, b acceptBody) (*acceptanceRow, error) {
	var a acceptanceRow
	e := m.db.R.GetContext(ctx, &a, `SELECT `+acceptanceCols+` FROM agents_acceptances WHERE idem_key=?`, key)
	if errors.Is(e, sql.ErrNoRows) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	if !sameAcceptance(a, id, b) {
		return nil, conflict("invalid", "request_id was already used for a different acceptance")
	}
	return &a, nil
}
func (m *Module) postAccept(c *echo.Context) error {
	id, e := idParam(c, "id")
	if e != nil {
		return e
	}
	var b acceptBody
	if e = decode(c, 1<<20, &b); e != nil {
		return e
	}
	if !opIDPattern.MatchString(b.RequestID) || len(b.Digest) != 64 {
		return invalid("request_id must be a new lowercase identifier up to 48 characters, and digest must be the reviewed preview hash")
	}
	ctx := c.Request().Context()
	key := "proposal:" + itoa(id) + ":" + b.RequestID
	if a, e := m.replay(ctx, key, id, b); e != nil {
		return e
	} else if a != nil {
		return c.JSON(200, map[string]any{"acceptance": acceptanceJSON(*a), "change": map[string]any{"id": a.ChangeID}})
	}
	sel, e := m.selection(ctx, id, b.selectionBody, true)
	if e != nil {
		return e
	}
	lib, e := m.lib()
	if e != nil {
		return e
	}
	plan, e := lib.Plan(ctx, withCoverHistory(requestWithBase(sel.ops, b.Confirm, sel.planBase), sel.ops, sel.opChanges))
	if e != nil {
		return e
	}
	if plan.Refusal != nil {
		return refused(plan.Refusal)
	}
	if plan.Preview.Digest != b.Digest {
		return conflict("preview_changed", "the selected effects changed; review again", "preview", plan.Preview)
	}
	if len(plan.Missing) > 0 {
		return conflict("confirm", "confirm each warning before accepting", "confirm", plan.Preview.Warnings)
	}
	a := userActor(ctx)
	s := snap(sel.prop, sel.rows)
	var accepted acceptanceRow
	var after func()
	replayed := false
	e = m.db.Write(ctx, func(tx *sqlx.Tx) error {
		err := tx.GetContext(ctx, &accepted, `SELECT `+acceptanceCols+` FROM agents_acceptances WHERE idem_key=?`, key)
		if err == nil {
			if !sameAcceptance(accepted, id, b) {
				return conflict("invalid", "request_id reused for another payload")
			}
			replayed = true
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		cur, err := recheck(ctx, tx, id, s)
		if err != nil {
			return err
		}
		if cur.withdrawn() {
			return conflict("decided_op", "proposal withdrawn")
		}
		if err := revalidateChangesTx(ctx, tx, lib, sel); err != nil {
			return err
		}
		ids := slices.Clone(b.Ops)
		slices.Sort(ids)
		confirm := slices.Clone(b.Confirm)
		slices.Sort(confirm)
		now := m.now()
		res, err := tx.ExecContext(ctx, `INSERT INTO agents_acceptances(proposal_id,revision,op_ids,idem_key,digest,preview,confirm,change_id,author_id,author,created_at) VALUES(?,?,?,?,?,?,?,0,?,?,?)`, id, b.Revision, mustJSON(ids), key, b.Digest, mustJSON(plan.Preview), mustJSON(confirm), a.ID, a.Name, now)
		if err != nil {
			return err
		}
		aid, err := res.LastInsertId()
		if err != nil {
			return err
		}
		cid, kick, err := lib.Enqueue(ctx, tx, plan, "proposal:"+itoa(id)+"/acceptance:"+itoa(aid))
		if err != nil {
			return err
		}
		after = kick
		if _, err = tx.ExecContext(ctx, `UPDATE agents_acceptances SET change_id=? WHERE id=?`, cid, aid); err != nil {
			return err
		}
		for _, op := range ids {
			if _, err = tx.ExecContext(ctx, `UPDATE agents_ops SET decision='accepted',decided_rev=?,acceptance_id=?,decided_at=?,decided_by_id=?,decided_by=? WHERE proposal_id=? AND op_id=?`, b.Revision, aid, now, a.ID, a.Name, id, op); err != nil {
				return err
			}
		}
		if err = setPending(ctx, tx, id, now); err != nil {
			return err
		}
		ev := userEvent(a, "accepted")
		ev.Proposal = id
		ev.Revision = b.Revision
		ev.Acceptance = aid
		ev.Data = map[string]any{"acceptance_id": aid, "change_id": cid, "ops": ids, "revision": b.Revision, "values": sel.ops}
		if _, err = m.insertEvent(ctx, tx, ev); err != nil {
			return err
		}
		if err = m.pin(ctx, tx, lib, id, previewImages(plan.Preview)); err != nil {
			return err
		}
		return tx.GetContext(ctx, &accepted, `SELECT `+acceptanceCols+` FROM agents_acceptances WHERE id=?`, aid)
	})
	if e != nil {
		return e
	}
	if after != nil && !replayed {
		after()
	}
	m.publish(id)
	status := http.StatusAccepted
	if replayed {
		status = 200
	}
	return c.JSON(status, map[string]any{"acceptance": acceptanceJSON(accepted), "change": map[string]any{"id": accepted.ChangeID, "state": "queued", "origin": "proposal:" + itoa(id) + "/acceptance:" + itoa(accepted.ID)}})
}
func (m *Module) postDecision(c *echo.Context, kind string) error {
	id, e := idParam(c, "id")
	if e != nil {
		return e
	}
	var b struct {
		Revision  int      `json:"revision"`
		Ops       []string `json:"ops"`
		Remaining bool     `json:"remaining"`
		Reason    string   `json:"reason"`
		Comment   string   `json:"comment"`
		Body      string   `json:"body"`
	}
	if e = decode(c, 1<<20, &b); e != nil {
		return e
	}
	if utf8.RuneCountInString(b.Reason) > m.limits.MaxBody {
		return invalid("reason too long")
	}
	text := b.Reason
	if kind == "changes_requested" {
		text = strings.TrimSpace(b.Comment)
		if e = m.checkComment(text); e != nil {
			return e
		}
	}
	if kind == "comment" {
		text = strings.TrimSpace(b.Body)
		if e = m.checkComment(text); e != nil {
			return e
		}
	}
	ctx := c.Request().Context()
	a := userActor(ctx)
	var eid int64
	e = m.db.Write(ctx, func(tx *sqlx.Tx) error {
		p, e := getProposal(ctx, tx, id)
		if e != nil {
			return e
		}
		if kind != "comment" && p.Head != b.Revision {
			return staleRevision(p.Head)
		}
		if kind != "comment" && p.withdrawn() {
			return conflict("decided_op", "proposal withdrawn")
		}
		if kind == "declined" {
			rows, e := getOps(ctx, tx, id)
			if e != nil {
				return e
			}
			if b.Remaining {
				b.Ops = []string{}
				for id, o := range rows {
					if o.Decision == "pending" {
						b.Ops = append(b.Ops, id)
					}
				}
			}
			if len(b.Ops) == 0 {
				return invalid("select pending operations")
			}
			for _, id := range b.Ops {
				if rows[id].Decision != "pending" {
					return conflict("decided_op", "operation already decided")
				}
			}
			for _, op := range b.Ops {
				if _, e = tx.ExecContext(ctx, `UPDATE agents_ops SET decision='declined',decided_rev=?,decided_at=?,decided_by_id=?,decided_by=? WHERE proposal_id=? AND op_id=?`, p.Head, m.now(), a.ID, a.Name, id, op); e != nil {
					return e
				}
			}
		}
		if kind == "changes_requested" {
			if p.Pending == 0 {
				return conflict("decided_op", "no pending operations")
			}
			if _, e = tx.ExecContext(ctx, `UPDATE agents_proposals SET changes_requested_at=? WHERE id=?`, m.now(), id); e != nil {
				return e
			}
		}
		if e = setPending(ctx, tx, id, m.now()); e != nil {
			return e
		}
		ev := userEvent(a, kind)
		ev.Proposal = id
		ev.Revision = p.Head
		ev.Body = text
		ev.Data = map[string]any{"ops": b.Ops, "revision": p.Head}
		eid, e = m.insertEvent(ctx, tx, ev)
		return e
	})
	if e != nil {
		return e
	}
	m.publish(id)
	return m.answerEvent(c, eid)
}

// firstAcceptedRev maps each accepted op ID to the revision of its earliest
// acceptance. Decided ops are immutable across revisions, so that revision's
// base always records the full set of target paths bound when the op was first
// accepted even if later revisions omit them.
func firstAcceptedRev(as []acceptanceRow) map[string]int {
	out := map[string]int{}
	for _, a := range as {
		for _, opID := range a.ops() {
			if _, ok := out[opID]; !ok {
				out[opID] = a.Revision
			}
		}
	}
	return out
}

// opChangeIDs maps each accepted op ID to the change IDs of its non-ViaSave
// acceptances, so retrying or checking a cover removal does not remove a
// second embedded picture from a file an earlier attempt already wrote.
func opChangeIDs(as []acceptanceRow) map[string][]int64 {
	out := map[string][]int64{}
	for _, a := range as {
		if a.ViaSave || a.ChangeID == 0 {
			continue
		}
		for _, opID := range a.ops() {
			out[opID] = append(out[opID], a.ChangeID)
		}
	}
	return out
}

func withCoverHistory(req libraryport.PlanRequest, ops []Op, changeIDs map[string][]int64) libraryport.PlanRequest {
	if req.Cover == nil || !req.Cover.Remove {
		return req
	}
	for _, o := range ops {
		if o.Type == "cover" && o.Action == "remove" {
			if ids := changeIDs[o.ID]; len(ids) > 0 {
				c := *req.Cover
				c.DoneChanges = slices.Clone(ids)
				req.Cover = &c
			}
			break
		}
	}
	return req
}

// revalidateChangesTx checks source change eligibility inside the enqueue
// transaction so an undo or history trim cannot race a retry or dependency.
func revalidateChangesTx(ctx context.Context, tx *sqlx.Tx, lib libraryport.Port, sel selectedPlan) error {
	if len(sel.retrySources) == 0 && len(sel.depSources) == 0 {
		return nil
	}
	seen := map[int64]bool{}
	changeIDs := []int64{}
	for _, acc := range sel.retrySources {
		if !seen[acc.ChangeID] {
			seen[acc.ChangeID] = true
			changeIDs = append(changeIDs, acc.ChangeID)
		}
	}
	for _, src := range sel.depSources {
		if !seen[src.acceptance.ChangeID] {
			seen[src.acceptance.ChangeID] = true
			changeIDs = append(changeIDs, src.acceptance.ChangeID)
		}
	}
	status, err := lib.ChangesTx(ctx, tx, changeIDs)
	if err != nil {
		return err
	}
	retryIDs := make([]string, 0, len(sel.retrySources))
	for opID := range sel.retrySources {
		retryIDs = append(retryIDs, opID)
	}
	slices.Sort(retryIDs)
	for _, opID := range retryIDs {
		acc := sel.retrySources[opID]
		st, ok := status[acc.ChangeID]
		if !ok || st.Undoing || !outcomeOf(st).retryable() {
			return conflict("decided_op", "op "+opID+" can no longer be retried; reload the proposal", "op", opID)
		}
	}
	depIDs := make([]string, 0, len(sel.depSources))
	for dep := range sel.depSources {
		depIDs = append(depIDs, dep)
	}
	slices.Sort(depIDs)
	for _, dep := range depIDs {
		src := sel.depSources[dep]
		st, ok := status[src.acceptance.ChangeID]
		if !ok {
			continue
		}
		o := outcomeOf(st)
		if o.Undone || st.Undoing {
			return fail(422, "refused", "operation "+src.by+" requires "+dep)
		}
		satisfied := slices.Contains([]string{"queued", "writing", "done"}, o.State) || (src.acceptance.ViaSave && o.State == "partial")
		if !src.live && !satisfied {
			return fail(422, "refused", "operation "+src.by+" requires "+dep)
		}
	}
	return nil
}

// File IDs alone are not enough after an index rebuild. The recorded paths
// bind the reviewed operations to the files the agent originally read.
func validateTargets(ctx context.Context, lib libraryport.Port, ops []Op, base []BaseTrack) error {
	opBases := make(map[string][]BaseTrack, len(ops))
	for _, o := range ops {
		opBases[o.ID] = base
	}
	_, err := validateSelectedTargets(ctx, lib, ops, opBases)
	return err
}

func validateSelectedTargets(ctx context.Context, lib libraryport.Port, ops []Op, opBases map[string][]BaseTrack) ([]BaseTrack, error) {
	expected := map[int64]string{}
	needed := map[int64]bool{}
	addExpected := func(trackID int64, p string) error {
		if p == "" {
			return conflict("stale_base", "a target has no recorded path")
		}
		if prev, ok := expected[trackID]; ok && prev != p {
			return conflict("stale_base", "selected operations disagree on a target path")
		}
		expected[trackID] = p
		needed[trackID] = true
		return nil
	}
	for _, o := range ops {
		base := opBases[o.ID]
		byID := make(map[int64]string, len(base))
		for _, b := range base {
			byID[b.TrackID] = b.Path
		}
		if o.Type == "cover" {
			if len(base) == 0 {
				return nil, conflict("stale_base", "a target has no recorded path")
			}
			for _, b := range base {
				if err := addExpected(b.TrackID, b.Path); err != nil {
					return nil, err
				}
			}
		}
		for _, t := range o.Tracks {
			if err := addExpected(t.TrackID, byID[t.TrackID]); err != nil {
				return nil, err
			}
		}
	}
	paths := []string{}
	for id := range needed {
		paths = append(paths, expected[id])
	}
	of, e := lib.AlbumsOf(ctx, paths)
	if e != nil {
		return nil, e
	}
	var aid int64
	for _, p := range paths {
		if of[p] == 0 || aid != 0 && aid != of[p] {
			return nil, conflict("stale_base", "selected files are no longer on one album")
		}
		aid = of[p]
	}
	if aid == 0 {
		return nil, conflict("stale_base", "the target album is gone")
	}
	actual, e := lib.AlbumTrackPaths(ctx, aid)
	if e != nil {
		return nil, e
	}
	for id := range needed {
		if actual[id] != expected[id] {
			return nil, conflict("stale_base", "a target file left the index; revise the proposal")
		}
	}
	ids := make([]int64, 0, len(expected))
	for id := range expected {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	planBase := make([]BaseTrack, len(ids))
	for i, id := range ids {
		planBase[i] = BaseTrack{TrackID: id, Path: expected[id]}
	}
	return planBase, nil
}
