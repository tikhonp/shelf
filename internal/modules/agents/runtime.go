package agents

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/shelf/internal/libraryport"
)

func (m *Module) CatchUpHistory(ctx context.Context, through int64) (int64, error) {
	return m.reconcileThrough(ctx, through)
}

func (m *Module) reconcile(ctx context.Context) error {
	_, err := m.reconcileThrough(ctx, math.MaxInt64)
	return err
}

func (m *Module) reconcileThrough(ctx context.Context, through int64) (int64, error) {
	select {
	case m.reconcileGate <- struct{}{}:
		defer func() { <-m.reconcileGate }()
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	lib, err := m.lib()
	if err != nil {
		return 0, err
	}
	cursor, err := m.reconcileSavesThrough(ctx, lib, through)
	if err != nil {
		return cursor, err
	}
	return cursor, m.reconcileOutcomes(ctx, lib)
}

func (m *Module) reconcileSavesThrough(ctx context.Context, lib libraryport.Port, through int64) (int64, error) {
	var cursor int64
	if err := m.db.R.GetContext(ctx, &cursor, `SELECT value FROM agents_state WHERE key='save_cursor'`); err != nil {
		return 0, err
	}
	for cursor < through {
		page, err := lib.SaveHistory(ctx, cursor, 50)
		if err != nil {
			return cursor, err
		}
		for _, change := range page.Changes {
			if change.ID > through {
				break
			}
			if err = m.acceptSaved(ctx, change); err != nil {
				return cursor, err
			}
		}
		next := min(page.Next, through)
		if len(page.Changes) == 0 {
			next = min(max(next, page.TrimmedThrough), through)
		}
		if next <= cursor {
			return cursor, nil
		}
		if _, err = m.db.W.ExecContext(ctx, `UPDATE agents_state SET value=? WHERE key='save_cursor'`, next); err != nil {
			return cursor, err
		}
		cursor = next
	}
	return cursor, nil
}

func savedOpKeys(op Op, base []BaseTrack, change libraryport.HistoryChange) map[string][]string {
	if op.Type != "tag" || len(op.Tracks) == 0 {
		return nil
	}
	paths := make(map[int64]string, len(base))
	for _, b := range base {
		paths[b.TrackID] = b.Path
	}
	out := map[string][]string{}
	for _, target := range op.Tracks {
		path := paths[target.TrackID]
		for _, f := range change.Files {
			if !f.Written || f.TrackID != target.TrackID || path == "" || f.Path != path {
				continue
			}
			for _, tag := range f.Tags {
				if op.Field != "" && slices.Contains(tag.Fields, op.Field) || op.TagKey != "" && strings.EqualFold(tag.Key, op.TagKey) {
					if !slices.Equal(tag.Values, target.Values) {
						return nil
					}
					for _, key := range f.Keys {
						if key.Key == tag.Key {
							out[path] = append(out[path], key.Key)
						}
					}
				}
			}
			break
		}
		if len(out[path]) == 0 {
			return nil
		}
	}
	return out
}

type savePreview struct {
	libraryport.Preview
	ProposalFieldsOnly bool `json:"proposal_fields_only"`
}

func savePreviewFor(change libraryport.HistoryChange, keys map[string]map[string]bool) savePreview {
	p := emptyPreview()
	p.Album = libraryport.PreviewAlbum{Folder: change.Folder, Title: change.Title, Artist: change.Artist}
	for _, f := range change.Files {
		if !f.Written || len(keys[f.Path]) == 0 {
			continue
		}
		pf := libraryport.PreviewFile{TrackID: f.TrackID, Path: f.Path, Keys: []libraryport.KeyChange{}}
		for _, key := range f.Keys {
			if keys[f.Path][key.Key] {
				pf.Keys = append(pf.Keys, key)
			}
		}
		p.Files = append(p.Files, pf)
	}
	sum := sha256.Sum256([]byte(mustJSON(p)))
	p.Digest = hex.EncodeToString(sum[:])
	return savePreview{Preview: p, ProposalFieldsOnly: true}
}

func (m *Module) acceptSaved(ctx context.Context, change libraryport.HistoryChange) error {
	if change.Kind != "save" || change.Origin != "" || change.Truncated {
		return nil
	}
	var paths []string
	for _, f := range change.Files {
		if f.Written {
			paths = append(paths, f.Path)
		}
	}
	if len(paths) == 0 {
		return nil
	}
	q, args, err := sqlx.In(`SELECT `+proposalCols+` FROM agents_proposals WHERE pending>0 AND withdrawn_at IS NULL
		AND id IN (SELECT proposal_id FROM agents_targets WHERE path IN (?)) ORDER BY id`, paths)
	if err != nil {
		return err
	}
	var proposals []proposalRow
	if err := m.db.R.SelectContext(ctx, &proposals, q, args...); err != nil {
		return err
	}
	for _, p := range proposals {
		changed := false
		err := m.db.Write(ctx, func(tx *sqlx.Tx) error {
			current, err := getProposal(ctx, tx, p.ID)
			if err != nil || current.withdrawn() {
				return err
			}
			p = current
			r, err := getRevision(ctx, tx, p.ID, p.Head)
			if err != nil {
				return err
			}
			at, err := time.Parse(time.RFC3339Nano, change.CreatedAt)
			if err != nil || at.Before(r.CreatedAt.Time) {
				return err
			}
			rows, err := getOps(ctx, tx, p.ID)
			if err != nil {
				return err
			}
			var ops []Op
			var ids []string
			keys := map[string]map[string]bool{}
			for _, op := range r.ops() {
				if rows[op.ID].Decision != "pending" {
					continue
				}
				matches := savedOpKeys(op, r.base(), change)
				if matches == nil {
					continue
				}
				ops, ids = append(ops, op), append(ids, op.ID)
				for path, names := range matches {
					if keys[path] == nil {
						keys[path] = map[string]bool{}
					}
					for _, key := range names {
						keys[path][key] = true
					}
				}
			}
			if len(ids) == 0 {
				return nil
			}
			slices.Sort(ids)
			preview := savePreviewFor(change, keys)
			result, err := tx.ExecContext(ctx, `INSERT INTO agents_acceptances(proposal_id,revision,op_ids,idem_key,digest,preview,change_id,author_id,author,created_at,via_save) VALUES(?,?,?,?,?,?,?,?,?,?,1)`,
				p.ID, p.Head, mustJSON(ids), "save:"+itoa(change.ID)+":proposal:"+itoa(p.ID), preview.Digest, mustJSON(preview), change.ID, change.AuthorID, change.Author, m.now())
			if err != nil {
				return err
			}
			aid, err := result.LastInsertId()
			if err != nil {
				return err
			}
			for _, id := range ids {
				if _, err = tx.ExecContext(ctx, `UPDATE agents_ops SET decision='accepted',decided_rev=?,acceptance_id=?,decided_at=?,decided_by_id=?,decided_by=? WHERE proposal_id=? AND op_id=?`,
					p.Head, aid, m.now(), change.AuthorID, change.Author, p.ID, id); err != nil {
					return err
				}
			}
			if err = setPending(ctx, tx, p.ID, m.now()); err != nil {
				return err
			}
			_, err = m.insertEvent(ctx, tx, event{Kind: "accepted", Proposal: p.ID, Revision: p.Head, Acceptance: aid, ActorKind: "user", ActorID: change.AuthorID, Actor: change.Author,
				Data: map[string]any{"acceptance_id": aid, "change_id": change.ID, "ops": ids, "revision": p.Head, "values": ops}})
			changed = err == nil
			return err
		})
		if err != nil {
			return err
		}
		if changed {
			m.publish(p.ID)
		}
	}
	return nil
}

func (m *Module) reconcileOutcomes(ctx context.Context, lib libraryport.Port) error {
	var as []acceptanceRow
	if err := m.db.R.SelectContext(ctx, &as, `SELECT `+acceptanceCols+` FROM agents_acceptances WHERE final=0 ORDER BY id`); err != nil {
		return err
	}
	for start := 0; start < len(as); start += 100 {
		batch := as[start:min(start+100, len(as))]
		ids := make([]int64, len(batch))
		for i, a := range batch {
			ids[i] = a.ChangeID
		}
		status, err := lib.Changes(ctx, ids)
		if err != nil {
			return err
		}
		for _, a := range batch {
			s, exists := status[a.ChangeID]
			o := a.outcome()
			if exists {
				o = outcomeOf(s)
			} else {
				o.Expired = true
			}
			encoded := mustJSON(o)
			if encoded == mustJSON(a.outcome()) {
				continue
			}
			err = m.db.Write(ctx, func(tx *sqlx.Tx) error {
				res, err := tx.ExecContext(ctx, `UPDATE agents_acceptances SET outcome=?,final=? WHERE id=? AND outcome=?`, encoded, !exists, a.ID, a.Outcome)
				if err != nil {
					return err
				}
				if n, err := res.RowsAffected(); err != nil || n == 0 {
					return err
				}
				_, err = m.insertEvent(ctx, tx, event{Kind: "outcome", Proposal: a.ProposalID, Acceptance: a.ID, Revision: a.Revision, ActorKind: "system", ActorID: "system", Actor: "Shelf",
					Data: map[string]any{"acceptance_id": a.ID, "change_id": a.ChangeID, "state": o.State, "reason": o.Reason, "undone": o.Undone, "written": o.Written, "files": o.Files, "expired": o.Expired}})
				return err
			})
			if err != nil {
				return err
			}
			m.publish(a.ProposalID)
		}
	}
	return nil
}

func (m *Module) retain(ctx context.Context) error {
	if !m.enabled {
		return nil
	}
	lib, err := m.lib()
	if err != nil {
		return err
	}
	cut := m.Now().Add(-365 * 24 * time.Hour).UTC().Format("2006-01-02T15:04:05.000Z")
	return m.db.Write(ctx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM agents_events WHERE proposal_id IS NULL AND at<? AND id<=(SELECT events_cursor FROM agents_learning WHERE id=1)`, cut); err != nil {
			return err
		}
		var ids []int64
		if err := tx.SelectContext(ctx, &ids, `SELECT p.id FROM agents_proposals p WHERE (p.pending=0 OR p.withdrawn_at IS NOT NULL) AND p.updated_at<? AND NOT EXISTS(SELECT 1 FROM agents_acceptances a WHERE a.proposal_id=p.id AND a.final=0) AND NOT EXISTS(SELECT 1 FROM agents_events e WHERE e.proposal_id=p.id AND e.id>(SELECT events_cursor FROM agents_learning WHERE id=1)) AND NOT EXISTS(SELECT 1 FROM agents_proposals f WHERE f.follow_up_of=p.id)`, cut); err != nil {
			return err
		}
		for _, id := range ids {
			if err := lib.Unpin(ctx, tx, holder(id)); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM agents_proposals WHERE id=?`, id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM agents_runs WHERE started_at<? AND NOT EXISTS(SELECT 1 FROM agents_proposals p WHERE p.run_id=agents_runs.id) AND NOT EXISTS(SELECT 1 FROM agents_revisions r WHERE r.run_id=agents_runs.id)`, cut); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM agents_usage WHERE day<?`, day(m.Now().Add(-30*24*time.Hour)))
		return err
	})
}
