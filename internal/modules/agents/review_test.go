package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/shelf/internal/libraryport"
	"github.com/tikhonp/shelf/internal/modules/library"
	"github.com/tikhonp/shelf/internal/platform/jobs"
	"github.com/tikhonp/shelf/internal/platform/testwait"
)

func proposeOps(t *testing.T, r *testRig, title string, base []BaseTrack, ops []Op) int64 {
	t.Helper()
	res := r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{
		"run_id": r.run, "album_id": 1, "title": title, "reason": "Test", "base": base, "ops": ops,
	}, true)
	want(t, res, 201)
	var p struct{ ID int64 }
	if err := json.Unmarshal(res.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	return p.ID
}

func savedChange() libraryport.HistoryChange {
	return libraryport.HistoryChange{
		ID: 42, Kind: "save", State: "done", AuthorID: "user:7", Author: "Owner",
		CreatedAt: time.Now().Add(time.Second).UTC().Format(time.RFC3339Nano),
		Files: []libraryport.HistoryFile{{
			PreviewFile: libraryport.PreviewFile{TrackID: 1, Path: "music/album/1.flac", Keys: []libraryport.KeyChange{{Key: "GENRE", After: []string{"Art Rock"}}}},
			Written:     true, Tags: []libraryport.Tag{{Key: "GENRE", Fields: []string{"genre"}, Values: []string{"Art Rock"}}},
		}},
	}
}

func TestSaveReviewMatchingAndCatchUp(t *testing.T) {
	t.Run("saved op requires every written target", func(t *testing.T) {
		base := []BaseTrack{{TrackID: 1, Path: "music/album/1.flac"}, {TrackID: 2, Path: "music/album/2.flac"}}
		for _, name := range []string{"match", "wrong value", "unwritten", "missing track", "new path", "reused id", "raw key", "remove", "cover", "aliases", "unrelated"} {
			t.Run(name, func(t *testing.T) {
				c := savedChange()
				op := Op{Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Art Rock"}}}}
				wantOK := false
				switch name {
				case "match":
					wantOK = true
				case "wrong value":
					op.Tracks[0].Values = []string{"Other"}
				case "unwritten":
					c.Files[0].Written = false
				case "missing track":
					op.Tracks = append(op.Tracks, OpTrack{TrackID: 2, Values: []string{"Art Rock"}})
				case "new path":
					c.Files[0].Path = "other.flac"
				case "reused id":
					c.Files[0].TrackID = 3
				case "raw key":
					op.Field, op.TagKey, wantOK = "", "genre", true
				case "remove":
					op.Tracks[0].Values, c.Files[0].Tags[0].Values, wantOK = nil, []string{}, true
				case "cover":
					op.Type = "cover"
				case "aliases":
					c.Files[0].Tags = append(c.Files[0].Tags, libraryport.Tag{Key: "ALIAS", Fields: []string{"genre"}, Values: []string{"Art Rock"}})
					wantOK = true
				case "unrelated":
					c.Files[0].Tags[0].Fields = []string{"mood"}
				}
				if got := savedOpKeys(op, base, c) != nil; got != wantOK {
					t.Fatalf("got %v, want %v", got, wantOK)
				}
			})
		}
	})

	t.Run("durable idempotent authored and dependency", func(t *testing.T) {
		r := rig(t, true, nil)
		id := create(t, r)
		c := savedChange()
		ctx := context.Background()
		for range 2 {
			if err := r.m.acceptSaved(ctx, c); err != nil {
				t.Fatal(err)
			}
		}
		as, err := getAcceptances(ctx, r.app.DB.R, id)
		if err != nil || len(as) != 1 || as[0].ChangeID != 42 || as[0].AuthorID != "user:7" || as[0].Author != "Owner" || !as[0].ViaSave {
			t.Fatalf("acceptances %+v %v", as, err)
		}
		if rows, err := getOps(ctx, r.app.DB.R, id); err != nil || rows["genre"].Decision != "accepted" || rows["mood"].Decision != "pending" {
			t.Fatalf("decisions %v %v", rows, err)
		}
		r.lib.states[42] = libraryport.ChangeStatus{ID: 42, State: "partial", Files: 2, Written: 1}
		if err := r.m.reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		_, _ = r.app.DB.W.Exec(`UPDATE agents_revisions SET ops=? WHERE proposal_id=?`, mustJSON([]Op{
			{ID: "genre", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Art Rock"}}}},
			{ID: "mood", Type: "tag", Field: "mood", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Happy"}}}, Requires: []string{"genre"}},
		}), id)
		if _, err := r.m.selection(ctx, id, selectionBody{Revision: 1, Ops: []string{"mood"}}, false); err != nil {
			t.Fatal(err)
		}
		r.lib.states[42] = libraryport.ChangeStatus{ID: 42, State: "done", Undone: true}
		if _, err := r.m.selection(ctx, id, selectionBody{Revision: 1, Ops: []string{"mood"}}, false); err == nil {
			t.Fatal("undone dependency satisfied")
		}
		want(t, r.call(t, "GET", fmt.Sprintf("/api/inbox/proposals/%d", id), nil, false), 200)
	})

	t.Run("non-matching saves stay pending", func(t *testing.T) {
		for _, kind := range []string{"old", "undo", "redo", "origin", "truncated", "wrong", "elsewhere", "nothing written"} {
			r := rig(t, true, nil)
			id := create(t, r)
			c := savedChange()
			switch kind {
			case "old":
				c.CreatedAt = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
			case "undo", "redo":
				c.Kind = kind
			case "origin":
				c.Origin = "proposal:1/acceptance:1"
			case "truncated":
				c.Truncated = true
			case "wrong":
				c.Files[0].Tags[0].Values = []string{"Other"}
			case "elsewhere":
				c.Files[0].Path = "music/other/1.flac"
			case "nothing written":
				c.Files[0].Written = false
			}
			if err := r.m.acceptSaved(context.Background(), c); err != nil {
				t.Fatal(err)
			}
			if as, err := getAcceptances(context.Background(), r.app.DB.R, id); err != nil || len(as) != 0 {
				t.Fatalf("%s: acceptances %v %v", kind, as, err)
			}
		}
	})

	t.Run("cursor replay, undone save, cutoff, deadline, preview", func(t *testing.T) {
		ctx := context.Background()
		r := rig(t, true, nil)
		id := create(t, r)
		c := savedChange()
		r.lib.history = []libraryport.HistoryChange{c}
		r.lib.states[c.ID] = libraryport.ChangeStatus{ID: c.ID, State: "done", Files: 1, Written: 1}
		for range 2 {
			if err := r.m.reconcile(ctx); err != nil {
				t.Fatal(err)
			}
			if as, err := getAcceptances(ctx, r.app.DB.R, id); err != nil || len(as) != 1 || as[0].outcome().State != "done" {
				t.Fatalf("acceptances %v %v", as, err)
			}
			_, _ = r.app.DB.W.Exec(`UPDATE agents_state SET value=0 WHERE key='save_cursor'`)
		}

		r2 := rig(t, true, nil)
		id2 := create(t, r2)
		c2 := savedChange()
		c2.Undone = true
		r2.lib.history = []libraryport.HistoryChange{c2}
		r2.lib.states[c2.ID] = libraryport.ChangeStatus{ID: c2.ID, State: "done", Files: 1, Written: 1, Undone: true}
		if err := r2.m.reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		if as, err := getAcceptances(ctx, r2.app.DB.R, id2); err != nil || len(as) != 1 || !as[0].outcome().Undone {
			t.Fatalf("undone save %v %v", as, err)
		}

		r3 := rig(t, true, nil)
		id3 := create(t, r3)
		r3.lib.history = []libraryport.HistoryChange{c}
		r3.lib.states[c.ID] = libraryport.ChangeStatus{ID: c.ID, State: "done", Files: 1, Written: 1}
		if cursor, err := r3.m.CatchUpHistory(ctx, c.ID-1); err != nil || cursor != c.ID-1 {
			t.Fatalf("cursor %d %v", cursor, err)
		}
		if as, _ := getAcceptances(ctx, r3.app.DB.R, id3); len(as) != 0 {
			t.Fatalf("accepted beyond cutoff: %v", as)
		}
		if cursor, err := r3.m.CatchUpHistory(ctx, c.ID); err != nil || cursor != c.ID {
			t.Fatalf("cursor %d %v", cursor, err)
		}
		r3.m.reconcileGate <- struct{}{}
		tctx, cancel := context.WithTimeout(ctx, time.Millisecond)
		defer cancel()
		_, err := r3.m.CatchUpHistory(tctx, c.ID)
		<-r3.m.reconcileGate
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("deadline: %v", err)
		}

		// Save preview includes only written proposal fields.
		r4 := rig(t, true, nil)
		id4 := create(t, r4)
		path := fmt.Sprintf("/api/inbox/proposals/%d", id4)
		want(t, r4.call(t, "POST", path+"/decline", map[string]any{"revision": 1, "ops": []string{"mood"}}, false), 201)
		c4 := savedChange()
		c4.Files[0].Tags = append(c4.Files[0].Tags, libraryport.Tag{Key: "MOOD", Fields: []string{"mood"}, Values: []string{"Happy"}})
		c4.Files[0].Keys = append(c4.Files[0].Keys, libraryport.KeyChange{Key: "MOOD", After: []string{"Happy"}})
		c4.Files[0].CoverAfter = "artwork"
		c4.Files = append(c4.Files, libraryport.HistoryFile{PreviewFile: libraryport.PreviewFile{Path: "music/album/cover.jpg", CoverAfter: "artwork"}, Written: true})
		if err := r4.m.acceptSaved(ctx, c4); err != nil {
			t.Fatal(err)
		}
		readPreview := func() *libraryport.Preview {
			res := r4.call(t, "GET", path, nil, false)
			want(t, res, 200)
			var d struct {
				Acceptances []struct {
					Preview *libraryport.Preview
					ViaSave bool `json:"via_save"`
				}
			}
			_ = json.Unmarshal(res.Body.Bytes(), &d)
			if len(d.Acceptances) != 1 || !d.Acceptances[0].ViaSave {
				t.Fatalf("Save acceptance: %+v", d)
			}
			return d.Acceptances[0].Preview
		}
		if p := readPreview(); p == nil || len(p.Files) != 1 || len(p.Folder) != 0 || len(p.Files[0].Keys) != 1 || p.Files[0].Keys[0].Key != "GENRE" || p.Files[0].CoverAfter != "" {
			t.Fatalf("Save preview: %+v", p)
		}
		legacy := emptyPreview()
		legacy.Files = append(legacy.Files, c4.Files[0].PreviewFile)
		_, _ = r4.app.DB.W.Exec(`UPDATE agents_acceptances SET preview=? WHERE proposal_id=?`, mustJSON(legacy), id4)
		if p := readPreview(); p != nil {
			t.Fatalf("legacy Save leaked: %+v", p)
		}
	})

	t.Run("history removal catches up matching save", func(t *testing.T) {
		for _, mode := range []string{"clear", "retention", "disabled"} {
			t.Run(mode, func(t *testing.T) {
				lib := library.New()
				r := rigWithLibrary(t, mode != "disabled", nil, lib)
				var proposal int64
				if mode != "disabled" {
					proposal = create(t, r)
				}
				r.m.SetLibrary(lib.Port())
				at := time.Now().Add(time.Second).UTC().Format("2006-01-02T15:04:05.000Z")
				exec := func(q string, args ...any) {
					if _, err := r.app.DB.W.Exec(q, args...); err != nil {
						t.Fatal(err)
					}
				}
				exec("INSERT INTO library_files(id,path,size,mtime_ns,first_seen) VALUES(1,'music/album/1.flac',1,1,?)", at)
				exec("INSERT INTO library_changes(id,kind,album_id,folder,title,artist,state,created_at,finished_at) VALUES(1,'save',1,'music/album','Album','Artist','done',?,?)", at, at)
				exec(`INSERT INTO library_change_files(change_id,path,before,after,written) VALUES(1,'music/album/1.flac','{"GENRE":["Rock"]}','{"GENRE":["Art Rock"]}',1)`)
				if mode == "retention" {
					for i := 2; i <= library.HistoryLimit+1; i++ {
						exec("INSERT INTO library_changes(id,kind,album_id,folder,title,artist,state,created_at,finished_at) VALUES(?,'save',1,'music/other','Other','Artist','done',?,?)", i, at, at)
					}
					ctx, cancel := context.WithCancel(context.Background())
					stopped := make(chan error, 1)
					go func() { stopped <- r.app.Jobs.Start(ctx) }()
					defer func() {
						cancel()
						if err := <-stopped; err != nil {
							t.Error(err)
						}
					}()
					enq, err := r.app.Jobs.EnqueueNow(ctx, jobs.Request{Type: library.RetentionJob, CreatedBy: "test"})
					if err != nil {
						t.Fatal(err)
					}
					deadline := testwait.Deadline(10 * time.Second)
					for {
						var state string
						_ = r.app.DB.R.Get(&state, "SELECT state FROM jobs WHERE id=?", enq.ID)
						if state == "succeeded" {
							break
						}
						if state == "failed" || time.Now().After(deadline) {
							t.Fatalf("retention state %s", state)
						}
						time.Sleep(5 * time.Millisecond)
					}
				} else {
					want(t, r.call(t, http.MethodDelete, "/api/library/history", nil, false), 200)
				}
				var remaining int
				if err := r.app.DB.R.Get(&remaining, "SELECT count(*) FROM library_changes WHERE id=1"); err != nil || remaining != 0 {
					t.Fatalf("remaining %d: %v", remaining, err)
				}
				if mode == "disabled" {
					return
				}
				if as, err := getAcceptances(context.Background(), r.app.DB.R, proposal); err != nil || len(as) != 1 || !as[0].ViaSave || as[0].outcome().State != "done" {
					t.Fatalf("acceptances %+v: %v", as, err)
				}
				if err := r.m.reconcile(context.Background()); err != nil {
					t.Fatal(err)
				}
				if as, err := getAcceptances(context.Background(), r.app.DB.R, proposal); err != nil || len(as) != 1 || !as[0].outcome().Expired || as[0].outcome().State != "done" {
					t.Fatalf("expired acceptances %+v: %v", as, err)
				}
			})
		}
	})
}

func TestRequiresChecksCurrentAcceptanceOutcome(t *testing.T) {
	for _, state := range []string{"queued", "writing", "done", "failed", "failed-written", "partial", "undone", "trimmed-done", "trimmed-failed", "trimmed-partial-written", "trimmed-partial-unwritten"} {
		t.Run(state, func(t *testing.T) {
			r := rig(t, true, nil)
			id := proposeOps(t, r, "Dependencies", []BaseTrack{{TrackID: 1, Revision: "r1"}}, []Op{
				{ID: "a", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Jazz"}}}, Requires: []string{"b"}},
				{ID: "b", Type: "tag", Field: "mood", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Happy"}}}},
			})
			path := fmt.Sprintf("/api/inbox/proposals/%d", id)
			pv := preview(t, r, id, []string{"b"})
			want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"b"}, "digest": pv.Digest, "request_id": "b"}, false), 202)
			r.lib.mu.Lock()
			if outcome, ok := strings.CutPrefix(state, "trimmed-"); ok {
				delete(r.lib.states, 1)
				switch outcome {
				case "partial-written":
					r.lib.values[1]["mood"] = []string{"Happy"}
					outcome = "partial"
				case "partial-unwritten":
					outcome = "partial"
				}
				_, _ = r.app.DB.W.Exec(`UPDATE agents_acceptances SET outcome=?,final=1`, `{"state":"`+outcome+`","expired":true}`)
			} else {
				s := libraryport.ChangeStatus{ID: 1, State: state}
				if state == "failed-written" {
					s.State = "failed"
					r.lib.values[1]["mood"] = []string{"Happy"}
				}
				if state == "undone" {
					s.State, s.Undone = "done", true
				}
				r.lib.states[1] = s
			}
			r.lib.mu.Unlock()
			good := slices.Contains([]string{"queued", "writing", "done", "failed-written", "trimmed-done", "trimmed-partial-written"}, state)
			code := 422
			if good {
				code = 200
			}
			body := map[string]any{"revision": 1, "ops": []string{"a"}}
			want(t, r.call(t, "POST", path+"/preview", body, false), code)
			if !good {
				body["digest"], body["request_id"] = strings.Repeat("a", 64), "a"
				want(t, r.call(t, "POST", path+"/accept", body, false), 422)
			}
			if state == "failed" || state == "partial" {
				pv = preview(t, r, id, []string{"a", "b"})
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

func TestMemoryVersionsQuotaAndRetention(t *testing.T) {
	t.Run("version survives removal and reset", func(t *testing.T) {
		for _, layer := range []string{"rule", "context", "preference"} {
			for _, reset := range []bool{false, true} {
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
					if tomb := memoryDoc(t, r, w.Key); tomb.Version <= old.Version || tomb.Body != old.Body {
						t.Fatalf("tombstone %+v", tomb)
					}
					continue
				}
				w.Body = "Recreated"
				putMemory(t, r, w)
				fresh := memoryDoc(t, r, w.Key)
				if fresh.Version <= old.Version {
					t.Fatalf("version reused: %d -> %d", old.Version, fresh.Version)
				}
				w.Expected, w.Body = old.Version, "Stale"
				want(t, r.call(t, "POST", "/api/agent/v1/memory/commit", map[string]any{"run_id": r.run, "writes": []memoryWrite{w}}, true), 409)
				w.Expected = fresh.Version
				putMemory(t, r, w)
				if memoryDoc(t, r, w.Key).Version <= fresh.Version {
					t.Fatal("update reused version")
				}
			}
		}
	})

	t.Run("context deletion releases quota", func(t *testing.T) {
		r := rig(t, true, nil)
		write := func(w memoryWrite) {
			if err := r.app.DB.Write(context.Background(), func(tx *sqlx.Tx) error {
				_, err := r.m.memoryWrite(context.Background(), tx, w, Connection{ID: 1, Name: "Test agent"}, r.run)
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		for i := range 64 {
			write(memoryWrite{Key: fmt.Sprintf("notes.%d", i), Layer: "context", Title: "Notes", Scope: "album", Body: strings.Repeat("x", 65536), Evidence: []memEvidence{{Note: "Research"}}})
		}
		for i := range 64 {
			key := fmt.Sprintf("notes.%d", i)
			write(memoryWrite{Op: "delete", Key: key, Expected: memoryDoc(t, r, key).Version})
			if doc := memoryDoc(t, r, key); doc.Body != "" || doc.Scope != "" || doc.Evidence != "[]" {
				t.Fatalf("deleted context retained content: %+v", doc)
			}
		}
		write(memoryWrite{Key: "more", Layer: "context", Title: "More notes", Body: "New research"})
	})

	t.Run("event retention preserves cursor and correction", func(t *testing.T) {
		r := rig(t, true, nil)
		putMemory(t, r, memoryWrite{Key: "preference", Layer: "preference", Title: "Preference", Body: "Original"})
		doc := memoryDoc(t, r, "preference")
		want(t, r.call(t, "PUT", fmt.Sprintf("/api/inbox/memory/%d", doc.ID), map[string]any{"expected_version": doc.Version, "body": "Correction"}, false), 200)
		var corrected int64
		_ = r.app.DB.R.Get(&corrected, "SELECT max(id) FROM agents_events")
		_, _ = r.app.DB.W.Exec("UPDATE agents_events SET at='2000-01-01T00:00:00.000Z'")
		if err := r.m.retain(context.Background()); err != nil || count(t, r, "agents_events") != 1 {
			t.Fatalf("unprocessed event removed: %v", err)
		}
		_, _ = r.app.DB.W.Exec("UPDATE agents_learning SET events_cursor=?", corrected)
		if err := r.m.retain(context.Background()); err != nil || count(t, r, "agents_events") != 0 {
			t.Fatalf("processed event retained: %v", err)
		}
		want(t, r.call(t, "POST", "/api/agent/v1/memory/commit", map[string]any{"run_id": r.run, "learning": map[string]any{"expected_version": 0, "events_cursor": corrected, "history_cursor": 0, "checkpoint": map[string]any{}}}, true), 200)
		doc = memoryDoc(t, r, "preference")
		w := memoryWrite{Key: doc.Key, Expected: doc.Version, Layer: doc.Layer, Title: doc.Title, Body: "Override"}
		want(t, r.call(t, "POST", "/api/agent/v1/memory/commit", map[string]any{"run_id": r.run, "writes": []memoryWrite{w}}, true), 409)
		want(t, r.call(t, "POST", "/api/inbox/memory", map[string]any{"key": "new.evidence", "layer": "rule", "title": "New evidence", "body": "New feedback"}, false), 200)
		var newer int64
		_ = r.app.DB.R.Get(&newer, "SELECT max(id) FROM agents_events")
		if newer <= corrected {
			t.Fatal("event ID reused")
		}
		w.Expected = memoryDoc(t, r, "preference").Version
		w.Reconsider = &struct {
			Reason string  `json:"reason"`
			Events []int64 `json:"evidence_events"`
		}{Events: []int64{corrected}, Reason: "Old evidence"}
		want(t, r.call(t, "POST", "/api/agent/v1/memory/commit", map[string]any{"run_id": r.run, "writes": []memoryWrite{w}}, true), 409)
		w.Reconsider.Events = []int64{newer}
		putMemory(t, r, w)
	})

	t.Run("version migration seeds maximum", func(t *testing.T) {
		r := rig(t, true, nil)
		putMemory(t, r, memoryWrite{Key: "existing", Layer: "context", Title: "Existing"})
		_, _ = r.app.DB.W.Exec("UPDATE agents_memory SET version=83")
		_, _ = r.app.DB.W.Exec("DELETE FROM agents_state WHERE key='memory_version'")
		migration, err := os.ReadFile("migrations/00002_memory_versions.sql")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.app.DB.W.Exec(strings.Split(string(migration), "-- +goose Down")[0]); err != nil {
			t.Fatal(err)
		}
		putMemory(t, r, memoryWrite{Key: "new", Layer: "context", Title: "New"})
		if memoryDoc(t, r, "new").Version != 84 {
			t.Fatal("migration did not seed maximum")
		}
	})
}

func TestListFiltersAndSupersededOps(t *testing.T) {
	r := rig(t, true, nil)
	base := []BaseTrack{{TrackID: 1, Revision: "r1"}}

	// Superseded op metadata from prior revision + kind filter excludes superseded cover.
	id := proposeOps(t, r, "With cover", base, []Op{
		{ID: "cov", Type: "cover", Action: "remove"},
		{ID: "op-1", Type: "tag", Field: "originaldate", Tracks: []OpTrack{{TrackID: 1, Values: []string{"1974"}}}},
		{ID: "genre", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Jazz"}}}},
	})
	want(t, r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/revisions", id), map[string]any{
		"run_id": r.run, "parent_revision": 1, "title": "Tag only", "reason": "Drop cover",
		"base": base, "ops": []Op{{ID: "genre", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Jazz"}}}}},
	}, true), 201)

	res := r.call(t, "GET", fmt.Sprintf("/api/inbox/proposals/%d", id), nil, false)
	want(t, res, 200)
	var detail struct {
		Ops []struct{ ID, Field, Decision string } `json:"ops"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &detail)
	if !slices.ContainsFunc(detail.Ops, func(o struct{ ID, Field, Decision string }) bool {
		return o.ID == "op-1" && o.Decision == "superseded" && o.Field == "originaldate"
	}) {
		t.Fatalf("superseded op metadata missing in %+v", detail.Ops)
	}
	listIDs := func(q string) []int64 {
		res := r.call(t, "GET", "/api/inbox/proposals?"+q, nil, false)
		want(t, res, 200)
		var out struct {
			Proposals []struct{ ID int64 } `json:"proposals"`
		}
		_ = json.Unmarshal(res.Body.Bytes(), &out)
		ids := make([]int64, len(out.Proposals))
		for i, p := range out.Proposals {
			ids[i] = p.ID
		}
		return ids
	}
	if ids := listIDs("kind=cover"); len(ids) != 0 {
		t.Fatalf("superseded cover matched: %v", ids)
	}
	if ids := listIDs("kind=tag"); !slices.Equal(ids, []int64{id}) {
		t.Fatalf("kind=tag: %v", ids)
	}

	// Withdrawn cover proposal matches state=withdrawn&kind=cover; same-ID cover->tag updates type.
	withdrawnID := proposeOps(t, r, "Cover only", base, []Op{{ID: "cov", Type: "cover", Action: "remove"}})
	want(t, r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/withdraw", withdrawnID), map[string]any{"run_id": r.run, "revision": 1, "reason": "Never mind"}, true), 200)
	if ids := listIDs("state=withdrawn&kind=cover"); !slices.Equal(ids, []int64{withdrawnID}) {
		t.Fatalf("withdrawn cover: %v", ids)
	}

	changedID := proposeOps(t, r, "Starts as cover", base, []Op{{ID: "slot", Type: "cover", Action: "remove"}})
	want(t, r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/revisions", changedID), map[string]any{
		"run_id": r.run, "parent_revision": 1, "title": "Now a tag", "reason": "Switched",
		"base": base, "ops": []Op{{ID: "slot", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Blues"}}}}},
	}, true), 201)
	var storedType string
	_ = r.app.DB.R.Get(&storedType, `SELECT type FROM agents_ops WHERE proposal_id=? AND op_id='slot'`, changedID)
	if storedType != "tag" || len(listIDs("kind=cover")) != 0 || !slices.Contains(listIDs("kind=tag"), changedID) {
		t.Fatalf("type=%q cover=%v tag=%v", storedType, listIDs("kind=cover"), listIDs("kind=tag"))
	}

	// Text search matches album, revision title, decoded op fields and values, and treats % and _ literally.
	rnbID := proposeOps(t, r, "Genre update", base, []Op{
		{ID: "g-rnb", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"R&B", "Drum & Bass"}}}},
	})
	if ids := listIDs("q=Blues"); !slices.Equal(ids, []int64{changedID}) {
		t.Fatalf("q=Blues: %v, want [%d]", ids, changedID)
	}
	if ids := listIDs("q=R%26B"); !slices.Equal(ids, []int64{rnbID}) {
		t.Fatalf("q=R&B: %v, want [%d]", ids, rnbID)
	}
	if ids := listIDs("q=Drum+%26+Bass"); !slices.Equal(ids, []int64{rnbID}) {
		t.Fatalf("q=Drum & Bass: %v, want [%d]", ids, rnbID)
	}
	if ids := listIDs("state=all&q=remove"); !slices.Equal(ids, []int64{withdrawnID}) {
		t.Fatalf("q=remove: %v, want [%d]", ids, withdrawnID)
	}
	if ids := listIDs("q=track_id"); len(ids) != 0 {
		t.Fatalf("q=track_id should not match JSON keys: %v", ids)
	}
	if ids := listIDs("q=values"); len(ids) != 0 {
		t.Fatalf("q=values should not match JSON keys: %v", ids)
	}
	if ids := listIDs("q=Tag+only"); !slices.Equal(ids, []int64{id}) {
		t.Fatalf("q=Tag+only: %v, want [%d]", ids, id)
	}
	if ids := listIDs("q=%25_"); len(ids) != 0 {
		t.Fatalf("q=%%_ should not act as wildcard: %v", ids)
	}

	// Text search folds Unicode case (including Greek final sigma) and typographic quotes and dashes across titles and op values.
	unicodeID := proposeOps(t, r, "Кино — Группа крови", base, []Op{
		{ID: "g-uni", Type: "tag", Field: "artist", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Björk", "Guns N’ Roses", "Λόγος"}}}},
	})
	for _, tc := range []struct{ name, query string }{
		{"lowercase cyrillic", "q=%D0%BA%D0%B8%D0%BD%D0%BE"},
		{"uppercase cyrillic", "q=%D0%9A%D0%A0%D0%9E%D0%92%D0%98"},
		{"ascii dash vs em dash", "q=%D0%BA%D0%B8%D0%BD%D0%BE+-+%D0%B3%D1%80%D1%83%D0%BF%D0%BF%D0%B0"},
		{"lowercase accented", "q=bj%C3%B6rk"},
		{"uppercase accented", "q=BJ%C3%96RK"},
		{"ascii apostrophe", "q=guns+n%27+roses"},
		{"uppercase greek final sigma", "q=%CE%9B%CE%8C%CE%93%CE%9F%CE%A3"},
		{"lowercase greek final sigma", "q=%CE%BB%CF%8C%CE%B3%CE%BF%CF%82"},
	} {
		if ids := listIDs(tc.query); !slices.Equal(ids, []int64{unicodeID}) {
			t.Fatalf("%s (%s): %v, want [%d]", tc.name, tc.query, ids, unicodeID)
		}
	}
}

func TestPartialRetryAndDependencies(t *testing.T) {
	t.Run("subset retry keeps prior failure and recorded preview", func(t *testing.T) {
		r := rig(t, true, nil)
		ctx := context.Background()
		tag := func(id, field, v string) Op {
			return Op{ID: id, Type: "tag", Field: field, Tracks: []OpTrack{{TrackID: 1, Values: []string{v}}}}
		}
		id := proposeOps(t, r, "Three fields", []BaseTrack{{TrackID: 1, Revision: "r1"}}, []Op{tag("a", "genre", "Jazz"), tag("b", "mood", "Happy"), tag("c", "title", "New title")})
		path := fmt.Sprintf("/api/inbox/proposals/%d", id)
		want(t, r.call(t, "POST", path+"/decline", map[string]any{"revision": 1, "ops": []string{"c"}}, false), 201)
		accept := func(key string, ops []string) libraryport.Preview {
			pv := preview(t, r, id, ops)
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
		preview(t, r, id, []string{"b"})
		rows, _ := getOps(ctx, r.app.DB.R, id)
		if rows["a"].Decision != "accepted" || rows["b"].Decision != "accepted" || rows["a"].AcceptanceID == rows["b"].AcceptanceID || rows["c"].Decision != "declined" {
			t.Fatalf("decisions: %+v", rows)
		}
		res := r.call(t, "GET", path, nil, false)
		want(t, res, 200)
		var detail struct {
			Acceptances []struct {
				ID      int64
				Preview libraryport.Preview
				Outcome outcome
			}
		}
		_ = json.Unmarshal(res.Body.Bytes(), &detail)
		as := detail.Acceptances
		if len(as) != 2 || as[0].ID != rows["b"].AcceptanceID.Int64 || as[0].Preview.Digest != failed.Digest ||
			as[0].Outcome.Error != "File changed before writing" || !as[0].Outcome.retryable() ||
			as[1].Outcome.State != "done" || as[1].Preview.Digest != written.Digest ||
			len(as[1].Preview.Files) != 1 || len(as[1].Preview.Files[0].Keys) != 1 || as[1].Preview.Files[0].Keys[0].Key != "genre" {
			t.Fatalf("acceptances: %+v", as)
		}
	})

	t.Run("partial acceptance retry and dependencies", func(t *testing.T) {
		r := rig(t, true, nil)
		ctx := context.Background()
		r.lib.album.Tracks = append(r.lib.album.Tracks, libraryport.Track{ID: 2, Path: "music/album/2.flac", Revision: "r2", Tags: []libraryport.Tag{{Key: "MOOD", Fields: []string{"mood"}, Values: []string{"Sad"}}}})
		r.lib.values[2] = map[string][]string{"mood": {"Sad"}}
		id := proposeOps(t, r, "Partial retry", []BaseTrack{{TrackID: 1, Revision: "r1"}, {TrackID: 2, Revision: "r2"}}, []Op{
			{ID: "a", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Jazz"}}}},
			{ID: "b", Type: "tag", Field: "mood", Tracks: []OpTrack{{TrackID: 2, Values: []string{"Calm"}}}},
			{ID: "c", Type: "tag", Field: "title", Tracks: []OpTrack{{TrackID: 1, Values: []string{"One"}}}, Requires: []string{"a"}},
			{ID: "d", Type: "tag", Field: "album", Tracks: []OpTrack{{TrackID: 2, Values: []string{"Two"}}}, Requires: []string{"b"}},
		})
		path := fmt.Sprintf("/api/inbox/proposals/%d", id)
		pv := preview(t, r, id, []string{"a", "b"})
		want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"a", "b"}, "digest": pv.Digest, "request_id": "first"}, false), 202)
		r.lib.mu.Lock()
		r.lib.values[1]["genre"] = []string{"Jazz"}
		r.lib.album.Tracks[0].Tags = []libraryport.Tag{{Key: "GENRE", Fields: []string{"genre"}, Values: []string{"Jazz"}}}
		r.lib.states[1] = libraryport.ChangeStatus{ID: 1, State: "partial", Files: 2, Written: 1, Error: "2.flac: locked"}
		r.lib.mu.Unlock()
		_ = r.m.reconcileOutcomes(ctx, r.lib)

		res := r.call(t, "GET", path, nil, false)
		want(t, res, 200)
		var detail struct {
			Live struct {
				Unchanged map[string]bool                `json:"op_unchanged"`
				Before    map[string]map[string][]string `json:"before"`
			} `json:"live"`
		}
		_ = json.Unmarshal(res.Body.Bytes(), &detail)
		if !detail.Live.Unchanged["a"] || detail.Live.Unchanged["b"] || !slices.Equal(detail.Live.Before["b"]["2"], []string{"Sad"}) || detail.Live.Before["a"] != nil {
			t.Fatalf("live: %+v", detail.Live)
		}
		for _, opsSel := range [][]string{{"a"}, {"a", "b"}} {
			for _, ep := range []string{"/preview", "/accept"} {
				body := map[string]any{"revision": 1, "ops": opsSel}
				if ep == "/accept" {
					body["digest"], body["request_id"] = strings.Repeat("a", 64), "noop-"+strings.Join(opsSel, "-")
				}
				res := r.call(t, "POST", path+ep, body, false)
				want(t, res, 422)
				var eb struct {
					Code string   `json:"code"`
					Ops  []string `json:"ops"`
				}
				_ = json.Unmarshal(res.Body.Bytes(), &eb)
				if eb.Code != "unchanged" || !slices.Equal(eb.Ops, []string{"a"}) {
					t.Fatalf("%s %v -> %+v", ep, opsSel, eb)
				}
			}
		}
		pv = preview(t, r, id, []string{"c"})
		want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"c"}, "digest": pv.Digest, "request_id": "dep-written"}, false), 202)
		want(t, r.call(t, "POST", path+"/preview", map[string]any{"revision": 1, "ops": []string{"d"}}, false), 422)
		want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"d"}, "digest": strings.Repeat("d", 64), "request_id": "dep-missing"}, false), 422)

		pv = preview(t, r, id, []string{"b", "d"})
		want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"b", "d"}, "digest": pv.Digest, "request_id": "retry-partial"}, false), 202)
		r.lib.mu.Lock()
		r.lib.states[3] = libraryport.ChangeStatus{ID: 3, State: "done", Files: 1, Written: 1}
		r.lib.mu.Unlock()
		_ = r.m.reconcileOutcomes(ctx, r.lib)
		if rows, _ := getOps(ctx, r.app.DB.R, id); rows["b"].AcceptanceID.Int64 != 3 || rows["a"].AcceptanceID.Int64 != 1 {
			t.Fatalf("links: a=%+v b=%+v", rows["a"].AcceptanceID, rows["b"].AcceptanceID)
		}
		want(t, r.call(t, "POST", path+"/preview", map[string]any{"revision": 1, "ops": []string{"b"}}, false), 409)
	})

	t.Run("retry guards, revision base, races, and target errors", func(t *testing.T) {
		// Guards: undone, expired, via_save.
		for _, mode := range []string{"undone", "expired", "via_save"} {
			r := rig(t, true, nil)
			id := create(t, r)
			path := fmt.Sprintf("/api/inbox/proposals/%d", id)
			pv := preview(t, r, id, []string{"genre"})
			want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"genre"}, "digest": pv.Digest, "request_id": "first"}, false), 202)
			r.lib.mu.Lock()
			switch mode {
			case "undone":
				r.lib.states[1] = libraryport.ChangeStatus{ID: 1, State: "partial", Files: 2, Written: 1, Undone: true}
			case "expired":
				delete(r.lib.states, 1)
				_, _ = r.app.DB.W.Exec(`UPDATE agents_acceptances SET outcome=?,final=1 WHERE id=1`, `{"state":"partial","files":2,"written":1,"expired":true}`)
			case "via_save":
				r.lib.states[1] = libraryport.ChangeStatus{ID: 1, State: "partial", Files: 2, Written: 1}
				_, _ = r.app.DB.W.Exec(`UPDATE agents_acceptances SET via_save=1 WHERE id=1`)
			}
			r.lib.mu.Unlock()
			want(t, r.call(t, "POST", path+"/preview", map[string]any{"revision": 1, "ops": []string{"genre"}}, false), 409)
			want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"genre"}, "digest": pv.Digest, "request_id": "retry"}, false), 409)
		}

		// Revision base preservation across revisions.
		r := rig(t, true, nil)
		ctx := context.Background()
		r.lib.album.Tracks = append(r.lib.album.Tracks, libraryport.Track{ID: 2, Path: "music/album/2.flac", Revision: "r2", Tags: []libraryport.Tag{{Key: "MOOD", Fields: []string{"mood"}, Values: []string{"Sad"}}}})
		r.lib.values[2] = map[string][]string{"mood": {"Sad"}}
		ops := []Op{
			{ID: "a", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Jazz"}}}},
			{ID: "b", Type: "tag", Field: "mood", Tracks: []OpTrack{{TrackID: 2, Values: []string{"Calm"}}}},
			{ID: "c", Type: "tag", Field: "title", Tracks: []OpTrack{{TrackID: 2, Values: []string{"Two"}}}, Requires: []string{"a"}},
		}
		id := proposeOps(t, r, "Rev base", []BaseTrack{{TrackID: 1, Revision: "r1"}, {TrackID: 2, Revision: "r2"}}, ops)
		path := fmt.Sprintf("/api/inbox/proposals/%d", id)
		pv := preview(t, r, id, []string{"a"})
		want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"a"}, "digest": pv.Digest, "request_id": "first"}, false), 202)
		r.lib.mu.Lock()
		r.lib.states[1] = libraryport.ChangeStatus{ID: 1, State: "partial", Files: 1, Written: 0, Error: "1.flac: locked"}
		r.lib.mu.Unlock()
		_ = r.m.reconcileOutcomes(ctx, r.lib)

		ops2 := slices.Clone(ops)
		ops2[1].Tracks = []OpTrack{{TrackID: 2, Values: []string{"Bright"}}}
		want(t, r.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/revisions", id), map[string]any{
			"run_id": r.run, "parent_revision": 1, "title": "Rev base 2", "reason": "Update b",
			"base": []BaseTrack{{TrackID: 2, Revision: "r2"}}, "ops": ops2,
		}, true), 201)
		res := r.call(t, "POST", path+"/preview", map[string]any{"revision": 2, "ops": []string{"a"}}, false)
		want(t, res, 200)
		var rev2Pv struct{ Preview libraryport.Preview }
		_ = json.Unmarshal(res.Body.Bytes(), &rev2Pv)
		if len(rev2Pv.Preview.Files) != 1 || rev2Pv.Preview.Files[0].TrackID != 1 {
			t.Fatalf("retry preview on rev 2 = %+v", rev2Pv.Preview.Files)
		}
		want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 2, "ops": []string{"a"}, "digest": rev2Pv.Preview.Digest, "request_id": "retry-rev2"}, false), 202)
		r.lib.mu.Lock()
		r.lib.states[2] = libraryport.ChangeStatus{ID: 2, State: "partial", Files: 1, Written: 0, Error: "1.flac: locked"}
		r.lib.mu.Unlock()
		_ = r.m.reconcileOutcomes(ctx, r.lib)
		want(t, r.call(t, "POST", path+"/preview", map[string]any{"revision": 2, "ops": []string{"a"}}, false), 200)

		r.lib.mu.Lock()
		r.lib.values[1]["genre"] = []string{"Jazz"}
		r.lib.mu.Unlock()
		res = r.call(t, "GET", path, nil, false)
		want(t, res, 200)
		var d2 struct {
			Live struct {
				Unchanged map[string]bool `json:"op_unchanged"`
			} `json:"live"`
		}
		_ = json.Unmarshal(res.Body.Bytes(), &d2)
		if !d2.Live.Unchanged["a"] {
			t.Fatal("op_unchanged[a] = false on rev 2")
		}
		want(t, r.call(t, "POST", path+"/preview", map[string]any{"revision": 2, "ops": []string{"c"}}, false), 200)
		r.lib.mu.Lock()
		r.lib.album.Tracks[0].Path, r.lib.values[1]["genre"] = "music/album/replaced.flac", []string{"Rock"}
		r.lib.mu.Unlock()
		want(t, r.call(t, "POST", path+"/preview", map[string]any{"revision": 2, "ops": []string{"a"}}, false), 409)
		r.lib.mu.Lock()
		r.lib.values[1]["genre"] = []string{"Jazz"}
		r.lib.mu.Unlock()
		want(t, r.call(t, "POST", path+"/preview", map[string]any{"revision": 2, "ops": []string{"c"}}, false), 422)

		// Undo/undoing/trim races during accept.
		for _, mode := range []string{"undo", "undoing", "trim"} {
			rr := rig(t, true, nil)
			rid := create(t, rr)
			rp := fmt.Sprintf("/api/inbox/proposals/%d", rid)
			rpv := preview(t, rr, rid, []string{"genre"})
			want(t, rr.call(t, "POST", rp+"/accept", map[string]any{"revision": 1, "ops": []string{"genre"}, "digest": rpv.Digest, "request_id": "first"}, false), 202)
			rr.lib.mu.Lock()
			rr.lib.states[1] = libraryport.ChangeStatus{ID: 1, State: "partial", Files: 1, Written: 0}
			rr.lib.mu.Unlock()
			retryPv := preview(t, rr, rid, []string{"genre"})
			rr.lib.mu.Lock()
			rr.lib.onPlan = func() {
				rr.lib.mu.Lock()
				defer rr.lib.mu.Unlock()
				switch mode {
				case "undo":
					st := rr.lib.states[1]
					st.Undone = true
					rr.lib.states[1] = st
				case "undoing":
					st := rr.lib.states[1]
					st.Undoing = true
					rr.lib.states[1] = st
				default:
					delete(rr.lib.states, 1)
				}
			}
			rr.lib.mu.Unlock()
			want(t, rr.call(t, "POST", rp+"/accept", map[string]any{"revision": 1, "ops": []string{"genre"}, "digest": retryPv.Digest, "request_id": "race"}, false), 409)
			if as, err := getAcceptances(ctx, rr.app.DB.R, rid); err != nil || len(as) != 1 {
				t.Fatalf("%s race enqueued extra acceptance: %+v %v", mode, as, err)
			}
		}

		// Queued undo blocks dependency + target errors (500 vs 422).
		rq := rig(t, true, nil)
		rq.lib.album.Tracks = append(rq.lib.album.Tracks, libraryport.Track{ID: 2, Path: "music/album/2.flac", Revision: "r2"})
		rq.lib.values[2] = map[string][]string{"mood": {"Calm"}, "genre": {"Rock"}}
		qid := proposeOps(t, rq, "Queued undo dep", []BaseTrack{{TrackID: 1, Revision: "r1"}, {TrackID: 2, Revision: "r2"}}, []Op{
			{ID: "a", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: 1, Values: []string{"Jazz"}}}},
			{ID: "b", Type: "tag", Field: "mood", Tracks: []OpTrack{{TrackID: 2, Values: []string{"Bright"}}}, Requires: []string{"a"}},
		})
		qp := fmt.Sprintf("/api/inbox/proposals/%d", qid)
		pvA := preview(t, rq, qid, []string{"a"})
		want(t, rq.call(t, "POST", qp+"/accept", map[string]any{"revision": 1, "ops": []string{"a"}, "digest": pvA.Digest, "request_id": "a"}, false), 202)
		rq.lib.mu.Lock()
		rq.lib.states[1] = libraryport.ChangeStatus{ID: 1, State: "partial", Files: 1, Written: 1}
		rq.lib.values[1]["genre"] = []string{"Jazz"}
		rq.lib.mu.Unlock()
		pvB := preview(t, rq, qid, []string{"b"})
		rq.lib.mu.Lock()
		rq.lib.onPlan = func() {
			rq.lib.mu.Lock()
			defer rq.lib.mu.Unlock()
			st := rq.lib.states[1]
			st.Undoing = true
			rq.lib.states[1] = st
		}
		rq.lib.mu.Unlock()
		want(t, rq.call(t, "POST", qp+"/accept", map[string]any{"revision": 1, "ops": []string{"b"}, "digest": pvB.Digest, "request_id": "b-race"}, false), 422)
		rq.lib.mu.Lock()
		rq.lib.onPlan = nil
		rq.lib.mu.Unlock()
		want(t, rq.call(t, "POST", qp+"/preview", map[string]any{"revision": 1, "ops": []string{"b"}}, false), 422)

		// DB error -> 500; moved path -> 422.
		rq.lib.mu.Lock()
		rq.lib.states[1] = libraryport.ChangeStatus{ID: 1, State: "partial", Files: 1, Written: 1}
		rq.lib.albumsOfErr = errors.New("db unavailable")
		rq.lib.mu.Unlock()
		want(t, rq.call(t, "POST", qp+"/preview", map[string]any{"revision": 1, "ops": []string{"b"}}, false), 500)
		rq.lib.mu.Lock()
		rq.lib.albumsOfErr = nil
		rq.lib.album.Tracks[0].Path = "music/album/moved.flac"
		rq.lib.mu.Unlock()
		want(t, rq.call(t, "POST", qp+"/preview", map[string]any{"revision": 1, "ops": []string{"b"}}, false), 422)
	})
}
