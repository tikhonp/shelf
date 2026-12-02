package library

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/modules/library/tagio"
	"github.com/tikhonp/shelf/internal/platform/config"
	"github.com/tikhonp/shelf/internal/platform/db"
	"github.com/tikhonp/shelf/internal/platform/db/dbtest"
	"github.com/tikhonp/shelf/internal/platform/hub"
	"github.com/tikhonp/shelf/internal/platform/jobs"
	"github.com/tikhonp/shelf/internal/platform/module"
	"github.com/tikhonp/shelf/internal/platform/testwait"
	"github.com/tikhonp/shelf/internal/platform/web"
	"go.senan.xyz/taglib"
)

var bg = context.Background()

// rig is the module on a migrated database and a music folder of its own.
type rig struct {
	t      *testing.T
	root   string
	data   string
	dbPath string
	m      *Module
	hub    *hub.Hub
	// sys runs the module's jobs once startJobs is called.
	sys      *jobs.System
	stopJobs func()
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{t: t, root: t.TempDir(), data: t.TempDir(), dbPath: filepath.Join(t.TempDir(), "shelf.db"), hub: hub.New()}
	dbtest.Seed(t, r.dbPath, dbtest.Platform, New())
	r.m = r.module(nil)
	return r
}

// module builds the module on the rig's database, as a start does.
func (r *rig) module(c ConfigReader) *Module {
	r.t.Helper()
	m := New()
	if c != nil {
		m.SetConfig(c)
	}
	d, err := db.Open(r.dbPath)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = d.Close() })
	r.sys = jobs.New(d, time.UTC, dbtest.Discard)
	r.sys.Poll, r.sys.Grace = 5*time.Millisecond, 200*time.Millisecond
	if err := m.Init(module.Deps{Cfg: &config.Config{MusicDir: r.root, DataDir: r.data}, Log: dbtest.Discard, DB: d, Hub: r.hub, Jobs: r.sys}); err != nil {
		r.t.Fatal(err)
	}
	if err := r.sys.Register(Name, m.JobTypes()...); err != nil {
		r.t.Fatal(err)
	}
	if err := m.ix.load(bg); err != nil {
		r.t.Fatal(err)
	}
	return m
}

// add copies a fixture to rel under the music folder and tags it.
func (r *rig) add(rel, fixture string, tags map[string][]string) string {
	r.t.Helper()
	p := filepath.Join(r.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		r.t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join("tagio", "testdata", fixture))
	if err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o644); err != nil {
		r.t.Fatal(err)
	}
	if tags != nil {
		if err := taglib.WriteTags(p, tags, 0); err != nil {
			r.t.Fatal(err)
		}
	}
	return p
}

func (r *rig) write(rel string, b []byte) {
	r.t.Helper()
	p := filepath.Join(r.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) walk() Status {
	r.t.Helper()
	if err := r.m.ix.walk(bg); err != nil {
		r.t.Fatal(err)
	}
	// As Run does, so the module reads an opened album under the walk's rules.
	r.m.mu.Lock()
	r.m.rules = r.m.ix.current()
	r.m.mu.Unlock()
	return r.m.ix.status()
}

func (r *rig) do(method, path string, hdr ...string) *httptest.ResponseRecorder {
	e := echo.New()
	e.HTTPErrorHandler = web.ErrorHandler
	r.m.Routes(e.Group("/api"))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	e.ServeHTTP(rec, req)
	return rec
}

func (r *rig) getJSON(path string, into any) {
	r.t.Helper()
	rec := r.do(http.MethodGet, path)
	if rec.Code != http.StatusOK {
		r.t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) albums(query string) listJSON {
	r.t.Helper()
	var l listJSON
	r.getJSON("/api/library/albums"+query, &l)
	return l
}

func blue(track string, over map[string][]string) map[string][]string {
	t := tagged(map[string][]string{"TRACKNUMBER": {track}, "TITLE": {"Track " + track}})
	for k, v := range over {
		t[k] = v
	}
	return t
}

func TestWalkIndexesTheLibrary(t *testing.T) {
	r := newRig(t)
	r.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
	r.add("folk/Blue/02.flac", "track.flac", blue("2", nil))
	r.write("folk/Blue/cover.jpg", jpegOf(t, 10, 10))
	r.add("apple-music/Album/01.m4a", "alac.m4a", map[string][]string{"TITLE": {"T"}, "ARTIST": {"A"}, "ALBUM": {"Album"}, "TRACKNUMBER": {"1"}})
	r.add("folk/.hidden/01.flac", "track.flac", blue("1", nil))
	r.add("folk/Blue/._01.flac", "track.flac", blue("1", nil))
	r.add("folk/@eaDir/01.flac", "track.flac", blue("1", nil))
	r.add("skip/01.flac", "track.flac", blue("1", nil))
	r.write("skip/.ndignore", []byte("# nothing but a comment\n"))
	r.add("...And Justice/01.flac", "track.flac", map[string][]string{"TITLE": {"One"}, "ALBUM": {"...And Justice"}})
	r.write("apple-music/Album/artwork.mp4", []byte("not audio"))
	r.write("broken/01.flac", []byte("not a flac file"))

	st := r.walk()
	if !st.Ready || st.Indexing || st.Albums != 3 || st.Tracks != 4 || st.Unreadable != 1 || st.Read != 5 || st.Rules != "default" {
		t.Fatalf("status %+v", st)
	}
	l := r.albums("?sort=album")
	if l.Total != 3 || l.Albums[0].Title != "...And Justice" || l.Albums[1].Title != "Album" || l.Albums[2].Title != "Blue" {
		t.Fatalf("albums %+v", l)
	}
	b := l.Albums[2]
	if b.Folder != "folk/Blue" || b.Tracks != 2 || b.Artist != "Joni Mitchell" || b.Year != 1971 || b.Lamp ||
		b.Quality != "FLAC 16/44.1" || b.NavidromeID == "" {
		t.Errorf("Blue %+v", b)
	}
	a := l.Albums[1]
	if !a.Lamp || !slices.ContainsFunc(a.Issues, func(i Issue) bool { return i.Kind == NoCover }) {
		t.Errorf("Album %+v", a)
	}

	// Nothing changed, so nothing is read, and the album keeps its row.
	if st := r.walk(); st.Read != 0 || st.Albums != 3 {
		t.Errorf("second walk %+v", st)
	}
	// A retag is read again; a removed file leaves.
	r.add("folk/Blue/02.flac", "track.flac", blue("2", map[string][]string{"LABEL": {"Asylum"}}))
	if err := os.Remove(filepath.Join(r.root, "apple-music/Album/01.m4a")); err != nil {
		t.Fatal(err)
	}
	st = r.walk()
	if st.Read != 1 || st.Albums != 2 || st.Tracks != 3 {
		t.Errorf("after a retag and a removal %+v", st)
	}
	l = r.albums("?filter=values_differ")
	if l.Total != 1 || l.Albums[0].ID != b.ID {
		t.Errorf("values_differ %+v, want Blue under its old ID %d", l, b.ID)
	}

	// A restart loads the index and reads nothing.
	r.m = r.module(nil)
	if st := r.m.ix.status(); !st.Ready || st.Tracks != 3 {
		t.Errorf("loaded %+v", st)
	}
	if st := r.walk(); st.Read != 0 {
		t.Errorf("walk after a restart read %d", st.Read)
	}
}

func TestNavidromeSettingsChangeTheIndex(t *testing.T) {
	r := newRig(t)
	r.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
	r.add("folk/Blue/02.flac", "track.flac", blue("2", map[string][]string{"ALBUMARTIST": {"Joni"}}))
	if st := r.walk(); st.Albums != 2 {
		t.Fatalf("by album artist %+v", st)
	}
	// One album per folder, as the owner may set PID.Album.
	cfg := tagio.NavidromeConfig{AlbumPID: "folder"}
	var fail error
	r.m = r.module(func(context.Context) (tagio.NavidromeConfig, error) { return cfg, fail })
	if st := r.walk(); st.Albums != 1 || st.Read != 2 || st.Rules != "navidrome" {
		t.Errorf("by folder %+v", st)
	}
	// While Navidrome is down, the settings last read stay in force.
	fail = errors.New("down")
	if st := r.walk(); st.Albums != 1 || st.Read != 0 || st.Rules != "cached" {
		t.Errorf("Navidrome down %+v", st)
	}
}

// A format the browser refuses is transcoded to a cached MP3 with byte ranges
// for seeking; a source change invalidates the cache, an unreadable file
// answers 422, and a symlink answers 404.
func TestAudioTranscode(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}
	r := newRig(t)
	r.m.FFmpeg = "ffmpeg"
	p := r.add("qobuz/Blue/01.wma", "track.wma", blue("1", nil))
	r.walk()
	var l listJSON
	r.getJSON("/api/library/albums", &l)
	var d detailJSON
	r.getJSON("/api/library/albums/"+itoa(l.Albums[0].ID), &d)
	url := "/api/library/tracks/" + itoa(d.Tracks[0].ID) + "/audio?transcode=1"

	rec := r.do(http.MethodGet, url)
	full := rec.Body.Bytes()
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "audio/mpeg" || len(full) < 1024 {
		t.Fatalf("transcode: %d %q, %d bytes", rec.Code, rec.Header().Get("Content-Type"), len(full))
	}
	if h := rec.Header().Get("Accept-Ranges"); h != "bytes" {
		t.Errorf("Accept-Ranges = %q, want bytes", h)
	}
	if h := rec.Header().Get("Content-Length"); h != strconv.Itoa(len(full)) {
		t.Errorf("Content-Length = %q, want %d", h, len(full))
	}
	if h := rec.Header().Get("Cache-Control"); h != "private, no-cache" {
		t.Errorf("Cache-Control = %q, want private, no-cache", h)
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatalf("ETag header is empty")
	}

	// Range and conditional requests hit the cached MP3 without running ffmpeg again.
	r.m.FFmpeg = "no-such-ffmpeg"
	notMod := r.do(http.MethodGet, url, "If-None-Match", etag)
	if notMod.Code != http.StatusNotModified {
		t.Errorf("If-None-Match with matching ETag: %d, want 304", notMod.Code)
	}
	staleRange := r.do(http.MethodGet, url, "Range", "bytes=0-511", "If-Range", `"stale"`)
	if staleRange.Code != http.StatusOK || staleRange.Body.Len() != len(full) {
		t.Errorf("If-Range with stale ETag: %d (%d bytes), want 200 (%d bytes)", staleRange.Code, staleRange.Body.Len(), len(full))
	}
	part1 := r.do(http.MethodGet, url, "Range", "bytes=0-511", "If-Range", etag)
	wantRange1 := "bytes 0-511/" + strconv.Itoa(len(full))
	if part1.Code != http.StatusPartialContent || part1.Header().Get("Content-Range") != wantRange1 {
		t.Fatalf("first range: %d Content-Range=%q, want 206 %q", part1.Code, part1.Header().Get("Content-Range"), wantRange1)
	}
	if !slices.Equal(part1.Body.Bytes(), full[:512]) {
		t.Errorf("first range body differs from full transcode")
	}
	part2 := r.do(http.MethodGet, url, "Range", "bytes=512-1023")
	wantRange2 := "bytes 512-1023/" + strconv.Itoa(len(full))
	if part2.Code != http.StatusPartialContent || part2.Header().Get("Content-Range") != wantRange2 {
		t.Fatalf("mid range: %d Content-Range=%q, want 206 %q", part2.Code, part2.Header().Get("Content-Range"), wantRange2)
	}
	if !slices.Equal(part2.Body.Bytes(), full[512:1024]) {
		t.Errorf("mid range body differs from full transcode")
	}
	oob := r.do(http.MethodGet, url, "Range", "bytes="+strconv.Itoa(len(full)+100)+"-")
	if oob.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Errorf("out-of-bounds range: %d, want 416", oob.Code)
	}

	// Same-second source update still changes the ETag so If-None-Match and If-Range do not serve stale audio.
	sameSec := time.Date(2026, 12, 1, 15, 0, 0, 100_000_000, time.UTC)
	if err := os.Chtimes(p, sameSec, sameSec); err != nil {
		t.Fatal(err)
	}
	r.m.FFmpeg = "ffmpeg"
	v1 := r.do(http.MethodGet, url)
	if v1.Code != http.StatusOK {
		t.Fatalf("same-second v1: %d", v1.Code)
	}
	etag1 := v1.Header().Get("ETag")
	sameSec2 := sameSec.Add(250 * time.Millisecond)
	if err := os.Chtimes(p, sameSec2, sameSec2); err != nil {
		t.Fatal(err)
	}
	reval := r.do(http.MethodGet, url, "If-None-Match", etag1)
	if reval.Code != http.StatusOK || reval.Header().Get("ETag") == etag1 {
		t.Fatalf("same-second If-None-Match: code=%d etag=%q (old=%q)", reval.Code, reval.Header().Get("ETag"), etag1)
	}
	ifRange := r.do(http.MethodGet, url, "Range", "bytes=0-127", "If-Range", etag1)
	if ifRange.Code != http.StatusOK || ifRange.Body.Len() != reval.Body.Len() {
		t.Fatalf("same-second If-Range with old ETag: code=%d len=%d, want 200 len=%d", ifRange.Code, ifRange.Body.Len(), reval.Body.Len())
	}

	// Encoding uses the opened descriptor, not the path, so replacing the file after opening cannot poison the encode.
	opened, _, err := openNoFollowUnder(r.root, "qobuz/Blue/01.wma")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = opened.Close() }()
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("swapped-after-open"), 0o644); err != nil {
		t.Fatal(err)
	}
	outMP3 := filepath.Join(t.TempDir(), "from-fd.mp3")
	if err := r.m.encodeMP3(bg, "qobuz/Blue/01.wma", opened, outMP3); err != nil {
		t.Fatalf("encodeMP3 from opened fd after path swap: %v", err)
	}
	if st, err := os.Stat(outMP3); err != nil || st.Size() < 1024 {
		t.Fatalf("encoded mp3 from fd: err=%v size=%d", err, st.Size())
	}

	// Changing the source invalidates the cached MP3; missing ffmpeg is 500, unreadable audio is 422.
	r.m.FFmpeg = "no-such-ffmpeg"
	r.write("qobuz/Blue/01.wma", []byte("not audio"))
	if rec := r.do(http.MethodGet, url); rec.Code != http.StatusInternalServerError {
		t.Errorf("missing ffmpeg binary: %d, want 500", rec.Code)
	}
	r.m.FFmpeg = "ffmpeg"
	if rec := r.do(http.MethodGet, url); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("a file ffmpeg can't read: %d", rec.Code)
	}

	// A file or parent directory swapped for a symlink is refused with 404.
	target := filepath.Join(t.TempDir(), "other.wma")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, p); err != nil {
		t.Fatal(err)
	}
	if rec := r.do(http.MethodGet, url); rec.Code != http.StatusNotFound {
		t.Errorf("symlink: %d, want 404", rec.Code)
	}
	parent := filepath.Dir(p)
	realDir := filepath.Join(t.TempDir(), "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realDir, "01.wma"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(parent); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, parent); err != nil {
		t.Fatal(err)
	}
	if rec := r.do(http.MethodGet, url); rec.Code != http.StatusNotFound {
		t.Errorf("symlink parent dir: %d, want 404", rec.Code)
	}
}

func TestKeysNavidromeReads(t *testing.T) {
	r := newRig(t)
	var got struct {
		Fields []keyField `json:"fields"`
	}
	r.getJSON("/api/library/keys", &got)
	by := map[string]keyField{}
	keys := map[string]bool{}
	for _, f := range got.Fields {
		by[f.Name] = f
		keys[f.Key] = true
	}
	for _, k := range []string{"TITLE", "TRACKNUMBER", "RELEASEDATE"} {
		if !keys[k] {
			t.Errorf("%s is missing from %v", k, got.Fields)
		}
	}
	if keys["STUDIO"] {
		t.Error("STUDIO is listed, and Navidrome ignores it")
	}
	for _, want := range []keyField{
		{"artists", "ARTISTS", true}, {"albumartists", "ALBUMARTISTS", true}, {"genre", "GENRE", true},
		{"releasetype", "RELEASETYPE", true}, {"composer", "COMPOSER", true}, {"performer", "PERFORMER", true},
		{"artist", "ARTIST", false}, {"albumartist", "ALBUMARTIST", false}, {"title", "TITLE", false},
		{"recordingdate", "DATE", false},
	} {
		if by[want.Name] != want {
			t.Errorf("%s is %+v, want %+v", want.Name, by[want.Name], want)
		}
	}
}

func TestListFiltersSortsAndSearches(t *testing.T) {
	r := newRig(t)
	r.add("qobuz/Blue/01.flac", "track.flac", blue("1", nil))
	r.write("qobuz/Blue/cover.jpg", jpegOf(t, 10, 10))
	r.add("qobuz-old/Hejira/01.flac", "track.flac", tagged(map[string][]string{"ALBUM": {"Hejira"}, "DATE": {"1976"}, "RELEASEDATE": nil}))
	r.add("jazz/Kind of Blue/01.flac", "track.flac", tagged(map[string][]string{"ALBUM": {"Kind of Blue"}, "ARTIST": {"Miles Davis"},
		"ALBUMARTIST": {"Miles Davis"}, "ALBUMARTISTS": nil, "DATE": {"1959"}, "MUSICBRAINZ_ALBUMID": {"8d2338a8-5e0e-4e3b-9f3e-6b1e4b8f6c11"}}))
	r.walk()
	titles := func(l listJSON) []string {
		var out []string
		for _, a := range l.Albums {
			out = append(out, a.Title)
		}
		return out
	}
	cases := map[string][]string{
		"":                        {"Blue", "Hejira", "Kind of Blue"},
		"?sort=year":              {"Kind of Blue", "Blue", "Hejira"},
		"?sort=year&order=desc":   {"Hejira", "Blue", "Kind of Blue"},
		"?q=blue":                 {"Blue", "Kind of Blue"},
		"?q=miles%20BLUE":         {"Kind of Blue"},
		"?q=jazz":                 {"Kind of Blue"},
		"?folder=qobuz":           {"Blue"},
		"?filter=issues":          {"Hejira", "Kind of Blue"},
		"?filter=no_releasedate":  {"Hejira"},
		"?filter=no_mbid":         {"Blue", "Hejira"},
		"?filter=guide":           {"Kind of Blue"},
		"?q=100%25":               nil,
		"?limit=1&offset=1":       {"Hejira"},
		"?filter=all&sort=artist": {"Blue", "Hejira", "Kind of Blue"},
	}
	for q, want := range cases {
		if got := titles(r.albums(q)); !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", q, got, want)
		}
	}
	for _, q := range []string{"?filter=nope", "?sort=size", "?order=up", "?limit=0", "?limit=501", "?offset=-1"} {
		if rec := r.do(http.MethodGet, "/api/library/albums"+q); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", q, rec.Code)
		}
	}
	var f filtersJSON
	r.getJSON("/api/library/filters", &f)
	if f.Albums != 3 || f.Issues != 2 || f.NoMBID != 2 || len(f.Kinds) != len(Kinds) ||
		!slices.Equal(f.Folders, []countJSON{{"jazz", 1}, {"qobuz", 1}, {"qobuz-old", 1}}) {
		t.Errorf("filters %+v", f)
	}
}

// The index keeps every release type any track of an album holds, lower case,
// and splits a value on commas as Navidrome does.
func TestReleaseTypeFilter(t *testing.T) {
	r := newRig(t)
	typed := func(rel, album string, types ...string) {
		tags := tagged(map[string][]string{"ALBUM": {album}})
		if types != nil {
			tags["RELEASETYPE"] = types
		}
		r.add(rel, "track.flac", tags)
	}
	typed("folk/Blue/01.flac", "Blue", "album")
	typed("folk/Blue/02.flac", "Blue")
	typed("jazz/Hejira/01.flac", "Hejira", "single, Soundtrack")
	typed("jazz/Court/01.flac", "Court and Spark", "ep")
	typed("rock/Shoreline/01.flac", "Shoreline", "EP")
	typed("rock/Plain/01.flac", "Plain")
	r.walk()

	titles := func(q string) []string {
		var out []string
		for _, a := range r.albums(q).Albums {
			out = append(out, a.Title)
		}
		return out
	}
	cases := map[string][]string{
		"?type=ep":                {"Court and Spark", "Shoreline"},
		"?type=EP":                {"Court and Spark", "Shoreline"},
		"?type=ep&folder=jazz":    {"Court and Spark"},
		"?type=ep&q=shore":        {"Shoreline"},
		"?type=ep&filter=no_mbid": {"Court and Spark", "Shoreline"},
		"?type=album":             {"Blue"},
		"?type=soundtrack":        {"Hejira"},
		"?type=single":            {"Hejira"},
		"?type=none":              {"Plain"},
		"?type=live":              nil,
		"?type=e_":                nil,
	}
	for q, want := range cases {
		if got := titles(q); !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", q, got, want)
		}
	}
	for _, q := range []string{"?type=", "?type=%20", "?type=single,soundtrack", "?type=ep%1F"} {
		if rec := r.do(http.MethodGet, "/api/library/albums"+q); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", q, rec.Code)
		}
	}

	var f filtersJSON
	r.getJSON("/api/library/filters", &f)
	want := []countJSON{{"album", 1}, {"ep", 2}, {"single", 1}, {"soundtrack", 1}, {"none", 1}}
	if !slices.Equal(f.Types, want) {
		t.Errorf("types %+v, want %+v", f.Types, want)
	}

	if p := r.preview(runBody{Selection: selection{All: true, Type: "ep"}, Fixes: []string{FixReplayGain}}); p.Selected != 2 {
		t.Errorf("a run over EPs selects %d", p.Selected)
	}
	if rec := r.post("/api/library/runs/preview", runBody{Selection: selection{All: true, Type: "ep,album"}, Fixes: []string{FixReplayGain}}); rec.Code != http.StatusBadRequest {
		t.Errorf("a run over a malformed type: %d", rec.Code)
	}
}

func TestOpenedAlbumIsReadAgain(t *testing.T) {
	r := newRig(t)
	p := r.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
	r.add("folk/Blue/02.flac", "track.flac", blue("2", nil))
	r.write("folk/Blue/cover.jpg", jpegOf(t, 10, 10))
	r.walk()
	id := r.albums("").Albums[0].ID
	var d detailJSON
	r.getJSON("/api/library/albums/"+itoa(id), &d)
	if d.Stale || len(d.Tracks) != 2 || d.Tracks[0].Title != "Track 1" || d.Tracks[0].Revision == "" || d.Lamp {
		t.Fatalf("detail %+v", d)
	}
	tr := d.Tracks[0]
	if tr.Format != "flac" || !slices.ContainsFunc(tr.Standard, func(k keyJSON) bool {
		return k.Key == "ALBUMARTIST" && slices.Equal(k.Fields, []string{"albumartist"})
	}) {
		t.Errorf("track %+v", tr)
	}

	// After another tool retags a track, the album shows it now and asks for a walk.
	if err := taglib.WriteTags(p, map[string][]string{"TITLE": {"Retitled"}, "ALBUM ARTIST": {"Joni"}}, 0); err != nil {
		t.Fatal(err)
	}
	r.getJSON("/api/library/albums/"+itoa(id), &d)
	if !d.Stale || d.Tracks[0].Title != "Retitled" || d.Tracks[0].Revision == tr.Revision ||
		!slices.ContainsFunc(d.Issues, func(i Issue) bool { return i.Kind == TagsDisagree }) {
		t.Errorf("after a retag %+v", d)
	}
	select {
	case <-r.m.kick:
	default:
		t.Error("no walk asked for")
	}

	for _, path := range []string{"/api/library/albums/999", "/api/library/albums/x", "/api/library/albums/-1"} {
		if rec := r.do(http.MethodGet, path); rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d", path, rec.Code)
		}
	}
}

func TestOpenedAlbumSeesItsSplit(t *testing.T) {
	r := newRig(t)
	r.add("folk/Blue/CD 1/01.flac", "track.flac", blue("1", nil))
	r.add("folk/Blue/CD 2/01.flac", "track.flac", blue("1", map[string][]string{"ALBUMARTIST": {"Joni"}, "DISCNUMBER": {"2"}}))
	r.walk()
	for _, a := range r.albums("").Albums {
		var d detailJSON
		r.getJSON("/api/library/albums/"+itoa(a.ID), &d)
		if !slices.ContainsFunc(d.Issues, func(i Issue) bool { return i.Kind == SplitAlbum }) || d.Stale {
			t.Errorf("%s: %+v", a.Artist, d.Issues)
		}
	}
}

func TestAudio(t *testing.T) {
	r := newRig(t)
	p := r.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
	r.walk()
	var d detailJSON
	r.getJSON("/api/library/albums/"+itoa(r.albums("").Albums[0].ID), &d)
	url := "/api/library/tracks/" + itoa(d.Tracks[0].ID) + "/audio"
	want, _ := os.ReadFile(p)
	rec := r.do(http.MethodGet, url)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "audio/flac" || rec.Body.Len() != len(want) {
		t.Fatalf("audio: %d %q %d bytes", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
	}
	rec = r.do(http.MethodGet, url, "Range", "bytes=0-3")
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "fLaC" {
		t.Errorf("range: %d %q", rec.Code, rec.Body)
	}
	// A file swapped for a symlink is not served.
	if err := os.Rename(p, p+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(p+".moved", p); err != nil {
		t.Fatal(err)
	}
	if rec := r.do(http.MethodGet, url); rec.Code != http.StatusNotFound {
		t.Errorf("symlink: %d", rec.Code)
	}
	if rec := r.do(http.MethodGet, "/api/library/tracks/999/audio"); rec.Code != http.StatusNotFound {
		t.Errorf("unknown track: %d", rec.Code)
	}
}

func TestRunSweepsWalksAndHearsDownloads(t *testing.T) {
	r := newRig(t)
	tmp := filepath.Join(r.root, "qobuz", "Album", ".shelf-tmp-0123456789abcdef")
	r.write("qobuz/Album/.shelf-tmp-0123456789abcdef", nil)
	r.add("qobuz/Album/01.flac", "track.flac", blue("1", nil))
	events, stop := r.hub.Subscribe(Topic)
	defer stop()
	ctx, cancel := context.WithCancel(bg)
	done := make(chan error, 1)
	r.m.Every = time.Hour
	go func() { done <- r.m.Run(ctx) }()
	ready := func() Status {
		t.Helper()
		deadline := time.After(testwait.For(10 * time.Second))
		for {
			select {
			case e := <-events:
				if st := e.Data.(Status); !st.Indexing && st.LastIndex != nil {
					return st
				}
			case <-deadline:
				t.Fatal("no walk")
			}
		}
	}
	if st := ready(); st.Tracks != 1 {
		t.Errorf("first walk %+v", st)
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Error("the temp file is still there")
	}
	r.add("qobuz/Album/02.flac", "track.flac", blue("2", nil))
	if err := r.m.RequestScan(bg); err != nil {
		t.Fatal(err)
	}
	if st := ready(); st.Tracks != 2 {
		t.Errorf("after a download %+v", st)
	}
	if rec := r.do(http.MethodPost, "/api/library/index"); rec.Code != http.StatusAccepted {
		t.Errorf("POST index: %d", rec.Code)
	}
	ready()
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}

	// A music folder that isn't there is a walk's error, not Run's.
	r = newRig(t)
	r.root = filepath.Join(r.root, "missing")
	r.m = r.module(nil)
	if err := r.m.ix.walk(bg); err == nil || r.m.ix.status().Error == "" {
		t.Errorf("walk of a missing folder: %v", err)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestWalkWithNothingNewWritesNothing(t *testing.T) {
	r := newRig(t)
	r.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
	r.walk()
	d, err := db.Open(r.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	if _, err := d.W.Exec(`UPDATE library_albums SET title = 'marked'`); err != nil {
		t.Fatal(err)
	}
	r.walk()
	if got := r.albums("").Albums[0].Title; got != "marked" {
		t.Errorf("a walk with nothing new rewrote the albums: %q", got)
	}
	r.add("folk/Blue/02.flac", "track.flac", blue("2", nil))
	r.walk()
	if got := r.albums("").Albums[0].Title; got != "Blue" {
		t.Errorf("a new track left the album as %q", got)
	}
}
