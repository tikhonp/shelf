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

func makePNG(t *testing.T, size int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	for y := range size {
		for x := range size {
			img.Set(x, y, c)
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

type realRig struct {
	*testRig
	t     *testing.T
	ctx   context.Context
	music string
	lib   *library.Module
	album libraryport.Album
}

func newRealRig(t *testing.T, wantTracks int, prepare func(music string)) *realRig {
	t.Helper()
	music := t.TempDir()
	prepare(music)
	cfg := &config.Config{DataDir: t.TempDir(), MusicDir: music, AuthProvider: "none", AgentEnabled: true, TZ: time.UTC}
	lib := library.New()
	m := New()
	m.SetLibrary(lib.Port())
	app, err := platform.Open(cfg, dbtest.Discard, lib, m)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	libDone := make(chan error, 1)
	go func() { libDone <- lib.Run(ctx) }()
	app.Jobs.Poll = 5 * time.Millisecond
	jobDone := make(chan error, 1)
	go func() { jobDone <- app.Jobs.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-libDone; err != nil {
			t.Error(err)
		}
		if err := <-jobDone; err != nil {
			t.Error(err)
		}
		_ = app.Close()
	})
	var album libraryport.Album
	until(t, func() bool {
		page, err := lib.Port().Albums(ctx, libraryport.AlbumQuery{})
		if err != nil || len(page.Albums) != 1 {
			return false
		}
		album, err = lib.Port().Album(ctx, page.Albums[0].ID)
		return err == nil && len(album.Tracks) == wantTracks
	})
	_, token, err := m.AddConnection(ctx, "Real agent", nil)
	if err != nil {
		t.Fatal(err)
	}
	r := &testRig{m: m, app: app, token: token, handler: app.HTTP()}
	res := r.call(t, "POST", "/api/agent/v1/runs", nil, true)
	want(t, res, 201)
	var boot struct {
		Run int64 `json:"run_id"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &boot)
	r.run = boot.Run
	return &realRig{testRig: r, t: t, ctx: ctx, music: music, lib: lib, album: album}
}

func writeFixtureTrack(t *testing.T, ext, dst string, tags map[string][]string) []byte {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	fx, err := os.ReadFile(filepath.Join("..", "library", "tagio", "testdata", "track."+ext))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, fx, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := taglib.WriteTags(dst, tags, 0); err != nil {
		t.Fatal(err)
	}
	return fx
}

func (r *realRig) base() []BaseTrack {
	out := make([]BaseTrack, len(r.album.Tracks))
	for i, tr := range r.album.Tracks {
		out[i] = BaseTrack{TrackID: tr.ID, Revision: tr.Revision}
	}
	return out
}

func (r *realRig) trackID(base string) int64 {
	for _, tr := range r.album.Tracks {
		if filepath.Base(tr.Path) == base {
			return tr.ID
		}
	}
	r.t.Fatalf("track %s not found", base)
	return 0
}

func (r *realRig) propose(title, reason string, base []BaseTrack, ops []Op) int64 {
	r.t.Helper()
	res := r.call(r.t, "POST", "/api/agent/v1/proposals", map[string]any{
		"run_id": r.run, "album_id": r.album.ID, "title": title, "reason": reason, "base": base, "ops": ops,
	}, true)
	want(r.t, res, 201)
	var p struct{ ID int64 }
	_ = json.Unmarshal(res.Body.Bytes(), &p)
	return p.ID
}

func (r *realRig) acceptAndWait(propID int64, ops []string, reqID string) int64 {
	r.t.Helper()
	pv := preview(r.t, r.testRig, propID, ops)
	res := r.call(r.t, "POST", fmt.Sprintf("/api/inbox/proposals/%d/accept", propID), map[string]any{
		"revision": 1, "ops": ops, "digest": pv.Digest, "request_id": reqID,
	}, false)
	want(r.t, res, 202)
	var out struct {
		Acceptance struct {
			Change int64 `json:"change_id"`
		} `json:"acceptance"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &out)
	r.waitChangeDone(out.Acceptance.Change)
	return out.Acceptance.Change
}

func (r *realRig) waitChangeDone(id int64) {
	r.t.Helper()
	until(r.t, func() bool {
		st, err := r.lib.Port().Changes(r.ctx, []int64{id})
		if err != nil {
			return false
		}
		if st[id].State == "failed" {
			r.t.Fatalf("change %d failed: %s", id, st[id].Error)
		}
		return st[id].State == "done"
	})
}

func (r *realRig) markPartial(changeID int64, errMsg, pathLike string) {
	r.t.Helper()
	if _, err := r.app.DB.W.ExecContext(r.ctx, `UPDATE library_changes SET state='partial', error=? WHERE id=?`, errMsg, changeID); err != nil {
		r.t.Fatal(err)
	}
	if pathLike != "" {
		if _, err := r.app.DB.W.ExecContext(r.ctx, `UPDATE library_change_files SET written=0 WHERE change_id=? AND path LIKE ?`, changeID, pathLike); err != nil {
			r.t.Fatal(err)
		}
	}
	if err := r.m.reconcile(r.ctx); err != nil {
		r.t.Fatal(err)
	}
}

func TestRealLibraryProposalAcceptAndArtwork(t *testing.T) {
	var dir, audio string
	r := newRealRig(t, 1, func(music string) {
		dir = filepath.Join(music, "source", "Album")
		audio = filepath.Join(dir, "1.flac")
		writeFixtureTrack(t, "flac", audio, map[string][]string{"TITLE": {"Track"}, "ALBUM": {"Album"}, "ARTIST": {"Artist"}, "ALBUMARTIST": {"Artist"}, "GENRE": {"Rock"}})
	})
	before, _ := os.ReadFile(audio)
	tr0 := r.album.Tracks[0]
	propID := r.propose("Specific genre", "More precise genre", r.base(), []Op{
		{ID: "genre", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: tr0.ID, Values: []string{"Art Rock"}}}},
		{ID: "mood", Type: "tag", TagKey: "MOOD", Tracks: []OpTrack{{TrackID: tr0.ID, Values: []string{"Calm"}}}},
	})
	if after, _ := os.ReadFile(audio); !bytes.Equal(before, after) {
		t.Fatal("proposal changed real file")
	}

	res := r.call(t, "GET", fmt.Sprintf("/api/inbox/proposals/%d", propID), nil, false)
	want(t, res, 200)
	var shown struct {
		Live struct {
			Before map[string]map[string][]string `json:"before"`
		} `json:"live"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &shown)
	tid := fmt.Sprint(tr0.ID)
	if g, md := shown.Live.Before["genre"][tid], shown.Live.Before["mood"][tid]; !slices.Equal(g, []string{"Rock"}) || md == nil || len(md) != 0 {
		t.Fatalf("values now %+v", shown.Live.Before)
	}

	r.acceptAndWait(propID, []string{"genre"}, "real-write")
	tags, err := taglib.ReadTags(audio)
	if err != nil || !slices.Equal(tags["GENRE"], []string{"Art Rock"}) || len(tags["MOOD"]) != 0 {
		t.Fatalf("selected field write %v %v", tags, err)
	}
	if err := r.m.reconcile(r.ctx); err != nil {
		t.Fatal(err)
	}
	want(t, r.call(t, "GET", fmt.Sprintf("/api/inbox/proposals/%d", propID), nil, false), 200)

	album, err := r.lib.Port().Album(r.ctx, r.album.ID)
	if err != nil {
		t.Fatal(err)
	}
	res = r.call(t, "POST", fmt.Sprintf("/api/library/albums/%d/save", album.ID), map[string]any{
		"tracks": []map[string]any{{"id": album.Tracks[0].ID, "revision": album.Tracks[0].Revision, "edits": []map[string]any{{"key": "MOOD", "values": []string{"Calm"}}}}},
	}, false)
	want(t, res, 202)
	var ordinary struct{ ID int64 }
	_ = json.Unmarshal(res.Body.Bytes(), &ordinary)
	r.waitChangeDone(ordinary.ID)
	if err := r.m.reconcile(r.ctx); err != nil {
		t.Fatal(err)
	}
	if as, err := getAcceptances(r.ctx, r.m.db.R, propID); err != nil || len(as) != 2 || as[1].ChangeID != ordinary.ID || !as[1].ViaSave || as[1].outcome().State != "done" {
		t.Fatalf("Save acceptances %+v %v", as, err)
	}
	want(t, r.call(t, "GET", "/api/agent/v1/history?after=0", nil, true), 200)

	imgBytes := makePNG(t, 8, color.RGBA{R: 255, A: 255})
	img, err := r.lib.Port().PutCover(r.ctx, imgBytes)
	if err != nil {
		t.Fatal(err)
	}
	album, _ = r.lib.Port().Album(r.ctx, r.album.ID)
	covProp := r.propose("Artwork", "More precise genre", []BaseTrack{{TrackID: album.Tracks[0].ID, Revision: album.Tracks[0].Revision}},
		[]Op{{ID: "cover", Type: "cover", Action: "replace", Image: img.ID}})
	r.acceptAndWait(covProp, []string{"cover"}, "real-cover")
	if stored, err := os.ReadFile(filepath.Join(dir, "cover.png")); err != nil || !bytes.Equal(stored, imgBytes) {
		t.Fatalf("accepted artwork missing: %v", err)
	}
	want(t, r.call(t, http.MethodPost, fmt.Sprintf("/api/inbox/proposals/%d/accept", covProp), map[string]any{}, true), 401)
}

func TestRealLibraryPartialAcceptanceRetry(t *testing.T) {
	var tracks []string
	r := newRealRig(t, 2, func(music string) {
		dir := filepath.Join(music, "source", "Album")
		tracks = []string{filepath.Join(dir, "1.flac"), filepath.Join(dir, "2.flac")}
		for i, p := range tracks {
			writeFixtureTrack(t, "flac", p, map[string][]string{
				"TITLE": {fmt.Sprintf("Track %d", i+1)}, "ALBUM": {"Album"}, "ARTIST": {"Artist"}, "ALBUMARTIST": {"Artist"}, "GENRE": {"Rock"},
			})
		}
	})
	opTracks := make([]OpTrack, len(r.album.Tracks))
	for i, tr := range r.album.Tracks {
		opTracks[i] = OpTrack{TrackID: tr.ID, Values: []string{"Art Rock"}}
	}
	propID := r.propose("Genre", "Update genre", r.base(), []Op{{ID: "genre", Type: "tag", Field: "genre", Tracks: opTracks}})
	change1 := r.acceptAndWait(propID, []string{"genre"}, "first")

	if err := taglib.WriteTags(tracks[1], map[string][]string{"GENRE": {"Rock"}}, 0); err != nil {
		t.Fatal(err)
	}
	r.markPartial(change1, "source/Album/2.flac: locked", "source/Album/2.flac")

	track1Before, _ := os.ReadFile(tracks[0])
	if retryPv := preview(t, r.testRig, propID, []string{"genre"}); len(retryPv.Files) != 1 || retryPv.Files[0].Path != "source/Album/2.flac" {
		t.Fatalf("retry preview files = %+v", retryPv.Files)
	}
	r.acceptAndWait(propID, []string{"genre"}, "retry")
	if err := r.m.reconcile(r.ctx); err != nil {
		t.Fatal(err)
	}
	if track1After, _ := os.ReadFile(tracks[0]); !bytes.Equal(track1Before, track1After) {
		t.Fatal("retry rewrote already-written track 1")
	}
	if tags2, err := taglib.ReadTags(tracks[1]); err != nil || !slices.Equal(tags2["GENRE"], []string{"Art Rock"}) {
		t.Fatalf("track 2 tags = %v %v", tags2, err)
	}
	if as, err := getAcceptances(r.ctx, r.m.db.R, propID); err != nil || len(as) != 2 || as[0].outcome().State != "partial" || as[1].outcome().State != "done" || as[1].outcome().Files != 1 || as[1].outcome().Written != 1 {
		t.Fatalf("acceptances = %+v %v", as, err)
	}
}

func TestRealLibraryArtworkPartialRetryAndRequires(t *testing.T) {
	var dir string
	var tracks []string
	var fx []byte
	r := newRealRig(t, 2, func(music string) {
		dir = filepath.Join(music, "source", "Album")
		tracks = []string{filepath.Join(dir, "1.flac"), filepath.Join(dir, "2.flac")}
		for i, p := range tracks {
			fx = writeFixtureTrack(t, "flac", p, map[string][]string{
				"TITLE": {fmt.Sprintf("Track %d", i+1)}, "TRACKNUMBER": {fmt.Sprintf("%d", i+1)},
				"ALBUM": {"Album"}, "ARTIST": {"Artist"}, "ALBUMARTIST": {"Artist"}, "GENRE": {"Rock"},
			})
		}
	})
	cover, err := r.lib.Port().PutCover(r.ctx, makePNG(t, 16, color.RGBA{R: 30, G: 120, B: 200, A: 255}))
	if err != nil {
		t.Fatal(err)
	}
	propID := r.propose("Cover", "Add cover", r.base(), []Op{
		{ID: "cover", Type: "cover", Action: "replace", Image: cover.ID, EveryTrack: true},
		{ID: "genre", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: r.album.Tracks[0].ID, Values: []string{"Jazz"}}}, Requires: []string{"cover"}},
	})
	path := fmt.Sprintf("/api/inbox/proposals/%d", propID)
	change1 := r.acceptAndWait(propID, []string{"cover"}, "first")

	track1Before, _ := os.ReadFile(tracks[0])
	albumAfterFirst, _ := r.lib.Port().Album(r.ctx, r.album.ID)
	track1RevBefore := albumAfterFirst.Tracks[0].Revision

	rollback := filepath.Join(dir, ".rollback.tmp")
	_ = os.WriteFile(rollback, fx, 0o644)
	_ = taglib.WriteTags(rollback, map[string][]string{"TITLE": {"Track 2"}, "TRACKNUMBER": {"2"}, "ALBUM": {"Album"}, "ARTIST": {"Artist"}, "ALBUMARTIST": {"Artist"}, "GENRE": {"Rock"}}, 0)
	if err := os.Rename(rollback, tracks[1]); err != nil {
		t.Fatal(err)
	}
	r.markPartial(change1, "source/Album/2.flac: locked", "source/Album/2.flac")

	want(t, r.call(t, "POST", path+"/preview", map[string]any{"revision": 1, "ops": []string{"genre"}}, false), 422)
	if retryPv := preview(t, r.testRig, propID, []string{"cover"}); len(retryPv.Files) != 1 || retryPv.Files[0].Path != "source/Album/2.flac" || len(retryPv.Folder) != 0 {
		t.Fatalf("cover retry preview = %+v", retryPv)
	}
	r.acceptAndWait(propID, []string{"cover"}, "retry")
	if track1After, _ := os.ReadFile(tracks[0]); !bytes.Equal(track1Before, track1After) {
		t.Fatal("artwork retry rewrote track 1")
	}
	if albumAfterRetry, _ := r.lib.Port().Album(r.ctx, r.album.ID); albumAfterRetry.Tracks[0].Revision != track1RevBefore {
		t.Fatalf("track 1 revision moved: %q -> %q", track1RevBefore, albumAfterRetry.Tracks[0].Revision)
	}

	if _, err := r.app.DB.W.ExecContext(r.ctx, `UPDATE agents_ops SET acceptance_id=1 WHERE proposal_id=? AND op_id='cover'`, propID); err != nil {
		t.Fatal(err)
	}
	want(t, r.call(t, "POST", path+"/preview", map[string]any{"revision": 1, "ops": []string{"cover"}}, false), 422)
	depPv := preview(t, r.testRig, propID, []string{"genre"})
	want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"genre"}, "digest": depPv.Digest, "request_id": "dep"}, false), 202)
}

func TestRealLibraryReadOnlyPrerequisiteSatisfiesDependency(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory write permissions")
	}
	var disc1, t2 string
	r := newRealRig(t, 2, func(music string) {
		disc1 = filepath.Join(music, "source", "Album", "Disc 1")
		disc2 := filepath.Join(music, "source", "Album", "Disc 2")
		t1 := filepath.Join(disc1, "1.flac")
		t2 = filepath.Join(disc2, "2.flac")
		for i, p := range []string{t1, t2} {
			writeFixtureTrack(t, "flac", p, map[string][]string{
				"TITLE": {fmt.Sprintf("Track %d", i+1)}, "TRACKNUMBER": {fmt.Sprintf("%d", i+1)}, "DISCNUMBER": {fmt.Sprintf("%d", i+1)},
				"ALBUM": {"Album"}, "ARTIST": {"Artist"}, "ALBUMARTIST": {"Artist"}, "GENRE": {"Rock"},
			})
		}
	})
	t.Cleanup(func() { _ = os.Chmod(disc1, 0o755) })

	id1, id2 := r.trackID("1.flac"), r.trackID("2.flac")
	propID := r.propose("Multi-disc", "Tag both discs", r.base(), []Op{
		{ID: "a", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: id1, Values: []string{"Jazz"}}}},
		{ID: "b", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: id2, Values: []string{"Jazz"}}}},
		{ID: "both", Type: "tag", Field: "comment", Tracks: []OpTrack{{TrackID: id1, Values: []string{"Remastered"}}, {TrackID: id2, Values: []string{"Remastered"}}}},
		{ID: "c", Type: "tag", Field: "mood", Tracks: []OpTrack{{TrackID: id2, Values: []string{"Calm"}}}, Requires: []string{"a"}},
	})
	path := fmt.Sprintf("/api/inbox/proposals/%d", propID)
	change1 := r.acceptAndWait(propID, []string{"a", "b", "both"}, "first")
	_ = taglib.WriteTags(t2, map[string][]string{"GENRE": {"Rock"}, "COMMENT": nil}, 0)
	r.markPartial(change1, "disc2: locked", "%2.flac")

	if err := os.Chmod(disc1, 0o555); err != nil {
		t.Fatal(err)
	}
	res := r.call(t, "GET", path, nil, false)
	want(t, res, 200)
	var detail struct {
		Live struct {
			Unchanged map[string]bool `json:"op_unchanged"`
		} `json:"live"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &detail)
	if !detail.Live.Unchanged["a"] || detail.Live.Unchanged["b"] || detail.Live.Unchanged["both"] {
		t.Fatalf("live.op_unchanged = %+v", detail.Live.Unchanged)
	}
	r.acceptAndWait(propID, []string{"c"}, "dep-ro")
	if bothPv := preview(t, r.testRig, propID, []string{"both"}); len(bothPv.Files) != 1 || filepath.Base(bothPv.Files[0].Path) != "2.flac" {
		t.Fatalf("multi-file retry preview = %+v", bothPv.Files)
	}
	r.acceptAndWait(propID, []string{"both"}, "retry-both-ro")
	if tags2, err := taglib.ReadTags(t2); err != nil || !slices.Equal(tags2["COMMENT"], []string{"Remastered"}) {
		t.Fatalf("disc 2 tags = %v %v", tags2, err)
	}
}

func TestPartialCoverRemovalMultiPictureAndQueuedUndo(t *testing.T) {
	for _, tc := range []struct{ ext, picType string }{
		{"flac", "Front Cover"},
		{"m4a", ""},
	} {
		t.Run(tc.ext, func(t *testing.T) {
			if tc.ext != "flac" {
				if _, err := exec.LookPath("ffmpeg"); err != nil {
					t.Skip("ffmpeg is not installed")
				}
			}
			pic1 := makePNG(t, 16, color.RGBA{R: 200, A: 255})
			pic2 := makePNG(t, 16, color.RGBA{B: 200, A: 255})
			var t1, t2 string
			r := newRealRig(t, 2, func(music string) {
				dir := filepath.Join(music, "source", "Album")
				t1, t2 = filepath.Join(dir, "1."+tc.ext), filepath.Join(dir, "2."+tc.ext)
				for i, p := range []string{t1, t2} {
					writeFixtureTrack(t, tc.ext, p, map[string][]string{"TITLE": {fmt.Sprintf("Track %d", i+1)}, "ALBUM": {"Album"}, "ARTIST": {"Artist"}, "ALBUMARTIST": {"Artist"}, "GENRE": {"Rock"}})
					if err := taglib.WriteImageOptions(p, pic1, 0, tc.picType, "", "image/png"); err != nil {
						t.Fatal(err)
					}
				}
				if err := taglib.WriteImageOptions(t1, pic2, 1, tc.picType, "", "image/png"); err != nil {
					t.Fatal(err)
				}
			})
			track2Name := "2." + tc.ext
			propID := r.propose("Remove cover", "Remove embedded cover", r.base(), []Op{
				{ID: "cover", Type: "cover", Action: "remove"},
				{ID: "genre", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: r.trackID(track2Name), Values: []string{"Jazz"}}}, Requires: []string{"cover"}},
			})
			path := fmt.Sprintf("/api/inbox/proposals/%d", propID)
			change1 := r.acceptAndWait(propID, []string{"cover"}, "cover-1")

			if err := taglib.WriteImageOptions(t2, pic1, 0, tc.picType, "", "image/png"); err != nil {
				t.Fatal(err)
			}
			r.markPartial(change1, track2Name+": locked", "%"+track2Name)

			if retryPv := preview(t, r.testRig, propID, []string{"cover"}); len(retryPv.Files) != 1 || filepath.Base(retryPv.Files[0].Path) != track2Name {
				t.Fatalf("cover retry preview = %+v", retryPv.Files)
			}
			change2 := r.acceptAndWait(propID, []string{"cover"}, "cover-2")

			if gotPic1, err := taglib.ReadImageOptions(t1, 0); err != nil || !bytes.Equal(gotPic1, pic2) {
				t.Fatalf("1.%s remaining picture mismatch: err=%v len=%d", tc.ext, err, len(gotPic1))
			}
			if props2, err := taglib.ReadProperties(t2); err != nil || len(props2.Images) != 0 {
				t.Fatalf("2.%s pictures = %+v %v", tc.ext, props2.Images, err)
			}

			r.markPartial(change2, "simulated", "")
			res := r.call(t, "GET", path, nil, false)
			want(t, res, 200)
			var detail struct {
				Live struct {
					Unchanged map[string]bool `json:"op_unchanged"`
				} `json:"live"`
			}
			_ = json.Unmarshal(res.Body.Bytes(), &detail)
			if !detail.Live.Unchanged["cover"] {
				t.Fatalf("live.op_unchanged[cover] = false for %s", tc.ext)
			}
			depPv := preview(t, r.testRig, propID, []string{"genre"})
			if _, err := r.app.DB.W.ExecContext(r.ctx, `INSERT INTO library_changes(kind, target, album_id, folder, title, artist, state, request, conflicts, created_at, author) VALUES('undo', ?, ?, 'source/Album', 'Album', 'Artist', 'queued', '{}', '[]', '2026-12-02T00:00:00Z', 'web')`, change2, r.album.ID); err != nil {
				t.Fatal(err)
			}
			want(t, r.call(t, "POST", path+"/accept", map[string]any{"revision": 1, "ops": []string{"genre"}, "digest": depPv.Digest, "request_id": "dep-undoing"}, false), 422)
		})
	}
}

func TestDetailEvaluatesRetryMatchesWhenProposalRegrouped(t *testing.T) {
	var t1, t2 string
	r := newRealRig(t, 2, func(music string) {
		dir := filepath.Join(music, "source", "Album")
		t1, t2 = filepath.Join(dir, "1.flac"), filepath.Join(dir, "2.flac")
		for i, p := range []string{t1, t2} {
			writeFixtureTrack(t, "flac", p, map[string][]string{"TITLE": {fmt.Sprintf("Track %d", i+1)}, "ALBUM": {"Album"}, "ARTIST": {"Artist"}, "ALBUMARTIST": {"Artist"}, "GENRE": {"Rock"}})
		}
	})
	propID := r.propose("Split retry", "Test regrouped detail", r.base(), []Op{
		{ID: "a", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: r.trackID("1.flac"), Values: []string{"Jazz"}}}},
		{ID: "b", Type: "tag", Field: "genre", Tracks: []OpTrack{{TrackID: r.trackID("2.flac"), Values: []string{"Blues"}}}},
	})
	path := fmt.Sprintf("/api/inbox/proposals/%d", propID)
	change1 := r.acceptAndWait(propID, []string{"a", "b"}, "split-1")

	_ = taglib.WriteTags(t1, map[string][]string{"ALBUM": {"Album Split"}}, 0)
	_ = taglib.WriteTags(t2, map[string][]string{"GENRE": {"Rock"}}, 0)
	r.markPartial(change1, "2.flac: locked", "%2.flac")
	want(t, r.call(t, "POST", "/api/library/index", nil, false), 202)
	until(t, func() bool {
		page, err := r.lib.Port().Albums(r.ctx, libraryport.AlbumQuery{})
		return err == nil && len(page.Albums) == 2
	})
	if err := r.m.reconcile(r.ctx); err != nil {
		t.Fatal(err)
	}

	res := r.call(t, "GET", path, nil, false)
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
	if detail.Album.CurrentID != 0 || detail.Live.Refusal == nil || detail.Live.Refusal.Reason != "regrouped" ||
		!detail.Live.Unchanged["a"] || detail.Live.Unchanged["b"] {
		t.Fatalf("detail = %+v", detail)
	}
	want(t, r.call(t, "POST", path+"/preview", map[string]any{"revision": 1, "ops": []string{"a"}}, false), 422)
}

func TestAliasFieldUnchangedAndRawKeyNormalization(t *testing.T) {
	var t1 string
	r := newRealRig(t, 1, func(music string) {
		t1 = filepath.Join(music, "source", "Album", "1.flac")
		writeFixtureTrack(t, "flac", t1, map[string][]string{
			"TITLE": {"Track 1"}, "ALBUM": {"Album"}, "ARTIST": {"Artist"}, "ALBUMARTIST": {"Artist"},
			"WRITER": {"Flea", "Anthony Kiedis"},
		})
	})
	id := r.trackID("1.flac")
	vals := []string{"Flea", "Anthony Kiedis"}

	// Proposing field "composer" with the values WRITER already holds returns 422 unchanged
	// because field ops update present alias keys in place.
	res := r.call(t, "POST", "/api/agent/v1/proposals", map[string]any{
		"run_id": r.run, "album_id": r.album.ID, "title": "Normalize composer", "reason": "Move WRITER to COMPOSER",
		"base": r.base(),
		"ops":  []Op{{ID: "composer", Type: "tag", Field: "composer", Tracks: []OpTrack{{TrackID: id, Values: vals}}}},
	}, true)
	want(t, res, 422)
	var refusal struct {
		Code string   `json:"code"`
		Ops  []string `json:"ops"`
	}
	_ = json.Unmarshal(res.Body.Bytes(), &refusal)
	if refusal.Code != "unchanged" || !slices.Equal(refusal.Ops, []string{"composer"}) {
		t.Fatalf("unexpected 422 body: %s", res.Body.String())
	}

	// Renaming WRITER -> COMPOSER explicitly uses two raw tag_key ops.
	propID := r.propose("Rename WRITER to COMPOSER", "Normalize raw Vorbis key", r.base(), []Op{
		{ID: "set-composer", Type: "tag", TagKey: "COMPOSER", Tracks: []OpTrack{{TrackID: id, Values: vals}}},
		{ID: "drop-writer", Type: "tag", TagKey: "WRITER", Tracks: []OpTrack{{TrackID: id, Values: []string{}}}, Requires: []string{"set-composer"}},
	})
	r.acceptAndWait(propID, []string{"set-composer", "drop-writer"}, "rename-writer")

	tags, err := taglib.ReadTags(t1)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(tags["COMPOSER"], vals) || len(tags["WRITER"]) != 0 {
		t.Fatalf("tags after rename = %v", tags)
	}
}
