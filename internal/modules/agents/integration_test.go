package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/tikhonp/shelf/internal/libraryport"
	"github.com/tikhonp/shelf/internal/modules/library"
	"github.com/tikhonp/shelf/internal/platform"
	"github.com/tikhonp/shelf/internal/platform/config"
	"github.com/tikhonp/shelf/internal/platform/db/dbtest"
	"github.com/tikhonp/shelf/internal/platform/testwait"
	"go.senan.xyz/taglib"
)

func until(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := testwait.Deadline(5 * time.Second)
	for time.Now().Before(deadline) {
		if ready() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out waiting for background work")
}
func TestRealLibraryProposalAcceptAndArtwork(t *testing.T) {
	music := t.TempDir()
	dir := filepath.Join(music, "source", "Album")
	if e := os.MkdirAll(dir, 0755); e != nil {
		t.Fatal(e)
	}
	audio := filepath.Join(dir, "1.flac")
	fixture, e := os.ReadFile(filepath.Join("..", "library", "tagio", "testdata", "track.flac"))
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(audio, fixture, 0644); e != nil {
		t.Fatal(e)
	}
	if e = taglib.WriteTags(audio, map[string][]string{"TITLE": {"Track"}, "ALBUM": {"Album"}, "ARTIST": {"Artist"}, "ALBUMARTIST": {"Artist"}, "GENRE": {"Rock"}}, 0); e != nil {
		t.Fatal(e)
	}
	cfg := &config.Config{DataDir: t.TempDir(), MusicDir: music, AuthProvider: "none", AgentEnabled: true, TZ: time.UTC}
	lib := library.New()
	m := New()
	m.SetLibrary(lib.Port())
	app, e := platform.Open(cfg, dbtest.Discard, lib, m)
	if e != nil {
		t.Fatal(e)
	}
	if e = app.Migrate(context.Background()); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	libDone := make(chan error, 1)
	go func() { libDone <- lib.Run(ctx) }()
	app.Jobs.Poll = 5 * time.Millisecond
	jobDone := make(chan error, 1)
	go func() { jobDone <- app.Jobs.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if e := <-libDone; e != nil {
			t.Error(e)
		}
		if e := <-jobDone; e != nil {
			t.Error(e)
		}
		_ = app.Close()
	})
	var album libraryport.Album
	until(t, func() bool {
		page, e := lib.Port().Albums(ctx, libraryport.AlbumQuery{})
		if e != nil || len(page.Albums) != 1 {
			return false
		}
		album, e = lib.Port().Album(ctx, page.Albums[0].ID)
		return e == nil && len(album.Tracks) == 1
	})
	_, token, e := m.AddConnection(ctx, "Real agent", nil)
	if e != nil {
		t.Fatal(e)
	}
	r := &testRig{m: m, app: app, token: token, handler: app.HTTP()}
	res := r.call(t, "POST", "/api/agent/v1/runs", nil, true)
	want(t, res, 201)
	var boot struct {
		Run int64 `json:"run_id"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &boot)
	r.run = boot.Run
	before, e := os.ReadFile(audio)
	if e != nil {
		t.Fatal(e)
	}
	body := map[string]any{"run_id": r.run, "album_id": album.ID, "title": "Specific genre", "reason": "More precise genre", "base": []BaseTrack{{TrackID: album.Tracks[0].ID, Revision: album.Tracks[0].Revision}}, "ops": []Op{{ID: "genre", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: album.Tracks[0].ID, Values: []string{"Art Rock"}}}}, {ID: "mood", Type: "tag", TagKey: "MOOD", Tracks: []OpTrack{{TrackID: album.Tracks[0].ID, Values: []string{"Calm"}}}}}}
	res = r.call(t, "POST", "/api/agent/v1/proposals", body, true)
	want(t, res, 201)
	var proposal struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &proposal)
	after, _ := os.ReadFile(audio)
	if !bytes.Equal(before, after) {
		t.Fatal("proposal changed real file")
	}
	// The detail tells the Inbox what each field holds now: the key that
	// feeds a field, a raw key, and [] for a tag the file lacks.
	res = r.call(t, "GET", fmt.Sprintf("/api/inbox/proposals/%d", proposal.ID), nil, false)
	want(t, res, 200)
	var shown struct {
		Live struct {
			Before map[string]map[string][]string `json:"before"`
		} `json:"live"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &shown)
	track := fmt.Sprint(album.Tracks[0].ID)
	if g, md := shown.Live.Before["genre"][track], shown.Live.Before["mood"][track]; len(g) != 1 || g[0] != "Rock" || md == nil || len(md) != 0 {
		t.Fatalf("values now %+v", shown.Live.Before)
	}
	pv := preview(t, r, proposal.ID, []string{"genre"})
	res = r.call(t, "POST", fmt.Sprintf("/api/inbox/proposals/%d/accept", proposal.ID), map[string]any{"revision": 1, "ops": []string{"genre"}, "digest": pv.Digest, "request_id": "real-write"}, false)
	want(t, res, 202)
	var accepted struct {
		Acceptance struct {
			Change int64 `json:"change_id"`
		} `json:"acceptance"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &accepted)
	until(t, func() bool {
		st, e := lib.Port().Changes(ctx, []int64{accepted.Acceptance.Change})
		return e == nil && st[accepted.Acceptance.Change].State == "done"
	})
	tags, e := taglib.ReadTags(audio)
	if e != nil {
		t.Fatal(e)
	}
	if !slices.Equal(tags["GENRE"], []string{"Art Rock"}) || len(tags["MOOD"]) != 0 {
		t.Fatalf("selected field write %v", tags)
	}
	if e = m.reconcile(ctx); e != nil {
		t.Fatal(e)
	}
	want(t, r.call(t, "GET", fmt.Sprintf("/api/inbox/proposals/%d", proposal.ID), nil, false), 200)
	album, e = lib.Port().Album(ctx, album.ID)
	if e != nil {
		t.Fatal(e)
	}
	res = r.call(t, "POST", fmt.Sprintf("/api/library/albums/%d/save", album.ID), map[string]any{"tracks": []map[string]any{{"id": album.Tracks[0].ID, "revision": album.Tracks[0].Revision, "edits": []map[string]any{{"key": "MOOD", "values": []string{"Calm"}}}}}}, false)
	want(t, res, 202)
	var ordinary struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &ordinary)
	until(t, func() bool {
		statuses, err := lib.Port().Changes(ctx, []int64{ordinary.ID})
		return err == nil && statuses[ordinary.ID].State == "done"
	})
	if e = m.reconcile(ctx); e != nil {
		t.Fatal(e)
	}
	acceptances, e := getAcceptances(ctx, m.db.R, proposal.ID)
	if e != nil || len(acceptances) != 2 || acceptances[1].ChangeID != ordinary.ID || !acceptances[1].ViaSave || acceptances[1].outcome().State != "done" {
		t.Fatalf("Save acceptances %+v %v", acceptances, e)
	}
	// A fresh run can learn the manual and accepted change through retained history.
	want(t, r.call(t, "GET", "/api/agent/v1/history?after=0", nil, true), 200)
	// Use a validated image byte upload, then propose a cover by its hash.
	pic := image.NewNRGBA(image.Rect(0, 0, 8, 8))
	pic.Set(0, 0, color.NRGBA{R: 255, A: 255})
	var imageBytes bytes.Buffer
	if e = png.Encode(&imageBytes, pic); e != nil {
		t.Fatal(e)
	}
	img, e := lib.Port().PutCover(ctx, imageBytes.Bytes())
	if e != nil {
		t.Fatal(e)
	}
	album, e = lib.Port().Album(ctx, album.ID)
	if e != nil {
		t.Fatal(e)
	}
	body["title"] = "Artwork"
	body["base"] = []BaseTrack{{TrackID: album.Tracks[0].ID, Revision: album.Tracks[0].Revision}}
	body["ops"] = []Op{{ID: "cover", Type: "cover", Action: "replace", Image: img.ID}}
	res = r.call(t, "POST", "/api/agent/v1/proposals", body, true)
	want(t, res, 201)
	_ = json.Unmarshal(res.Body.Bytes(), &proposal)
	pv = preview(t, r, proposal.ID, []string{"cover"})
	res = r.call(t, "POST", fmt.Sprintf("/api/inbox/proposals/%d/accept", proposal.ID), map[string]any{"revision": 1, "ops": []string{"cover"}, "digest": pv.Digest, "request_id": "real-cover"}, false)
	want(t, res, 202)
	_ = json.Unmarshal(res.Body.Bytes(), &accepted)
	until(t, func() bool {
		st, e := lib.Port().Changes(ctx, []int64{accepted.Acceptance.Change})
		return e == nil && st[accepted.Acceptance.Change].State == "done"
	})
	stored, e := os.ReadFile(filepath.Join(dir, "cover.png"))
	if e != nil || !bytes.Equal(stored, imageBytes.Bytes()) {
		t.Fatalf("accepted artwork missing: %v", e)
	}
	// The machine credential cannot call the human approval path, even here.
	want(t, r.call(t, http.MethodPost, fmt.Sprintf("/api/inbox/proposals/%d/accept", proposal.ID), map[string]any{}, true), 401)
}

func TestRealLibraryPartialAcceptanceRetry(t *testing.T) {
	music := t.TempDir()
	dir := filepath.Join(music, "source", "Album")
	if e := os.MkdirAll(dir, 0755); e != nil {
		t.Fatal(e)
	}
	fixture, e := os.ReadFile(filepath.Join("..", "library", "tagio", "testdata", "track.flac"))
	if e != nil {
		t.Fatal(e)
	}
	tracks := []string{filepath.Join(dir, "1.flac"), filepath.Join(dir, "2.flac")}
	for i, audio := range tracks {
		if e = os.WriteFile(audio, fixture, 0644); e != nil {
			t.Fatal(e)
		}
		if e = taglib.WriteTags(audio, map[string][]string{
			"TITLE": {fmt.Sprintf("Track %d", i+1)}, "ALBUM": {"Album"}, "ARTIST": {"Artist"}, "ALBUMARTIST": {"Artist"}, "GENRE": {"Rock"},
		}, 0); e != nil {
			t.Fatal(e)
		}
	}
	cfg := &config.Config{DataDir: t.TempDir(), MusicDir: music, AuthProvider: "none", AgentEnabled: true, TZ: time.UTC}
	lib := library.New()
	m := New()
	m.SetLibrary(lib.Port())
	app, e := platform.Open(cfg, dbtest.Discard, lib, m)
	if e != nil {
		t.Fatal(e)
	}
	if e = app.Migrate(context.Background()); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	libDone := make(chan error, 1)
	go func() { libDone <- lib.Run(ctx) }()
	app.Jobs.Poll = 5 * time.Millisecond
	jobDone := make(chan error, 1)
	go func() { jobDone <- app.Jobs.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if e := <-libDone; e != nil {
			t.Error(e)
		}
		if e := <-jobDone; e != nil {
			t.Error(e)
		}
		_ = app.Close()
	})
	var album libraryport.Album
	until(t, func() bool {
		page, e := lib.Port().Albums(ctx, libraryport.AlbumQuery{})
		if e != nil || len(page.Albums) != 1 {
			return false
		}
		album, e = lib.Port().Album(ctx, page.Albums[0].ID)
		return e == nil && len(album.Tracks) == 2
	})
	_, token, e := m.AddConnection(ctx, "Real agent", nil)
	if e != nil {
		t.Fatal(e)
	}
	r := &testRig{m: m, app: app, token: token, handler: app.HTTP()}
	res := r.call(t, "POST", "/api/agent/v1/runs", nil, true)
	want(t, res, 201)
	var boot struct {
		Run int64 `json:"run_id"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &boot)
	r.run = boot.Run

	base := make([]BaseTrack, len(album.Tracks))
	opTracks := make([]OpTrack, len(album.Tracks))
	for i, tr := range album.Tracks {
		base[i] = BaseTrack{TrackID: tr.ID, Revision: tr.Revision}
		opTracks[i] = OpTrack{TrackID: tr.ID, Values: []string{"Art Rock"}}
	}
	res = r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{
		"run_id": r.run, "album_id": album.ID, "title": "Genre", "reason": "Update genre",
		"base": base, "ops": []Op{{ID: "genre", Type: "tag", Field: "genre", Tracks: opTracks}},
	}, true)
	want(t, res, 201)
	var proposal struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &proposal)
	path := fmt.Sprintf("/api/inbox/proposals/%d", proposal.ID)

	// Accept genre; once the real job finishes writing both files, roll back track 2 and mark the change partial
	// so the files and library_changes match a real mid-write failure on track 2.
	pv := preview(t, r, proposal.ID, []string{"genre"})
	res = r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"genre"}, "digest": pv.Digest, "request_id": "first"}, false)
	want(t, res, 202)
	var first struct {
		Acceptance struct {
			ID     int64 `json:"id"`
			Change int64 `json:"change_id"`
		} `json:"acceptance"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &first)
	until(t, func() bool {
		st, e := lib.Port().Changes(ctx, []int64{first.Acceptance.Change})
		return e == nil && st[first.Acceptance.Change].State == "done"
	})
	if e = taglib.WriteTags(tracks[1], map[string][]string{"GENRE": {"Rock"}}, 0); e != nil {
		t.Fatal(e)
	}
	if _, e = app.DB.W.ExecContext(ctx, `UPDATE library_changes SET state='partial', error='source/Album/2.flac: locked' WHERE id=?`, first.Acceptance.Change); e != nil {
		t.Fatal(e)
	}
	if _, e = app.DB.W.ExecContext(ctx, `UPDATE library_change_files SET written=0 WHERE change_id=? AND path='source/Album/2.flac'`, first.Acceptance.Change); e != nil {
		t.Fatal(e)
	}
	if e = m.reconcile(ctx); e != nil {
		t.Fatal(e)
	}

	// Retry preview must plan only track 2, skipping already-written track 1.
	track1Before, e := os.ReadFile(tracks[0])
	if e != nil {
		t.Fatal(e)
	}
	retryPv := preview(t, r, proposal.ID, []string{"genre"})
	if len(retryPv.Files) != 1 || retryPv.Files[0].Path != "source/Album/2.flac" {
		t.Fatalf("retry preview files = %+v, want only source/Album/2.flac", retryPv.Files)
	}
	res = r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"genre"}, "digest": retryPv.Digest, "request_id": "retry"}, false)
	want(t, res, 202)
	var second struct {
		Acceptance struct {
			ID     int64 `json:"id"`
			Change int64 `json:"change_id"`
		} `json:"acceptance"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &second)
	until(t, func() bool {
		st, e := lib.Port().Changes(ctx, []int64{second.Acceptance.Change})
		return e == nil && st[second.Acceptance.Change].State == "done"
	})
	if e = m.reconcile(ctx); e != nil {
		t.Fatal(e)
	}
	track1After, e := os.ReadFile(tracks[0])
	if e != nil {
		t.Fatal(e)
	}
	if !bytes.Equal(track1Before, track1After) {
		t.Fatal("retry rewrote already-written track 1")
	}
	tags2, e := taglib.ReadTags(tracks[1])
	if e != nil {
		t.Fatal(e)
	}
	if !slices.Equal(tags2["GENRE"], []string{"Art Rock"}) {
		t.Fatalf("track 2 tags after retry = %v", tags2)
	}
	acceptances, e := getAcceptances(ctx, m.db.R, proposal.ID)
	if e != nil || len(acceptances) != 2 || acceptances[0].outcome().State != "partial" || acceptances[1].outcome().State != "done" || acceptances[1].outcome().Files != 1 || acceptances[1].outcome().Written != 1 {
		t.Fatalf("acceptances after retry = %+v %v", acceptances, e)
	}
}

func TestRealLibraryArtworkPartialRetryAndRequires(t *testing.T) {
	music := t.TempDir()
	dir := filepath.Join(music, "source", "Album")
	if e := os.MkdirAll(dir, 0755); e != nil {
		t.Fatal(e)
	}
	fixture, e := os.ReadFile(filepath.Join("..", "library", "tagio", "testdata", "track.flac"))
	if e != nil {
		t.Fatal(e)
	}
	tracks := []string{filepath.Join(dir, "1.flac"), filepath.Join(dir, "2.flac")}
	for i, file := range tracks {
		if e = os.WriteFile(file, fixture, 0644); e != nil {
			t.Fatal(e)
		}
		if e = taglib.WriteTags(file, map[string][]string{
			"TITLE": {fmt.Sprintf("Track %d", i+1)}, "TRACKNUMBER": {fmt.Sprintf("%d", i+1)},
			"ALBUM": {"Album"}, "ARTIST": {"Artist"}, "ALBUMARTIST": {"Artist"}, "GENRE": {"Rock"},
		}, 0); e != nil {
			t.Fatal(e)
		}
	}
	cfg := &config.Config{DataDir: t.TempDir(), MusicDir: music, AuthProvider: "none", AgentEnabled: true, TZ: time.UTC}
	lib := library.New()
	m := New()
	m.SetLibrary(lib.Port())
	app, e := platform.Open(cfg, dbtest.Discard, lib, m)
	if e != nil {
		t.Fatal(e)
	}
	if e = app.Migrate(context.Background()); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	libDone := make(chan error, 1)
	go func() { libDone <- lib.Run(ctx) }()
	app.Jobs.Poll = 5 * time.Millisecond
	jobDone := make(chan error, 1)
	go func() { jobDone <- app.Jobs.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if e := <-libDone; e != nil {
			t.Error(e)
		}
		if e := <-jobDone; e != nil {
			t.Error(e)
		}
		_ = app.Close()
	})
	var album libraryport.Album
	until(t, func() bool {
		page, e := lib.Port().Albums(ctx, libraryport.AlbumQuery{})
		if e != nil || len(page.Albums) != 1 {
			return false
		}
		album, e = lib.Port().Album(ctx, page.Albums[0].ID)
		return e == nil && len(album.Tracks) == 2
	})
	_, token, e := m.AddConnection(ctx, "Real agent", nil)
	if e != nil {
		t.Fatal(e)
	}
	r := &testRig{m: m, app: app, token: token, handler: app.HTTP()}
	res := r.call(t, "POST", "/api/agent/v1/runs", nil, true)
	want(t, res, 201)
	var boot struct {
		Run int64 `json:"run_id"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &boot)
	r.run = boot.Run

	var buf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.Set(x, y, color.RGBA{R: 30, G: 120, B: 200, A: 255})
		}
	}
	if e = png.Encode(&buf, img); e != nil {
		t.Fatal(e)
	}
	cover, e := lib.Port().PutCover(ctx, buf.Bytes())
	if e != nil {
		t.Fatal(e)
	}

	base := make([]BaseTrack, len(album.Tracks))
	for i, tr := range album.Tracks {
		base[i] = BaseTrack{TrackID: tr.ID, Revision: tr.Revision}
	}
	res = r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{
		"run_id": r.run, "album_id": album.ID, "title": "Cover", "reason": "Add cover",
		"base": base,
		"ops": []Op{
			{ID: "cover", Type: "cover", Action: "replace", Image: cover.ID, EveryTrack: true},
			{ID: "genre", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: album.Tracks[0].ID, Values: []string{"Jazz"}}}, Requires: []string{"cover"}},
		},
	}, true)
	want(t, res, 201)
	var proposal struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &proposal)
	path := fmt.Sprintf("/api/inbox/proposals/%d", proposal.ID)

	// Accept cover; once it finishes, restore track 2 to its original cover-free copy and mark the change partial.
	pv := preview(t, r, proposal.ID, []string{"cover"})
	res = r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"cover"}, "digest": pv.Digest, "request_id": "first"}, false)
	want(t, res, 202)
	var first struct {
		Acceptance struct {
			Change int64 `json:"change_id"`
		} `json:"acceptance"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &first)
	until(t, func() bool {
		st, e := lib.Port().Changes(ctx, []int64{first.Acceptance.Change})
		return e == nil && st[first.Acceptance.Change].State == "done"
	})
	track1Before, e := os.ReadFile(tracks[0])
	if e != nil {
		t.Fatal(e)
	}
	albumAfterFirst, e := lib.Port().Album(ctx, album.ID)
	if e != nil {
		t.Fatal(e)
	}
	track1RevBefore := albumAfterFirst.Tracks[0].Revision

	// Roll back track 2's embedded cover atomically so a background index walk
	// never observes an untagged fixture between writes.
	rollback := filepath.Join(dir, ".rollback.tmp")
	if e = os.WriteFile(rollback, fixture, 0644); e != nil {
		t.Fatal(e)
	}
	if e = taglib.WriteTags(rollback, map[string][]string{
		"TITLE": {"Track 2"}, "TRACKNUMBER": {"2"},
		"ALBUM": {"Album"}, "ARTIST": {"Artist"}, "ALBUMARTIST": {"Artist"}, "GENRE": {"Rock"},
	}, 0); e != nil {
		t.Fatal(e)
	}
	if e = os.Rename(rollback, tracks[1]); e != nil {
		t.Fatal(e)
	}
	if _, e = app.DB.W.ExecContext(ctx, `UPDATE library_changes SET state='partial', error='source/Album/2.flac: locked' WHERE id=?`, first.Acceptance.Change); e != nil {
		t.Fatal(e)
	}
	if _, e = app.DB.W.ExecContext(ctx, `UPDATE library_change_files SET written=0 WHERE change_id=? AND path='source/Album/2.flac'`, first.Acceptance.Change); e != nil {
		t.Fatal(e)
	}
	if e = m.reconcile(ctx); e != nil {
		t.Fatal(e)
	}

	// Cover is incomplete, so dependent genre alone is refused.
	want(t, r.call(t, "POST", path+"/preview", map[string]any{"revision": 1, "ops": []string{"genre"}}, false), 422)

	// Retry preview targets only track 2 and leaves track 1 and the folder cover alone.
	retryPv := preview(t, r, proposal.ID, []string{"cover"})
	if len(retryPv.Files) != 1 || retryPv.Files[0].Path != "source/Album/2.flac" || len(retryPv.Folder) != 0 {
		t.Fatalf("cover retry preview = %+v, want only track 2 and no folder ops", retryPv)
	}
	res = r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"cover"}, "digest": retryPv.Digest, "request_id": "retry"}, false)
	want(t, res, 202)
	var second struct {
		Acceptance struct {
			Change int64 `json:"change_id"`
		} `json:"acceptance"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &second)
	until(t, func() bool {
		st, e := lib.Port().Changes(ctx, []int64{second.Acceptance.Change})
		return e == nil && st[second.Acceptance.Change].State == "done"
	})
	track1After, e := os.ReadFile(tracks[0])
	if e != nil {
		t.Fatal(e)
	}
	if !bytes.Equal(track1Before, track1After) {
		t.Fatal("artwork retry rewrote already-matching track 1")
	}
	albumAfterRetry, e := lib.Port().Album(ctx, album.ID)
	if e != nil {
		t.Fatal(e)
	}
	if albumAfterRetry.Tracks[0].Revision != track1RevBefore {
		t.Fatalf("track 1 revision changed from %q to %q", track1RevBefore, albumAfterRetry.Tracks[0].Revision)
	}

	// Now simulate the partial acceptance still being linked to cover while every file holds the cover:
	// cover is unchanged and satisfies requires for genre.
	if _, e = app.DB.W.ExecContext(ctx, `UPDATE agents_ops SET acceptance_id=1 WHERE proposal_id=? AND op_id='cover'`, proposal.ID); e != nil {
		t.Fatal(e)
	}
	want(t, r.call(t, "POST", path+"/preview", map[string]any{"revision": 1, "ops": []string{"cover"}}, false), 422)
	depPv := preview(t, r, proposal.ID, []string{"genre"})
	want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"genre"}, "digest": depPv.Digest, "request_id": "dep"}, false), 202)
}

func TestRealLibraryReadOnlyPrerequisiteSatisfiesDependency(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory write permissions")
	}
	music := t.TempDir()
	disc1 := filepath.Join(music, "source", "Album", "Disc 1")
	disc2 := filepath.Join(music, "source", "Album", "Disc 2")
	for _, d := range []string{disc1, disc2} {
		if e := os.MkdirAll(d, 0755); e != nil {
			t.Fatal(e)
		}
	}
	fixture, e := os.ReadFile(filepath.Join("..", "library", "tagio", "testdata", "track.flac"))
	if e != nil {
		t.Fatal(e)
	}
	t1 := filepath.Join(disc1, "1.flac")
	t2 := filepath.Join(disc2, "2.flac")
	for i, file := range []string{t1, t2} {
		if e = os.WriteFile(file, fixture, 0644); e != nil {
			t.Fatal(e)
		}
		if e = taglib.WriteTags(file, map[string][]string{
			"TITLE": {fmt.Sprintf("Track %d", i+1)}, "TRACKNUMBER": {fmt.Sprintf("%d", i+1)},
			"DISCNUMBER": {fmt.Sprintf("%d", i+1)},
			"ALBUM":      {"Album"}, "ARTIST": {"Artist"}, "ALBUMARTIST": {"Artist"}, "GENRE": {"Rock"},
		}, 0); e != nil {
			t.Fatal(e)
		}
	}
	cfg := &config.Config{DataDir: t.TempDir(), MusicDir: music, AuthProvider: "none", AgentEnabled: true, TZ: time.UTC}
	lib := library.New()
	m := New()
	m.SetLibrary(lib.Port())
	app, e := platform.Open(cfg, dbtest.Discard, lib, m)
	if e != nil {
		t.Fatal(e)
	}
	if e = app.Migrate(context.Background()); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	libDone := make(chan error, 1)
	go func() { libDone <- lib.Run(ctx) }()
	app.Jobs.Poll = 5 * time.Millisecond
	jobDone := make(chan error, 1)
	go func() { jobDone <- app.Jobs.Start(ctx) }()
	t.Cleanup(func() {
		_ = os.Chmod(disc1, 0755)
		cancel()
		if e := <-libDone; e != nil {
			t.Error(e)
		}
		if e := <-jobDone; e != nil {
			t.Error(e)
		}
		_ = app.Close()
	})
	var album libraryport.Album
	until(t, func() bool {
		page, e := lib.Port().Albums(ctx, libraryport.AlbumQuery{})
		if e != nil || len(page.Albums) != 1 {
			return false
		}
		album, e = lib.Port().Album(ctx, page.Albums[0].ID)
		return e == nil && len(album.Tracks) == 2
	})
	var track1ID, track2ID int64
	base := make([]BaseTrack, len(album.Tracks))
	for i, tr := range album.Tracks {
		base[i] = BaseTrack{TrackID: tr.ID, Revision: tr.Revision}
		if filepath.Base(tr.Path) == "1.flac" {
			track1ID = tr.ID
		} else {
			track2ID = tr.ID
		}
	}
	_, token, e := m.AddConnection(ctx, "Real agent", nil)
	if e != nil {
		t.Fatal(e)
	}
	r := &testRig{m: m, app: app, token: token, handler: app.HTTP()}
	res := r.call(t, "POST", "/api/agent/v1/runs", nil, true)
	want(t, res, 201)
	var boot struct {
		Run int64 `json:"run_id"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &boot)
	r.run = boot.Run

	res = r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{
		"run_id": r.run, "album_id": album.ID, "title": "Multi-disc", "reason": "Tag both discs",
		"base": base,
		"ops": []Op{
			{ID: "a", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: track1ID, Values: []string{"Jazz"}}}},
			{ID: "b", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: track2ID, Values: []string{"Jazz"}}}},
			{ID: "both", Type: "tag", Field: "comment", Tracks: []OpTrack{{TrackID: track1ID, Values: []string{"Remastered"}}, {TrackID: track2ID, Values: []string{"Remastered"}}}},
			{ID: "c", Type: "tag", Field: "mood", Tracks: []OpTrack{{TrackID: track2ID, Values: []string{"Calm"}}}, Requires: []string{"a"}},
		},
	}, true)
	want(t, res, 201)
	var proposal struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &proposal)
	path := fmt.Sprintf("/api/inbox/proposals/%d", proposal.ID)

	// Accept a, b, and multi-file op both; roll back disc 2 and mark the change partial.
	pv := preview(t, r, proposal.ID, []string{"a", "b", "both"})
	res = r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"a", "b", "both"}, "digest": pv.Digest, "request_id": "first"}, false)
	want(t, res, 202)
	var first struct {
		Acceptance struct {
			Change int64 `json:"change_id"`
		} `json:"acceptance"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &first)
	until(t, func() bool {
		st, e := lib.Port().Changes(ctx, []int64{first.Acceptance.Change})
		return e == nil && st[first.Acceptance.Change].State == "done"
	})
	if e = taglib.WriteTags(t2, map[string][]string{"GENRE": {"Rock"}, "COMMENT": nil}, 0); e != nil {
		t.Fatal(e)
	}
	if _, e = app.DB.W.ExecContext(ctx, `UPDATE library_changes SET state='partial', error='disc2: locked' WHERE id=?`, first.Acceptance.Change); e != nil {
		t.Fatal(e)
	}
	if _, e = app.DB.W.ExecContext(ctx, `UPDATE library_change_files SET written=0 WHERE change_id=? AND path LIKE '%2.flac'`, first.Acceptance.Change); e != nil {
		t.Fatal(e)
	}
	if e = m.reconcile(ctx); e != nil {
		t.Fatal(e)
	}

	// Make Disc 1 read-only. Op a already holds its accepted value, so detail marks it unchanged,
	// dependent c on writable Disc 2 can be accepted, and retrying multi-file op both writes only Disc 2.
	if e = os.Chmod(disc1, 0555); e != nil {
		t.Fatal(e)
	}
	res = r.call(t, "GET", path, nil, false)
	want(t, res, 200)
	var detail struct {
		Live struct {
			Unchanged map[string]bool `json:"op_unchanged"`
		} `json:"live"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &detail)
	if !detail.Live.Unchanged["a"] || detail.Live.Unchanged["b"] || detail.Live.Unchanged["both"] {
		t.Fatalf("live.op_unchanged with read-only Disc 1 = %+v, want a=true b=false both=false", detail.Live.Unchanged)
	}
	depPv := preview(t, r, proposal.ID, []string{"c"})
	res = r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"c"}, "digest": depPv.Digest, "request_id": "dep-ro"}, false)
	want(t, res, 202)
	var depAcc struct {
		Acceptance struct {
			Change int64 `json:"change_id"`
		} `json:"acceptance"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &depAcc)
	until(t, func() bool {
		st, e := lib.Port().Changes(ctx, []int64{depAcc.Acceptance.Change})
		return e == nil && st[depAcc.Acceptance.Change].State == "done"
	})

	bothPv := preview(t, r, proposal.ID, []string{"both"})
	if len(bothPv.Files) != 1 || filepath.Base(bothPv.Files[0].Path) != "2.flac" {
		t.Fatalf("multi-file retry preview with read-only Disc 1 = %+v, want only 2.flac", bothPv.Files)
	}
	res = r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"both"}, "digest": bothPv.Digest, "request_id": "retry-both-ro"}, false)
	want(t, res, 202)
	var retryBoth struct {
		Acceptance struct {
			Change int64 `json:"change_id"`
		} `json:"acceptance"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &retryBoth)
	until(t, func() bool {
		st, e := lib.Port().Changes(ctx, []int64{retryBoth.Acceptance.Change})
		return e == nil && st[retryBoth.Acceptance.Change].State == "done"
	})
	tags2, e := taglib.ReadTags(t2)
	if e != nil {
		t.Fatal(e)
	}
	if !slices.Equal(tags2["COMMENT"], []string{"Remastered"}) {
		t.Fatalf("disc 2 tags after multi-file retry = %v", tags2)
	}
}

func needFFmpeg(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}
}

func waitChangeDone(t *testing.T, ctx context.Context, lib *library.Module, id int64) {
	t.Helper()
	until(t, func() bool {
		st, e := lib.Port().Changes(ctx, []int64{id})
		if e != nil {
			return false
		}
		if st[id].State == "failed" {
			t.Fatalf("change %d failed: %s", id, st[id].Error)
		}
		return st[id].State == "done"
	})
}

func TestPartialCoverRemovalFLACMultiPictureAndQueuedUndo(t *testing.T) {
	testPartialCoverRemovalMultiPictureAndQueuedUndo(t, "flac", "Front Cover")
}

func TestPartialCoverRemovalM4AMultiPictureAndQueuedUndo(t *testing.T) {
	// Tag writes to non-FLAC formats hash audio through ffmpeg.
	needFFmpeg(t)
	testPartialCoverRemovalMultiPictureAndQueuedUndo(t, "m4a", "")
}

func testPartialCoverRemovalMultiPictureAndQueuedUndo(t *testing.T, ext, picType string) {
	music := t.TempDir()
	dir := filepath.Join(music, "source", "Album")
	if e := os.MkdirAll(dir, 0755); e != nil {
		t.Fatal(e)
	}
	fixture, e := os.ReadFile(filepath.Join("..", "library", "tagio", "testdata", "track."+ext))
	if e != nil {
		t.Fatal(e)
	}
	t1 := filepath.Join(dir, "1."+ext)
	t2 := filepath.Join(dir, "2."+ext)
	if e = os.WriteFile(t1, fixture, 0644); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(t2, fixture, 0644); e != nil {
		t.Fatal(e)
	}
	makePNG := func(c color.RGBA) []byte {
		img := image.NewRGBA(image.Rect(0, 0, 16, 16))
		for y := range 16 {
			for x := range 16 {
				img.Set(x, y, c)
			}
		}
		var b bytes.Buffer
		if err := png.Encode(&b, img); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	pic1 := makePNG(color.RGBA{R: 200, A: 255})
	pic2 := makePNG(color.RGBA{B: 200, A: 255})
	for i, f := range []string{t1, t2} {
		if e = taglib.WriteTags(f, map[string][]string{"TITLE": {fmt.Sprintf("Track %d", i+1)}, "ALBUM": {"Album"}, "ARTIST": {"Artist"}, "ALBUMARTIST": {"Artist"}, "GENRE": {"Rock"}}, 0); e != nil {
			t.Fatal(e)
		}
		if e = taglib.WriteImageOptions(f, pic1, 0, picType, "", "image/png"); e != nil {
			t.Fatal(e)
		}
	}
	// Track 1 has a second front-matching picture that must survive retrying cover removal.
	if e = taglib.WriteImageOptions(t1, pic2, 1, picType, "", "image/png"); e != nil {
		t.Fatal(e)
	}
	cfg := &config.Config{DataDir: t.TempDir(), MusicDir: music, AuthProvider: "none", AgentEnabled: true, TZ: time.UTC}
	lib := library.New()
	m := New()
	m.SetLibrary(lib.Port())
	app, e := platform.Open(cfg, dbtest.Discard, lib, m)
	if e != nil {
		t.Fatal(e)
	}
	if e = app.Migrate(context.Background()); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	libDone := make(chan error, 1)
	go func() { libDone <- lib.Run(ctx) }()
	app.Jobs.Poll = 5 * time.Millisecond
	jobDone := make(chan error, 1)
	go func() { jobDone <- app.Jobs.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if e := <-libDone; e != nil {
			t.Error(e)
		}
		if e := <-jobDone; e != nil {
			t.Error(e)
		}
		_ = app.Close()
	})
	var album libraryport.Album
	until(t, func() bool {
		page, e := lib.Port().Albums(ctx, libraryport.AlbumQuery{})
		if e != nil || len(page.Albums) != 1 {
			return false
		}
		album, e = lib.Port().Album(ctx, page.Albums[0].ID)
		return e == nil && len(album.Tracks) == 2
	})
	track2Name := "2." + ext
	var track2ID int64
	base := make([]BaseTrack, len(album.Tracks))
	for i, tr := range album.Tracks {
		base[i] = BaseTrack{TrackID: tr.ID, Revision: tr.Revision}
		if filepath.Base(tr.Path) == track2Name {
			track2ID = tr.ID
		}
	}
	_, token, e := m.AddConnection(ctx, "Real agent", nil)
	if e != nil {
		t.Fatal(e)
	}
	r := &testRig{m: m, app: app, token: token, handler: app.HTTP()}
	res := r.call(t, "POST", "/api/agent/v1/runs", nil, true)
	want(t, res, 201)
	var boot struct {
		Run int64 `json:"run_id"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &boot)
	r.run = boot.Run

	res = r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{
		"run_id": r.run, "album_id": album.ID, "title": "Remove cover", "reason": "Remove embedded cover",
		"base": base,
		"ops": []Op{
			{ID: "cover", Type: "cover", Action: "remove"},
			{ID: "genre", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: track2ID, Values: []string{"Jazz"}}}, Requires: []string{"cover"}},
		},
	}, true)
	want(t, res, 201)
	var proposal struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &proposal)
	path := fmt.Sprintf("/api/inbox/proposals/%d", proposal.ID)

	pv := preview(t, r, proposal.ID, []string{"cover"})
	res = r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"cover"}, "digest": pv.Digest, "request_id": "cover-1"}, false)
	want(t, res, 202)
	var first struct {
		Acceptance struct {
			Change int64 `json:"change_id"`
		} `json:"acceptance"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &first)
	waitChangeDone(t, ctx, lib, first.Acceptance.Change)

	// Simulate partial outcome: track 1 already lost pic1 (keeping pic2), while track 2 failed and still has pic1.
	if e = taglib.WriteImageOptions(t2, pic1, 0, picType, "", "image/png"); e != nil {
		t.Fatal(e)
	}
	if _, e = app.DB.W.ExecContext(ctx, `UPDATE library_changes SET state='partial', error=? WHERE id=?`, track2Name+": locked", first.Acceptance.Change); e != nil {
		t.Fatal(e)
	}
	if _, e = app.DB.W.ExecContext(ctx, `UPDATE library_change_files SET written=0 WHERE change_id=? AND path LIKE ?`, first.Acceptance.Change, "%"+track2Name); e != nil {
		t.Fatal(e)
	}
	if e = m.reconcile(ctx); e != nil {
		t.Fatal(e)
	}

	// Retry preview must plan only track 2 and leave track 1's second picture alone.
	retryPv := preview(t, r, proposal.ID, []string{"cover"})
	if len(retryPv.Files) != 1 || filepath.Base(retryPv.Files[0].Path) != track2Name {
		t.Fatalf("cover retry preview files = %+v, want only %s", retryPv.Files, track2Name)
	}
	res = r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"cover"}, "digest": retryPv.Digest, "request_id": "cover-2"}, false)
	want(t, res, 202)
	var second struct {
		Acceptance struct {
			Change int64 `json:"change_id"`
		} `json:"acceptance"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &second)
	waitChangeDone(t, ctx, lib, second.Acceptance.Change)

	// Verify track 1 kept pic2 and track 2 has no pictures left.
	gotPic1, e := taglib.ReadImageOptions(t1, 0)
	if e != nil || !bytes.Equal(gotPic1, pic2) {
		t.Fatalf("1.%s remaining picture mismatch: err=%v len=%d", ext, e, len(gotPic1))
	}
	if props2, e := taglib.ReadProperties(t2); e != nil || len(props2.Images) != 0 {
		t.Fatalf("2.%s pictures after retry: %+v %v", ext, props2.Images, e)
	}

	// Even if the retry change were marked partial after track 2 landed, cover still matches
	// (because track 1's earlier cover deletion is recorded) and unblocks dependent genre.
	if _, e = app.DB.W.ExecContext(ctx, `UPDATE library_changes SET state='partial', error='simulated' WHERE id=?`, second.Acceptance.Change); e != nil {
		t.Fatal(e)
	}
	if e = m.reconcile(ctx); e != nil {
		t.Fatal(e)
	}
	res = r.call(t, "GET", path, nil, false)
	want(t, res, 200)
	var detail struct {
		Live struct {
			Unchanged map[string]bool `json:"op_unchanged"`
		} `json:"live"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &detail)
	if !detail.Live.Unchanged["cover"] {
		t.Fatalf("live.op_unchanged[cover] = false with 1.%s's second picture remaining, want true", ext)
	}
	// Dependent genre is allowed now, but a queued undo of second.Acceptance.Change blocks it.
	depPv := preview(t, r, proposal.ID, []string{"genre"})
	if _, e = app.DB.W.ExecContext(ctx, `INSERT INTO library_changes(kind, target, album_id, folder, title, artist, state, request, conflicts, created_at, author) VALUES('undo', ?, ?, 'source/Album', 'Album', 'Artist', 'queued', '{}', '[]', '2026-12-02T00:00:00Z', 'web')`, second.Acceptance.Change, album.ID); e != nil {
		t.Fatal(e)
	}
	want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"genre"}, "digest": depPv.Digest, "request_id": "dep-undoing"}, false), 422)
}

func TestDetailEvaluatesRetryMatchesWhenProposalRegrouped(t *testing.T) {
	music := t.TempDir()
	dir := filepath.Join(music, "source", "Album")
	if e := os.MkdirAll(dir, 0755); e != nil {
		t.Fatal(e)
	}
	fixture, e := os.ReadFile(filepath.Join("..", "library", "tagio", "testdata", "track.flac"))
	if e != nil {
		t.Fatal(e)
	}
	t1 := filepath.Join(dir, "1.flac")
	t2 := filepath.Join(dir, "2.flac")
	if e = os.WriteFile(t1, fixture, 0644); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(t2, fixture, 0644); e != nil {
		t.Fatal(e)
	}
	for i, f := range []string{t1, t2} {
		if e = taglib.WriteTags(f, map[string][]string{"TITLE": {fmt.Sprintf("Track %d", i+1)}, "ALBUM": {"Album"}, "ARTIST": {"Artist"}, "ALBUMARTIST": {"Artist"}, "GENRE": {"Rock"}}, 0); e != nil {
			t.Fatal(e)
		}
	}
	cfg := &config.Config{DataDir: t.TempDir(), MusicDir: music, AuthProvider: "none", AgentEnabled: true, TZ: time.UTC}
	lib := library.New()
	m := New()
	m.SetLibrary(lib.Port())
	app, e := platform.Open(cfg, dbtest.Discard, lib, m)
	if e != nil {
		t.Fatal(e)
	}
	if e = app.Migrate(context.Background()); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	libDone := make(chan error, 1)
	go func() { libDone <- lib.Run(ctx) }()
	app.Jobs.Poll = 5 * time.Millisecond
	jobDone := make(chan error, 1)
	go func() { jobDone <- app.Jobs.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if e := <-libDone; e != nil {
			t.Error(e)
		}
		if e := <-jobDone; e != nil {
			t.Error(e)
		}
		_ = app.Close()
	})
	var album libraryport.Album
	until(t, func() bool {
		page, e := lib.Port().Albums(ctx, libraryport.AlbumQuery{})
		if e != nil || len(page.Albums) != 1 {
			return false
		}
		album, e = lib.Port().Album(ctx, page.Albums[0].ID)
		return e == nil && len(album.Tracks) == 2
	})
	var track1ID, track2ID int64
	base := make([]BaseTrack, len(album.Tracks))
	for i, tr := range album.Tracks {
		base[i] = BaseTrack{TrackID: tr.ID, Revision: tr.Revision}
		if filepath.Base(tr.Path) == "1.flac" {
			track1ID = tr.ID
		} else {
			track2ID = tr.ID
		}
	}
	_, token, e := m.AddConnection(ctx, "Real agent", nil)
	if e != nil {
		t.Fatal(e)
	}
	r := &testRig{m: m, app: app, token: token, handler: app.HTTP()}
	res := r.call(t, "POST", "/api/agent/v1/runs", nil, true)
	want(t, res, 201)
	var boot struct {
		Run int64 `json:"run_id"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &boot)
	r.run = boot.Run

	res = r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{
		"run_id": r.run, "album_id": album.ID, "title": "Split retry", "reason": "Test regrouped detail",
		"base": base,
		"ops": []Op{
			{ID: "a", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: track1ID, Values: []string{"Jazz"}}}},
			{ID: "b", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: track2ID, Values: []string{"Blues"}}}},
		},
	}, true)
	want(t, res, 201)
	var proposal struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &proposal)
	path := fmt.Sprintf("/api/inbox/proposals/%d", proposal.ID)

	pv := preview(t, r, proposal.ID, []string{"a", "b"})
	res = r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"a", "b"}, "digest": pv.Digest, "request_id": "split-1"}, false)
	want(t, res, 202)
	var first struct {
		Acceptance struct {
			Change int64 `json:"change_id"`
		} `json:"acceptance"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &first)
	until(t, func() bool {
		st, e := lib.Port().Changes(ctx, []int64{first.Acceptance.Change})
		return e == nil && st[first.Acceptance.Change].State == "done"
	})

	// Roll back track 2, split track 1 onto a different album, and re-index so proposal current_id == 0.
	if e = taglib.WriteTags(t1, map[string][]string{"ALBUM": {"Album Split"}}, 0); e != nil {
		t.Fatal(e)
	}
	if e = taglib.WriteTags(t2, map[string][]string{"GENRE": {"Rock"}}, 0); e != nil {
		t.Fatal(e)
	}
	if _, e = app.DB.W.ExecContext(ctx, `UPDATE library_changes SET state='partial', error='2.flac: locked' WHERE id=?`, first.Acceptance.Change); e != nil {
		t.Fatal(e)
	}
	if _, e = app.DB.W.ExecContext(ctx, `UPDATE library_change_files SET written=0 WHERE change_id=? AND path LIKE '%2.flac'`, first.Acceptance.Change); e != nil {
		t.Fatal(e)
	}
	want(t, r.call(t, "POST", "/api/library/index", nil, false), 202)
	until(t, func() bool {
		page, e := lib.Port().Albums(ctx, libraryport.AlbumQuery{})
		return e == nil && len(page.Albums) == 2
	})
	if e = m.reconcile(ctx); e != nil {
		t.Fatal(e)
	}

	res = r.call(t, "GET", path, nil, false)
	want(t, res, 200)
	var detail struct {
		Album struct {
			CurrentID int64 `json:"current_id"`
		} `json:"album"`
		Live struct {
			Refusal   *libraryport.Refusal `json:"refusal"`
			Unchanged map[string]bool      `json:"op_unchanged"`
		} `json:"live"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &detail)
	if detail.Album.CurrentID != 0 {
		t.Fatalf("album.current_id = %d, want 0 after split", detail.Album.CurrentID)
	}
	if detail.Live.Refusal == nil || detail.Live.Refusal.Reason != "regrouped" {
		t.Fatalf("live.refusal = %+v, want regrouped", detail.Live.Refusal)
	}
	if !detail.Live.Unchanged["a"] || detail.Live.Unchanged["b"] {
		t.Fatalf("live.op_unchanged = %+v, want a=true b=false", detail.Live.Unchanged)
	}
	want(t, r.call(t, "POST", path+"/preview", map[string]any{"revision": 1, "ops": []string{"a"}}, false), 422)
}

func TestRealLibraryHonorsRaisedAlbumsPageAndEditsLimits(t *testing.T) {
	music := t.TempDir()
	dir := filepath.Join(music, "Artist", "Album")
	if e := os.MkdirAll(dir, 0755); e != nil {
		t.Fatal(e)
	}
	fixture, e := os.ReadFile(filepath.Join("..", "library", "tagio", "testdata", "track.flac"))
	if e != nil {
		t.Fatal(e)
	}
	const trackCount = 41
	for i := 1; i <= trackCount; i++ {
		f := filepath.Join(dir, fmt.Sprintf("%02d.flac", i))
		if e = os.WriteFile(f, fixture, 0644); e != nil {
			t.Fatal(e)
		}
		if e = taglib.WriteTags(f, map[string][]string{"TITLE": {fmt.Sprintf("Track %d", i)}, "ALBUM": {"Big Album"}, "ARTIST": {"Artist"}, "ALBUMARTIST": {"Artist"}, "GENRE": {"Rock"}}, 0); e != nil {
			t.Fatal(e)
		}
	}

	limits := config.DefaultAgentLimits()
	limits.MaxAlbumsPage = 105
	limits.MaxEdits = 2100
	cfg := &config.Config{DataDir: t.TempDir(), MusicDir: music, AuthProvider: "none", AgentEnabled: true, AgentLimits: limits, TZ: time.UTC}
	lib := library.New()
	m := New()
	m.SetLibrary(lib.Port())
	app, e := platform.Open(cfg, dbtest.Discard, lib, m)
	if e != nil {
		t.Fatal(e)
	}
	if e = app.Migrate(context.Background()); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	libDone := make(chan error, 1)
	go func() { libDone <- lib.Run(ctx) }()
	stopped := false
	stopFirst := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		if e := <-libDone; e != nil {
			t.Error(e)
		}
		_ = app.Close()
	}
	t.Cleanup(stopFirst)

	var album libraryport.Album
	until(t, func() bool {
		page, e := lib.Port().Albums(ctx, libraryport.AlbumQuery{})
		if e != nil || len(page.Albums) != 1 {
			return false
		}
		album, e = lib.Port().Album(ctx, page.Albums[0].ID)
		return e == nil && len(album.Tracks) == trackCount
	})

	_, token, e := m.AddConnection(ctx, "Raised limits agent", nil)
	if e != nil {
		t.Fatal(e)
	}
	r := &testRig{m: m, app: app, token: token, handler: app.HTTP()}
	runRes := r.call(t, "POST", "/api/agent/v1/runs", nil, true)
	want(t, runRes, 201)
	var boot struct {
		Run int64 `json:"run_id"`
	}
	_ = json.Unmarshal(runRes.Body.Bytes(), &boot)

	// Default albums request (uses MaxAlbumsPage=105) and explicit limit=105 both succeed; 106 fails with 400.
	want(t, r.call(t, "GET", "/api/agent/v1/albums", nil, true), 200)
	want(t, r.call(t, "GET", "/api/agent/v1/albums?limit=105", nil, true), 200)
	want(t, r.call(t, "GET", "/api/agent/v1/albums?limit=106", nil, true), 400)

	// Proposal with 50 ops * 41 tracks = 2050 edits (> default 2000, <= configured 2100) succeeds through real library planner and preview.
	base := make([]BaseTrack, len(album.Tracks))
	opTracks := make([]OpTrack, len(album.Tracks))
	for i, tr := range album.Tracks {
		base[i] = BaseTrack{TrackID: tr.ID, Revision: tr.Revision}
		opTracks[i] = OpTrack{TrackID: tr.ID, Values: []string{"v"}}
	}
	ops := make([]Op, 50)
	opIDs := make([]string, 50)
	for i := range ops {
		id := fmt.Sprintf("k-%d", i)
		opIDs[i] = id
		ops[i] = Op{ID: id, Type: "tag", TagKey: fmt.Sprintf("CUSTOM_%d", i), Tracks: opTracks}
	}
	propRes := r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{
		"run_id": boot.Run, "album_id": album.ID, "title": "Large proposal", "reason": "Over 2000 edits",
		"base": base, "ops": ops,
	}, true)
	want(t, propRes, 201)
	var prop struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(propRes.Body.Bytes(), &prop)
	previewRes := r.call(t, "POST", fmt.Sprintf("/api/inbox/proposals/%d/preview", prop.ID), map[string]any{"revision": 1, "ops": opIDs}, false)
	want(t, previewRes, 200)
	var prevBody struct {
		Refusal *libraryport.Refusal `json:"refusal"`
	}
	if err := json.Unmarshal(previewRes.Body.Bytes(), &prevBody); err != nil {
		t.Fatal(err)
	}
	if prevBody.Refusal != nil {
		t.Fatalf("preview refused raised-limit proposal: %+v", prevBody.Refusal)
	}

	// Ordinary library Save still caps at 2000 edits.
	saveTracks := make([]map[string]any, len(album.Tracks))
	edits := make([]map[string]any, 50)
	for i := range edits {
		edits[i] = map[string]any{"key": fmt.Sprintf("CUSTOM_%d", i), "values": []string{"v"}}
	}
	for i, tr := range album.Tracks {
		saveTracks[i] = map[string]any{"id": tr.ID, "revision": tr.Revision, "edits": edits}
	}
	want(t, r.call(t, "POST", fmt.Sprintf("/api/library/albums/%d/save", album.ID), map[string]any{"tracks": saveTracks}, false), 400)

	// Restarting with MaxEdits lowered back to 2000 still allows previewing, reading,
	// and submitting a text-only revision on the existing 2050-edit proposal.
	stopFirst()

	lowered := config.DefaultAgentLimits()
	cfg2 := &config.Config{DataDir: cfg.DataDir, MusicDir: music, AuthProvider: "none", AgentEnabled: true, AgentLimits: lowered, TZ: time.UTC}
	lib2 := library.New()
	m2 := New()
	m2.SetLibrary(lib2.Port())
	app2, e := platform.Open(cfg2, dbtest.Discard, lib2, m2)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = app2.Close() })
	r2 := &testRig{m: m2, app: app2, token: token, handler: app2.HTTP()}

	detailRes := r2.call(t, "GET", fmt.Sprintf("/api/inbox/proposals/%d", prop.ID), nil, false)
	want(t, detailRes, 200)
	var detailBody struct {
		Live struct {
			Refusal *libraryport.Refusal `json:"refusal"`
		} `json:"live"`
	}
	if err := json.Unmarshal(detailRes.Body.Bytes(), &detailBody); err != nil {
		t.Fatal(err)
	}
	if detailBody.Live.Refusal != nil {
		t.Fatalf("live detail refused grandfathered proposal after lowering MaxEdits: %+v", detailBody.Live.Refusal)
	}

	previewRes2 := r2.call(t, "POST", fmt.Sprintf("/api/inbox/proposals/%d/preview", prop.ID), map[string]any{"revision": 1, "ops": opIDs}, false)
	want(t, previewRes2, 200)
	var prevBody2 struct {
		Refusal *libraryport.Refusal `json:"refusal"`
	}
	if err := json.Unmarshal(previewRes2.Body.Bytes(), &prevBody2); err != nil {
		t.Fatal(err)
	}
	if prevBody2.Refusal != nil {
		t.Fatalf("preview refused grandfathered proposal after lowering MaxEdits: %+v", prevBody2.Refusal)
	}

	runRes2 := r2.call(t, "POST", "/api/agent/v1/runs", nil, true)
	want(t, runRes2, 201)
	var boot2 struct {
		Run int64 `json:"run_id"`
	}
	_ = json.Unmarshal(runRes2.Body.Bytes(), &boot2)
	want(t, r2.call(t, "POST", fmt.Sprintf("/api/agent/v1/proposals/%d/revisions", prop.ID), map[string]any{
		"run_id": boot2.Run, "parent_revision": 1, "title": "Large proposal", "reason": "Updated explanation",
		"base": base, "ops": ops,
	}, true), 201)
}
