package agents

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/platform/db"
)

type memoryRow struct {
	ID         int64  `db:"id"`
	Key        string `db:"key"`
	Layer      string `db:"layer"`
	Status     string `db:"status"`
	Title      string `db:"title"`
	Scope      string `db:"scope"`
	Body       string `db:"body"`
	Confidence *int   `db:"confidence"`
	Evidence   string `db:"evidence"`
	Version    int64  `db:"version"`
	AuthorKind string `db:"author_kind"`
	AuthorID   string `db:"author_id"`
	Author     string `db:"author"`
	Connection *int64 `db:"connection_id"`
	Run        *int64 `db:"run_id"`
	Corrected  *int64 `db:"corrected_event"`
	Created    string `db:"created_at"`
	Updated    string `db:"updated_at"`
}

func (r memoryRow) json() map[string]any {
	return map[string]any{
		"id": r.ID, "key": r.Key, "layer": r.Layer, "status": r.Status,
		"title": r.Title, "scope": r.Scope, "body": r.Body, "confidence": r.Confidence,
		"evidence": json.RawMessage(cmp.Or(r.Evidence, "[]")), "version": r.Version,
		"author_kind": r.AuthorKind, "author": r.Author, "corrected_event": r.Corrected,
		"created_at": r.Created, "updated_at": r.Updated,
	}
}

type learningRow struct {
	ID         int    `db:"id"`
	Version    int64  `db:"version"`
	Events     int64  `db:"events_cursor"`
	History    int64  `db:"history_cursor"`
	Checkpoint string `db:"checkpoint"`
	Updated    string `db:"updated_at"`
	Connection *int64 `db:"connection_id"`
	Run        *int64 `db:"run_id"`
}

func (r learningRow) json() map[string]any {
	return map[string]any{"version": r.Version, "events_cursor": r.Events, "history_cursor": r.History, "checkpoint": json.RawMessage(r.Checkpoint), "updated_at": r.Updated}
}

func learning(ctx context.Context, q querier) (learningRow, error) {
	var r learningRow
	err := q.GetContext(ctx, &r, `SELECT * FROM agents_learning WHERE id=1`)
	return r, err
}

type memEvidence struct {
	Event    int64  `json:"event,omitempty"`
	Change   int64  `json:"change,omitempty"`
	Proposal int64  `json:"proposal,omitempty"`
	Note     string `json:"note,omitempty"`
}

type memoryWrite struct {
	Op         string        `json:"op"`
	Key        string        `json:"key"`
	Expected   int64         `json:"expected_version"`
	Layer      string        `json:"layer"`
	Title      string        `json:"title"`
	Scope      string        `json:"scope"`
	Body       string        `json:"body"`
	Confidence *int          `json:"confidence"`
	Evidence   []memEvidence `json:"evidence"`
	Reconsider *struct {
		Reason string  `json:"reason"`
		Events []int64 `json:"evidence_events"`
	} `json:"reconsider"`
}

type learningWrite struct {
	Expected   int64           `json:"expected_version"`
	Events     int64           `json:"events_cursor"`
	History    int64           `json:"history_cursor"`
	Checkpoint json.RawMessage `json:"checkpoint"`
}

var memoryKey = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,119}$`)

func nextMemoryVersion(ctx context.Context, tx *sqlx.Tx) (int64, error) {
	var version int64
	err := tx.GetContext(ctx, &version, `UPDATE agents_state SET value=value+1 WHERE key='memory_version' RETURNING value`)
	return version, err
}

func (m *Module) memoryWrite(ctx context.Context, tx *sqlx.Tx, w memoryWrite, conn Connection, run int64) (memoryRow, error) {
	var old memoryRow
	err := tx.GetContext(ctx, &old, `SELECT * FROM agents_memory WHERE key=?`, w.Key)
	exists := err == nil
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return old, err
		}
		// sqlx allocates pointer fields before returning ErrNoRows.
		old = memoryRow{}
	}
	if !memoryKey.MatchString(w.Key) {
		return old, invalid("invalid memory key")
	}
	if old.Version != w.Expected {
		return old, conflict("stale_memory", "memory changed", "current", old.json())
	}
	if exists && w.Layer != "" && old.Layer != w.Layer {
		return old, invalid("memory layer cannot change")
	}
	agent, a, kind := conn.ID != 0, userActor(ctx), "user"
	if agent {
		a.ID, a.Name, kind = agentID(conn.ID), conn.Name, "agent"
	}
	if exists && w.Layer == "" {
		w.Layer = old.Layer
	}
	if !slices.Contains([]string{"rule", "preference", "context"}, w.Layer) {
		return old, invalid("layer is rule, preference or context")
	}
	if agent && exists && old.Layer == "rule" && old.Status == "active" {
		return old, conflict("user_corrected", "active user rules cannot be changed by an agent")
	}
	if agent && old.Corrected != nil {
		valid := false
		if w.Reconsider != nil && strings.TrimSpace(w.Reconsider.Reason) != "" && len(w.Reconsider.Reason) <= 4000 {
			for _, id := range w.Reconsider.Events {
				if id > *old.Corrected {
					var n int
					if err := tx.GetContext(ctx, &n, `SELECT count(*) FROM agents_events WHERE id=? AND actor_kind='user' AND kind IN ('comment','accepted','declined','changes_requested','proposal_edited','memory_changed')`, id); err != nil {
						return old, err
					}
					valid = valid || n == 1
				}
			}
		}
		if !valid {
			return old, conflict("user_corrected", "user-corrected memory needs newer user evidence and a reason", "current", old.json())
		}
	}
	var status string
	switch w.Op {
	case "delete":
		if !exists {
			return old, notFound("memory")
		}
		if agent && (old.Layer != "context" || old.AuthorKind != "agent") {
			return old, conflict("user_corrected", "an agent may only delete agent context")
		}
		status = "deleted"
		w.Title, w.Scope, w.Body, w.Confidence = old.Title, old.Scope, old.Body, old.Confidence
		_ = json.Unmarshal([]byte(old.Evidence), &w.Evidence)
		if old.Layer == "context" {
			w.Body, w.Scope, w.Evidence = "", "", nil
		}
	case "", "put":
		status = "active"
		if agent && w.Layer == "rule" {
			status = "proposed"
		}
	default:
		return old, invalid("memory op is put or delete")
	}
	if len(w.Title) == 0 || len(w.Title) > 200 || len(w.Scope) > 500 || len(w.Body) > 65536 || len(w.Evidence) > 20 || w.Confidence != nil && (*w.Confidence < 0 || *w.Confidence > 100) {
		return old, invalid("memory fields exceed their limits")
	}
	if w.Evidence == nil {
		w.Evidence = []memEvidence{}
	}
	for _, ev := range w.Evidence {
		if len(ev.Note) > 4000 {
			return old, invalid("evidence note too long")
		}
	}
	now := m.now()
	var connID, runID any
	if agent {
		connID, runID = conn.ID, run
	}
	version, err := nextMemoryVersion(ctx, tx)
	if err != nil {
		return old, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO agents_memory(key,layer,status,title,scope,body,confidence,evidence,version,author_kind,author_id,author,connection_id,run_id,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(key) DO UPDATE SET status=excluded.status,title=excluded.title,scope=excluded.scope,body=excluded.body,confidence=excluded.confidence,evidence=excluded.evidence,version=excluded.version,author_kind=excluded.author_kind,author_id=excluded.author_id,author=excluded.author,connection_id=excluded.connection_id,run_id=excluded.run_id,updated_at=excluded.updated_at`,
		w.Key, w.Layer, status, w.Title, w.Scope, w.Body, w.Confidence, mustJSON(w.Evidence), version, kind, a.ID, a.Name, connID, runID, now, now); err != nil {
		return old, err
	}
	var out memoryRow
	if err := tx.GetContext(ctx, &out, `SELECT * FROM agents_memory WHERE key=?`, w.Key); err != nil {
		return old, err
	}
	if !agent {
		ev := userEvent(a, "memory_changed")
		ev.Memory, ev.Data = out.ID, map[string]any{"key": w.Key, "action": w.Op, "before": old.json(), "after": out.json()}
		id, err := m.insertEvent(ctx, tx, ev)
		if err != nil {
			return out, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE agents_memory SET corrected_event=? WHERE id=?`, id, out.ID); err != nil {
			return out, err
		}
		out.Corrected = &id
	}
	var quota struct {
		N    int `db:"n"`
		Size int `db:"size"`
	}
	if err := tx.GetContext(ctx, &quota, `SELECT count(*) AS n, coalesce(sum(length(CAST(body AS BLOB))),0) AS size FROM agents_memory`); err != nil {
		return out, err
	}
	if quota.N > 2000 || quota.Size > 4<<20 {
		return out, fail(413, "quota", "shared memory quota exceeded")
	}
	return out, nil
}

func (m *Module) commitMemory(c *echo.Context) error {
	var b struct {
		Run      int64          `json:"run_id"`
		Writes   []memoryWrite  `json:"writes"`
		Learning *learningWrite `json:"learning"`
	}
	if err := decode(c, 1<<20, &b); err != nil {
		return err
	}
	if len(b.Writes) > 100 {
		return invalid("at most 100 memory writes per commit")
	}
	ctx, conn := c.Request().Context(), current(c)
	docs := []map[string]any{}
	var state learningRow
	if err := m.db.Write(ctx, func(tx *sqlx.Tx) error {
		if err := m.checkRun(ctx, tx, conn, b.Run); err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, w := range b.Writes {
			if seen[w.Key] {
				return invalid("memory key repeated in commit")
			}
			seen[w.Key] = true
			r, err := m.memoryWrite(ctx, tx, w, conn, b.Run)
			if err != nil {
				return err
			}
			docs = append(docs, r.json())
		}
		var err error
		if state, err = learning(ctx, tx); err != nil || b.Learning == nil {
			return err
		}
		w := b.Learning
		if w.Expected != state.Version {
			return conflict("stale_learning", "learning progress changed", "current", state.json())
		}
		var high, historyHigh int64
		if err := tx.GetContext(ctx, &high, `SELECT coalesce(max(id),0) FROM agents_events`); err != nil {
			return err
		}
		if err := tx.GetContext(ctx, &historyHigh, `SELECT value FROM agents_state WHERE key='history_high'`); err != nil {
			return err
		}
		if w.Events < state.Events || w.Events > max(high, state.Events) || w.History < state.History || w.History > historyHigh {
			return invalid("learning cursors must advance within available feedback")
		}
		if len(w.Checkpoint) == 0 {
			w.Checkpoint = json.RawMessage(`{}`)
		}
		if len(w.Checkpoint) > 65536 || !json.Valid(w.Checkpoint) {
			return invalid("checkpoint must be JSON up to 64 KiB")
		}
		if _, err := tx.ExecContext(ctx, `UPDATE agents_learning SET version=version+1,events_cursor=?,history_cursor=?,checkpoint=?,updated_at=?,connection_id=?,run_id=? WHERE id=1`,
			w.Events, w.History, string(w.Checkpoint), m.now(), conn.ID, b.Run); err != nil {
			return err
		}
		state, err = learning(ctx, tx)
		return err
	}); err != nil {
		return err
	}
	return c.JSON(200, map[string]any{"memory": docs, "learning": state.json()})
}

func (m *Module) getMemory(c *echo.Context) error {
	after, err := intQuery(c, "after", 0, 0, 1<<62)
	if err != nil {
		return err
	}
	limit, err := intQuery(c, "limit", 100, 1, 100)
	if err != nil {
		return err
	}
	q, args := `SELECT * FROM agents_memory WHERE id>?`, []any{after}
	for _, f := range []string{"layer", "status"} {
		if v := c.QueryParam(f); v != "" && v != "all" {
			q += ` AND ` + f + `=?`
			args = append(args, v)
		}
	}
	var rs []memoryRow
	if err := m.db.R.SelectContext(c.Request().Context(), &rs, q+` ORDER BY id LIMIT ?`, append(args, limit+1)...); err != nil {
		return err
	}
	var next any
	if int64(len(rs)) > limit {
		rs = rs[:limit]
		next = rs[len(rs)-1].ID
	}
	out := make([]map[string]any, len(rs))
	for i, r := range rs {
		out[i] = r.json()
	}
	return c.JSON(200, map[string]any{"memory": out, "next": next})
}

func (m *Module) getMemoryKey(c *echo.Context) error {
	var r memoryRow
	if err := m.db.R.GetContext(c.Request().Context(), &r, `SELECT * FROM agents_memory WHERE key=?`, c.Param("key")); errors.Is(err, sql.ErrNoRows) {
		return notFound("memory")
	} else if err != nil {
		return err
	}
	return c.JSON(200, r.json())
}

func (m *Module) getLearning(c *echo.Context) error {
	ctx := c.Request().Context()
	r, err := learning(ctx, m.db.R)
	if err != nil {
		return err
	}
	var n int
	if err := m.db.R.GetContext(ctx, &n, `SELECT count(*) FROM agents_events WHERE id>?`, r.Events); err != nil {
		return err
	}
	out := r.json()
	out["unprocessed_events"] = n
	return c.JSON(200, out)
}

func (m *Module) userMemory(c *echo.Context, action string) error {
	ctx := c.Request().Context()
	var w memoryWrite
	var before memoryRow
	if action == "create" {
		if err := decode(c, 1<<20, &w); err != nil {
			return err
		}
		if w.Layer != "rule" || w.Expected != 0 {
			return invalid("users create explicit rules")
		}
	} else {
		id, err := idParam(c, "id")
		if err != nil {
			return err
		}
		if err := m.db.R.GetContext(ctx, &before, `SELECT * FROM agents_memory WHERE id=?`, id); errors.Is(err, sql.ErrNoRows) {
			return notFound("memory")
		} else if err != nil {
			return err
		}
		w = memoryWrite{Key: before.Key, Layer: before.Layer, Title: before.Title, Scope: before.Scope, Body: before.Body, Confidence: before.Confidence}
		_ = json.Unmarshal([]byte(before.Evidence), &w.Evidence)
		if action == "delete" {
			v, err := intQuery(c, "expected_version", -1, 0, 1<<62)
			if err != nil || v < 0 {
				return invalid("expected_version is required")
			}
			w.Expected, w.Op = v, "delete"
		} else {
			var b struct {
				Expected   int64           `json:"expected_version"`
				Title      *string         `json:"title"`
				Scope      *string         `json:"scope"`
				Body       *string         `json:"body"`
				Confidence json.RawMessage `json:"confidence"`
			}
			if err := decode(c, 1<<20, &b); err != nil {
				return err
			}
			w.Expected = b.Expected
			if b.Title != nil {
				w.Title = *b.Title
			}
			if b.Scope != nil {
				w.Scope = *b.Scope
			}
			if b.Body != nil {
				w.Body = *b.Body
			}
			if b.Confidence != nil {
				if err := json.Unmarshal(b.Confidence, &w.Confidence); err != nil {
					return invalid("confidence must be a number or null")
				}
			}
			if action == "confirm" && (before.Layer != "rule" || before.Status != "proposed") {
				return invalid("only proposed rules can be confirmed")
			}
		}
	}
	if action == "delete" && before.Layer != "preference" {
		if err := m.db.Write(ctx, func(tx *sqlx.Tx) error {
			var now memoryRow
			if err := tx.GetContext(ctx, &now, `SELECT * FROM agents_memory WHERE id=?`, before.ID); err != nil {
				return err
			}
			if now.Version != w.Expected {
				return conflict("stale_memory", "memory changed", "current", now.json())
			}
			ev := userEvent(userActor(ctx), "memory_changed")
			ev.Memory, ev.Data = now.ID, map[string]any{"action": "deleted", "key": now.Key}
			if _, err := m.insertEvent(ctx, tx, ev); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `DELETE FROM agents_memory WHERE id=?`, now.ID)
			return err
		}); err != nil {
			return err
		}
		return c.JSON(200, map[string]any{"deleted": true})
	}
	var out memoryRow
	if err := m.db.Write(ctx, func(tx *sqlx.Tx) error { var e error; out, e = m.memoryWrite(ctx, tx, w, Connection{}, 0); return e }); err != nil {
		return err
	}
	return c.JSON(200, out.json())
}

func (m *Module) resetMemory(c *echo.Context) error {
	var b struct {
		Layers []string `json:"layers"`
	}
	if err := decode(c, 1<<20, &b); err != nil {
		return err
	}
	if len(b.Layers) == 0 || len(b.Layers) > 3 {
		return invalid("select memory layers")
	}
	for _, l := range b.Layers {
		if !slices.Contains([]string{"rule", "preference", "context"}, l) {
			return invalid("unknown memory layer")
		}
	}
	ctx, a := c.Request().Context(), userActor(c.Request().Context())
	if err := m.db.Write(ctx, func(tx *sqlx.Tx) error {
		q, args, err := sqlx.In(`SELECT * FROM agents_memory WHERE layer IN (?)`, b.Layers)
		if err != nil {
			return err
		}
		var rs []memoryRow
		if err := tx.SelectContext(ctx, &rs, q, args...); err != nil {
			return err
		}
		for _, r := range rs {
			ev := userEvent(a, "memory_changed")
			ev.Memory, ev.Data = r.ID, map[string]any{"action": "reset", "key": r.Key}
			id, err := m.insertEvent(ctx, tx, ev)
			if err != nil {
				return err
			}
			if r.Layer == "preference" {
				var version int64
				version, err = nextMemoryVersion(ctx, tx)
				if err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, `UPDATE agents_memory SET status='deleted',version=?,corrected_event=?,updated_at=? WHERE id=?`, version, id, m.now(), r.ID)
			} else {
				_, err = tx.ExecContext(ctx, `DELETE FROM agents_memory WHERE id=?`, r.ID)
			}
			if err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return c.JSON(200, map[string]any{"reset": true})
}

func (m *Module) exportMemory(c *echo.Context) error {
	ctx := c.Request().Context()
	var rs []memoryRow
	if err := m.db.R.SelectContext(ctx, &rs, `SELECT * FROM agents_memory ORDER BY id`); err != nil {
		return err
	}
	docs := make([]map[string]any, len(rs))
	for i, r := range rs {
		docs[i] = r.json()
	}
	l, err := learning(ctx, m.db.R)
	if err != nil {
		return err
	}
	c.Response().Header().Set("Content-Disposition", `attachment; filename="shelf-memory.json"`)
	return c.JSON(200, map[string]any{"memory": docs, "learning": l.json(), "exported_at": stamp(db.At(m.Now()))})
}
