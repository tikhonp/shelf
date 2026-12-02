package downloads

import (
	"testing"

	"github.com/tikhonp/shelf/internal/platform/db"
	"github.com/tikhonp/shelf/internal/platform/db/dbtest"
)

// Migration 00004 adds downloads.tracks_unavailable and rebuilds
// download_tracks to allow 'unavailable'. Both directions run inside goose's
// transaction with foreign keys on, and rolling back merges unavailable counts
// back into tracks_failed so counts match the converted failed track rows.
func TestUnavailableMigrationUpDown(t *testing.T) {
	d := dbtest.Open(t, New())
	dbtest.DownTo(t, d, New(), 3)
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
	const at = "2026-12-03T00:42:26.000Z"
	exec(`INSERT INTO downloads (id, source, kind, item_id, format, status, tracks_total, tracks_done, tracks_failed, origin, created_at)
		VALUES (1, 'applemusic', 'album', 'alb-1', 'applemusic:alac', 'partial', 3, 2, 1, 'web', ?)`, at)
	exec(`INSERT INTO download_tracks (download_id, position, disc, item_id, title, status, error)
		VALUES (1, 1, 1, 't1', 'Opening', 'done', ''), (1, 2, 1, 't2', 'Middle', 'done', ''), (1, 3, 1, 't3', 'End', 'failed', 'err')`)

	if err := db.MigrateUp(bg, d, dbtest.Discard, New()); err != nil {
		t.Fatal(err)
	}
	if count(`SELECT count(*) FROM pragma_foreign_key_check`) != 0 || count(`PRAGMA foreign_keys`) != 1 {
		t.Fatal("foreign keys are broken or off after up")
	}
	if count(`SELECT count(*) FROM download_tracks WHERE download_id = 1`) != 3 {
		t.Fatal("existing track rows lost on up")
	}

	// Insert an incomplete album and a parent collection with unavailable tracks.
	exec(`INSERT INTO downloads (id, source, kind, item_id, format, status, tracks_total, tracks_done, tracks_failed, tracks_unavailable, origin, created_at)
		VALUES (2, 'applemusic', 'artist', 'art-1', 'applemusic:alac', 'partial', 3, 1, 0, 2, 'web', ?)`, at)
	exec(`INSERT INTO downloads (id, parent_id, source, kind, item_id, format, status, tracks_total, tracks_done, tracks_failed, tracks_unavailable, origin, created_at)
		VALUES (3, 2, 'applemusic', 'album', 'alb-2', 'applemusic:alac', 'partial', 3, 1, 0, 2, 'web', ?)`, at)
	exec(`INSERT INTO download_tracks (download_id, position, disc, item_id, title, status)
		VALUES (3, 1, 1, 'u1', 'Available', 'done'), (3, 2, 1, 'u2', 'Track 2', 'unavailable'), (3, 3, 1, 'u3', 'Track 3', 'unavailable')`)

	// ON DELETE CASCADE still works on the rebuilt table.
	exec(`DELETE FROM downloads WHERE id = 1`)
	if count(`SELECT count(*) FROM download_tracks WHERE download_id = 1`) != 0 {
		t.Fatal("deleting download did not cascade to download_tracks")
	}

	// Downgrade converts unavailable tracks to failed and transfers
	// tracks_unavailable into tracks_failed on both the album and its parent.
	dbtest.DownTo(t, d, New(), 3)
	if count(`SELECT count(*) FROM pragma_foreign_key_check`) != 0 || count(`PRAGMA foreign_keys`) != 1 {
		t.Fatal("foreign keys are broken or off after down")
	}
	if got := count(`SELECT tracks_failed FROM downloads WHERE id = 3`); got != 2 {
		t.Fatalf("album tracks_failed after down = %d, want 2", got)
	}
	if got := count(`SELECT tracks_failed FROM downloads WHERE id = 2`); got != 2 {
		t.Fatalf("parent tracks_failed after down = %d, want 2", got)
	}
	if got := count(`SELECT count(*) FROM download_tracks WHERE download_id = 3 AND status = 'failed' AND error = 'unavailable'`); got != 2 {
		t.Fatalf("converted failed tracks = %d, want 2", got)
	}

	// Migrating up again succeeds cleanly.
	if err := db.MigrateUp(bg, d, dbtest.Discard, New()); err != nil {
		t.Fatal(err)
	}
	if count(`SELECT count(*) FROM pragma_foreign_key_check`) != 0 || count(`PRAGMA foreign_keys`) != 1 {
		t.Fatal("foreign keys are broken or off after second up")
	}
}
