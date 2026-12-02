package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/shelf/internal/libraryport"
)

func TestRequiresChecksCurrentAcceptanceOutcome(t *testing.T) {
	for _, state := range []string{"queued", "writing", "done", "failed", "failed-written", "partial", "undone", "trimmed-done", "trimmed-failed", "trimmed-partial-written", "trimmed-partial-unwritten"} {
		t.Run(state, func(t *testing.T) {
			r := rig(t, true, nil)
			ops := []Op{{ID: "a", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Jazz"}}}, Requires: []string{"b"}}, {ID: "b", Type: "tag", Field: "mood", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Happy"}}}}}
			res := r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{"run_id": r.run, "album_id": 1, "title": "Dependencies", "reason": "Test", "base": []BaseTrack{{TrackID: 1, Revision: "r1"}}, "ops": ops}, true)
			want(t, res, 201)
			var p struct{ ID int64 }
			_ = json.Unmarshal(res.Body.Bytes(), &p)
			path := fmt.Sprintf("/api/inbox/proposals/%d", p.ID)
			pv := preview(t, r, p.ID, []string{"b"})
			want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"b"}, "digest": pv.Digest, "request_id": "b"}, false), 202)
			r.lib.mu.Lock()
			if outcome, ok := strings.CutPrefix(state, "trimmed-"); ok {
				// Trimmed from the history: the last recorded outcome decides.
				delete(r.lib.states, 1)
				switch outcome {
				case "partial-written":
					r.lib.values[1]["mood"] = []string{"Happy"}
					outcome = "partial"
				case "partial-unwritten":
					outcome = "partial"
				}
				if _, err := r.app.DB.W.Exec(`UPDATE agents_acceptances SET outcome=?,final=1`, `{"state":"`+outcome+`","expired":true}`); err != nil {
					t.Fatal(err)
				}
			} else {
				s := libraryport.ChangeStatus{ID: 1, State: state}
				if state == "failed-written" {
					s.State = "failed"
					r.lib.values[1]["mood"] = []string{"Happy"}
				}
				if state == "undone" {
					s.State = "done"
					s.Undone = true
				}
				r.lib.states[1] = s
			}
			r.lib.mu.Unlock()
			good := state == "queued" || state == "writing" || state == "done" || state == "failed-written" || state == "trimmed-done" || state == "trimmed-partial-written"
			code := 422
			if good {
				code = 200
			}
			body := map[string]any{"revision": 1, "ops": []string{"a"}}
			want(t, r.call(t, "POST", path+"/preview", body, false), code)
			body["digest"] = strings.Repeat("a", 64)
			body["request_id"] = "a"
			if !good {
				want(t, r.call(t, "POST", path+"/accept", body, false), 422)
			}
			if state == "failed" || state == "partial" {
				pv = preview(t, r, p.ID, []string{"a", "b"})
				want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"a", "b"}, "digest": pv.Digest, "request_id": "retry"}, false), 202)
			}
		})
	}
}

func memoryDoc(t *testing.T, r *testRig, key string) memoryRow {
	t.Helper()
	var doc memoryRow
	if err := r.app.DB.R.Get(&doc, "SELECT * FROM agents_memory WHERE key=?", key); err != nil {
		t.Fatal(err)
	}
	return doc
}
func putMemory(t *testing.T, r *testRig, w memoryWrite) {
	t.Helper()
	want(t, r.call(t, "POST", "/api/agent/v1/memory/commit", map[string]any{"run_id": r.run, "writes": []memoryWrite{w}}, true), 200)
}
func TestMemoryVersionSurvivesRemovalAndReset(t *testing.T) {
	for _, layer := range []string{"rule", "context", "preference"} {
		for _, reset := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reset=%v", layer, reset), func(t *testing.T) {
				r := rig(t, true, nil)
				w := memoryWrite{Key: "album.notes", Layer: layer, Title: "Notes", Body: "Original"}
				putMemory(t, r, w)
				old := memoryDoc(t, r, w.Key)
				if reset {
					want(t, r.call(t, "POST", "/api/inbox/memory/reset", map[string]any{"layers": []string{layer}}, false), 200)
				} else {
					want(t, r.call(t, "DELETE", fmt.Sprintf("/api/inbox/memory/%d?expected_version=%d", old.ID, old.Version), nil, false), 200)
				}
				if layer == "preference" {
					tomb := memoryDoc(t, r, w.Key)
					if tomb.Version <= old.Version || tomb.Body != old.Body {
						t.Fatalf("tombstone %+v", tomb)
					}
					return
				}
				w.Body = "Recreated"
				putMemory(t, r, w)
				fresh := memoryDoc(t, r, w.Key)
				if fresh.Version <= old.Version {
					t.Fatalf("version reused: %d -> %d", old.Version, fresh.Version)
				}
				w.Expected = old.Version
				w.Body = "Stale"
				want(t, r.call(t, "POST", "/api/agent/v1/memory/commit", map[string]any{"run_id": r.run, "writes": []memoryWrite{w}}, true), 409)
				w.Expected = fresh.Version
				putMemory(t, r, w)
				if memoryDoc(t, r, w.Key).Version <= fresh.Version {
					t.Fatal("update reused version")
				}
			})
		}
	}
}
func TestAgentContextDeletionReleasesQuota(t *testing.T) {
	r := rig(t, true, nil)
	write := func(w memoryWrite) {
		t.Helper()
		if err := r.app.DB.Write(context.Background(), func(tx *sqlx.Tx) error {
			_, err := r.m.memoryWrite(context.Background(), tx, w, Connection{ID: 1, Name: "Test agent"}, r.run)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 64; i++ {
		write(memoryWrite{Key: fmt.Sprintf("notes.%d", i), Layer: "context", Title: "Notes", Scope: "album", Body: strings.Repeat("x", 65536), Evidence: []memEvidence{{Note: "Research"}}})
	}
	for i := 0; i < 64; i++ {
		key := fmt.Sprintf("notes.%d", i)
		old := memoryDoc(t, r, key)
		write(memoryWrite{Op: "delete", Key: key, Expected: old.Version})
		doc := memoryDoc(t, r, key)
		if doc.Body != "" || doc.Scope != "" || doc.Evidence != "[]" {
			t.Fatalf("deleted context retained content: %+v", doc)
		}
	}
	write(memoryWrite{Key: "more", Layer: "context", Title: "More notes", Body: "New research"})
}
func TestMemoryEventRetentionPreservesCursorAndCorrection(t *testing.T) {
	r := rig(t, true, nil)
	putMemory(t, r, memoryWrite{Key: "preference", Layer: "preference", Title: "Preference", Body: "Original"})
	doc := memoryDoc(t, r, "preference")
	want(t, r.call(t, "PUT", fmt.Sprintf("/api/inbox/memory/%d", doc.ID), map[string]any{"expected_version": doc.Version, "body": "Correction"}, false), 200)
	var corrected int64
	if err := r.app.DB.R.Get(&corrected, "SELECT max(id) FROM agents_events"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.app.DB.W.Exec("UPDATE agents_events SET at='2000-01-01T00:00:00.000Z'"); err != nil {
		t.Fatal(err)
	}
	if err := r.m.retain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if count(t, r, "agents_events") != 1 {
		t.Fatal("unprocessed event removed")
	}
	if _, err := r.app.DB.W.Exec("UPDATE agents_learning SET events_cursor=?", corrected); err != nil {
		t.Fatal(err)
	}
	if err := r.m.retain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if count(t, r, "agents_events") != 0 {
		t.Fatal("processed old event retained")
	}
	want(t, r.call(t, "POST", "/api/agent/v1/memory/commit", map[string]any{"run_id": r.run, "learning": map[string]any{"expected_version": 0, "events_cursor": corrected, "history_cursor": 0, "checkpoint": map[string]any{}}}, true), 200)
	doc = memoryDoc(t, r, "preference")
	w := memoryWrite{Key: doc.Key, Expected: doc.Version, Layer: doc.Layer, Title: doc.Title, Body: "Override"}
	want(t, r.call(t, "POST", "/api/agent/v1/memory/commit", map[string]any{"run_id": r.run, "writes": []memoryWrite{w}}, true), 409)
	want(t, r.call(t, "POST", "/api/inbox/memory", map[string]any{"key": "new.evidence", "layer": "rule", "title": "New evidence", "body": "New feedback"}, false), 200)
	var newer int64
	if err := r.app.DB.R.Get(&newer, "SELECT max(id) FROM agents_events"); err != nil {
		t.Fatal(err)
	}
	if newer <= corrected {
		t.Fatal("event ID reused")
	}
	doc = memoryDoc(t, r, "preference")
	w.Expected = doc.Version
	w.Reconsider = &struct {
		Reason string  `json:"reason"`
		Events []int64 `json:"evidence_events"`
	}{Events: []int64{corrected}, Reason: "Old evidence"}
	want(t, r.call(t, "POST", "/api/agent/v1/memory/commit", map[string]any{"run_id": r.run, "writes": []memoryWrite{w}}, true), 409)
	w.Reconsider.Events = []int64{newer}
	putMemory(t, r, w)
}

func TestMemoryVersionMigrationSeedsExistingMaximum(t *testing.T) {
	r := rig(t, true, nil)
	putMemory(t, r, memoryWrite{Key: "existing", Layer: "context", Title: "Existing"})
	if _, err := r.app.DB.W.Exec("UPDATE agents_memory SET version=83"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.app.DB.W.Exec("DELETE FROM agents_state WHERE key='memory_version'"); err != nil {
		t.Fatal(err)
	}
	migration, err := os.ReadFile("migrations/00002_memory_versions.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.app.DB.W.Exec(strings.Split(string(migration), "-- +goose Down")[0]); err != nil {
		t.Fatal(err)
	}
	putMemory(t, r, memoryWrite{Key: "new", Layer: "context", Title: "New"})
	if memoryDoc(t, r, "new").Version != 84 {
		t.Fatal("migration did not seed maximum")
	}
}

func TestSubsetRetryKeepsPriorFailureAndRecordedPreview(t *testing.T) {
	r := rig(t, true, nil)
	ctx := context.Background()
	tag := func(id, field, value string) Op {
		return Op{ID: id, Type: "tag", Field: field, Tracks: []OpTrack{{TrackID: 1, Values: []string{value}}}}
	}
	res := r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{
		"run_id": r.run, "album_id": 1, "title": "Three fields", "reason": "Test",
		"base": []BaseTrack{{TrackID: 1, Revision: "r1"}},
		"ops":  []Op{tag("a", "genre", "Jazz"), tag("b", "mood", "Happy"), tag("c", "title", "New title")},
	}, true)
	want(t, res, 201)
	var p struct{ ID int64 }
	if err := json.Unmarshal(res.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/api/inbox/proposals/%d", p.ID)
	want(t, r.call(t, "POST", path+"/decline", map[string]any{"revision": 1, "ops": []string{"c"}}, false), 201)
	accept := func(key string, ops []string) libraryport.Preview {
		t.Helper()
		pv := preview(t, r, p.ID, ops)
		want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": ops, "digest": pv.Digest, "request_id": key}, false), 202)
		return pv
	}
	failed := accept("first", []string{"a", "b"})
	r.lib.mu.Lock()
	r.lib.states[1] = libraryport.ChangeStatus{ID: 1, State: "failed", Files: 1, Error: "File changed before writing"}
	r.lib.mu.Unlock()
	written := accept("subset", []string{"a"})
	r.lib.mu.Lock()
	r.lib.states[2] = libraryport.ChangeStatus{ID: 2, State: "done", Files: 1, Written: 1}
	r.lib.mu.Unlock()
	if err := r.m.reconcileOutcomes(ctx, r.lib); err != nil {
		t.Fatal(err)
	}
	want(t, r.call(t, "POST", path+"/decline", map[string]any{"revision": 1, "ops": []string{"b"}}, false), 409)
	preview(t, r, p.ID, []string{"b"})
	rows, err := getOps(ctx, r.app.DB.R, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rows["a"].Decision != "accepted" || rows["b"].Decision != "accepted" || rows["a"].AcceptanceID == rows["b"].AcceptanceID || rows["c"].Decision != "declined" {
		t.Fatalf("field decisions after retry: %+v", rows)
	}
	res = r.call(t, "GET", path, nil, false)
	want(t, res, 200)
	var detail struct {
		Acceptances []struct {
			ID      int64
			Preview libraryport.Preview
			Outcome outcome
		}
	}
	if err := json.Unmarshal(res.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	as := detail.Acceptances
	if len(as) != 2 || as[0].ID != rows["b"].AcceptanceID.Int64 || as[0].Preview.Digest != failed.Digest ||
		as[0].Outcome.Error != "File changed before writing" || !as[0].Outcome.retryable() ||
		as[1].Outcome.State != "done" || as[1].Preview.Digest != written.Digest {
		t.Fatalf("acceptance records after retry: %+v", as)
	}
	if files := as[1].Preview.Files; len(files) != 1 || len(files[0].Keys) != 1 || files[0].Keys[0].Key != "genre" {
		t.Fatalf("subset snapshot: %+v", files)
	}
}

func TestSupersededOpMetadataFromPriorRevision(t *testing.T) {
	r := rig(t, true, nil)
	base := []BaseTrack{{TrackID: 1, Revision: "r1"}}
	ops1 := []Op{
		{ID: "op-1", Type: "tag", Field: "originaldate", Tracks: []OpTrack{{TrackID: 1, Values: []string{"1974"}}}},
		{ID: "op-2", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Jazz"}}}},
	}
	res := r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{"run_id": r.run, "album_id": 1, "title": "Initial", "reason": "Test", "base": base, "ops": ops1}, true)
	want(t, res, 201)
	var p struct{ ID int64 }
	_ = json.Unmarshal(res.Body.Bytes(), &p)

	ops2 := []Op{{ID: "op-2", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Jazz"}}}}}
	want(t, r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/revisions", p.ID), map[string]any{
		"run_id": r.run, "parent_revision": 1, "title": "Revised", "reason": "Drop original date", "base": base, "ops": ops2,
	}, true), 201)

	res = r.call(t, "GET", fmt.Sprintf("/api/inbox/proposals/%d", p.ID), nil, false)
	want(t, res, 200)
	var detail struct {
		Ops []struct {
			ID       string `json:"id"`
			Field    string `json:"field"`
			Decision string `json:"decision"`
		} `json:"ops"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, op := range detail.Ops {
		if op.ID == "op-1" {
			found = true
			if op.Decision != "superseded" || op.Field != "originaldate" {
				t.Fatalf("superseded op metadata = %+v", op)
			}
		}
	}
	if !found {
		t.Fatalf("op-1 not found in %+v", detail.Ops)
	}
}

func TestListKindFilterExcludesSupersededOps(t *testing.T) {
	r := rig(t, true, nil)
	base := []BaseTrack{{TrackID: 1, Revision: "r1"}}
	ops1 := []Op{
		{ID: "cov", Type: "cover", Action: "remove"},
		{ID: "genre", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Jazz"}}}},
	}
	res := r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{"run_id": r.run, "album_id": 1, "title": "With cover", "reason": "Test", "base": base, "ops": ops1}, true)
	want(t, res, 201)
	var p struct{ ID int64 }
	_ = json.Unmarshal(res.Body.Bytes(), &p)

	ops2 := []Op{{ID: "genre", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Jazz"}}}}}
	want(t, r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/revisions", p.ID), map[string]any{
		"run_id": r.run, "parent_revision": 1, "title": "Tag only", "reason": "Drop cover", "base": base, "ops": ops2,
	}, true), 201)

	res = r.call(t, "GET", "/api/inbox/proposals?kind=cover", nil, false)
	want(t, res, 200)
	var covers struct {
		Proposals []struct{ ID int64 } `json:"proposals"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &covers); err != nil {
		t.Fatal(err)
	}
	if len(covers.Proposals) != 0 {
		t.Fatalf("superseded cover op matched kind=cover: %+v", covers.Proposals)
	}

	res = r.call(t, "GET", "/api/inbox/proposals?kind=tag", nil, false)
	want(t, res, 200)
	var tags struct {
		Proposals []struct{ ID int64 } `json:"proposals"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &tags); err != nil {
		t.Fatal(err)
	}
	if len(tags.Proposals) != 1 || tags.Proposals[0].ID != p.ID {
		t.Fatalf("expected proposal %d for kind=tag, got %+v", p.ID, tags.Proposals)
	}
}

func TestListKindFilterMatchesHeadOnWithdrawAndSameIDTypeChange(t *testing.T) {
	r := rig(t, true, nil)
	base := []BaseTrack{{TrackID: 1, Revision: "r1"}}

	// 1. Withdrawn cover-only proposal still matches state=withdrawn&kind=cover.
	res := r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{
		"run_id": r.run, "album_id": 1, "title": "Cover only", "reason": "Test",
		"base": base, "ops": []Op{{ID: "cov", Type: "cover", Action: "remove"}},
	}, true)
	want(t, res, 201)
	var withdrawn struct{ ID int64 }
	_ = json.Unmarshal(res.Body.Bytes(), &withdrawn)

	want(t, r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/withdraw", withdrawn.ID), map[string]any{
		"run_id": r.run, "revision": 1, "reason": "Never mind",
	}, true), 200)

	res = r.call(t, "GET", "/api/inbox/proposals?state=withdrawn&kind=cover", nil, false)
	want(t, res, 200)
	var list struct {
		Proposals []struct{ ID int64 } `json:"proposals"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Proposals) != 1 || list.Proposals[0].ID != withdrawn.ID {
		t.Fatalf("expected withdrawn cover proposal %d, got %+v", withdrawn.ID, list.Proposals)
	}

	// 2. Same-ID revision from cover to tag matches kind=tag, not kind=cover, and updates agents_ops.type.
	res = r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{
		"run_id": r.run, "album_id": 1, "title": "Starts as cover", "reason": "Test",
		"base": base, "ops": []Op{{ID: "slot", Type: "cover", Action: "remove"}},
	}, true)
	want(t, res, 201)
	var changed struct{ ID int64 }
	_ = json.Unmarshal(res.Body.Bytes(), &changed)

	want(t, r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/revisions", changed.ID), map[string]any{
		"run_id": r.run, "parent_revision": 1, "title": "Now a tag", "reason": "Switched to tag",
		"base": base, "ops": []Op{{ID: "slot", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Jazz"}}}}},
	}, true), 201)

	var storedType string
	if err := r.app.DB.R.Get(&storedType, `SELECT type FROM agents_ops WHERE proposal_id=? AND op_id='slot'`, changed.ID); err != nil {
		t.Fatal(err)
	}
	if storedType != "tag" {
		t.Fatalf("agents_ops.type = %q, want tag", storedType)
	}

	res = r.call(t, "GET", "/api/inbox/proposals?kind=cover", nil, false)
	want(t, res, 200)
	list.Proposals = nil
	if err := json.Unmarshal(res.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Proposals) != 0 {
		t.Fatalf("same-ID cover->tag proposal matched kind=cover: %+v", list.Proposals)
	}

	res = r.call(t, "GET", "/api/inbox/proposals?kind=tag", nil, false)
	want(t, res, 200)
	list.Proposals = nil
	if err := json.Unmarshal(res.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Proposals) != 1 || list.Proposals[0].ID != changed.ID {
		t.Fatalf("expected proposal %d for kind=tag, got %+v", changed.ID, list.Proposals)
	}
}

func TestPartialAcceptanceRetryAndDependencies(t *testing.T) {
	r := rig(t, true, nil)
	ctx := context.Background()
	r.lib.album.Tracks = append(r.lib.album.Tracks, libraryport.Track{
		ID: 2, Path: "music/album/2.flac", Revision: "r2",
		Tags: []libraryport.Tag{{Key: "MOOD", Fields: []string{"mood"}, Values: []string{"Sad"}}},
	})
	r.lib.values[2] = map[string][]string{"mood": {"Sad"}}

	ops := []Op{
		{ID: "a", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Jazz"}}}},
		{ID: "b", Type: "tag", Field: "mood", Tracks: []OpTrack{{TrackID: 2, Values: []string{"Calm"}}}},
		{ID: "c", Type: "tag", Field: "title", Tracks: []OpTrack{{TrackID: 1, Values: []string{"One"}}}, Requires: []string{"a"}},
		{ID: "d", Type: "tag", Field: "album", Tracks: []OpTrack{{TrackID: 2, Values: []string{"Two"}}}, Requires: []string{"b"}},
	}
	base := []BaseTrack{{TrackID: 1, Revision: "r1"}, {TrackID: 2, Revision: "r2"}}
	res := r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{
		"run_id": r.run, "album_id": 1, "title": "Partial retry", "reason": "Test", "base": base, "ops": ops,
	}, true)
	want(t, res, 201)
	var p struct{ ID int64 }
	if err := json.Unmarshal(res.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/api/inbox/proposals/%d", p.ID)

	// Accept a (track 1) and b (track 2) together; simulate a partial write where track 1 wrote and track 2 failed.
	pv := preview(t, r, p.ID, []string{"a", "b"})
	want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"a", "b"}, "digest": pv.Digest, "request_id": "first"}, false), 202)
	r.lib.mu.Lock()
	r.lib.values[1]["genre"] = []string{"Jazz"}
	r.lib.album.Tracks[0].Tags = []libraryport.Tag{{Key: "GENRE", Fields: []string{"genre"}, Values: []string{"Jazz"}}}
	r.lib.states[1] = libraryport.ChangeStatus{ID: 1, State: "partial", Files: 2, Written: 1, Error: "2.flac: locked"}
	r.lib.mu.Unlock()
	if err := r.m.reconcileOutcomes(ctx, r.lib); err != nil {
		t.Fatal(err)
	}

	// Detail marks the already-written op unchanged and keeps the unwritten op retryable with live before values.
	res = r.call(t, "GET", path, nil, false)
	want(t, res, 200)
	var detail struct {
		Live struct {
			Unchanged map[string]bool                `json:"op_unchanged"`
			Before    map[string]map[string][]string `json:"before"`
		} `json:"live"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if !detail.Live.Unchanged["a"] || detail.Live.Unchanged["b"] {
		t.Fatalf("live.op_unchanged = %+v, want a=true b=false", detail.Live.Unchanged)
	}
	if got := detail.Live.Before["b"]["2"]; len(got) != 1 || got[0] != "Sad" {
		t.Fatalf("live.before[b] = %+v, want track 2 Sad", detail.Live.Before["b"])
	}
	if _, ok := detail.Live.Before["a"]; ok {
		t.Fatalf("already-written op a should not populate live.before: %+v", detail.Live.Before["a"])
	}

	// Retrying already-written op a alone or alongside unwritten op b is refused as unchanged so a keeps its original acceptance link.
	for _, opsSel := range [][]string{{"a"}, {"a", "b"}} {
		for _, ep := range []string{"/preview", "/accept"} {
			body := map[string]any{"revision": 1, "ops": opsSel}
			if ep == "/accept" {
				body["digest"] = strings.Repeat("a", 64)
				body["request_id"] = "noop-" + strings.Join(opsSel, "-")
			}
			res = r.call(t, "POST", path+ep, body, false)
			want(t, res, 422)
			var errBody struct {
				Code string   `json:"code"`
				Ops  []string `json:"ops"`
			}
			_ = json.Unmarshal(res.Body.Bytes(), &errBody)
			if errBody.Code != "unchanged" || !slices.Equal(errBody.Ops, []string{"a"}) {
				t.Fatalf("%s %v -> %+v, want unchanged [a]", ep, opsSel, errBody)
			}
		}
	}

	// Op c depends on a, which already wrote to disk, so c can be accepted on its own.
	pv = preview(t, r, p.ID, []string{"c"})
	want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"c"}, "digest": pv.Digest, "request_id": "dep-written"}, false), 202)

	// Op d depends on b, which still has unwritten files, so d alone is refused until b is retried with it.
	want(t, r.call(t, "POST", path+"/preview", map[string]any{"revision": 1, "ops": []string{"d"}}, false), 422)
	want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"d"}, "digest": strings.Repeat("d", 64), "request_id": "dep-missing"}, false), 422)

	// Retrying b alongside d succeeds and moves b onto the new acceptance while preserving acceptance 1's partial record.
	pv = preview(t, r, p.ID, []string{"b", "d"})
	want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"b", "d"}, "digest": pv.Digest, "request_id": "retry-partial"}, false), 202)
	r.lib.mu.Lock()
	r.lib.states[3] = libraryport.ChangeStatus{ID: 3, State: "done", Files: 1, Written: 1}
	r.lib.mu.Unlock()
	if err := r.m.reconcileOutcomes(ctx, r.lib); err != nil {
		t.Fatal(err)
	}
	rows, err := getOps(ctx, r.app.DB.R, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rows["b"].AcceptanceID.Int64 != 3 || rows["a"].AcceptanceID.Int64 != 1 {
		t.Fatalf("unexpected acceptance links: a=%+v b=%+v", rows["a"].AcceptanceID, rows["b"].AcceptanceID)
	}
	// Completed retry cannot be retried again.
	want(t, r.call(t, "POST", path+"/preview", map[string]any{"revision": 1, "ops": []string{"b"}}, false), 409)
}

func TestPartialAcceptanceRetryGuards(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, r *testRig)
	}{
		{
			name: "undone",
			setup: func(_ *testing.T, r *testRig) {
				r.lib.mu.Lock()
				r.lib.states[1] = libraryport.ChangeStatus{ID: 1, State: "partial", Files: 2, Written: 1, Undone: true}
				r.lib.mu.Unlock()
			},
		},
		{
			name: "expired",
			setup: func(t *testing.T, r *testRig) {
				r.lib.mu.Lock()
				delete(r.lib.states, 1)
				r.lib.mu.Unlock()
				if _, err := r.app.DB.W.Exec(`UPDATE agents_acceptances SET outcome=?,final=1 WHERE id=1`, `{"state":"partial","files":2,"written":1,"expired":true}`); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "via_save",
			setup: func(t *testing.T, r *testRig) {
				r.lib.mu.Lock()
				r.lib.states[1] = libraryport.ChangeStatus{ID: 1, State: "partial", Files: 2, Written: 1}
				r.lib.mu.Unlock()
				if _, err := r.app.DB.W.Exec(`UPDATE agents_acceptances SET via_save=1 WHERE id=1`); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := rig(t, true, nil)
			id := create(t, r)
			path := fmt.Sprintf("/api/inbox/proposals/%d", id)
			pv := preview(t, r, id, []string{"genre"})
			want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"genre"}, "digest": pv.Digest, "request_id": "first"}, false), 202)
			tc.setup(t, r)
			want(t, r.call(t, "POST", path+"/preview", map[string]any{"revision": 1, "ops": []string{"genre"}}, false), 409)
			want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"genre"}, "digest": pv.Digest, "request_id": "retry"}, false), 409)
		})
	}
}

func TestPartialRetryUsesAcceptanceRevisionBase(t *testing.T) {
	r := rig(t, true, nil)
	ctx := context.Background()
	r.lib.album.Tracks = append(r.lib.album.Tracks, libraryport.Track{
		ID: 2, Path: "music/album/2.flac", Revision: "r2",
		Tags: []libraryport.Tag{{Key: "MOOD", Fields: []string{"mood"}, Values: []string{"Sad"}}},
	})
	r.lib.values[2] = map[string][]string{"mood": {"Sad"}}

	ops := []Op{
		{ID: "a", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Jazz"}}}},
		{ID: "b", Type: "tag", Field: "mood", Tracks: []OpTrack{{TrackID: 2, Values: []string{"Calm"}}}},
		{ID: "c", Type: "tag", Field: "title", Tracks: []OpTrack{{TrackID: 2, Values: []string{"Two"}}}, Requires: []string{"a"}},
	}
	res := r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{
		"run_id": r.run, "album_id": 1, "title": "Rev base", "reason": "Test",
		"base": []BaseTrack{{TrackID: 1, Revision: "r1"}, {TrackID: 2, Revision: "r2"}}, "ops": ops,
	}, true)
	want(t, res, 201)
	var p struct{ ID int64 }
	_ = json.Unmarshal(res.Body.Bytes(), &p)
	path := fmt.Sprintf("/api/inbox/proposals/%d", p.ID)

	// Accept a on revision 1 and mark it partial (track 1 not written yet).
	pv := preview(t, r, p.ID, []string{"a"})
	want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"a"}, "digest": pv.Digest, "request_id": "first"}, false), 202)
	r.lib.mu.Lock()
	r.lib.states[1] = libraryport.ChangeStatus{ID: 1, State: "partial", Files: 1, Written: 0, Error: "1.flac: locked"}
	r.lib.mu.Unlock()
	if err := r.m.reconcileOutcomes(ctx, r.lib); err != nil {
		t.Fatal(err)
	}

	// Agent posts revision 2 changing pending op b, supplying only track 2 in base (omitting track 1).
	ops2 := slices.Clone(ops)
	ops2[1].Tracks = []OpTrack{{TrackID: 2, Values: []string{"Bright"}}}
	want(t, r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/revisions", p.ID), map[string]any{
		"run_id": r.run, "parent_revision": 1, "title": "Rev base 2", "reason": "Update b",
		"base": []BaseTrack{{TrackID: 2, Revision: "r2"}}, "ops": ops2,
	}, true), 201)

	// Retrying a on revision 2 still works using revision 1's recorded path for track 1.
	res = r.call(t, "POST", path+"/preview", map[string]any{"revision": 2, "ops": []string{"a"}}, false)
	want(t, res, 200)
	var rev2Pv struct{ Preview libraryport.Preview }
	_ = json.Unmarshal(res.Body.Bytes(), &rev2Pv)
	if len(rev2Pv.Preview.Files) != 1 || rev2Pv.Preview.Files[0].TrackID != 1 {
		t.Fatalf("retry preview on rev 2 = %+v", rev2Pv.Preview.Files)
	}

	// If that retry on revision 2 also fails/ends partial, a's acceptance now has revision 2
	// (whose base omits track 1), yet a subsequent retry and dependency check still use revision 1's base.
	want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 2, "ops": []string{"a"}, "digest": rev2Pv.Preview.Digest, "request_id": "retry-rev2"}, false), 202)
	r.lib.mu.Lock()
	r.lib.states[2] = libraryport.ChangeStatus{ID: 2, State: "partial", Files: 1, Written: 0, Error: "1.flac: locked"}
	r.lib.mu.Unlock()
	if err := r.m.reconcileOutcomes(ctx, r.lib); err != nil {
		t.Fatal(err)
	}
	res = r.call(t, "POST", path+"/preview", map[string]any{"revision": 2, "ops": []string{"a"}}, false)
	want(t, res, 200)

	// When track 1 holds a's value, dependent c passes even though revision 2's base lacks track 1.
	r.lib.mu.Lock()
	r.lib.values[1]["genre"] = []string{"Jazz"}
	r.lib.mu.Unlock()
	res = r.call(t, "GET", path, nil, false)
	want(t, res, 200)
	var detail struct {
		Live struct {
			Unchanged map[string]bool `json:"op_unchanged"`
		} `json:"live"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &detail)
	if !detail.Live.Unchanged["a"] {
		t.Fatalf("live.op_unchanged[a] = false on rev 2, want true")
	}
	want(t, r.call(t, "POST", path+"/preview", map[string]any{"revision": 2, "ops": []string{"c"}}, false), 200)

	// If track 1's ID is reused for a different path, revision 1's path blocks both retry and dependent c.
	r.lib.mu.Lock()
	r.lib.album.Tracks[0].Path = "music/album/replaced.flac"
	r.lib.values[1]["genre"] = []string{"Rock"}
	r.lib.mu.Unlock()
	want(t, r.call(t, "POST", path+"/preview", map[string]any{"revision": 2, "ops": []string{"a"}}, false), 409)
	r.lib.mu.Lock()
	r.lib.values[1]["genre"] = []string{"Jazz"}
	r.lib.mu.Unlock()
	want(t, r.call(t, "POST", path+"/preview", map[string]any{"revision": 2, "ops": []string{"c"}}, false), 422)
}

func TestPartialRetryUndoAndTrimRace(t *testing.T) {
	for _, mode := range []string{"undo", "undoing", "trim"} {
		t.Run(mode, func(t *testing.T) {
			r := rig(t, true, nil)
			id := create(t, r)
			path := fmt.Sprintf("/api/inbox/proposals/%d", id)
			pv := preview(t, r, id, []string{"genre"})
			want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"genre"}, "digest": pv.Digest, "request_id": "first"}, false), 202)
			r.lib.mu.Lock()
			r.lib.states[1] = libraryport.ChangeStatus{ID: 1, State: "partial", Files: 1, Written: 0}
			r.lib.mu.Unlock()
			retryPv := preview(t, r, id, []string{"genre"})

			// Mutate change 1 right after Plan returns and before the enqueue transaction runs.
			r.lib.mu.Lock()
			r.lib.onPlan = func() {
				r.lib.mu.Lock()
				defer r.lib.mu.Unlock()
				switch mode {
				case "undo":
					st := r.lib.states[1]
					st.Undone = true
					r.lib.states[1] = st
				case "undoing":
					st := r.lib.states[1]
					st.Undoing = true
					r.lib.states[1] = st
				default:
					delete(r.lib.states, 1)
				}
			}
			r.lib.mu.Unlock()

			res := r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"genre"}, "digest": retryPv.Digest, "request_id": "race"}, false)
			want(t, res, 409)
			as, err := getAcceptances(context.Background(), r.app.DB.R, id)
			if err != nil || len(as) != 1 {
				t.Fatalf("race enqueued an extra acceptance: %+v %v", as, err)
			}
		})
	}
}

func TestQueuedUndoBlocksDependency(t *testing.T) {
	r := rig(t, true, nil)
	r.lib.album.Tracks = append(r.lib.album.Tracks, libraryport.Track{ID: 2, Path: "music/album/2.flac", Revision: "r2"})
	r.lib.values[2] = map[string][]string{"mood": {"Calm"}}
	res := r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{
		"run_id": r.run, "album_id": 1, "title": "Queued undo dep", "reason": "Test",
		"base": []BaseTrack{{TrackID: 1, Revision: "r1"}, {TrackID: 2, Revision: "r2"}},
		"ops": []Op{
			{ID: "a", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Jazz"}}}},
			{ID: "b", Type: "tag", Field: "mood", Tracks: []OpTrack{{TrackID: 2, Values: []string{"Bright"}}}, Requires: []string{"a"}},
		},
	}, true)
	want(t, res, 201)
	var p struct{ ID int64 }
	_ = json.Unmarshal(res.Body.Bytes(), &p)
	path := fmt.Sprintf("/api/inbox/proposals/%d", p.ID)

	pvA := preview(t, r, p.ID, []string{"a"})
	want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"a"}, "digest": pvA.Digest, "request_id": "a"}, false), 202)
	r.lib.mu.Lock()
	r.lib.states[1] = libraryport.ChangeStatus{ID: 1, State: "partial", Files: 1, Written: 1}
	r.lib.values[1]["genre"] = []string{"Jazz"}
	r.lib.mu.Unlock()

	// Preview b succeeds before an undo is queued; racing an undo into the enqueue tx refuses b.
	pvB := preview(t, r, p.ID, []string{"b"})
	r.lib.mu.Lock()
	r.lib.onPlan = func() {
		r.lib.mu.Lock()
		defer r.lib.mu.Unlock()
		st := r.lib.states[1]
		st.Undoing = true
		r.lib.states[1] = st
	}
	r.lib.mu.Unlock()
	want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"b"}, "digest": pvB.Digest, "request_id": "b-race"}, false), 422)

	// With Undoing set, preview of b is also refused.
	r.lib.mu.Lock()
	r.lib.onPlan = nil
	r.lib.mu.Unlock()
	want(t, r.call(t, "POST", path+"/preview", map[string]any{"revision": 1, "ops": []string{"b"}}, false), 422)
}

func TestPartialDependencyTargetErrors(t *testing.T) {
	r := rig(t, true, nil)
	ops := []Op{
		{ID: "a", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Jazz"}}}, Requires: []string{"b"}},
		{ID: "b", Type: "tag", Field: "mood", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Happy"}}}},
	}
	res := r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{
		"run_id": r.run, "album_id": 1, "title": "Dep errors", "reason": "Test",
		"base": []BaseTrack{{TrackID: 1, Revision: "r1"}}, "ops": ops,
	}, true)
	want(t, res, 201)
	var p struct{ ID int64 }
	_ = json.Unmarshal(res.Body.Bytes(), &p)
	path := fmt.Sprintf("/api/inbox/proposals/%d", p.ID)

	pv := preview(t, r, p.ID, []string{"b"})
	want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"b"}, "digest": pv.Digest, "request_id": "b"}, false), 202)
	r.lib.mu.Lock()
	r.lib.states[1] = libraryport.ChangeStatus{ID: 1, State: "partial", Files: 1, Written: 1}
	r.lib.values[1]["mood"] = []string{"Happy"}
	r.lib.mu.Unlock()

	// Unexpected port/DB error from validateTargets must propagate as 500, not 422.
	r.lib.mu.Lock()
	r.lib.albumsOfErr = errors.New("db unavailable")
	r.lib.mu.Unlock()
	want(t, r.call(t, "POST", path+"/preview", map[string]any{"revision": 1, "ops": []string{"a"}}, false), 500)
	r.lib.mu.Lock()
	r.lib.albumsOfErr = nil
	r.lib.mu.Unlock()

	// Moving the target track path out of the recorded base refuses dependent a (409 on a's own target, or 422 when b is on another track).
	r.lib.album.Tracks = append(r.lib.album.Tracks, libraryport.Track{ID: 2, Path: "music/album/2.flac", Revision: "r2"})
	r.lib.values[2] = map[string][]string{"genre": {"Rock"}}
	res = r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{
		"run_id": r.run, "album_id": 1, "title": "Dep split", "reason": "Test",
		"base": []BaseTrack{{TrackID: 1, Revision: "r1"}, {TrackID: 2, Revision: "r2"}},
		"ops": []Op{
			{ID: "b", Type: "tag", Field: "mood", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Calm2"}}}},
			{ID: "a", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 2, Values: []string{"Jazz2"}}}, Requires: []string{"b"}},
		},
	}, true)
	want(t, res, 201)
	var p2 struct{ ID int64 }
	_ = json.Unmarshal(res.Body.Bytes(), &p2)
	path2 := fmt.Sprintf("/api/inbox/proposals/%d", p2.ID)
	pv2 := preview(t, r, p2.ID, []string{"b"})
	want(t, r.call(t, "POST", path2+"/accept", map[string]any{"revision": 1, "ops": []string{"b"}, "digest": pv2.Digest, "request_id": "b2"}, false), 202)
	r.lib.mu.Lock()
	r.lib.states[2] = libraryport.ChangeStatus{ID: 2, State: "partial", Files: 1, Written: 1}
	r.lib.values[1]["mood"] = []string{"Calm2"}
	r.lib.album.Tracks[0].Path = "music/album/moved.flac"
	r.lib.mu.Unlock()
	want(t, r.call(t, "POST", path2+"/preview", map[string]any{"revision": 1, "ops": []string{"a"}}, false), 422)
}
