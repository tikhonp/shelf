package agents

import (
	"context"
	"encoding/json"
	"errors"
	"io"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/libraryport"
)

const (
	uploadLimit      = 32 << 20
	maxClient        = 200
	maxAlbumsPage    = 100
	outstandingLimit = 100
)

func (m *Module) agentRoutes(g *echo.Group) {
	g.GET("", m.h(m.description))
	g.POST("/runs", m.h(m.bootstrap))
	g.GET("/albums", m.need(OpLibraryRead, m.albums))
	g.GET("/albums/:id", m.need(OpLibraryRead, m.album))
	g.GET("/albums/:id/cover", m.need(OpLibraryRead, m.albumCover))
	g.GET("/albums/:id/suggestions", m.need(OpLibraryRead, m.suggestions))
	g.GET("/history", m.need(OpHistoryRead, m.history))
	g.POST("/covers", m.need(OpCoversUpload, m.upload))
	g.POST("/covers/offers/:offer", m.need(OpLibraryLookup, m.offer))
	g.GET("/proposals", m.h(m.listProposals))
	g.GET("/proposals/:id", m.h(m.getDetail))
	g.POST("/proposals", m.need(OpProposalsWrite, m.postProposal))
	g.POST("/proposals/:id/revisions", m.need(OpProposalsWrite, m.postRevision))
	g.POST("/proposals/:id/comments", m.need(OpProposalsWrite, m.postAgentComment))
	g.POST("/proposals/:id/withdraw", m.need(OpProposalsWrite, m.postWithdraw))
	g.GET("/events", m.h(m.getEvents))
	g.GET("/memory", m.h(m.getMemory))
	g.GET("/memory/:key", m.h(m.getMemoryKey))
	g.POST("/memory/commit", m.need(OpMemoryWrite, m.commitMemory))
	g.GET("/learning", m.h(m.getLearning))
}

func (m *Module) inboxRoutes(g *echo.Group) {
	g.GET("", m.h(m.info))
	g.GET("/proposals", m.h(m.listProposals))
	g.GET("/proposals/:id", m.h(m.getDetail))
	g.POST("/proposals/:id/preview", m.h(m.previewSelection))
	g.POST("/proposals/:id/accept", m.h(m.postAccept))
	g.POST("/proposals/:id/revisions", m.h(m.postUserRevision))
	for _, r := range []struct{ path, kind string }{{"decline", "declined"}, {"request-changes", "changes_requested"}, {"comments", "comment"}} {
		g.POST("/proposals/:id/"+r.path, m.h(func(c *echo.Context) error { return m.postDecision(c, r.kind) }))
	}
	g.GET("/albums/:id/proposals", m.h(m.albumProposals))
	g.GET("/connections", m.h(m.listConnections))
	g.POST("/connections", m.h(m.addConnection))
	g.POST("/connections/:id/revoke", m.h(m.revokeConnection))
	g.POST("/connections/:id/secret", m.h(m.newSecret))
	g.GET("/setup", m.h(m.setup))
	g.GET("/memory", m.h(m.getMemory))
	g.POST("/memory", m.h(func(c *echo.Context) error { return m.userMemory(c, "create") }))
	g.PUT("/memory/:id", m.h(func(c *echo.Context) error { return m.userMemory(c, "correct") }))
	g.DELETE("/memory/:id", m.h(func(c *echo.Context) error { return m.userMemory(c, "delete") }))
	g.POST("/memory/:id/confirm", m.h(func(c *echo.Context) error { return m.userMemory(c, "confirm") }))
	g.POST("/memory/reset", m.h(m.resetMemory))
	g.GET("/memory/export", m.h(m.exportMemory))
}

func (m *Module) info(c *echo.Context) error {
	var counts struct {
		Pending     int `db:"pending"`
		Changes     int `db:"changes"`
		Connections int `db:"connections"`
	}
	if err := m.db.R.GetContext(c.Request().Context(), &counts, `SELECT
		(SELECT count(*) FROM agents_proposals WHERE pending>0 AND withdrawn_at IS NULL) AS pending,
		(SELECT count(*) FROM agents_proposals WHERE changes_requested_at IS NOT NULL AND pending>0 AND withdrawn_at IS NULL) AS changes,
		(SELECT count(*) FROM agents_connections WHERE revoked_at IS NULL) AS connections`); err != nil {
		return err
	}
	mode := "none"
	if m.accounts != nil && m.accounts.AuthenticationEnabled() {
		mode = "simple"
	}
	return c.JSON(200, map[string]any{"pending": counts.Pending, "changes_requested": counts.Changes, "connections": counts.Connections, "accounts": mode, "can_create_connections": mode == "simple"})
}

func (m *Module) listConnections(c *echo.Context) error {
	cs, err := m.ListConnections(c.Request().Context())
	if err != nil {
		return err
	}
	return c.JSON(200, cs)
}

func (m *Module) addConnection(c *echo.Context) error {
	if m.accounts == nil || !m.accounts.AuthenticationEnabled() {
		return fail(403, "forbidden_operation", "use shelf manage agents add <name> without Shelf sign-in")
	}
	var b struct {
		Name       string   `json:"name"`
		Operations []string `json:"operations"`
	}
	if err := decode(c, 1<<20, &b); err != nil {
		return err
	}
	if err := checkName(b.Name); err != nil {
		return invalid("%s", err)
	}
	if _, err := checkOperations(b.Operations); err != nil {
		return invalid("%s", err)
	}
	conn, token, err := m.AddConnection(c.Request().Context(), b.Name, b.Operations)
	if errors.Is(err, ErrNameTaken) {
		return conflict("duplicate", "an active connection has this name")
	}
	if err != nil {
		return err
	}
	return c.JSON(201, map[string]any{"connection": conn, "token": token, "prompt": prompt(m.serverOrigin(c)+"/api/agent/v1", m.reviewBase(c), token)})
}

func (m *Module) newSecret(c *echo.Context) error {
	if m.accounts == nil || !m.accounts.AuthenticationEnabled() {
		return fail(403, "forbidden_operation", "use shelf manage agents secret <id> without Shelf sign-in")
	}
	id, err := idParam(c, "id")
	if err != nil {
		return err
	}
	conn, token, err := m.NewSecret(c.Request().Context(), id)
	switch {
	case errors.Is(err, ErrConnectionNotFound):
		return notFound("connection")
	case errors.Is(err, ErrAlreadyRevoked):
		return conflict("revoked", "this connection was revoked")
	case err != nil:
		return err
	}
	return c.JSON(200, map[string]any{"connection": conn, "token": token, "prompt": prompt(m.serverOrigin(c)+"/api/agent/v1", m.reviewBase(c), token)})
}

func (m *Module) revokeConnection(c *echo.Context) error {
	id, err := idParam(c, "id")
	if err != nil {
		return err
	}
	if err := m.RevokeConnection(c.Request().Context(), id); errors.Is(err, ErrConnectionNotFound) {
		return notFound("connection")
	} else if err != nil && !errors.Is(err, ErrAlreadyRevoked) {
		return err
	}
	return c.JSON(200, map[string]any{"revoked": true})
}

func (m *Module) setup(c *echo.Context) error {
	base := m.serverOrigin(c) + "/api/agent/v1"
	ops := make([]map[string]string, len(Operations))
	for i, o := range Operations {
		ops[i] = map[string]string{"name": o.Name, "summary": o.Summary}
	}
	return c.JSON(200, map[string]any{"api_base": base, "review_base": m.reviewBase(c), "operations": ops, "prompt": prompt(base, m.reviewBase(c), "")})
}

func (m *Module) description(c *echo.Context) error {
	endpoints := []map[string]string{}
	for _, r := range []struct{ method, path, op, summary string }{
		{"POST", "/runs", "", "Start a fresh run; returns run_id, shared memory without context bodies, learning progress, this connection's outstanding work, limits and usage"},
		{"GET", "/albums?limit=100&offset=0&search=&filter=", "library.read", "Search current albums; filter=issues lists albums with check issues"},
		{"GET", "/albums/:id", "library.read", "Read track IDs, base revisions, tags and check issues"},
		{"GET", "/albums/:id/suggestions?external=false", "library.read", "Local suggestions; external=true also requires library.lookup"},
		{"GET", "/history?after=0&limit=50", "history.read", "Existing tagging history with authors, undo state and coverage gaps"},
		{"POST", "/covers", "covers.upload", "Upload raw JPEG or PNG bytes; returns the cover id"},
		{"POST", "/covers/offers/:offer", "library.lookup", "Materialize a cover offer from suggestions; returns the cover id"},
		{"GET", "/proposals?state=all&after=0", "", "List proposals"},
		{"GET", "/proposals/:id", "", "Read a proposal: head, current revision, events, and acceptances with their outcome"},
		{"POST", "/proposals", "proposals.write", "Create a proposal for one album"},
		{"POST", "/proposals/:id/revisions", "proposals.write", "Send a full new revision"},
		{"POST", "/proposals/:id/comments", "proposals.write", "Comment on a proposal"},
		{"POST", "/proposals/:id/withdraw", "proposals.write", "Withdraw the pending ops"},
		{"GET", "/events?after=0&limit=100", "", "Replay durable feedback; stop when next equals highest"},
		{"GET", "/memory?status=all&after=0", "", "List shared rules, preferences, context and tombstones"},
		{"GET", "/memory/:key", "", "Read one memory entry with its body"},
		{"GET", "/learning", "", "Read the library-wide learning checkpoint"},
		{"POST", "/memory/commit", "memory.write", "Atomically update memory and the learning checkpoint"},
	} {
		endpoints = append(endpoints, map[string]string{"method": r.method, "path": r.path, "operation": r.op, "summary": r.summary})
	}
	fields := []libraryport.Field{}
	if lib, err := m.lib(); err == nil {
		fields = lib.Fields()
	}
	return c.JSON(200, map[string]any{"protocol": 1, "endpoints": endpoints, "fields": fields,
		"bodies": map[string]map[string]string{
			"POST /runs": {"client": "your name and model, up to 200 bytes"},
			"POST /proposals": {
				"run_id": "from POST /runs", "album_id": "the album", "title": "required, up to 200 characters", "reason": "required, up to 4000 characters, saying what changes and why",
				"uncertainties": "what you could not confirm, up to 2000 characters", "confidence": "0 to 100, or omit", "evidence": "up to 20 proposal evidence items",
				"base": "[{track_id, revision}] for every track an op touches, every album track for a cover op", "ops": "1 to 100 ops",
				"group":        "optional label shared by the proposals of one pass, up to 100 characters",
				"follow_up_of": "optional ID of the proposal whose declined op this repeats", "follow_up_reason": "required with follow_up_of: the new evidence",
			},
			"POST /proposals/:id/revisions": {
				"run_id": "from POST /runs", "parent_revision": "the proposal's head", "title": "required", "reason": "required", "uncertainties": "optional",
				"confidence": "optional", "evidence": "optional", "base": "required, as in POST /proposals",
				"ops": "the full op list; decided ops unchanged, a dropped op's ID never reused",
			},
			"POST /proposals/:id/comments": {"run_id": "from POST /runs", "body": "the comment, up to 4000 characters"},
			"POST /proposals/:id/withdraw": {"run_id": "from POST /runs", "revision": "the proposal's head", "reason": "why"},
			"POST /memory/commit":          {"run_id": "from POST /runs", "writes": "up to 100 memory writes", "learning": "optional learning write"},
			"op": {
				"id": "unique in the revision, matching ^[a-z0-9][a-z0-9._-]{0,47}$", "type": "tag or cover",
				"field": "a tag op: a name from fields", "tag_key": "a tag op: a raw tag key, instead of field",
				"tracks": "a tag op: [{track_id, values}]; values is the track's full new list, [] removes the tag",
				"anchor": "a tag op: the MusicBrainz release ID the value came from", "action": "a cover op: replace or remove",
				"image":       "a cover op with replace: the id from POST /covers or an offer",
				"every_track": "a cover op: true also embeds the cover in tracks that have none", "requires": "IDs of ops the user must accept with this one",
			},
			"proposal evidence": {"kind": "suggestion, memory, change, event, note or link", "source": "optional", "field": "optional", "anchor": "optional",
				"key": "optional memory key", "change": "optional history change ID", "event": "optional event ID", "text": "optional", "url": "optional link"},
			"memory write": {
				"op": "put or delete; an agent deletes only context an agent wrote", "key": "matching ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,119}$",
				"expected_version": "0 to create, else the entry's current version", "layer": "rule, preference or context; fixed once created",
				"title": "required, up to 200 bytes", "scope": "optional, up to 500 bytes", "body": "up to 64 KiB", "confidence": "optional, 0 to 100",
				"evidence":   "up to 20 memory evidence items",
				"reconsider": "{reason, evidence_events}, required for an entry with corrected_event; cite a user event newer than it",
			},
			"memory evidence": {"event": "optional event ID", "change": "optional history change ID", "proposal": "optional proposal ID", "note": "optional, up to 4000 bytes"},
			"learning write": {
				"expected_version": "learning.version", "events_cursor": "the last event you read", "history_cursor": "the last history change you read; send it back unchanged otherwise",
				"checkpoint": "your JSON state, up to 64 KiB; an omitted one becomes {}",
			},
		},
		"operation_examples": []Op{
			{ID: "genre", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Art Rock"}}}},
			{ID: "custom", Type: "tag", TagKey: "MOOD", Tracks: []OpTrack{{TrackID: 1, Values: []string{}}}},
			{ID: "artwork", Type: "cover", Action: "replace", Image: "sha256 returned by upload or materialized offer"},
			{ID: "remove-artwork", Type: "cover", Action: "remove"},
		},
		"rules": []string{
			"The API refuses unknown JSON fields.",
			"Use actual track IDs and revisions returned by GET /albums/:id. Replace example IDs and hashes.",
			"An empty values array removes a tag. Values are independent literal strings.",
			"A field op updates existing alias keys in place, so an alias Navidrome already reads, such as WRITER for composer, needs no change. To rename a raw key, use tag_key ops to set the new key and clear the old one.",
			"A revision has at most one cover op, and two ops may not set the same field of one track.",
			"A proposal takes one anchor. Shelf refuses an anchored op that would leave a track with another musicbrainz_albumid.",
			"requires lists operation IDs that must be reviewed together. Cycles are refused.",
			"An op that repeats a pending op of another proposal is refused. One that repeats a declined op needs follow_up_of and follow_up_reason.",
			"POST /proposals/:id/revisions sends the full operation list; decided operations must remain unchanged.",
			"An undo arrives as an outcome event with undone true. GET /proposals/:id also shows it in acceptances[].outcome.undone.",
			"GET /events never returns an empty next. Stop paging when next equals highest.",
			"An agent may propose a rule but only a user can activate it. Active rules cannot be changed by an agent.",
			"All memory writes need expected_version, using 0 to create. To reconsider a corrected or deleted preference, cite a user event newer than the correction.",
			"POST /runs leaves out context bodies. GET /memory/:key returns a full document. Follow pagination cursors on list endpoints.",
			"Only Shelf users may accept. Return proposal URLs to the user for review.",
		},
		"proposal_example":      map[string]any{"run_id": 1, "album_id": 1, "title": "Correct genre", "reason": "Explain evidence", "base": []BaseTrack{{TrackID: 1, Revision: "from album read"}}, "ops": []Op{{ID: "genre", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Art Rock"}}}}}},
		"memory_commit_example": json.RawMessage(`{"run_id":1,"writes":[{"op":"put","key":"genres","expected_version":0,"layer":"preference","title":"Genre preference","body":"Prefer specific genres","evidence":[{"event":12,"note":"The user declined Rock for Art Rock"}]}],"learning":{"expected_version":0,"events_cursor":12,"history_cursor":0,"checkpoint":{}}}`),
	})
}

func (m *Module) outstanding(ctx context.Context, conn, cursor int64, review string) (map[string]any, error) {
	ids := []int64{}
	if err := m.db.R.SelectContext(ctx, &ids, `SELECT id FROM agents_proposals WHERE connection_id=? AND pending>0 AND withdrawn_at IS NULL ORDER BY updated_at DESC LIMIT ?`, conn, outstandingLimit); err != nil {
		return nil, err
	}
	var pending int
	if err := m.db.R.GetContext(ctx, &pending, `SELECT count(*) FROM agents_proposals WHERE connection_id=? AND pending>0 AND withdrawn_at IS NULL`, conn); err != nil {
		return nil, err
	}
	changes := []struct {
		Proposal int64  `db:"id" json:"proposal"`
		URL      string `db:"-" json:"url"`
		Album    int64  `db:"album_id" json:"album"`
		Event    int64  `db:"event" json:"comment_event"`
	}{}
	if err := m.db.R.SelectContext(ctx, &changes, `SELECT p.id, p.album_id,
		coalesce((SELECT max(e.id) FROM agents_events e WHERE e.proposal_id=p.id AND e.kind='changes_requested'), 0) AS event
		FROM agents_proposals p WHERE p.connection_id=? AND p.changes_requested_at IS NOT NULL AND p.pending>0 AND p.withdrawn_at IS NULL
		ORDER BY p.id LIMIT ?`, conn, outstandingLimit); err != nil {
		return nil, err
	}
	for i := range changes {
		changes[i].URL = review + itoa(changes[i].Proposal)
	}
	comments := []struct {
		Proposal int64 `db:"proposal_id" json:"proposal"`
		Event    int64 `db:"event" json:"event"`
	}{}
	if err := m.db.R.SelectContext(ctx, &comments, `SELECT e.proposal_id, max(e.id) AS event FROM agents_events e
		JOIN agents_proposals p ON p.id=e.proposal_id
		WHERE p.connection_id=? AND p.withdrawn_at IS NULL AND e.kind='comment' AND e.actor_kind='user'
		AND NOT EXISTS (SELECT 1 FROM agents_events a WHERE a.proposal_id=e.proposal_id AND a.actor_kind='agent' AND a.id>e.id)
		GROUP BY e.proposal_id ORDER BY e.proposal_id LIMIT ?`, conn, outstandingLimit); err != nil {
		return nil, err
	}
	outcomes := []struct {
		Proposal   int64  `db:"proposal_id" json:"proposal"`
		Acceptance int64  `db:"acceptance_id" json:"acceptance"`
		State      string `db:"state" json:"state"`
		Undone     bool   `db:"undone" json:"undone"`
		Event      int64  `db:"id" json:"event"`
	}{}
	if err := m.db.R.SelectContext(ctx, &outcomes, `SELECT e.id, e.proposal_id, coalesce(e.acceptance_id, 0) AS acceptance_id,
		coalesce(json_extract(e.data, '$.state'), '') AS state, coalesce(json_extract(e.data, '$.undone'), 0) AS undone
		FROM agents_events e JOIN agents_proposals p ON p.id=e.proposal_id
		WHERE p.connection_id=? AND e.kind='outcome' AND e.id>? ORDER BY e.id LIMIT ?`, conn, cursor, outstandingLimit); err != nil {
		return nil, err
	}
	return map[string]any{"proposals": ids, "pending": pending, "changes_requested": changes, "unanswered_comments": comments, "outcomes": outcomes}, nil
}

func (m *Module) bootstrap(c *echo.Context) error {
	var b struct {
		Client string `json:"client"`
	}
	if err := decode(c, 1<<20, &b); err != nil {
		return err
	}
	if len(b.Client) > maxClient {
		return invalid("client too long")
	}
	ctx, conn := c.Request().Context(), current(c)
	var run int64
	if err := m.db.Write(ctx, func(tx *sqlx.Tx) error {
		if err := m.spend(ctx, tx, conn.ID, "run", 1); err != nil {
			return err
		}
		r, err := tx.ExecContext(ctx, `INSERT INTO agents_runs(connection_id,client,started_at,last_seen_at) VALUES(?,?,?,?)`, conn.ID, b.Client, m.now(), m.now())
		if err == nil {
			run, err = r.LastInsertId()
		}
		return err
	}); err != nil {
		return err
	}
	l, err := learning(ctx, m.db.R)
	if err != nil {
		return err
	}
	var docs []memoryRow
	if err := m.db.R.SelectContext(ctx, &docs, `SELECT * FROM agents_memory ORDER BY id`); err != nil {
		return err
	}
	memory := make([]map[string]any, len(docs))
	for i, d := range docs {
		v := d.json()
		if d.Layer == "context" && d.Status != "deleted" {
			delete(v, "body")
		}
		memory[i] = v
	}
	out, err := m.outstanding(ctx, conn.ID, l.Events, m.reviewBase(c))
	if err != nil {
		return err
	}
	lj := l.json()
	var unread int64
	if err := m.db.R.GetContext(ctx, &unread, `SELECT count(*) FROM agents_events WHERE id>?`, l.Events); err != nil {
		return err
	}
	lj["unprocessed_events"] = unread
	u, err := m.usage(ctx, conn.ID)
	if err != nil {
		return err
	}
	return c.JSON(201, map[string]any{"protocol": 1, "run_id": run, "connection": conn, "library": map[string]any{"name": "Music Shelf", "review_base": m.reviewBase(c)},
		"memory": memory, "learning": lj, "outstanding": out, "feedback_after": l.Events,
		"limits": map[string]any{"ops_per_proposal": maxOps, "edits_per_proposal": maxEdits, "pending_proposals": m.limits.MaxPending, "daily": m.dailyBudgets()}, "usage": u})
}

func (m *Module) albums(c *echo.Context) error {
	lib, err := m.lib()
	if err != nil {
		return err
	}
	limit, err := intQuery(c, "limit", maxAlbumsPage, 1, maxAlbumsPage)
	if err != nil {
		return err
	}
	offset, err := intQuery(c, "offset", 0, 0, 1<<31)
	if err != nil {
		return err
	}
	q := libraryport.AlbumQuery{Search: c.QueryParam("search"), Filter: c.QueryParam("filter"), Folder: c.QueryParam("folder"),
		Source: c.QueryParam("source"), Sort: c.QueryParam("sort"), Desc: c.QueryParam("desc") == "true", Limit: int(limit), Offset: int(offset)}
	p, err := lib.Albums(c.Request().Context(), q)
	if err != nil {
		return m.libraryError(err)
	}
	return c.JSON(200, p)
}

func (m *Module) album(c *echo.Context) error {
	id, err := idParam(c, "id")
	if err != nil {
		return err
	}
	lib, err := m.lib()
	if err != nil {
		return err
	}
	a, err := lib.Album(c.Request().Context(), id)
	if err != nil {
		return m.libraryError(err)
	}
	return c.JSON(200, a)
}

func (m *Module) albumCover(c *echo.Context) error {
	id, err := idParam(c, "id")
	if err != nil {
		return err
	}
	lib, err := m.lib()
	if err != nil {
		return err
	}
	b, mime, err := lib.AlbumCover(c.Request().Context(), id)
	if err != nil {
		return m.libraryError(err)
	}
	return c.Blob(200, mime, b)
}

func (m *Module) suggestions(c *echo.Context) error {
	id, err := idParam(c, "id")
	if err != nil {
		return err
	}
	external, conn := c.QueryParam("external") == "true", current(c)
	if external && !conn.can(OpLibraryLookup) {
		return fail(403, "forbidden_operation", "external lookups need library.lookup")
	}
	lib, err := m.lib()
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	var raw json.RawMessage
	work := func() error { var e error; raw, e = lib.Suggestions(ctx, id, external); return e }
	if external {
		if err := m.spendNow(ctx, conn.ID, "lookup", 1); err != nil {
			return err
		}
		err = m.lookup(ctx, work)
	} else {
		err = work()
	}
	if err != nil {
		return m.libraryError(err)
	}
	return c.JSON(200, raw)
}

func (m *Module) history(c *echo.Context) error {
	after, err := intQuery(c, "after", 0, 0, 1<<62)
	if err != nil {
		return err
	}
	limit, err := intQuery(c, "limit", 50, 1, 50)
	if err != nil {
		return err
	}
	lib, err := m.lib()
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	p, err := lib.History(ctx, after, int(limit))
	if err != nil {
		return err
	}
	high := p.TrimmedThrough
	for _, ch := range p.Changes {
		high = max(high, ch.ID)
	}
	if err := m.db.Write(ctx, func(tx *sqlx.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE agents_state SET value=max(value,?) WHERE key='history_high'`, high)
		return err
	}); err != nil {
		return err
	}
	return c.JSON(200, p)
}

func (m *Module) upload(c *echo.Context) error {
	ctx, conn := c.Request().Context(), current(c)
	lib, err := m.lib()
	if err != nil {
		return err
	}
	var img libraryport.Image
	err = m.lookup(ctx, func() error {
		b, err := io.ReadAll(io.LimitReader(c.Request().Body, uploadLimit+1))
		if err != nil {
			return invalid("cannot read image")
		}
		if len(b) > uploadLimit {
			return fail(413, "quota", "cover over 32 MiB")
		}
		if err := m.spendNow(ctx, conn.ID, "upload_bytes", int64(len(b))); err != nil {
			return err
		}
		img, err = lib.PutCover(ctx, b)
		return err
	})
	if err != nil {
		return m.libraryError(err)
	}
	return c.JSON(201, img)
}

func (m *Module) offer(c *echo.Context) error {
	ctx := c.Request().Context()
	if err := m.spendNow(ctx, current(c).ID, "lookup", 1); err != nil {
		return err
	}
	lib, err := m.lib()
	if err != nil {
		return err
	}
	var img libraryport.Image
	if err := m.lookup(ctx, func() error { var e error; img, e = lib.MaterializeOffer(ctx, c.Param("offer")); return e }); err != nil {
		return m.libraryError(err)
	}
	return c.JSON(201, img)
}

func (m *Module) albumProposals(c *echo.Context) error {
	id, err := idParam(c, "id")
	if err != nil {
		return err
	}
	lib, err := m.lib()
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	trackPaths, err := lib.AlbumTrackPaths(ctx, id)
	if err != nil {
		return m.libraryError(err)
	}
	paths := make([]string, 0, len(trackPaths))
	for _, p := range trackPaths {
		paths = append(paths, p)
	}
	var ids []int64
	if len(paths) > 0 {
		q, args, err := sqlx.In(`SELECT DISTINCT p.id FROM agents_proposals p JOIN agents_targets t ON t.proposal_id=p.id WHERE p.pending>0 AND p.withdrawn_at IS NULL AND t.path IN (?) ORDER BY p.id DESC`, paths)
		if err != nil {
			return err
		}
		if err := m.db.R.SelectContext(ctx, &ids, q, args...); err != nil {
			return err
		}
	}
	out := make([]map[string]any, 0, len(ids))
	for _, pid := range ids {
		d, err := m.detail(ctx, pid, m.reviewBase(c), false)
		if err != nil {
			return err
		}
		out = append(out, d)
	}
	return c.JSON(200, map[string]any{"proposals": out})
}
