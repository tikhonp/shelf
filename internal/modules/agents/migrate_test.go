package agents

import (
	"context"
	"strings"
	"testing"

	"github.com/tikhonp/shelf/internal/platform/db"
	"github.com/tikhonp/shelf/internal/platform/db/dbtest"
)

func TestConfigurableLimitsMigrationPreservesDataAndSequences(t *testing.T) {
	d := dbtest.Open(t, New())
	dbtest.DownTo(t, d, New(), 5)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.W.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	count := func(q string) int {
		t.Helper()
		var n int
		if err := d.W.Get(&n, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	const at = "2026-12-06T10:00:00.000Z"
	exec(`INSERT INTO agents_connections (id, name, token_hash, operations, created_by_id, created_by, created_at) VALUES (1, 'Agent', 'h', '[]', 'cli', 'cli', ?)`, at)
	exec(`INSERT INTO agents_runs (id, connection_id, client, started_at, last_seen_at) VALUES (1, 1, 'v1', ?, ?)`, at, at)
	exec(`INSERT INTO agents_runs (id, connection_id, client, started_at, last_seen_at) VALUES (2, 1, 'v2', ?, ?)`, at, at)
	exec(`DELETE FROM agents_runs WHERE id = 2`)
	exec(`INSERT INTO agents_proposals (id, connection_id, run_id, album_id, folder, title, artist, head, pending, created_at, updated_at) VALUES (1, 1, 1, 1, 'a', 'Album', 'Artist', 1, 1, ?, ?)`, at, at)
	exec(`INSERT INTO agents_revisions (proposal_id, revision, author_kind, connection_id, run_id, author_id, author, title, reason, uncertainties, base, ops, preview, op_digests, created_at)
		VALUES (1, 1, 'agent', 1, 1, 'agent:1', 'Agent', 'Title', 'Reason', 'Uncertain', '[]', '[]', '{}', '{}', ?)`, at)
	exec(`INSERT INTO agents_events (id, at, kind, proposal_id, revision, actor_kind, actor_id, actor, connection_id, run_id, body)
		VALUES (1, ?, 'comment', 1, 1, 'agent', 'agent:1', 'Agent', 1, 1, 'hello')`, at)
	exec(`INSERT INTO agents_events (id, at, kind, proposal_id, revision, actor_kind, actor_id, actor, connection_id, run_id, body)
		VALUES (2, ?, 'comment', 1, 1, 'agent', 'agent:1', 'Agent', 1, 1, 'temp')`, at)
	exec(`DELETE FROM agents_events WHERE id = 2`)

	if err := db.MigrateUp(context.Background(), d, dbtest.Discard, New()); err != nil {
		t.Fatal(err)
	}
	if count(`SELECT count(*) FROM agents_runs`) != 1 || count(`SELECT count(*) FROM agents_revisions`) != 1 || count(`SELECT count(*) FROM agents_events`) != 1 {
		t.Fatal("rebuild lost rows")
	}
	if count(`SELECT count(*) FROM pragma_foreign_key_check`) != 0 || count(`PRAGMA foreign_keys`) != 1 {
		t.Fatal("foreign keys are broken or off")
	}

	// Sequences carry over and values above the old CHECK limits now insert cleanly.
	var runID int64
	if err := d.W.Get(&runID, `INSERT INTO agents_runs (connection_id, client, started_at, last_seen_at) VALUES (1, ?, ?, ?) RETURNING id`, strings.Repeat("c", 250), at, at); err != nil {
		t.Fatal(err)
	}
	if runID != 3 {
		t.Fatalf("run ID = %d, want 3", runID)
	}
	exec(`INSERT INTO agents_revisions (proposal_id, revision, author_kind, connection_id, run_id, author_id, author, title, reason, uncertainties, base, ops, preview, op_digests, created_at)
		VALUES (1, 2, 'agent', 1, ?, 'agent:1', 'Agent', ?, ?, ?, '[]', '[]', '{}', '{}', ?)`,
		runID, strings.Repeat("t", 250), strings.Repeat("r", 4200), strings.Repeat("u", 2200), at)
	var eventID int64
	if err := d.W.Get(&eventID, `INSERT INTO agents_events (at, kind, proposal_id, revision, actor_kind, actor_id, actor, connection_id, run_id, body)
		VALUES (?, 'comment', 1, 2, 'agent', 'agent:1', 'Agent', 1, ?, ?) RETURNING id`, at, runID, strings.Repeat("b", 4200)); err != nil {
		t.Fatal(err)
	}
	if eventID != 3 {
		t.Fatalf("event ID = %d, want 3", eventID)
	}

	// Compatible text containing a NUL byte stays intact across downgrade.
	exec(`INSERT INTO agents_events (at, kind, proposal_id, revision, actor_kind, actor_id, actor, connection_id, run_id, body)
		VALUES (?, 'comment', 1, 1, 'agent', 'agent:1', 'Agent', 1, 1, ?)`, at, "a\x00b")

	// Down migration refuses rollback while above-limit rows exist, leaving data and foreign keys intact.
	if err := db.MigrateDown(context.Background(), d, dbtest.Discard, New()); err == nil {
		t.Fatal("expected down migration to refuse rollback with above-limit rows")
	}
	if count(`PRAGMA foreign_keys`) != 1 || count(`SELECT count(*) FROM pragma_foreign_key_check`) != 0 {
		t.Fatal("foreign keys broken after refused down migration")
	}
	var keptBody string
	if err := d.W.Get(&keptBody, `SELECT body FROM agents_events WHERE id = ?`, eventID); err != nil {
		t.Fatal(err)
	}
	if len(keptBody) != 4200 {
		t.Fatalf("refused down migration altered body length to %d, want 4200", len(keptBody))
	}

	// Once above-limit rows are removed, down migration succeeds and preserves compatible values verbatim.
	exec(`DELETE FROM agents_events WHERE id = ?`, eventID)
	exec(`DELETE FROM agents_revisions WHERE proposal_id = 1 AND revision = 2`)
	exec(`DELETE FROM agents_runs WHERE id = ?`, runID)
	dbtest.DownTo(t, d, New(), 5)
	if count(`PRAGMA foreign_keys`) != 1 || count(`SELECT count(*) FROM pragma_foreign_key_check`) != 0 {
		t.Fatal("foreign keys broken after down migration")
	}
	if count(`SELECT count(*) FROM agents_revisions`) != 1 {
		t.Fatal("down migration lost revision")
	}
	var nulBody string
	if err := d.W.Get(&nulBody, `SELECT body FROM agents_events WHERE id = ?`, eventID+1); err != nil {
		t.Fatal(err)
	}
	if nulBody != "a\x00b" {
		t.Fatalf("down migration altered NUL body to %q, want %q", nulBody, "a\x00b")
	}
}
