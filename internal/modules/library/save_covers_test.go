package library

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/libraryport"
	"github.com/tikhonp/shelf/internal/modules/library/tagio"
	"github.com/tikhonp/shelf/internal/platform/db"
	"github.com/tikhonp/shelf/internal/platform/jobs"
	"github.com/tikhonp/shelf/internal/platform/testwait"
	"github.com/tikhonp/shelf/internal/platform/web"
	"go.senan.xyz/taglib"
)

func (r *rig) startJobs() {
	r.t.Helper()
	ctx, cancel := context.WithCancel(bg)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := r.sys.Start(ctx); err != nil {
			r.t.Errorf("jobs: %v", err)
		}
	}()
	var once sync.Once
	r.stopJobs = func() { once.Do(func() { cancel(); <-done }) }
	r.t.Cleanup(r.stopJobs)
}

func (r *rig) drain() {
	r.t.Helper()
	deadline := testwait.Deadline(30 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		if err := r.m.store.db.R.Get(&n, `SELECT count(*) FROM jobs WHERE state IN ('queued', 'running', 'interrupted')`); err != nil {
			r.t.Fatal(err)
		}
		if n == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	var left []struct {
		ID               int64  `db:"id"`
		Type, State, Err string `db:"error"`
	}
	_ = r.m.store.db.R.Select(&left, `SELECT id, type, state, coalesce(error, '') AS error FROM jobs WHERE state IN ('queued', 'running', 'interrupted')`)
	r.t.Fatalf("jobs did not end: %+v", left)
}

func (r *rig) post(path string, body any) *httptest.ResponseRecorder {
	r.t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		r.t.Fatal(err)
	}
	return r.raw(http.MethodPost, path, b)
}

func (r *rig) raw(method, path string, body []byte) *httptest.ResponseRecorder {
	e := echo.New()
	e.HTTPErrorHandler = web.ErrorHandler
	r.m.Routes(e.Group("/api"))
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(method, path, bytes.NewReader(body)))
	return rec
}

func (r *rig) open(id int64) detailJSON {
	r.t.Helper()
	var d detailJSON
	r.getJSON("/api/library/albums/"+itoa(id), &d)
	return d
}

func everyTrack(d detailJSON, edits ...editJSON) []trackEdits {
	out := make([]trackEdits, len(d.Tracks))
	for i, tr := range d.Tracks {
		out[i] = trackEdits{ID: tr.ID, Revision: tr.Revision, Edits: edits}
	}
	return out
}

func (r *rig) change(id int64) changeJSON {
	r.t.Helper()
	var c changeJSON
	r.getJSON("/api/library/changes/"+itoa(id), &c)
	return c
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("%d %s: %v", rec.Code, rec.Body, err)
	}
	return v
}

func tagsOf(t *testing.T, path string) map[string][]string {
	t.Helper()
	tags, err := taglib.ReadTags(path)
	if err != nil {
		t.Fatal(err)
	}
	return tags
}

func testImage(w, h int) image.Image {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	pix := img.Pix
	for y := range h {
		row := y * img.Stride
		for x := range w {
			o := row + x*4
			pix[o], pix[o+1], pix[o+2], pix[o+3] = uint8(x), uint8(y), 128, 255
		}
	}
	return img
}

func jpegOf(t testing.TB, w, h int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, testImage(w, h), nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func pngOf(t testing.TB, w, h int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, testImage(w, h)); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func size(t *testing.T, b []byte) (int, int) {
	t.Helper()
	cfg, _, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return cfg.Width, cfg.Height
}

func (r *rig) upload(b []byte) imageInfo {
	r.t.Helper()
	rec := r.raw(http.MethodPost, "/api/library/covers", b)
	if rec.Code != http.StatusCreated {
		r.t.Fatalf("upload: %d %s", rec.Code, rec.Body)
	}
	return decode[imageInfo](r.t, rec)
}

func front(t *testing.T, p string) []byte {
	t.Helper()
	b, err := tagio.FrontCover(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func embedCover(t *testing.T, p string, b []byte) {
	t.Helper()
	if err := taglib.WriteImageOptions(p, b, 0, "Front Cover", "", "image/jpeg"); err != nil {
		t.Fatal(err)
	}
}

func (r *rig) shown(id int64) []byte {
	r.t.Helper()
	rec := r.do(http.MethodGet, "/api/library/albums/"+itoa(id)+"/cover")
	if rec.Code != http.StatusOK {
		return nil
	}
	return rec.Body.Bytes()
}

func exists(t *testing.T, r *rig, rel string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(r.root, filepath.FromSlash(rel)))
	return err == nil
}

func (r *rig) writing(files ...changeFile) int64 {
	r.t.Helper()
	var id int64
	err := r.m.store.db.Write(bg, func(tx *sqlx.Tx) error {
		c := changeRow{Kind: KindSave, Folder: "folk/Blue", Title: "Blue", Artist: "Joni Mitchell", State: StateWriting, CreatedAt: db.At(time.Now())}
		if err := r.m.store.insertChange(bg, tx, &c); err != nil {
			return err
		}
		id = c.ID
		for _, f := range files {
			before, _ := json.Marshal(f.Before)
			after, _ := json.Marshal(f.After)
			if _, err := tx.Exec(`INSERT INTO library_change_files (change_id, path, before, after) VALUES (?, ?, ?, ?)`, id, f.Path, string(before), string(after)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return id
}

func jobsRequest(change int64) jobs.Request {
	return jobs.Request{Type: WriteJob, Payload: writePayload{Change: change}, CreatedBy: "test"}
}

func TestSaveWritesRefusalsAndConfirmations(t *testing.T) {
	t.Run("writes album and follows new ID", func(t *testing.T) {
		r := newRig(t)
		p1 := r.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
		p2 := r.add("folk/Blue/02.flac", "track.flac", blue("2", nil))
		r.walk()
		var scans atomic.Int32
		r.m.SetScanner(func(context.Context) error { scans.Add(1); return nil })
		events, stop := r.hub.Subscribe(ChangeTopic)
		defer stop()
		old := r.albums("").Albums[0]
		d := r.open(old.ID)

		rec := r.post("/api/library/albums/"+itoa(old.ID)+"/save", saveBody{Tracks: everyTrack(d,
			editJSON{Field: "album", Values: []string{"Blue (Remastered)"}},
			editJSON{Field: "albumartist", Values: []string{"Joni Mitchell"}},
			editJSON{Key: "MOOD", Values: []string{"calm"}})})
		if rec.Code != http.StatusAccepted {
			t.Fatalf("save: %d %s", rec.Code, rec.Body)
		}
		c := decode[changeJSON](t, rec)
		if c.State != StateQueued || c.Kind != KindSave || c.Title != "Blue" || c.JobID == nil {
			t.Fatalf("queued %+v", c)
		}
		r.startJobs()
		r.drain()
		for _, p := range []string{p1, p2} {
			tags := tagsOf(t, p)
			if !slices.Equal(tags["ALBUM"], []string{"Blue (Remastered)"}) || !slices.Equal(tags["MOOD"], []string{"calm"}) || !slices.Equal(tags["ALBUMARTIST"], []string{"Joni Mitchell"}) {
				t.Errorf("%s: %v", p, tags)
			}
		}
		c = r.change(c.ID)
		if c.State != StateDone || c.Error != "" || c.FinishedAt == nil || c.Tags != 4 || len(c.Files) != 2 ||
			!c.Files[1].Written || c.Files[1].Path != "folk/Blue/02.flac" || c.Files[1].TrackID != d.Tracks[1].ID ||
			len(c.Files[1].Keys) != 2 || c.Files[1].Keys[0].Key != "ALBUM" || scans.Load() != 1 {
			t.Fatalf("done %+v", c)
		}
		select {
		case <-r.m.kick:
		default:
			t.Error("no walk kicked")
		}
		var states []string
		for len(events) > 0 {
			states = append(states, (<-events).Data.(changeJSON).State)
		}
		if !slices.Equal(states, []string{StateQueued, StateDone}) {
			t.Errorf("events %q", states)
		}
		r.walk()
		now := r.albums("").Albums
		if len(now) != 1 || now[0].ID == old.ID || now[0].Title != "Blue (Remastered)" || r.change(c.ID).AlbumID != now[0].ID {
			t.Fatalf("post-rename albums %+v", now)
		}
		r.saved(now[0].ID, saveBody{Tracks: everyTrack(r.open(now[0].ID), editJSON{Key: "MOOD"})})
		if _, ok := tagsOf(t, p1)["MOOD"]; ok {
			t.Error("MOOD stayed")
		}
	})

	t.Run("refusals, WMA multi-value, conflict before job", func(t *testing.T) {
		r := newRig(t)
		r.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
		r.add("folk/Blue/02.flac", "track.flac", blue("2", nil))
		r.add("folk/Court/01.flac", "track.flac", blue("1", map[string][]string{"ALBUM": {"Court and Spark"}}))
		r.walk()
		blueID, courtID := r.albumID("Blue"), r.albumID("Court and Spark")
		d := r.open(blueID)
		other := r.open(courtID).Tracks[0]
		save := "/api/library/albums/" + itoa(blueID) + "/save"
		title := editJSON{Field: "title", Values: []string{"New"}}
		stale := d.Tracks[0]
		stale.Revision = "0-0-0"

		for name, tc := range map[string]struct {
			path   string
			body   any
			code   int
			reason string
			track  int64
			field  string
		}{
			"no body":        {save, "x", http.StatusBadRequest, "", 0, ""},
			"no tracks":      {save, saveBody{}, http.StatusBadRequest, "", 0, ""},
			"no album":       {"/api/library/albums/999/save", saveBody{Tracks: everyTrack(d, title)}, http.StatusNotFound, "", 0, ""},
			"another album":  {save, saveBody{Tracks: []trackEdits{{ID: other.ID, Revision: other.Revision, Edits: []editJSON{title}}}}, http.StatusUnprocessableEntity, "", 0, ""},
			"conflict":       {save, saveBody{Tracks: []trackEdits{{ID: stale.ID, Revision: stale.Revision, Edits: []editJSON{title}}}}, http.StatusConflict, ReasonConflict, stale.ID, ""},
			"unknown field":  {save, saveBody{Tracks: everyTrack(d, editJSON{Field: "nope", Values: []string{"x"}})}, http.StatusUnprocessableEntity, ReasonRefused, d.Tracks[0].ID, "nope"},
			"nothing to do":  {save, saveBody{Tracks: everyTrack(d, editJSON{Field: "album", Values: []string{"Blue"}})}, http.StatusUnprocessableEntity, ReasonRefused, 0, ""},
			"too many edits": {save, saveBody{Tracks: everyTrack(d, slices.Repeat([]editJSON{title}, maxEdits/len(d.Tracks)+1)...)}, http.StatusBadRequest, "", 0, ""},
		} {
			rec := r.post(tc.path, tc.body)
			if rec.Code != tc.code {
				t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
				continue
			}
			if tc.reason != "" {
				if f := decode[refusal](t, rec); f.Reason != tc.reason || f.Track != tc.track || f.Field != tc.field || f.Error == "" || strings.Contains(f.Error, r.root) {
					t.Errorf("%s: %+v", name, f)
				}
			}
		}
		r.m.SetBusy(func(dir string) bool { return strings.HasSuffix(dir, "Blue") })
		if f := decode[refusal](t, r.post(save, saveBody{Tracks: everyTrack(d, title)})); f.Reason != ReasonBusy {
			t.Errorf("busy: %+v", f)
		}
		r.m.SetBusy(nil)
		if os.Getuid() != 0 {
			dir := filepath.Join(r.root, "folk", "Blue")
			_ = os.Chmod(dir, 0o555)
			t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
			if f := decode[refusal](t, r.post(save, saveBody{Tracks: everyTrack(d, title)})); f.Reason != ReasonLocked {
				t.Errorf("locked: %+v", f)
			}
		}
		var n int
		if _ = r.m.store.db.R.Get(&n, `SELECT count(*) FROM library_changes`); n != 0 {
			t.Errorf("%d changes stored", n)
		}

		// WMA multi-value refusal.
		rw := newRig(t)
		rw.add("folk/Blue/01.wma", "track.wma", blue("1", nil))
		rw.walk()
		wid := rw.albums("").Albums[0].ID
		wd := rw.open(wid)
		rec := rw.post("/api/library/albums/"+itoa(wid)+"/save", saveBody{Tracks: everyTrack(wd, editJSON{Field: "artists", Values: []string{"Joni Mitchell", "David Crosby"}})})
		if f := decode[refusal](t, rec); rec.Code != http.StatusUnprocessableEntity || f.Reason != ReasonRefused || f.Field != "artists" || f.Track != wd.Tracks[0].ID || !strings.Contains(f.Error, "WMA files keep one value per tag") {
			t.Errorf("WMA: %d %+v", rec.Code, f)
		}

		// File modified before job runs.
		rc := newRig(t)
		p := rc.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
		rc.walk()
		cid := rc.albums("").Albums[0].ID
		rec = rc.post("/api/library/albums/"+itoa(cid)+"/save", saveBody{Tracks: everyTrack(rc.open(cid), editJSON{Field: "title", Values: []string{"Mine"}})})
		ch := decode[changeJSON](t, rec)
		_ = taglib.WriteTags(p, map[string][]string{"TITLE": {"Picard's"}}, 0)
		rc.startJobs()
		rc.drain()
		if ch = rc.change(ch.ID); ch.State != StateFailed || ch.Reason != ReasonConflict || !strings.HasPrefix(ch.Error, "folk/Blue/01.flac: ") || len(ch.Files) != 0 || !slices.Equal(tagsOf(t, p)["TITLE"], []string{"Picard's"}) {
			t.Fatalf("conflict before job: %+v", ch)
		}
	})

	t.Run("confirmations and albumartists split", func(t *testing.T) {
		r := newRig(t)
		r.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
		r.add("folk/Blue/02.flac", "track.flac", blue("2", nil))
		r.add("folk/Court/01.flac", "track.flac", blue("1", map[string][]string{"ALBUM": {"Court and Spark"}}))
		r.walk()
		blueID := r.albumID("Blue")
		d := r.open(blueID)
		save := "/api/library/albums/" + itoa(blueID) + "/save"
		asks := func(name string, body saveBody, want ...string) {
			rec := r.post(save, body)
			if want == nil {
				if rec.Code != http.StatusAccepted {
					t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
				}
				return
			}
			f := decode[refusal](t, rec)
			var ks []string
			for _, w := range f.Confirm {
				ks = append(ks, w.Kind)
				if w.Message == "" {
					t.Errorf("%s: %s empty message", name, w.Kind)
				}
			}
			if rec.Code != http.StatusConflict || f.Reason != "confirm" || !slices.Equal(ks, want) {
				t.Errorf("%s: %d %+v", name, rec.Code, f)
			}
		}
		one := func(edits ...editJSON) []trackEdits {
			return []trackEdits{{ID: d.Tracks[0].ID, Revision: d.Tracks[0].Revision, Edits: edits}}
		}
		alb := func(v string) editJSON { return editJSON{Field: "album", Values: []string{v}} }
		asks("one track renamed", saveBody{Tracks: one(alb("Blue Too"))}, ConfirmSplit)
		asks("one track merged", saveBody{Tracks: one(alb("Court and Spark"))}, ConfirmSplit, ConfirmMerge)
		asks("all tracks merged", saveBody{Tracks: everyTrack(d, alb("Court and Spark"))}, ConfirmMerge)
		asks("album artist renamed", saveBody{Tracks: everyTrack(d, editJSON{Field: "albumartist", Values: []string{"Joni"}})})
		asks("album artists renamed", saveBody{Tracks: everyTrack(d, editJSON{Field: "albumartists", Values: []string{"Joni"}})}, ConfirmArtist)
		asks("partial confirm", saveBody{Tracks: one(alb("Court and Spark")), Confirm: []string{ConfirmSplit}}, ConfirmMerge)
		asks("whole album renamed", saveBody{Tracks: everyTrack(d, alb("Blue (Remastered)"))})
		asks("confirmed", saveBody{Tracks: one(alb("Blue Too")), Confirm: []string{ConfirmSplit}})

		// AlbumArtists matching split asks nothing.
		r2 := newRig(t)
		duo := map[string][]string{"ALBUMARTIST": {"Joni Mitchell; David Crosby"}, "ALBUMARTISTS": nil}
		r2.add("folk/Blue/01.flac", "track.flac", blue("1", duo))
		r2.add("folk/Blue/02.flac", "track.flac", blue("2", duo))
		r2.walk()
		id2 := r2.albums("").Albums[0].ID
		d2 := r2.open(id2)
		s2 := "/api/library/albums/" + itoa(id2) + "/save"
		if rec := r2.post(s2, saveBody{Tracks: everyTrack(d2, editJSON{Field: "albumartists", Values: []string{"Joni Mitchell", "David Crosby"}})}); rec.Code != http.StatusAccepted {
			t.Errorf("matching split: %d %s", rec.Code, rec.Body)
		}
		if f := decode[refusal](t, r2.post(s2, saveBody{Tracks: everyTrack(d2, editJSON{Field: "albumartists", Values: []string{"Joni Mitchell"}})})); f.Reason != "confirm" || len(f.Confirm) != 1 || f.Confirm[0].Kind != ConfirmArtist {
			t.Errorf("different artists: %+v", f)
		}
	})

	t.Run("interrupted settling and probe", func(t *testing.T) {
		r := newRig(t)
		p1 := r.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
		r.add("folk/Blue/02.flac", "track.flac", blue("2", nil))
		now := func(p string) map[string][]string { return tagsOf(t, filepath.Join(r.root, p)) }
		moved := now("folk/Blue/01.flac")
		moved["TITLE"] = []string{"Old"}
		partial := r.writing(
			changeFile{Path: "folk/Blue/01.flac", Before: moved, After: now("folk/Blue/01.flac")},
			changeFile{Path: "folk/Blue/02.flac", Before: now("folk/Blue/02.flac"), After: map[string][]string{"TITLE": {"New"}}})
		none := r.writing(changeFile{Path: "folk/Blue/02.flac", Before: now("folk/Blue/02.flac"), After: map[string][]string{"TITLE": {"New"}}})
		all := r.writing(changeFile{Path: "folk/Blue/01.flac", Before: moved, After: now("folk/Blue/01.flac")})
		if err := r.m.reconcileAll(bg); err != nil {
			t.Fatal(err)
		}
		for id, want := range map[int64]string{partial: StatePartial, none: StateFailed, all: StateDone} {
			if c := r.change(id); c.State != want || c.Reason != ReasonInterrupted || c.FinishedAt == nil {
				t.Errorf("change %d: %+v", id, c)
			}
		}
		c := r.change(partial)
		rev, _ := tagio.Read(p1)
		var stored string
		_ = r.m.store.db.R.Get(&stored, `SELECT revision FROM library_change_files WHERE change_id = ? AND path = ?`, partial, "folk/Blue/01.flac")
		if !c.Files[0].Written || c.Files[1].Written || stored != rev.Revision() {
			t.Errorf("partial %+v rev=%q", c.Files, stored)
		}

		job := r.writing(changeFile{Path: "folk/Blue/01.flac", Before: moved, After: now("folk/Blue/01.flac")})
		_ = r.m.store.db.Write(bg, func(tx *sqlx.Tx) error {
			e, err := r.sys.Enqueue(bg, tx, jobsRequest(job))
			if err != nil {
				return err
			}
			_, err = tx.Exec(`UPDATE library_changes SET job_id = ? WHERE id = ?`, e.ID, job)
			return err
		})
		r.startJobs()
		r.drain()
		if c := r.change(job); c.State != StateDone || c.Reason != ReasonInterrupted {
			t.Errorf("resumed: %+v", c)
		}
		before := r.change(all)
		_ = r.m.reconcile(bg, changeRow{ID: all})
		if *r.change(all).FinishedAt != *before.FinishedAt {
			t.Error("settled twice")
		}

		// Probe and locked files.
		rp := newRig(t)
		rp.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
		rp.add("jazz/Kind of Blue/01.flac", "track.flac", blue("1", nil))
		rp.write(".hidden/x", nil)
		readOnly := os.Getuid() != 0
		if readOnly {
			jazz := filepath.Join(rp.root, "jazz")
			_ = os.Chmod(jazz, 0o555)
			t.Cleanup(func() { _ = os.Chmod(jazz, 0o755) })
		}
		rp.m.ix.probe()
		st := rp.m.ix.status()
		if len(st.Folders) != 2 || st.Folders[0] != (FolderState{Name: "folk", Writable: true}) || st.Folders[1].Name != "jazz" ||
			st.Folders[1].Writable == readOnly || (st.Folders[1].Error == "") == readOnly || strings.Contains(st.Folders[1].Error, rp.root) {
			t.Fatalf("folders %+v", st.Folders)
		}
		if entries, _ := os.ReadDir(filepath.Join(rp.root, "folk")); len(entries) != 1 {
			t.Errorf("probe left %v", entries)
		}
		rp.m.ix.uid++
		if st = rp.walk(); st.Locked != 2 || st.Folders[0].Locked != 1 || st.Folders[1].Locked != 1 {
			t.Errorf("locked %+v", st)
		}
	})
}

func TestCoversAndUploads(t *testing.T) {
	t.Run("uploads and embedded sizing", func(t *testing.T) {
		r := newRig(t)
		big := jpegOf(t, 1040, 780)
		info := r.upload(big)
		if info.MIME != "image/jpeg" || info.Width != 1040 || info.Height != 780 || info.Size != len(big) || info.ID != hashOf(big) {
			t.Fatalf("info %+v", info)
		}
		if rec := r.do(http.MethodGet, "/api/library/covers/"+info.ID); rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), big) || rec.Header().Get("Content-Type") != "image/jpeg" {
			t.Fatalf("get: %d", rec.Code)
		}
		for name, b := range map[string][]byte{"text": []byte("hello"), "half JPEG": big[:200], "GIF": []byte("GIF89a....")} {
			if rec := r.raw(http.MethodPost, "/api/library/covers", b); rec.Code != http.StatusUnprocessableEntity {
				t.Errorf("%s: %d", name, rec.Code)
			}
		}
		for _, id := range []string{"x", "../shelf.db", hashOf([]byte("none"))} {
			if rec := r.do(http.MethodGet, "/api/library/covers/"+id); rec.Code != http.StatusNotFound {
				t.Errorf("%s: %d", id, rec.Code)
			}
		}
		for _, tc := range []struct {
			in   []byte
			w, h int
			mime string
			kept bool
		}{
			{big, 1000, 750, "image/jpeg", false},
			{pngOf(t, 440, 1100), 400, 1000, "image/png", false},
			{jpegOf(t, 1000, 1000), 1000, 1000, "image/jpeg", true},
		} {
			out, err := embedded(tc.in)
			if err != nil {
				t.Fatal(err)
			}
			if w, h := size(t, out); w != tc.w || h != tc.h || http.DetectContentType(out) != tc.mime || tc.kept != bytes.Equal(out, tc.in) {
				t.Errorf("%dx%d %s, want %dx%d %s", w, h, http.DetectContentType(out), tc.w, tc.h, tc.mime)
			}
		}
	})

	t.Run("save cover, undo, redo, every track, delete", func(t *testing.T) {
		r := newRig(t)
		p1 := r.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
		p2 := r.add("folk/Blue/02.flac", "track.flac", blue("2", nil))
		old, oldPNG := jpegOf(t, 50, 50), pngOf(t, 40, 40)
		embedCover(t, p1, old)
		r.write("folk/Blue/cover.png", oldPNG)
		r.walk()
		r.startJobs()
		id := r.albums("").Albums[0].ID
		up := jpegOf(t, 1040, 780)
		info := r.upload(up)

		s := r.saved(id, saveBody{Tracks: everyTrack(r.open(id)), Cover: &coverEdit{Upload: info.ID}})
		if s.State != StateDone || s.Tags != 0 || !s.Cover || front(t, p2) != nil {
			t.Fatalf("save %+v", s)
		}
		if w, h := size(t, front(t, p1)); w != 1000 || h != 750 {
			t.Errorf("embedded %dx%d", w, h)
		}
		if b, err := os.ReadFile(filepath.Join(r.root, "folk/Blue/cover.jpg")); err != nil || !bytes.Equal(b, up) || exists(t, r, "folk/Blue/cover.png") {
			t.Errorf("folder covers: %v", err)
		}
		if fi, err := os.Stat(filepath.Join(r.root, "folk/Blue/cover.jpg")); err != nil || fi.Mode().Perm() != 0o644 {
			t.Errorf("mode %v", fi)
		}
		kinds := map[string]string{}
		for _, f := range s.Files {
			kinds[f.Path] = f.Kind + " " + f.CoverBefore[:min(8, len(f.CoverBefore))] + ">" + f.CoverAfter[:min(8, len(f.CoverAfter))]
			if !f.Written {
				t.Errorf("%s not written", f.Path)
			}
		}
		if len(kinds) != 3 || kinds["folk/Blue/01.flac"] != "audio "+hashOf(old)[:8]+">"+s.Files[0].CoverAfter[:8] ||
			kinds["folk/Blue/cover.jpg"] != "cover >"+info.ID[:8] || kinds["folk/Blue/cover.png"] != "cover "+hashOf(oldPNG)[:8]+">" {
			t.Errorf("files %v", kinds)
		}
		if !bytes.Equal(r.shown(id), up) {
			t.Error("album cover mismatch")
		}

		if u := r.reversed(KindUndo, s.ID); u.State != StateDone || len(u.Conflicts) != 0 || !bytes.Equal(front(t, p1), old) || !bytes.Equal(r.shown(id), oldPNG) || exists(t, r, "folk/Blue/cover.jpg") {
			t.Fatalf("undo %+v", u)
		}
		r.reversed(KindRedo, s.ID)
		if w, _ := size(t, front(t, p1)); w != 1000 {
			t.Error("redo failed")
		}

		r.walk()
		id = r.albums("").Albums[0].ID
		small := r.upload(jpegOf(t, 120, 120))
		r.saved(id, saveBody{Tracks: everyTrack(r.open(id)), Cover: &coverEdit{Upload: small.ID, EveryTrack: true}})
		if front(t, p2) == nil || !bytes.Equal(front(t, p2), front(t, p1)) {
			t.Error("EveryTrack missed track 2")
		}
		r.walk()
		id = r.albums("").Albums[0].ID
		if d := r.saved(id, saveBody{Tracks: everyTrack(r.open(id)), Cover: &coverEdit{Delete: true}}); d.State != StateDone || front(t, p1) != nil || front(t, p2) != nil || r.m.folderCovers("folk/Blue") != nil || r.shown(id) != nil {
			t.Fatalf("delete cover %+v", d)
		}
	})

	t.Run("description, folder-only, staged edits, refusals, unreadable folder", func(t *testing.T) {
		// Description preserved across replace/delete/undo/redo.
		r := newRig(t)
		p := r.add("electronic/Kraftwerk/01.flac", "track.flac", blue("1", nil))
		old := pngOf(t, 50, 50)
		_ = taglib.WriteImageOptions(p, old, 0, "Front Cover", "Cover", "image/png")
		r.walk()
		r.startJobs()
		tagHash := func() string { f, _ := tagio.Read(p); rev := f.Revision(); return rev[strings.LastIndex(rev, "-")+1:] }
		desc := func() string { _, pic, _ := tagio.FrontPicture(p); return pic.Description }
		was := tagHash()
		id := r.albums("").Albums[0].ID
		s := r.saved(id, saveBody{Tracks: everyTrack(r.open(id)), Cover: &coverEdit{Upload: r.upload(jpegOf(t, 120, 120)).ID}})
		if s.State != StateDone || desc() != "Cover" {
			t.Fatalf("replace desc %q", desc())
		}
		if u := r.reversed(KindUndo, s.ID); u.State != StateDone || !bytes.Equal(front(t, p), old) || tagHash() != was {
			t.Fatalf("undo replace %+v", u)
		}
		r.walk()
		id = r.albums("").Albums[0].ID
		d := r.saved(id, saveBody{Tracks: everyTrack(r.open(id)), Cover: &coverEdit{Delete: true}})
		if d.State != StateDone || front(t, p) != nil {
			t.Fatalf("delete %+v", d)
		}
		if u := r.reversed(KindUndo, d.ID); u.State != StateDone || !bytes.Equal(front(t, p), old) || desc() != "Cover" || tagHash() != was {
			t.Fatalf("undo delete %+v", u)
		}
		if rd := r.reversed(KindRedo, d.ID); rd.State != StateDone || front(t, p) != nil {
			t.Fatalf("redo delete %+v", rd)
		}

		// Folder-only cover leaves audio revisions intact.
		rf := newRig(t)
		rf.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
		rf.add("folk/Blue/02.flac", "track.flac", blue("2", nil))
		oldF := pngOf(t, 40, 40)
		rf.write("folk/Blue/cover.png", oldF)
		rf.walk()
		rf.startJobs()
		fid := rf.albums("").Albums[0].ID
		loaded := rf.open(fid)
		imgF := jpegOf(t, 120, 120)
		sf := rf.saved(fid, saveBody{Tracks: everyTrack(loaded), Cover: &coverEdit{Upload: rf.upload(imgF).ID}})
		if sf.State != StateDone || !sf.Cover || len(sf.Files) != 2 || !bytes.Equal(rf.shown(fid), imgF) || exists(t, rf, "folk/Blue/cover.png") {
			t.Fatalf("folder-only %+v", sf)
		}
		for i, tr := range rf.open(fid).Tracks {
			if tr.Revision != loaded.Tracks[i].Revision {
				t.Errorf("%s moved", tr.Path)
			}
		}
		if u := rf.reversed(KindUndo, sf.ID); u.State != StateDone || !bytes.Equal(rf.shown(fid), oldF) || exists(t, rf, "folk/Blue/cover.jpg") {
			t.Fatalf("undo folder-only %+v", u)
		}
		if rd := rf.reversed(KindRedo, sf.ID); rd.State != StateDone || !bytes.Equal(rf.shown(fid), imgF) {
			t.Fatalf("redo folder-only %+v", rd)
		}

		// Staged edits rebased after save cover alone.
		rs := newRig(t)
		ps := rs.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
		rs.add("folk/Blue/02.flac", "track.flac", blue("2", nil))
		oldS := jpegOf(t, 50, 50)
		embedCover(t, ps, oldS)
		rs.walk()
		rs.startJobs()
		sid := rs.albums("").Albums[0].ID
		sl := rs.open(sid)
		saveURL := "/api/library/albums/" + itoa(sid) + "/save"
		staged := everyTrack(sl, editJSON{Key: "MOOD", Values: []string{"calm"}})
		rebased := func(c changeJSON) []trackEdits {
			out := slices.Clone(staged)
			for i := range out {
				for _, f := range c.Files {
					if f.Kind == fileAudio && f.TrackID == out[i].ID && f.Written {
						out[i].Revision = f.Revision
					}
				}
			}
			return out
		}
		cc := rs.saved(sid, saveBody{Tracks: everyTrack(sl), Cover: &coverEdit{Upload: rs.upload(jpegOf(t, 120, 120)).ID}})
		if f := decode[refusal](t, rs.post(saveURL, saveBody{Tracks: staged})); f.Reason != ReasonConflict {
			t.Fatalf("stale staged: %+v", f)
		}
		ss := rs.saved(sid, saveBody{Tracks: rebased(cc)})
		var h historyJSON
		rs.getJSON("/api/library/history", &h)
		if ss.State != StateDone || ss.Tags != 2 || ss.Cover || len(h.Changes) != 2 || !h.Changes[1].Cover || h.Changes[0].Cover {
			t.Fatalf("staged save/history %+v %+v", ss, h.Changes)
		}
		if u := rs.reversed(KindUndo, cc.ID); u.State != StateDone || !bytes.Equal(front(t, ps), oldS) || !slices.Equal(tagsOf(t, ps)["MOOD"], []string{"calm"}) {
			t.Fatalf("undo cover kept tags: %+v", u)
		}
		cc = rs.saved(sid, saveBody{Tracks: everyTrack(rs.open(sid)), Cover: &coverEdit{Upload: rs.upload(jpegOf(t, 100, 100)).ID}})
		_ = taglib.WriteTags(ps, map[string][]string{"TITLE": {"Picard's"}}, 0)
		if rec := rs.post(saveURL, saveBody{Tracks: rebased(cc)}); rec.Code != http.StatusConflict {
			t.Errorf("external edit conflict: %d", rec.Code)
		}

		// Refusals + conflict on cover.jpg.
		rr := newRig(t)
		rr.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
		rr.add("folk/Blue/02.flac", "track.flac", blue("2", nil))
		rr.walk()
		rid := rr.albums("").Albums[0].ID
		rd := rr.open(rid)
		up := rr.upload(jpegOf(t, 20, 20))
		rsave := "/api/library/albums/" + itoa(rid) + "/save"
		for name, body := range map[string]saveBody{
			"one track": {Tracks: everyTrack(rd)[:1], Cover: &coverEdit{Upload: up.ID}},
			"both":      {Tracks: everyTrack(rd), Cover: &coverEdit{Upload: up.ID, Delete: true}},
			"neither":   {Tracks: everyTrack(rd), Cover: &coverEdit{}},
			"missing":   {Tracks: everyTrack(rd), Cover: &coverEdit{Upload: hashOf([]byte("x"))}},
			"none":      {Tracks: everyTrack(rd), Cover: &coverEdit{Delete: true}},
		} {
			if rec := rr.post(rsave, body); rec.Code != http.StatusUnprocessableEntity {
				t.Errorf("%s: %d", name, rec.Code)
			}
		}
		rec := rr.post(rsave, saveBody{Tracks: everyTrack(rd), Cover: &coverEdit{Upload: up.ID}})
		theirs := pngOf(t, 5, 5)
		rr.write("folk/Blue/cover.jpg", theirs)
		rr.startJobs()
		rr.drain()
		if ch := rr.change(decode[changeJSON](t, rec).ID); ch.State != StateFailed || ch.Reason != ReasonConflict {
			t.Fatalf("cover conflict %+v", ch)
		}
		if b, _ := os.ReadFile(filepath.Join(rr.root, "folk/Blue/cover.jpg")); !bytes.Equal(b, theirs) {
			t.Error("their cover replaced")
		}

		// Execute-only folder denies listing.
		if os.Geteuid() != 0 {
			ru := newRig(t)
			ru.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
			dir := filepath.Join(ru.root, "folk/Blue")
			_ = os.WriteFile(filepath.Join(dir, "cover.jpg"), jpegOf(t, 20, 20), 0o644)
			ru.walk()
			tid := ru.open(ru.albums("").Albums[0].ID).Tracks[0].ID
			_ = os.Chmod(dir, 0o111)
			t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
			req := libraryport.PlanRequest{Files: []libraryport.PlanFile{{TrackID: tid}}, Cover: &libraryport.PlanCover{Remove: true}}
			if m, err := ru.m.Port().Matches(bg, []libraryport.PlanRequest{req}); err != nil || m[0] {
				t.Fatalf("unreadable Matches: %v %v", m, err)
			}
			if pl, err := ru.m.Port().Plan(bg, req); err != nil || pl.Refusal == nil || pl.Refusal.Reason != ReasonLocked {
				t.Fatalf("unreadable Plan: %+v %v", pl, err)
			}
		}
	})

	t.Run("disc covers, shared folder, bad cover repair, interrupted, sweep", func(t *testing.T) {
		// Disc folder covers.
		r := newRig(t)
		r.add("folk/Blue/CD1/01.flac", "track.flac", blue("1", map[string][]string{"DISCNUMBER": {"1"}}))
		r.add("folk/Blue/CD2/01.flac", "track.flac", blue("1", map[string][]string{"DISCNUMBER": {"2"}}))
		one, two := jpegOf(t, 60, 60), jpegOf(t, 70, 70)
		r.write("folk/Blue/CD1/cover.jpg", one)
		r.write("folk/Blue/CD2/cover.jpg", two)
		r.write("folk/Blue/CD2/folder.jpg", two)
		r.walk()
		r.startJobs()
		id := r.albums("").Albums[0].ID
		if !bytes.Equal(r.shown(id), one) || slices.Contains(kinds(r.open(id).Issues), NoCover) {
			t.Fatal("disc cover not detected")
		}
		img := jpegOf(t, 120, 120)
		s := r.saved(id, saveBody{Tracks: everyTrack(r.open(id)), Cover: &coverEdit{Upload: r.upload(img).ID}})
		if s.State != StateDone || !bytes.Equal(r.shown(id), img) {
			t.Fatalf("disc replace %+v", s)
		}
		if b, _ := os.ReadFile(filepath.Join(r.root, "folk/Blue/CD1/cover.jpg")); !bytes.Equal(b, one) {
			t.Error("disc art modified")
		}
		r.m.SetBusy(func(dir string) bool { return filepath.Base(dir) == "CD2" })
		if f := decode[refusal](t, r.post("/api/library/albums/"+itoa(id)+"/save", saveBody{Tracks: everyTrack(r.open(id)), Cover: &coverEdit{Delete: true}})); f.Reason != ReasonBusy {
			t.Fatalf("busy disc: %+v", f)
		}
		r.m.SetBusy(nil)
		d := r.saved(id, saveBody{Tracks: everyTrack(r.open(id)), Cover: &coverEdit{Delete: true}})
		for _, rel := range []string{"folk/Blue/cover.jpg", "folk/Blue/CD1/cover.jpg", "folk/Blue/CD2/cover.jpg"} {
			if exists(t, r, rel) {
				t.Errorf("%s stayed", rel)
			}
		}
		if !exists(t, r, "folk/Blue/CD2/folder.jpg") || !bytes.Equal(r.shown(id), two) {
			t.Error("folder.jpg fallback")
		}
		r.reversed(KindUndo, d.ID)
		if b, _ := os.ReadFile(filepath.Join(r.root, "folk/Blue/CD2/cover.jpg")); !bytes.Equal(b, two) || !bytes.Equal(r.shown(id), img) {
			t.Error("disc undo failed")
		}

		// Shared folder confirmation.
		rs := newRig(t)
		named := func(n string) map[string][]string { return blue("1", map[string][]string{"ALBUM": {n}}) }
		p1 := rs.add("singles/a.flac", "track.flac", named("One"))
		rs.add("singles/b.flac", "track.flac", named("Two"))
		rs.add("singles/c.flac", "track.flac", named("Three"))
		rs.add("duo/a.flac", "track.flac", named("Four"))
		rs.add("duo/b.flac", "track.flac", named("Five"))
		old := jpegOf(t, 50, 50)
		rs.write("singles/cover.jpg", old)
		embedCover(t, p1, jpegOf(t, 60, 60))
		rs.walk()
		rs.startJobs()
		ids := map[string]int64{}
		for _, a := range rs.albums("").Albums {
			ids[a.Title] = a.ID
		}
		up := rs.upload(img)
		asks := func(name string, ce coverEdit, want string) {
			id := ids[name]
			rec := rs.post("/api/library/albums/"+itoa(id)+"/save", saveBody{Tracks: everyTrack(rs.open(id)), Cover: &ce})
			f := decode[refusal](t, rec)
			if rec.Code != http.StatusConflict || f.Reason != "confirm" || len(f.Confirm) != 1 || f.Confirm[0].Kind != ConfirmSharedCover || !strings.Contains(f.Confirm[0].Message, want) {
				t.Fatalf("%s: %d %+v", name, rec.Code, f)
			}
		}
		asks("One", coverEdit{Upload: up.ID}, "2 other albums")
		asks("Four", coverEdit{Upload: up.ID}, "Another album")
		sc := rs.saved(ids["One"], saveBody{Tracks: everyTrack(rs.open(ids["One"])), Confirm: []string{ConfirmSharedCover}, Cover: &coverEdit{Upload: up.ID}})
		if sc.State != StateDone || !bytes.Equal(rs.shown(ids["Two"]), img) {
			t.Fatalf("shared confirmed %+v", sc)
		}
		asks("Two", coverEdit{Delete: true}, "2 other albums")
		if u := rs.reversed(KindUndo, sc.ID); u.State != StateDone || !bytes.Equal(rs.shown(ids["Two"]), old) {
			t.Fatalf("shared undo %+v", u)
		}
		if sEmb := rs.saved(ids["One"], saveBody{Tracks: everyTrack(rs.open(ids["One"])), Cover: &coverEdit{Upload: rs.upload(old).ID}}); sEmb.State != StateDone || !bytes.Equal(front(t, p1), old) {
			t.Fatalf("embedded only %+v", sEmb)
		}

		// Bad cover & repair (including damaged disc cover) when ffmpeg is installed.
		if _, err := exec.LookPath("ffmpeg"); err == nil {
			rb := newRig(t)
			pb := rb.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
			good := jpegOf(t, 80, 80)
			broken := jpegOf(t, 200, 200)
			broken = broken[:len(broken)/2]
			embedCover(t, pb, good)
			rb.write("folk/Blue/cover.jpg", broken)
			rb.walk()
			bid := rb.albums("").Albums[0].ID
			if is, ok := issue(rb.open(bid).Issues, BadCover); !ok || !slices.Equal(is.Fields, []string{"folk/Blue/cover.jpg"}) {
				t.Fatalf("bad cover issue %+v", is)
			}
			if rec := rb.raw(http.MethodPost, "/api/library/albums/"+itoa(bid)+"/cover/repair", nil); rec.Code != http.StatusCreated || decode[imageInfo](t, rec).ID != hashOf(good) {
				t.Fatalf("repair from good: %d", rec.Code)
			}
			embedCover(t, pb, broken)
			rec := rb.raw(http.MethodPost, "/api/library/albums/"+itoa(bid)+"/cover/repair", nil)
			f := decode[imageInfo](t, rec)
			if b, err := rb.m.covers.get(f.ID); rec.Code != http.StatusCreated || f.MIME != "image/jpeg" || f.Width != 200 || err != nil || rb.m.judge(bg, b) != nil {
				t.Fatalf("re-encoded repair: %+v %v", f, err)
			}
			rb.write("folk/Blue/cover.jpg", good)
			_ = taglib.WriteImageOptions(pb, nil, 0, "", "", "")
			if rb.raw(http.MethodPost, "/api/library/albums/"+itoa(bid)+"/cover/repair", nil).Code != http.StatusUnprocessableEntity || slices.Contains(kinds(rb.open(bid).Issues), BadCover) {
				t.Error("healthy cover flagged")
			}

			// Damaged disc cover.
			rd := newRig(t)
			rd.add("folk/Blue/CD1/01.flac", "track.flac", blue("1", map[string][]string{"DISCNUMBER": {"1"}}))
			rd.add("folk/Blue/CD2/01.flac", "track.flac", blue("1", map[string][]string{"DISCNUMBER": {"2"}}))
			rd.write("folk/Blue/CD1/cover.jpg", good)
			rd.write("folk/Blue/CD2/cover.jpg", broken)
			rd.walk()
			rd.startJobs()
			did := rd.albums("").Albums[0].ID
			if is, ok := issue(rd.open(did).Issues, BadCover); !ok || !slices.Equal(is.Fields, []string{"folk/Blue/CD2/cover.jpg"}) {
				t.Fatalf("disc bad cover %+v", is)
			}
			f = decode[imageInfo](t, rd.raw(http.MethodPost, "/api/library/albums/"+itoa(did)+"/cover/repair", nil))
			sd := rd.saved(did, saveBody{Tracks: everyTrack(rd.open(did)), Cover: &coverEdit{Upload: f.ID}})
			if sd.State != StateDone || exists(t, rd, "folk/Blue/CD2/cover.jpg") || !exists(t, rd, "folk/Blue/CD1/cover.jpg") || slices.Contains(kinds(rd.open(did).Issues), BadCover) {
				t.Fatalf("disc repair failed")
			}
			rd.reversed(KindUndo, sd.ID)
			if b, _ := os.ReadFile(filepath.Join(rd.root, "folk/Blue/CD2/cover.jpg")); !bytes.Equal(b, broken) {
				t.Error("disc repair undo failed")
			}
		}

		// Interrupted cover change + cover store sweep.
		ri := newRig(t)
		tiny := jpegOf(t, 10, 10)
		ri.write("folk/Blue/cover.jpg", tiny)
		cid := ri.writing()
		_ = ri.m.store.db.Write(bg, func(tx *sqlx.Tx) error {
			for _, row := range [][3]string{{"folk/Blue/cover.jpg", "", hashOf(tiny)}, {"folk/Blue/cover.png", "abc", ""}} {
				if _, err := tx.Exec(`INSERT INTO library_change_files (change_id, path, kind, before, after, cover_before, cover_after) VALUES (?, ?, 'cover', '{}', '{}', ?, ?)`, cid, row[0], row[1], row[2]); err != nil {
					return err
				}
			}
			return nil
		})
		_ = ri.m.reconcileAll(bg)
		if ch := ri.change(cid); ch.State != StateDone || !ch.Files[0].Written || !ch.Files[1].Written {
			t.Fatalf("interrupted cover %+v", ch)
		}

		used, young, oldUp := ri.upload(jpegOf(t, 1, 1)), ri.upload(jpegOf(t, 2, 2)), ri.upload(jpegOf(t, 3, 3))
		for _, uid := range []string{used.ID, oldUp.ID} {
			_ = os.Chtimes(filepath.Join(ri.m.covers.dir, uid+".jpg"), time.Now(), time.Now().Add(-48*time.Hour))
		}
		wid := ri.writing(changeFile{Path: "a.flac"})
		_, _ = ri.m.store.db.W.Exec(`UPDATE library_change_files SET cover_before = ? WHERE change_id = ?`, used.ID, wid)
		if cids, err := ri.m.store.coverIDs(bg); err != nil || !cids[used.ID] {
			t.Fatalf("coverIDs %v %v", cids, err)
		} else if n, err := ri.m.covers.sweep(cids, time.Now()); err != nil || n != 1 {
			t.Fatalf("sweep %d %v", n, err)
		}
		for _, tc := range []struct {
			id   string
			kept bool
		}{{used.ID, true}, {young.ID, true}, {oldUp.ID, false}} {
			if _, err := ri.m.covers.get(tc.id); (err == nil) != tc.kept {
				t.Errorf("%s: %v", tc.id[:8], err)
			}
		}

		// Large PNG with transparency preserves straight-channel truncated averaging
		// so persisted embedded-cover hashes remain byte-compatible across upgrades.
		src := image.NewNRGBA(image.Rect(0, 0, 2000, 2))
		for y := range 2 {
			for x := range 2000 {
				if x%2 == 0 {
					src.SetNRGBA(x, y, color.NRGBA{R: 255, G: 0, B: 0, A: 255})
				} else {
					src.SetNRGBA(x, y, color.NRGBA{R: 0, G: 0, B: 255, A: 0})
				}
			}
		}
		var raw bytes.Buffer
		if err := png.Encode(&raw, src); err != nil {
			t.Fatal(err)
		}
		emb, err := embedded(raw.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		gotImg, err := png.Decode(bytes.NewReader(emb))
		if err != nil {
			t.Fatal(err)
		}
		if b := gotImg.Bounds(); b.Dx() != 1000 || b.Dy() != 1 {
			t.Fatalf("embedded PNG bounds %v, want 1000x1", b)
		}
		wantPx := color.NRGBA{R: 127, G: 0, B: 127, A: 127}
		if gotPx := color.NRGBAModel.Convert(gotImg.At(0, 0)).(color.NRGBA); gotPx != wantPx {
			t.Fatalf("embedded PNG pixel = %+v, want %+v", gotPx, wantPx)
		}
		const wantDigest = "ff342b3a4c38b6945b0cf0d69a2f002662e8c9cf4a766e1a19de367a26559aac"
		if got := hashOf(emb); got != wantDigest {
			t.Fatalf("embedded PNG hash = %s, want %s", got, wantDigest)
		}
	})
}

func TestWriteCancelResumesAndCancels(t *testing.T) {
	t.Run("shutdown before rename resets to queued and resumes with concurrent startup cleanup", func(t *testing.T) {
		r := newRig(t)
		p := r.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
		r.walk()
		d := r.open(r.albums("").Albums[0].ID)

		rec := r.post("/api/library/albums/"+itoa(d.ID)+"/save", saveBody{Tracks: everyTrack(d, editJSON{Key: "MOOD", Values: []string{"calm"}})})
		if rec.Code != http.StatusAccepted {
			t.Fatalf("save: %d %s", rec.Code, rec.Body)
		}
		saved := decode[changeJSON](t, rec)

		r.sys.Grace = 10 * time.Millisecond
		reached := make(chan struct{})
		var once sync.Once
		r.m.afterBegin = func(ctx context.Context) {
			once.Do(func() {
				close(reached)
				<-ctx.Done()
			})
		}
		r.startJobs()
		<-reached
		r.stopJobs()

		ch := r.change(saved.ID)
		if ch.State != StateQueued || ch.Reason != "" || ch.Error != "" || ch.FinishedAt != nil || ch.Tags != 0 {
			t.Fatalf("change after shutdown: %+v", ch)
		}
		var fileRows int
		if err := r.m.store.db.R.Get(&fileRows, `SELECT count(*) FROM library_change_files WHERE change_id = ?`, saved.ID); err != nil || fileRows != 0 {
			t.Fatalf("change files = %d err=%v", fileRows, err)
		}
		var jobState string
		if err := r.m.store.db.R.Get(&jobState, `SELECT state FROM jobs WHERE id = ?`, *saved.JobID); err != nil || jobState != string(jobs.Interrupted) {
			t.Fatalf("job state = %q err=%v, want interrupted", jobState, err)
		}
		if tags := tagsOf(t, p); tags["MOOD"] != nil {
			t.Fatalf("file touched before rename: %v", tags)
		}

		// Plant a leftover temp file and simulate production startup ordering:
		// jobs.Start and library.Module.Run start concurrently.
		staleTmp := filepath.Join(r.root, "folk", "Blue", ".shelf-tmp-0123456789abcdef")
		r.write("folk/Blue/.shelf-tmp-0123456789abcdef", []byte("stale"))
		r.m = r.module(nil)
		r.m.Every = time.Hour
		runCtx, stopRun := context.WithCancel(bg)
		runDone := make(chan error, 1)
		r.startJobs()
		go func() { runDone <- r.m.Run(runCtx) }()
		r.drain()
		stopRun()
		if err := <-runDone; err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("module run: %v", err)
		}

		if _, err := os.Stat(staleTmp); !os.IsNotExist(err) {
			t.Errorf("leftover temp file was not swept: %v", err)
		}
		ch = r.change(saved.ID)
		if ch.State != StateDone || ch.Reason != "" || ch.Error != "" || ch.FinishedAt == nil {
			t.Fatalf("resumed change: %+v", ch)
		}
		if err := r.m.store.db.R.Get(&jobState, `SELECT state FROM jobs WHERE id = ?`, *saved.JobID); err != nil || jobState != string(jobs.Succeeded) {
			t.Fatalf("resumed job state = %q err=%v", jobState, err)
		}
		if tags := tagsOf(t, p); !slices.Equal(tags["MOOD"], []string{"calm"}) {
			t.Fatalf("resumed file tags = %v", tags)
		}
	})

	t.Run("explicit cancel marks queued and mid-staging writes cancelled and publishes", func(t *testing.T) {
		r := newRig(t)
		p := r.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
		r.walk()
		d := r.open(r.albums("").Albums[0].ID)

		events, stop := r.hub.Subscribe(ChangeTopic)
		defer stop()
		waitEvent := func(id int64, wantState, wantReason string) {
			t.Helper()
			deadline := time.After(testwait.For(5 * time.Second))
			for {
				select {
				case e := <-events:
					got := e.Data.(changeJSON)
					if got.ID == id && got.State == wantState && got.Reason == wantReason {
						return
					}
				case <-deadline:
					t.Fatalf("timed out waiting for change %d %s/%s event", id, wantState, wantReason)
				}
			}
		}

		// Cancel while still queued.
		rec := r.post("/api/library/albums/"+itoa(d.ID)+"/save", saveBody{Tracks: everyTrack(d, editJSON{Key: "MOOD", Values: []string{"calm"}})})
		if rec.Code != http.StatusAccepted {
			t.Fatalf("save: %d %s", rec.Code, rec.Body)
		}
		queued := decode[changeJSON](t, rec)
		if err := r.sys.Cancel(bg, *queued.JobID, "web"); err != nil {
			t.Fatal(err)
		}
		waitEvent(queued.ID, StateFailed, ReasonCancelled)
		if ch := r.change(queued.ID); ch.State != StateFailed || ch.Reason != ReasonCancelled || ch.FinishedAt == nil {
			t.Fatalf("cancelled queued change: %+v", ch)
		}

		// Cancel mid-staging after journal.Begin.
		rec = r.post("/api/library/albums/"+itoa(d.ID)+"/save", saveBody{Tracks: everyTrack(d, editJSON{Key: "MOOD", Values: []string{"warm"}})})
		if rec.Code != http.StatusAccepted {
			t.Fatalf("save 2: %d %s", rec.Code, rec.Body)
		}
		running := decode[changeJSON](t, rec)
		reached := make(chan struct{})
		var once sync.Once
		r.m.afterBegin = func(ctx context.Context) {
			once.Do(func() {
				close(reached)
				<-ctx.Done()
			})
		}
		r.startJobs()
		<-reached
		if err := r.sys.Cancel(bg, *running.JobID, "web"); err != nil {
			t.Fatal(err)
		}
		r.drain()
		waitEvent(running.ID, StateFailed, ReasonCancelled)
		if ch := r.change(running.ID); ch.State != StateFailed || ch.Reason != ReasonCancelled || ch.FinishedAt == nil {
			t.Fatalf("cancelled running change: %+v", ch)
		}
		var jobState string
		if err := r.m.store.db.R.Get(&jobState, `SELECT state FROM jobs WHERE id = ?`, *running.JobID); err != nil || jobState != string(jobs.Cancelled) {
			t.Fatalf("job state = %q err=%v, want cancelled", jobState, err)
		}
		if tags := tagsOf(t, p); tags["MOOD"] != nil {
			t.Fatalf("cancelled write touched disk: %v", tags)
		}
	})

	t.Run("explicit cancel of hard-stopped writing change leaves reconciliation intact", func(t *testing.T) {
		r := newRig(t)
		p1 := r.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
		p2 := r.add("folk/Blue/02.flac", "track.flac", blue("2", nil))
		before1 := tagsOf(t, p1)
		before1["TITLE"] = []string{"Old"}
		id := r.writing(
			changeFile{Path: "folk/Blue/01.flac", Before: before1, After: tagsOf(t, p1)},
			changeFile{Path: "folk/Blue/02.flac", Before: tagsOf(t, p2), After: map[string][]string{"TITLE": {"New"}}},
		)
		var jobID int64
		if err := r.m.store.db.Write(bg, func(tx *sqlx.Tx) error {
			e, err := r.sys.Enqueue(bg, tx, jobsRequest(id))
			if err != nil {
				return err
			}
			jobID = e.ID
			if _, err := tx.Exec(`UPDATE jobs SET state = 'interrupted' WHERE id = ?`, jobID); err != nil {
				return err
			}
			_, err = tx.Exec(`UPDATE library_changes SET job_id = ? WHERE id = ?`, jobID, id)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := r.sys.Cancel(bg, jobID, "web"); err != nil {
			t.Fatal(err)
		}
		if ch := r.change(id); ch.State != StateWriting {
			t.Fatalf("writeCancelled overwrote hard-stopped writing change: %+v", ch)
		}
		if err := r.m.reconcileAll(bg); err != nil {
			t.Fatal(err)
		}
		ch := r.change(id)
		if ch.State != StatePartial || ch.Reason != ReasonInterrupted || !ch.Files[0].Written || ch.Files[1].Written {
			t.Fatalf("reconciled change = %+v", ch)
		}
	})

	t.Run("cancel before begin and on cover-only save leaves disk untouched", func(t *testing.T) {
		r := newRig(t)
		r.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
		origCover := jpegOf(t, 40, 40)
		r.write("folk/Blue/cover.jpg", origCover)
		r.walk()
		d := r.open(r.albums("").Albums[0].ID)

		// Pre-journal.Begin cancellation leaves change queued and returns ctx.Err().
		rec := r.post("/api/library/albums/"+itoa(d.ID)+"/save", saveBody{Tracks: everyTrack(d, editJSON{Key: "MOOD", Values: []string{"calm"}})})
		if rec.Code != http.StatusAccepted {
			t.Fatalf("save: %d %s", rec.Code, rec.Body)
		}
		pre := decode[changeJSON](t, rec)
		row, err := r.m.store.change(bg, r.m.store.db.R, pre.ID)
		if err != nil {
			t.Fatal(err)
		}
		var preErr error
		if err := r.sys.Register("test", jobs.Type{
			Name: "test.prebegin", Queue: jobs.QueueSystem, MaxAttempts: 1,
			Steps: []jobs.Step{{Name: "run", Run: func(_ context.Context, jr *jobs.Run) error {
				canceledCtx, cancelNow := context.WithCancel(bg)
				cancelNow()
				preErr = r.m.writeChange(canceledCtx, row, jr.Log())
				return nil
			}}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := r.sys.Cancel(bg, *pre.JobID, "web"); err != nil {
			t.Fatal(err)
		}
		if _, err := r.m.store.db.W.Exec(`UPDATE library_changes SET state = ?, reason = '', error = '', finished_at = NULL WHERE id = ?`, StateQueued, pre.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := r.sys.EnqueueNow(bg, jobs.Request{Type: "test.prebegin", CreatedBy: "test"}); err != nil {
			t.Fatal(err)
		}
		r.startJobs()
		r.drain()
		r.stopJobs()
		if !errors.Is(preErr, context.Canceled) {
			t.Fatalf("writeChange pre-begin = %v, want context.Canceled", preErr)
		}
		if ch := r.change(pre.ID); ch.State != StateQueued {
			t.Fatalf("pre-begin change state = %+v", ch)
		}
		if _, err := r.m.store.db.W.Exec(`UPDATE library_changes SET state = ?, reason = ?, finished_at = ? WHERE id = ?`, StateFailed, ReasonCancelled, db.Now(), pre.ID); err != nil {
			t.Fatal(err)
		}

		// Cover-only save canceled after journal.Begin resets to queued and keeps cover.jpg intact.
		up := r.upload(jpegOf(t, 60, 60))
		rec = r.post("/api/library/albums/"+itoa(d.ID)+"/save", saveBody{
			Tracks: everyTrack(d),
			Cover:  &coverEdit{Upload: up.ID},
		})
		if rec.Code != http.StatusAccepted {
			t.Fatalf("cover save: %d %s", rec.Code, rec.Body)
		}
		cov := decode[changeJSON](t, rec)
		r.sys.Grace = 10 * time.Millisecond
		reached := make(chan struct{})
		var once sync.Once
		r.m.afterBegin = func(ctx context.Context) {
			once.Do(func() {
				close(reached)
				<-ctx.Done()
			})
		}
		r.startJobs()
		<-reached
		r.stopJobs()

		if ch := r.change(cov.ID); ch.State != StateQueued || ch.FinishedAt != nil {
			t.Fatalf("cover-only change after shutdown: %+v", ch)
		}
		var fileRows int
		if err := r.m.store.db.R.Get(&fileRows, `SELECT count(*) FROM library_change_files WHERE change_id = ?`, cov.ID); err != nil || fileRows != 0 {
			t.Fatalf("cover-only change files = %d err=%v", fileRows, err)
		}
		gotCover, err := os.ReadFile(filepath.Join(r.root, "folk", "Blue", "cover.jpg"))
		if err != nil || !bytes.Equal(gotCover, origCover) {
			t.Fatalf("cover.jpg changed despite cancel before writeFolder: err=%v", err)
		}
	})
}

func TestReasonOf(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"canceled", context.Canceled, ReasonCancelled},
		{"deadline", context.DeadlineExceeded, ReasonCancelled},
		{"canceled wrapped in verify", errors.Join(tagio.ErrVerify, context.Canceled), ReasonCancelled},
		{"conflict", tagio.ErrConflict, ReasonConflict},
		{"not exist", fs.ErrNotExist, ReasonConflict},
		{"locked", tagio.ErrLocked, ReasonLocked},
		{"permission", fs.ErrPermission, ReasonLocked},
		{"busy", tagio.ErrBusy, ReasonBusy},
		{"refused", tagio.ErrRefused, ReasonRefused},
		{"verify", tagio.ErrVerify, ReasonVerify},
		{"other", errors.New("boom"), ReasonError},
	} {
		if got := reasonOf(tc.err); got != tc.want {
			t.Errorf("%s: reasonOf(%v) = %q, want %q", tc.name, tc.err, got, tc.want)
		}
	}
}
