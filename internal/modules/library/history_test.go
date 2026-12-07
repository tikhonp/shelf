package library

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/shelf/internal/libraryport"
	"github.com/tikhonp/shelf/internal/platform/db"
	"github.com/tikhonp/shelf/internal/platform/identity"
	"go.senan.xyz/taglib"
)

func (r *rig) saved(id int64, body saveBody) changeJSON {
	r.t.Helper()
	rec := r.post("/api/library/albums/"+itoa(id)+"/save", body)
	if rec.Code != http.StatusAccepted {
		r.t.Fatalf("save: %d %s", rec.Code, rec.Body)
	}
	c := decode[changeJSON](r.t, rec)
	r.drain()
	return r.change(c.ID)
}

func (r *rig) reversed(kind string, id int64, confirm ...string) changeJSON {
	r.t.Helper()
	rec := r.post("/api/library/changes/"+itoa(id)+"/"+kind, map[string]any{"confirm": confirm})
	if rec.Code != http.StatusAccepted {
		r.t.Fatalf("%s: %d %s", kind, rec.Code, rec.Body)
	}
	c := decode[changeJSON](r.t, rec)
	r.drain()
	return r.change(c.ID)
}

func (r *rig) albumHistory(album int64, query string) historyJSON {
	r.t.Helper()
	var h historyJSON
	r.getJSON("/api/library/history?album="+itoa(album)+query, &h)
	return h
}

func (r *rig) getChangeAlbum(id, album int64) changeJSON {
	r.t.Helper()
	var c changeJSON
	r.getJSON("/api/library/changes/"+itoa(id)+"?album="+itoa(album), &c)
	return c
}

func changeIDs(rows []changeJSON) []int64 {
	out := make([]int64, len(rows))
	for i, c := range rows {
		out[i] = c.ID
	}
	return out
}

type fakeNavidrome struct {
	mu                sync.Mutex
	scans, looks      int
	markAfter, tracks int
	purges            bool
	err               error
	folders           []string
}

func (f *fakeNavidrome) port() Navidrome {
	return Navidrome{
		ScanNow: func(context.Context) error { f.mu.Lock(); defer f.mu.Unlock(); f.scans++; return nil },
		RemoveMissing: func(_ context.Context, folder string) (int, bool, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.looks++
			f.folders = append(f.folders, folder)
			if f.err != nil || f.purges {
				return 0, f.purges, f.err
			}
			if f.looks < f.markAfter {
				return 0, false, nil
			}
			return f.tracks, false, nil
		},
	}
}

type forgetter struct {
	mu      sync.Mutex
	folders []string
}

func (f *forgetter) forget(_ context.Context, folder string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.folders = append(f.folders, folder)
	return 1, nil
}

func (r *rig) deletes(nav *fakeNavidrome) *forgetter {
	r.m.DeleteWait = time.Millisecond
	if nav != nil {
		r.m.SetNavidrome(nav.port())
	}
	fg := &forgetter{}
	r.m.SetForget(fg.forget)
	return fg
}

func (r *rig) deleteAlbum(id int64, confirm ...string) changeJSON {
	r.t.Helper()
	rec := r.post("/api/library/albums/"+itoa(id)+"/delete", map[string]any{"confirm": confirm})
	if rec.Code != http.StatusAccepted {
		r.t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	return decode[changeJSON](r.t, rec)
}

func onDisk(p string) bool { _, err := os.Lstat(p); return !errors.Is(err, os.ErrNotExist) }

func TestUndoRedoAndHistory(t *testing.T) {
	t.Run("undo redo cycle", func(t *testing.T) {
		r := newRig(t)
		p1 := r.add("folk/Blue/01.flac", "track.flac", blue("1", map[string][]string{"MOOD": {"calm"}}))
		p2 := r.add("folk/Blue/02.flac", "track.flac", blue("2", nil))
		r.walk()
		r.startJobs()
		id := r.albums("").Albums[0].ID
		before := tagsOf(t, p1)
		s := r.saved(id, saveBody{Tracks: everyTrack(r.open(id), editJSON{Field: "title", Values: []string{"Same"}}, editJSON{Key: "MOOD"}, editJSON{Key: "GROUPING", Values: []string{"x"}})})
		if s.State != StateDone || s.Undone {
			t.Fatalf("save %+v", s)
		}
		after := tagsOf(t, p1)

		u := r.reversed(KindUndo, s.ID)
		if u.Kind != KindUndo || u.Target == nil || *u.Target != s.ID || u.State != StateDone || len(u.Conflicts) != 0 || u.Title != "Blue" ||
			!sameTags(tagsOf(t, p1), before) || !slices.Equal(tagsOf(t, p2)["TITLE"], []string{"Track 2"}) || tagsOf(t, p2)["GROUPING"] != nil || !r.change(s.ID).Undone {
			t.Fatalf("undo %+v", u)
		}
		if rec := r.post("/api/library/changes/"+itoa(s.ID)+"/undo", nil); rec.Code != http.StatusConflict {
			t.Errorf("repeat undo: %d", rec.Code)
		}
		if rd := r.reversed(KindRedo, s.ID); rd.State != StateDone || rd.Kind != KindRedo || !sameTags(tagsOf(t, p1), after) || r.change(s.ID).Undone {
			t.Fatalf("redo %+v", rd)
		}
		if rec := r.post("/api/library/changes/"+itoa(s.ID)+"/redo", nil); rec.Code != http.StatusConflict {
			t.Errorf("repeat redo: %d", rec.Code)
		}
		r.reversed(KindUndo, s.ID)
		if !sameTags(tagsOf(t, p1), before) {
			t.Error("second undo failed")
		}
		for _, path := range []string{"/api/library/changes/999/undo", "/api/library/changes/x/undo", "/api/library/changes/" + itoa(u.ID) + "/undo"} {
			if rec := r.post(path, nil); rec.Code != http.StatusNotFound {
				t.Errorf("%s: %d", path, rec.Code)
			}
		}
	})

	t.Run("conflicts, release IDs, confirm merge, concurrent undo", func(t *testing.T) {
		r := newRig(t)
		p1 := r.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
		p2 := r.add("folk/Blue/02.flac", "track.flac", blue("2", nil))
		r.walk()
		r.startJobs()
		id := r.albums("").Albums[0].ID
		s := r.saved(id, saveBody{Tracks: everyTrack(r.open(id), editJSON{Field: "title", Values: []string{"Same"}}, editJSON{Key: "MOOD", Values: []string{"calm"}})})
		_ = taglib.WriteTags(p1, map[string][]string{"TITLE": {"Picard's"}}, 0)
		u := r.reversed(KindUndo, s.ID)
		if u.State != StateDone || !slices.Equal(u.Conflicts, []conflictJSON{{Path: "folk/Blue/01.flac", Key: "TITLE"}}) ||
			!slices.Equal(tagsOf(t, p1)["TITLE"], []string{"Picard's"}) || tagsOf(t, p1)["MOOD"] != nil || !slices.Equal(tagsOf(t, p2)["TITLE"], []string{"Track 2"}) {
			t.Fatalf("conflict undo %+v", u)
		}
		_ = taglib.WriteTags(p2, map[string][]string{"TITLE": {"Mine"}, "MOOD": {"loud"}}, 0)
		_ = taglib.WriteTags(p1, map[string][]string{"MOOD": {"loud"}}, 0)
		rec := r.post("/api/library/changes/"+itoa(s.ID)+"/redo", nil)
		if f := decode[refusal](t, rec); rec.Code != http.StatusConflict || f.Reason != ReasonConflict || len(f.Conflicts) != 4 {
			t.Fatalf("redo conflict: %d %+v", rec.Code, f)
		}

		// Release IDs stay together on undo.
		r2 := newRig(t)
		q1 := r2.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
		q2 := r2.add("folk/Blue/02.flac", "track.flac", blue("2", nil))
		r2.walk()
		r2.startJobs()
		id2 := r2.albums("").Albums[0].ID
		const albID, grpID = "6a3a4bc4-1d68-4c8a-a2e0-a6d0b1b3c6f1", "0b3e1f5c-5c3f-4b5e-9f0a-1a2b3c4d5e6f"
		s2 := r2.saved(id2, saveBody{Tracks: everyTrack(r2.open(id2),
			editJSON{Field: "musicbrainz_albumid", Values: []string{albID}},
			editJSON{Field: "musicbrainz_releasegroupid", Values: []string{grpID}},
			editJSON{Field: "genre", Values: []string{"Folk"}})})
		r2.walk()
		_ = taglib.WriteTags(q2, map[string][]string{"MUSICBRAINZ_ALBUMID": {"11111111-1111-1111-1111-111111111111"}}, 0)
		r2.walk()
		u2 := r2.reversed(KindUndo, s2.ID, ConfirmSplit, ConfirmMerge)
		if t1 := tagsOf(t, q1); u2.State != StateDone || len(u2.Conflicts) != 4 || !slices.Equal(t1["MUSICBRAINZ_ALBUMID"], []string{albID}) || !slices.Equal(t1["MUSICBRAINZ_RELEASEGROUPID"], []string{grpID}) || t1["GENRE"] != nil {
			t.Fatalf("release undo %+v %v", u2, t1)
		}

		// Split/merge confirmation on undo.
		r3 := newRig(t)
		r3.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
		r3.add("folk/Blue/02.flac", "track.flac", blue("2", nil))
		r3.walk()
		r3.startJobs()
		id3 := r3.albums("").Albums[0].ID
		d3 := r3.open(id3)
		s3 := r3.saved(id3, saveBody{Tracks: []trackEdits{{ID: d3.Tracks[0].ID, Revision: d3.Tracks[0].Revision, Edits: []editJSON{{Field: "album", Values: []string{"Blue Too"}}}}}, Confirm: []string{ConfirmSplit}})
		r3.walk()
		rec3 := r3.post("/api/library/changes/"+itoa(s3.ID)+"/undo", nil)
		if f := decode[refusal](t, rec3); rec3.Code != http.StatusConflict || len(f.Confirm) != 1 || f.Confirm[0].Kind != ConfirmMerge {
			t.Fatalf("undo merge confirm: %d %+v", rec3.Code, f)
		}
		if u3 := r3.reversed(KindUndo, s3.ID, ConfirmMerge); u3.State != StateDone {
			t.Fatalf("undo %+v", u3)
		}
		r3.walk()
		if l := r3.albums(""); len(l.Albums) != 1 || l.Albums[0].Tracks != 2 {
			t.Errorf("albums after undo %+v", l.Albums)
		}

		// Concurrent undo on same album refused.
		r4 := newRig(t)
		k1 := r4.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
		r4.walk()
		r4.startJobs()
		id4 := r4.albums("").Albums[0].ID
		sa := r4.saved(id4, saveBody{Tracks: everyTrack(r4.open(id4), editJSON{Key: "MOOD", Values: []string{"calm"}})})
		sb := r4.saved(id4, saveBody{Tracks: everyTrack(r4.open(id4), editJSON{Key: "GROUPING", Values: []string{"late"}})})
		r4.stopJobs()
		if rec := r4.post("/api/library/changes/"+itoa(sa.ID)+"/undo", nil); rec.Code != http.StatusAccepted {
			t.Fatalf("first undo: %d", rec.Code)
		}
		if rec := r4.post("/api/library/changes/"+itoa(sb.ID)+"/undo", nil); rec.Code != http.StatusConflict {
			t.Fatalf("second undo: %d", rec.Code)
		}
		r4.startJobs()
		r4.drain()
		if got := tagsOf(t, k1); got["MOOD"] != nil || !slices.Equal(got["GROUPING"], []string{"late"}) {
			t.Fatalf("after first undo: %v", got)
		}
		r4.reversed(KindUndo, sb.ID)
		if got := tagsOf(t, k1); got["MOOD"] != nil || got["GROUPING"] != nil {
			t.Fatalf("after second undo: %v", got)
		}
	})

	t.Run("history paging trim clear and authors", func(t *testing.T) {
		r := newRig(t)
		r.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
		r.walk()
		r.startJobs()
		id := r.albums("").Albums[0].ID
		var saves []changeJSON
		for _, v := range []string{"a", "b", "c"} {
			saves = append(saves, r.saved(id, saveBody{Tracks: everyTrack(r.open(id), editJSON{Key: "MOOD", Values: []string{v}})}))
		}
		r.reversed(KindUndo, saves[2].ID)
		var h historyJSON
		r.getJSON("/api/library/history?limit=2", &h)
		if len(h.Changes) != 2 || h.Changes[0].ID != saves[2].ID || !h.Changes[0].Undone || h.Next == nil || *h.Next != saves[1].ID {
			t.Fatalf("page 1 %+v", h)
		}
		r.getJSON("/api/library/history?limit=2&before="+itoa(*h.Next), &h)
		if len(h.Changes) != 1 || h.Changes[0].ID != saves[0].ID || h.Next != nil || h.Changes[0].Tags != 1 {
			t.Fatalf("page 2 %+v", h)
		}
		if rec := r.do(http.MethodGet, "/api/library/history?limit=0"); rec.Code != http.StatusBadRequest {
			t.Errorf("limit 0: %d", rec.Code)
		}
		if n, err := r.m.store.trim(bg, 2, time.Now()); err != nil || n != 1 {
			t.Fatalf("trim %d %v", n, err)
		}
		r.stopJobs()
		if rec := r.post("/api/library/changes/"+itoa(saves[1].ID)+"/undo", nil); rec.Code != http.StatusAccepted {
			t.Fatalf("undo: %d", rec.Code)
		}
		if rec := r.post("/api/library/changes/"+itoa(saves[1].ID)+"/undo", nil); rec.Code != http.StatusConflict {
			t.Errorf("dup undo: %d", rec.Code)
		}
		rec := r.do(http.MethodDelete, "/api/library/history")
		if got := decode[map[string]int64](t, rec); rec.Code != http.StatusOK || got["deleted"] != 1 {
			t.Fatalf("clear: %d %v", rec.Code, got)
		}
		r.getJSON("/api/library/history", &h)
		if len(h.Changes) != 1 || h.Changes[0].ID != saves[1].ID {
			t.Fatalf("after clear %+v", h)
		}

		// Authors preserve creators and run children.
		ra := newRig(t)
		alice, bob := identity.Account(1, "Alice"), identity.Account(2, "Bob")
		ins := func(ctx context.Context, c *changeRow) {
			if err := ra.m.store.db.Write(ctx, func(tx *sqlx.Tx) error { return ra.m.store.insertChange(ctx, tx, c) }); err != nil {
				t.Fatal(err)
			}
		}
		save := changeRow{Kind: KindSave, State: StateQueued, Request: "{}", CreatedAt: db.Now()}
		ins(identity.With(bg, alice), &save)
		undo := changeRow{Kind: KindUndo, Target: &save.ID, State: StateQueued, Request: "{}", CreatedAt: db.Now()}
		ins(identity.With(bg, bob), &undo)
		child := changeRow{Kind: KindUndo, Parent: &undo.ID, State: StateQueued, Request: "{}", CreatedAt: db.Now()}
		ins(bg, &child)
		for _, w := range []struct {
			id int64
			a  identity.Author
		}{{save.ID, alice}, {undo.ID, bob}, {child.ID, bob}} {
			c, _ := ra.m.store.change(bg, ra.m.store.db.R, w.id)
			if c.AuthorID == nil || *c.AuthorID != w.a.ID || c.Author != w.a.Name || ra.m.changeJSON(bg, c).Author != w.a.Name {
				t.Fatalf("author %+v", c)
			}
		}
		unk := changeRow{Kind: KindSave, State: StateQueued, Request: "{}", CreatedAt: db.Now()}
		ins(bg, &unk)
		if ra.m.changeJSON(bg, unk).Author != "Unknown" {
			t.Fatal("unknown author")
		}
	})
}

func TestAlbumHistory(t *testing.T) {
	t.Run("saves pages stale IDs conflicts and deletes", func(t *testing.T) {
		r := newRig(t)
		r.album("Blue", legacy(), legacy())
		r.album("Hejira", legacy())
		r.album("Court", legacy())
		r.walk()
		r.deletes(&fakeNavidrome{markAfter: 1, tracks: 2})
		r.startJobs()
		a, b, quiet := r.albumID("Blue"), r.albumID("Hejira"), r.albumID("Court")

		for _, id := range []int64{quiet, 99999} {
			if h := r.albumHistory(id, ""); h.Changes == nil || len(h.Changes) != 0 || h.Next != nil {
				t.Fatalf("empty %d: %+v", id, h)
			}
		}
		var ids []int64
		for i, v := range []string{"a", "b", "c"} {
			ids = append(ids, r.saved(a, saveBody{Tracks: everyTrack(r.open(a), editJSON{Key: "MOOD", Values: []string{v}})}).ID)
			if i == 1 {
				r.saved(b, saveBody{Tracks: everyTrack(r.open(b), editJSON{Key: "MOOD", Values: []string{v}})})
			}
		}
		if h := r.albumHistory(a, ""); h.Changes[0].Author != "Unknown" || h.Changes[0].Tracks != 2 {
			t.Errorf("row %+v", h.Changes[0])
		}
		for _, bad := range []string{"0", "x", "-1"} {
			if r.do(http.MethodGet, "/api/library/history?album="+bad).Code != http.StatusBadRequest ||
				r.do(http.MethodGet, "/api/library/changes/"+itoa(ids[0])+"?album="+bad).Code != http.StatusBadRequest {
				t.Errorf("bad album %s", bad)
			}
		}
		if len(r.getChangeAlbum(ids[0], b).Files) != 2 {
			t.Error("non-run ignored album param")
		}
		h := r.albumHistory(a, "&limit=2")
		if !slices.Equal(changeIDs(h.Changes), []int64{ids[2], ids[1]}) || h.Next == nil || *h.Next != ids[1] {
			t.Fatalf("page 1 %+v", h)
		}
		h = r.albumHistory(a, "&limit=2&before="+itoa(*h.Next))
		if !slices.Equal(changeIDs(h.Changes), []int64{ids[0]}) || h.Next != nil {
			t.Fatalf("page 2 %+v", h)
		}
		// Stale album IDs still resolve through files.
		_, _ = r.m.store.db.W.Exec(`UPDATE library_changes SET album_id = 424242 WHERE id = ?`, ids[0])
		if !slices.Contains(changeIDs(r.albumHistory(a, "").Changes), ids[0]) {
			t.Fatal("stale album_id lost change")
		}
		// Delete shows in album history with 0 tracks.
		del := r.deleteAlbum(quiet, ConfirmDelete)
		r.drain()
		if dh := r.albumHistory(quiet, ""); !slices.Equal(changeIDs(dh.Changes), []int64{del.ID}) || dh.Changes[0].Tracks != 0 {
			t.Fatalf("delete history %+v", dh)
		}

		// Undone save with conflict stays visible as undone.
		r2 := newRig(t)
		p1 := r2.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
		r2.add("folk/Blue/02.flac", "track.flac", blue("2", nil))
		r2.walk()
		r2.startJobs()
		id2 := r2.albums("").Albums[0].ID
		s2 := r2.saved(id2, saveBody{Tracks: everyTrack(r2.open(id2), editJSON{Field: "title", Values: []string{"Same"}})})
		_ = taglib.WriteTags(p1, map[string][]string{"TITLE": {"Picard's"}}, 0)
		if u := r2.reversed(KindUndo, s2.ID); len(u.Conflicts) != 1 || u.Tracks != 1 {
			t.Fatalf("undo %+v", u)
		}
		if h2 := r2.albumHistory(id2, ""); len(h2.Changes) != 1 || h2.Changes[0].ID != s2.ID || !h2.Changes[0].Undone {
			t.Fatalf("undone history %+v", h2)
		}
	})

	t.Run("run history and stale IDs", func(t *testing.T) {
		r := newRig(t)
		r.album("Blue", legacy(), legacy())
		r.album("Hejira", legacy())
		r.walk()
		r.startJobs()
		a, b := r.albumID("Blue"), r.albumID("Hejira")
		run := r.startRun(every(string(NoReleaseDate)))
		r.drain()
		for _, id := range []int64{a, b} {
			if h := r.albumHistory(id, ""); !slices.Equal(changeIDs(h.Changes), []int64{run.ID}) || h.Changes[0].Tracks != 0 {
				t.Fatalf("album %d: %+v", id, h)
			}
		}
		if len(r.change(run.ID).Files) != 3 || len(r.getChangeAlbum(run.ID, a).Files) != 2 || len(r.getChangeAlbum(run.ID, b).Files) != 1 || len(r.getChangeAlbum(run.ID, 99999).Files) != 0 {
			t.Fatal("run file counts")
		}
		sum := 0
		for _, id := range []int64{a, b} {
			c := r.getChangeAlbum(run.ID, id)
			keys := 0
			for _, f := range c.Files {
				keys += len(f.Keys)
			}
			if keys == 0 || c.Tags != keys || r.albumHistory(id, "").Changes[0].Tags != keys {
				t.Errorf("album %d tags=%d keys=%d", id, c.Tags, keys)
			}
			sum += keys
		}
		if r.change(run.ID).Tags != sum {
			t.Errorf("run tags=%d sum=%d", r.change(run.ID).Tags, sum)
		}
		_, _ = r.m.store.db.W.Exec(`UPDATE library_changes SET album_id = 424242 WHERE id = ? OR parent = ?`, run.ID, run.ID)
		if !slices.Equal(changeIDs(r.albumHistory(b, "").Changes), []int64{run.ID}) || len(r.getChangeAlbum(run.ID, b).Files) != 1 {
			t.Fatal("stale run album IDs")
		}
	})
}

type historyReaderFunc func(context.Context, int64) (int64, error)

func (f historyReaderFunc) CatchUpHistory(ctx context.Context, id int64) (int64, error) {
	return f(ctx, id)
}

var _ libraryport.HistoryReader = historyReaderFunc(nil)

func TestHistoryReaderTrimBoundary(t *testing.T) {
	for _, mode := range []string{"confirmed", "behind", "failure", "timeout", "finishes", "new save", "new undo", "disabled"} {
		t.Run(mode, func(t *testing.T) {
			r := newRig(t)
			exec := func(q string, args ...any) {
				if _, err := r.m.store.db.W.Exec(q, args...); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
			add := func(id int, state string) {
				exec("INSERT INTO library_changes(id,kind,album_id,folder,title,artist,state,created_at,finished_at) VALUES(?,'save',1,'a','a','a',?,?,?)", id, state, now, now)
			}
			add(1, "done")
			if mode == "finishes" {
				add(2, "writing")
				add(3, "done")
			}
			calls := 0
			reader := historyReaderFunc(func(ctx context.Context, through int64) (int64, error) {
				calls++
				if through != 1 {
					t.Fatalf("cutoff %d", through)
				}
				if _, ok := ctx.Deadline(); !ok {
					t.Fatal("no deadline")
				}
				switch mode {
				case "behind":
					return 0, nil
				case "failure":
					return 1, errors.New("reader failed")
				case "timeout":
					return 0, context.DeadlineExceeded
				case "finishes":
					exec("UPDATE library_changes SET state='done' WHERE id=2")
				case "new save":
					add(2, "done")
				case "new undo":
					exec("INSERT INTO library_changes(id,kind,target,album_id,folder,title,artist,state,created_at) VALUES(2,'undo',1,1,'a','a','a','done',?)", now)
				}
				return through, nil
			})
			if mode != "disabled" {
				r.m.store.historyReader = reader
			}
			n, err := r.m.store.trim(bg, 0, time.Now())
			failed := mode == "failure" || mode == "timeout"
			wantDel := int64(1)
			if failed || mode == "behind" || mode == "new undo" {
				wantDel = 0
			}
			if (err != nil) != failed || n != wantDel || (mode == "disabled" && calls != 0) {
				t.Fatalf("trim n=%d err=%v calls=%d", n, err, calls)
			}
			if mode == "finishes" || mode == "new save" {
				wantN := 1
				if mode == "finishes" {
					wantN = 2
				}
				if page, err := r.m.Port().SaveHistory(bg, 1, 50); err != nil || len(page.Changes) != wantN {
					t.Fatalf("unread %+v %v", page, err)
				}
			}
			if mode == "new undo" {
				var cnt int
				if err := r.m.store.db.R.Get(&cnt, "SELECT count(*) FROM library_changes"); err != nil || cnt != 2 {
					t.Fatalf("cascade removed undo: %d %v", cnt, err)
				}
			}
		})
	}
}

func TestDeleteAlbums(t *testing.T) {
	t.Run("removes folder and talks to navidrome", func(t *testing.T) {
		r := newRig(t)
		r.album("Blue", nil, nil)
		r.add("folk/Blue/CD 2/1.flac", "track.flac", map[string][]string{"ALBUM": {"Blue"}, "ALBUMARTIST": {"Joni Mitchell"}, "ARTIST": {"Joni Mitchell"}, "TITLE": {"Track"}, "TRACKNUMBER": {"1"}, "DISCNUMBER": {"2"}})
		r.write("folk/Blue/cover.jpg", []byte("jpeg"))
		r.write("folk/Blue/shelf.txt", []byte("provenance"))
		r.album("Hejira", nil)
		r.walk()
		nav := &fakeNavidrome{markAfter: 2, tracks: 3}
		fg := r.deletes(nav)
		id := r.albumID("Blue")

		rec := r.post("/api/library/albums/"+itoa(id)+"/delete", map[string]any{})
		got := decode[refusal](t, rec)
		if rec.Code != http.StatusConflict || got.Reason != "confirm" || len(got.Confirm) != 1 || got.Confirm[0].Kind != ConfirmDelete || !strings.Contains(got.Confirm[0].Message, "5 files") || !onDisk(filepath.Join(r.root, "folk/Blue")) {
			t.Fatalf("no confirm: %d %+v", rec.Code, got)
		}
		c := r.deleteAlbum(id, ConfirmDelete)
		if c.Kind != KindDelete || c.State != StateQueued || c.Deleted == nil || c.Deleted.Files != 5 || c.Deleted.Navidrome != NavidromeWaiting {
			t.Fatalf("queued %+v %+v", c, c.Deleted)
		}
		r.startJobs()
		r.drain()
		if onDisk(filepath.Join(r.root, "folk/Blue")) || !onDisk(filepath.Join(r.root, "folk/Hejira/1.flac")) {
			t.Fatal("wrong folders removed")
		}
		if c = r.change(c.ID); c.State != StateDone || c.Deleted.Navidrome != NavidromeRemoved || c.Deleted.NavidromeTracks != 3 || c.Deleted.Forgot != 1 ||
			nav.scans != 1 || nav.looks != 2 || nav.folders[0] != "folk/Blue" || !slices.Equal(fg.folders, []string{"folk/Blue"}) {
			t.Fatalf("done %+v %+v", c, c.Deleted)
		}
		r.walk()
		if len(r.albums("").Albums) != 1 || len(r.historyRows()) != 1 || r.historyRows()[0].Deleted == nil {
			t.Fatal("post-delete index/history")
		}
		for _, path := range []string{"/api/library/changes/" + itoa(c.ID) + "/undo", "/api/library/changes/" + itoa(c.ID) + "/redo"} {
			if r.post(path, map[string]any{}).Code != http.StatusNotFound {
				t.Errorf("%s accepted", path)
			}
		}
		if r.post("/api/library/albums/"+itoa(id)+"/delete", map[string]any{"confirm": []string{ConfirmDelete}}).Code != http.StatusNotFound {
			t.Error("deleted album accepted again")
		}
	})

	t.Run("shared folder, refusals, navidrome outcomes, cut off", func(t *testing.T) {
		r := newRig(t)
		tags := func(alb string) map[string][]string {
			return map[string][]string{"ALBUM": {alb}, "ALBUMARTIST": {"Joni Mitchell"}, "ARTIST": {"Joni Mitchell"}, "TITLE": {"T"}, "TRACKNUMBER": {"1"}}
		}
		r.add("folk/Joni/1.flac", "track.flac", tags("Singles"))
		r.add("folk/Joni/2.flac", "track.flac", tags("Other Singles"))
		r.add("folk/Joni/Blue/1.flac", "track.flac", tags("Blue"))
		r.add("folk/Joni Two/1.flac", "track.flac", tags("Beside"))
		r.walk()
		r.deletes(nil)
		id := r.albumID("Singles")
		rec := r.post("/api/library/albums/"+itoa(id)+"/delete", map[string]any{"confirm": []string{ConfirmDelete}})
		got := decode[refusal](t, rec)
		if rec.Code != http.StatusConflict || len(got.Confirm) != 1 || got.Confirm[0].Kind != ConfirmSharedFolder ||
			!strings.Contains(got.Confirm[0].Message, "2 other albums") || !strings.Contains(got.Confirm[0].Message, "Other Singles by Joni Mitchell") ||
			!strings.Contains(got.Confirm[0].Message, "Blue") || strings.Contains(got.Confirm[0].Message, "Beside") {
			t.Fatalf("shared confirm %d %+v", rec.Code, got)
		}
		c := r.deleteAlbum(id, ConfirmDelete, ConfirmSharedFolder)
		r.startJobs()
		r.drain()
		if len(c.Deleted.Albums) != 2 || onDisk(filepath.Join(r.root, "folk/Joni")) || !onDisk(filepath.Join(r.root, "folk/Joni Two/1.flac")) || r.change(c.ID).Deleted.Navidrome != NavidromeOff {
			t.Fatal("shared delete failed")
		}

		// Refusals + folder gone while queued.
		r2 := newRig(t)
		r2.album("Blue", nil)
		r2.add("Loose/1.flac", "track.flac", map[string][]string{"ALBUM": {"Loose"}, "ARTIST": {"A"}, "TITLE": {"T"}, "TRACKNUMBER": {"1"}})
		r2.walk()
		r2.deletes(nil)
		try := func(id int64, confirm ...string) (int, refusal) {
			rec := r2.post("/api/library/albums/"+itoa(id)+"/delete", map[string]any{"confirm": confirm})
			return rec.Code, decode[refusal](t, rec)
		}
		if code, _ := try(9999, ConfirmDelete); code != http.StatusNotFound {
			t.Errorf("unknown: %d", code)
		}
		if code, f := try(r2.albumID("Loose"), ConfirmDelete); code != http.StatusUnprocessableEntity || f.Reason != ReasonRefused {
			t.Errorf("top folder: %d %+v", code, f)
		}
		r2.m.SetBusy(func(dir string) bool { return strings.HasSuffix(dir, "Blue") })
		if code, f := try(r2.albumID("Blue"), ConfirmDelete); code != http.StatusConflict || f.Reason != ReasonBusy {
			t.Errorf("busy: %d %+v", code, f)
		}
		r2.m.SetBusy(nil)
		if os.Getuid() != 0 {
			for _, d := range []string{filepath.Join(r2.root, "folk/Blue"), filepath.Join(r2.root, "folk")} {
				_ = os.Chmod(d, 0o555)
				if code, f := try(r2.albumID("Blue"), ConfirmDelete); code != http.StatusConflict || f.Reason != ReasonLocked {
					t.Errorf("locked %s: %d %+v", d, code, f)
				}
				_ = os.Chmod(d, 0o755)
			}
		}
		c2 := r2.deleteAlbum(r2.albumID("Blue"), ConfirmDelete)
		if code, _ := try(r2.albumID("Blue"), ConfirmDelete); code != http.StatusConflict {
			t.Errorf("dup delete: %d", code)
		}
		nav2 := &fakeNavidrome{tracks: 1}
		fg2 := r2.deletes(nav2)
		_ = os.RemoveAll(filepath.Join(r2.root, "folk/Blue"))
		r2.startJobs()
		r2.drain()
		if c2 = r2.change(c2.ID); c2.State != StateFailed || c2.Reason != ReasonConflict || c2.Deleted.Navidrome != "" || nav2.scans+nav2.looks != 0 || len(fg2.folders) != 0 {
			t.Fatalf("gone folder: %+v", c2)
		}

		// Navidrome outcomes.
		for _, tc := range []struct {
			nav  *fakeNavidrome
			want string
		}{
			{&fakeNavidrome{purges: true}, NavidromePurges},
			{&fakeNavidrome{markAfter: 1000}, NavidromeNone},
			{&fakeNavidrome{err: errors.New("no answer")}, NavidromeFailed},
		} {
			rn := newRig(t)
			rn.album("Blue", nil)
			rn.walk()
			rn.deletes(tc.nav)
			cn := rn.deleteAlbum(rn.albumID("Blue"), ConfirmDelete)
			rn.startJobs()
			rn.drain()
			if got := rn.change(cn.ID); got.State != StateDone || got.Deleted.Navidrome != tc.want || (tc.want != NavidromePurges && tc.nav.looks != deleteTries) {
				t.Fatalf("outcome %s: %+v looks=%d", tc.want, got, tc.nav.looks)
			}
		}

		// Cut-off delete resumes.
		rc := newRig(t)
		rc.album("Blue", nil, nil)
		rc.walk()
		rc.deletes(nil)
		cc := rc.deleteAlbum(rc.albumID("Blue"), ConfirmDelete)
		_, _ = rc.m.store.db.W.Exec(`UPDATE library_changes SET state = ? WHERE id = ?`, StateWriting, cc.ID)
		_ = os.Remove(filepath.Join(rc.root, "folk/Blue/1.flac"))
		if err := rc.m.reconcileAll(bg); err != nil || rc.change(cc.ID).State != StateWriting {
			t.Fatalf("settled delete: %v", err)
		}
		rc.startJobs()
		rc.drain()
		if got := rc.change(cc.ID); got.State != StateDone || onDisk(filepath.Join(rc.root, "folk/Blue")) {
			t.Errorf("resumed delete: %+v", got)
		}
	})
}
