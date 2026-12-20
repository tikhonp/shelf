package library

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/modules/library/musicbrainz"
	"github.com/tikhonp/shelf/internal/modules/library/tagio"
	"github.com/tikhonp/shelf/internal/platform/config"
	"github.com/tikhonp/shelf/internal/platform/db"
	"github.com/tikhonp/shelf/internal/platform/db/dbtest"
	"github.com/tikhonp/shelf/internal/platform/hub"
	"github.com/tikhonp/shelf/internal/platform/jobs"
	"github.com/tikhonp/shelf/internal/platform/module"
	"github.com/tikhonp/shelf/internal/platform/testwait"
	"github.com/tikhonp/shelf/internal/platform/web"
	"github.com/tikhonp/shelf/internal/source"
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
	r.t.Cleanup(m.uploads.closeAll)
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

	// Search folds Unicode case (Greek final sigma, German sharp s, Cyrillic, accents) and typographic punctuation,
	// including pre-upgrade library_albums.search rows that were stored with strings.ToLower.
	r.add("world/Logos/01.flac", "track.flac", tagged(map[string][]string{
		"ALBUM": {"Кино — Λόγος Straße"}, "ARTIST": {"Guns N’ Roses"}, "ALBUMARTIST": {"Guns N’ Roses"}, "ALBUMARTISTS": nil, "DATE": {"1988"},
	}))
	r.walk()
	for _, q := range []string{
		"кино - λόγος",
		"ΛΌΓΟΣ",
		"STRASSE",
		"guns n' roses",
	} {
		if got := titles(r.albums("?q=" + url.QueryEscape(q))); !slices.Equal(got, []string{"Кино — Λόγος Straße"}) {
			t.Errorf("unicode %q: %q", q, got)
		}
	}
	if _, err := r.m.store.db.W.Exec(`UPDATE library_albums SET search = 'λόγος straße' WHERE folder = 'world/Logos'`); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"ΛΌΓΟΣ", "STRASSE"} {
		if got := titles(r.albums("?q=" + url.QueryEscape(q))); !slices.Equal(got, []string{"Кино — Λόγος Straße"}) {
			t.Errorf("legacy row %q: %q", q, got)
		}
	}
	if got := titles(r.albums("?q=%25_")); len(got) != 0 {
		t.Errorf("wildcard %%_: %q", got)
	}
	many := strings.Repeat("strasse ", 20) + "unmatched"
	if got := titles(r.albums("?q=" + url.QueryEscape(many))); !slices.Equal(got, []string{"Кино — Λόγος Straße"}) {
		t.Errorf("20-term cap: %q", got)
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

func TestLibraryGenres(t *testing.T) {
	r := newRig(t)

	var before genresJSON
	r.getJSON("/api/library/genres", &before)
	if before.Ready || len(before.Genres) != 0 {
		t.Fatalf("before walk: %+v", before)
	}

	addGenre := func(rel, album string, gs ...string) string {
		tags := tagged(map[string][]string{"ALBUM": {album}})
		if gs != nil {
			tags["GENRE"] = gs
		}
		return r.add(rel, "track.flac", tags)
	}
	addGenre("jazz/A/01.flac", "A", "Jazz-Rock")
	addGenre("jazz/A/02.flac", "A", "Jazz-Rock", "Fusion")
	addGenre("jazz/B/01.flac", "B", "Jazz-Rock; Post-Bop")
	pC := addGenre("rock/C/01.flac", "C", "Art Rock")
	addGenre("rock/D/01.flac", "D", "art rock")
	addGenre("folk/E/01.flac", "E")
	r.walk()

	var got genresJSON
	r.getJSON("/api/library/genres", &got)
	if !got.Ready || !slices.Equal(got.Separators, []string{";", "/", ","}) {
		t.Fatalf("expected ready and default separators after walk: %+v", got)
	}
	want := []countJSON{
		{Name: "Jazz-Rock", Albums: 2},
		{Name: "Art Rock", Albums: 1},
		{Name: "art rock", Albums: 1},
		{Name: "Fusion", Albums: 1},
		{Name: "Post-Bop", Albums: 1},
	}
	if !slices.Equal(got.Genres, want) {
		t.Fatalf("genres = %+v, want %+v", got.Genres, want)
	}

	// Updating only a genre invalidates the counts cache and updates /api/library/genres on re-walk.
	if err := taglib.WriteTags(pC, map[string][]string{"GENRE": {"Jazz-Rock"}}, 0); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(pC, future, future); err != nil {
		t.Fatal(err)
	}
	r.walk()
	r.getJSON("/api/library/genres", &got)
	wantAfter := []countJSON{
		{Name: "Jazz-Rock", Albums: 3},
		{Name: "art rock", Albums: 1},
		{Name: "Fusion", Albums: 1},
		{Name: "Post-Bop", Albums: 1},
	}
	if !slices.Equal(got.Genres, wantAfter) {
		t.Fatalf("after retag genres = %+v, want %+v", got.Genres, wantAfter)
	}

	// Upgrading from facts version < 4 keeps /api/library/genres unready until a walk finishes.
	if _, err := r.m.store.db.W.Exec(`UPDATE library_files SET version = 3`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.m.store.db.W.Exec(`UPDATE library_albums SET genres = '[]'`); err != nil {
		t.Fatal(err)
	}
	r.m = r.module(nil)
	var upgrading genresJSON
	r.getJSON("/api/library/genres", &upgrading)
	if !r.m.ix.status().Ready || upgrading.Ready || len(upgrading.Genres) != 0 {
		t.Fatalf("during upgrade before walk: indexReady=%v got=%+v", r.m.ix.status().Ready, upgrading)
	}
	r.walk()
	r.getJSON("/api/library/genres", &upgrading)
	if !upgrading.Ready || !slices.Equal(upgrading.Genres, wantAfter) {
		t.Fatalf("after upgrade walk: %+v", upgrading)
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
		t.Errorf("walk with nothing new rewrote albums: %q", got)
	}
	r.add("folk/Blue/02.flac", "track.flac", blue("2", nil))
	r.walk()
	if got := r.albums("").Albums[0].Title; got != "Blue" {
		t.Errorf("new track left album as %q", got)
	}
}

func tagged(over map[string][]string) map[string][]string {
	t := map[string][]string{
		"TITLE": {"Track"}, "ARTIST": {"Joni Mitchell"}, "ALBUMARTIST": {"Joni Mitchell"}, "ALBUMARTISTS": {"Joni Mitchell"},
		"ALBUM": {"Blue"}, "TRACKNUMBER": {"1"}, "DATE": {"1971"}, "RELEASEDATE": {"1971-06-22"}, "REPLAYGAIN_TRACK_GAIN": {"-6 dB"},
	}
	for k, v := range over {
		if v == nil {
			delete(t, k)
		} else {
			t[k] = v
		}
	}
	return t
}

func factsOf(t *testing.T, rel string, tags map[string][]string) facts {
	t.Helper()
	return read(tagio.DefaultRules(), tagio.File{Format: tagio.FormatOf(rel), Tags: tags}, rel)
}

func kinds(is []Issue) []Kind {
	out := make([]Kind, len(is))
	for i, x := range is {
		out[i] = x.Kind
	}
	return out
}

func issue(is []Issue, k Kind) (Issue, bool) {
	for _, x := range is {
		if x.Kind == k {
			return x, true
		}
	}
	return Issue{}, false
}

func indexed(t *testing.T, tracks map[string]map[string][]string) []*file {
	t.Helper()
	var out []*file
	for rel, tags := range tracks {
		out = append(out, &file{Path: rel, Size: 100, FirstSeen: time.Unix(int64(len(out)), 0).UTC(), Facts: factsOf(t, rel, tags)})
	}
	return out
}

func TestFactsChecksAndGrouping(t *testing.T) {
	t.Parallel()
	fc := factsOf(t, "folk/Blue/01.flac", tagged(nil))
	if fc.Issues != nil || fc.Album != "Blue" || fc.AlbumArtist != "Joni Mitchell" || fc.Year != 1971 || fc.Track != 1 || fc.AlbumKey != "blue" {
		t.Fatalf("facts %+v", fc)
	}
	for _, c := range []struct {
		name   string
		tags   map[string][]string
		want   Kind
		fields []string
	}{
		{"missing tags", tagged(map[string][]string{"TITLE": nil, "TRACKNUMBER": nil}), MissingTag, []string{"title", "track"}},
		{"stale alias", tagged(map[string][]string{"ALBUM ARTIST": {"Joni"}}), TagsDisagree, []string{"albumartist"}},
		{"no release date", tagged(map[string][]string{"RELEASEDATE": nil}), NoReleaseDate, []string{"releasedate"}},
		{"artist over-split", tagged(map[string][]string{"ARTIST": {"Crosby; Stills"}, "MUSICBRAINZ_ARTISTID": {"6b4ab5f6-3a2f-4b2e-9d1a-0a1c3a5e2f11"}}), ArtistSplit, []string{"artist"}},
		{"album artists without IDs", tagged(map[string][]string{"ALBUMARTISTS": {"A", "B"}, "MUSICBRAINZ_ALBUMARTISTID": {"6b4ab5f6-3a2f-4b2e-9d1a-0a1c3a5e2f11"}}), ArtistSplit, []string{"albumartist"}},
		{"no album artists", tagged(map[string][]string{"ALBUMARTISTS": nil}), GuideAlbumArtists, []string{"albumartists"}},
		{"no replaygain", tagged(map[string][]string{"REPLAYGAIN_TRACK_GAIN": nil}), GuideReplayGain, []string{"replaygain_track_gain"}},
	} {
		is := factsOf(t, "a/b.flac", c.tags).Issues
		if got, ok := issue(is, c.want); !ok || !slices.Equal(got.Fields, c.fields) || len(is) != 1 {
			t.Errorf("%s: issues %+v", c.name, is)
		}
	}
	if fc := factsOf(t, "a/b.flac", tagged(map[string][]string{"DATE": {"2006"}, "ORIGINALDATE": {"1958"}, "RELEASEDATE": nil})); fc.Year != 1958 || fc.OriginalYear != 1958 {
		t.Errorf("legacy dates: year=%d orig=%d issues=%+v", fc.Year, fc.OriginalYear, fc.Issues)
	}
	if fc := factsOf(t, "a/b.flac", tagged(map[string][]string{"ARTIST": {"Alpha feat. Beta"}, "MUSICBRAINZ_ARTISTID": {"6b4ab5f6-3a2f-4b2e-9d1a-0a1c3a5e2f11", "7b4ab5f6-3a2f-4b2e-9d1a-0a1c3a5e2f11"}})); fc.Issues != nil {
		t.Errorf("valid split: %+v", fc.Issues)
	}

	// Disc folders merge.
	files := indexed(t, map[string]map[string][]string{
		"folk/Blue/CD 1/01.flac": tagged(nil),
		"folk/Blue/CD 1/02.flac": tagged(map[string][]string{"TRACKNUMBER": {"2"}}),
		"folk/Blue/CD2/01.flac":  tagged(map[string][]string{"DISCNUMBER": {"2"}}),
	})
	albums := group(files, map[string][]string{"folk/Blue": {"cover.jpg"}}, tagio.DefaultRules())
	if len(albums) != 1 || albums[0].Folder != "folk/Blue" || len(albums[0].Files) != 3 || albums[0].Files[2].Path != "folk/Blue/CD2/01.flac" ||
		albums[0].Issues != nil || albums[0].Title != "Blue" || albums[0].Artist != "Joni Mitchell" || albums[0].Year != 1971 || albums[0].Size != 300 || !albums[0].Added.Equal(time.Unix(0, 0)) {
		t.Fatalf("disc merge %+v", albums)
	}

	// Splits and two releases vs playlists.
	mb := func(id string) map[string][]string { return tagged(map[string][]string{"MUSICBRAINZ_ALBUMID": {id}}) }
	splits := group(indexed(t, map[string]map[string][]string{
		"folk/Blue/CD 1/01.flac": tagged(nil),
		"folk/Blue/CD 2/01.flac": tagged(map[string][]string{"ALBUMARTIST": {"Joni"}, "ALBUMARTISTS": {"Joni"}, "DISCNUMBER": {"2"}}),
		"rock/Ten/01.flac":       mb("11111111-1111-1111-1111-111111111111"),
		"rock/Ten/02.flac":       mb("22222222-2222-2222-2222-222222222222"),
		"playlists/Mix/01.flac":  tagged(map[string][]string{"ALBUM": {"One"}}),
		"playlists/Mix/02.flac":  tagged(map[string][]string{"ALBUM": {"Two"}}),
	}), map[string][]string{}, tagio.DefaultRules())
	if len(splits) != 6 {
		t.Fatalf("%d split albums", len(splits))
	}
	for _, a := range splits {
		_, split := issue(a.Issues, SplitAlbum)
		_, two := issue(a.Issues, TwoReleases)
		if (a.Folder == "folk/Blue" && (!split || two)) || (a.Folder == "rock/Ten" && (!split || !two)) || (a.Folder == "playlists/Mix" && split) {
			t.Errorf("%s: %v", a.Folder, kinds(a.Issues))
		}
	}

	// Album checks.
	chk := group(indexed(t, map[string]map[string][]string{
		"pop/Hits/01.flac": tagged(map[string][]string{"ALBUMARTIST": {"Various Artists"}, "ALBUMARTISTS": nil, "LABEL": {"A"}, "MUSICBRAINZ_RELEASEGROUPID": {"11111111-1111-1111-1111-111111111111"}}),
		"pop/Hits/02.flac": tagged(map[string][]string{"ALBUMARTIST": {"Various Artists"}, "ALBUMARTISTS": nil, "LABEL": {"B"}, "COMPILATION": {"1"}, "TRACKNUMBER": {"2"}, "MUSICBRAINZ_RELEASEGROUPID": {"22222222-2222-2222-2222-222222222222"}}),
	}), map[string][]string{}, tagio.DefaultRules())
	if len(chk) != 1 || !slices.Equal(kinds(chk[0].Issues), []Kind{ValuesDiffer, VariousArtists, TwoReleases, NoCover, GuideAlbumArtists}) || !chk[0].lamp() {
		t.Fatalf("album checks %+v", chk)
	}
	if is, _ := issue(chk[0].Issues, ValuesDiffer); !slices.Equal(is.Fields, []string{"compilation", "recordlabel"}) {
		t.Errorf("differ %q", is.Fields)
	}

	// Cover priority + unreadable skipping + quality summary.
	plain := indexed(t, map[string]map[string][]string{"folk/Blue/01.flac": tagged(nil)})
	embedded := indexed(t, map[string]map[string][]string{"folk/Blue/01.flac": tagged(nil)})
	embedded[0].Facts.HasPicture = true
	noEmb := tagio.NewRules(tagio.NavidromeConfig{CoverArtPriority: "folder.*, external"})
	for _, c := range []struct {
		name   string
		files  []*file
		images map[string][]string
		rules  *tagio.Rules
		want   bool
	}{
		{"cover file", plain, map[string][]string{"folk/Blue": {"cover.jpg"}}, tagio.DefaultRules(), true},
		{"back.jpg", plain, map[string][]string{"folk/Blue": {"back.jpg"}}, tagio.DefaultRules(), false},
		{"embedded", embedded, nil, tagio.DefaultRules(), true},
		{"embedded excluded", embedded, nil, noEmb, false},
		{"folder.png", plain, map[string][]string{"folk/Blue": {"folder.png"}}, noEmb, true},
		{"cover.jpg excluded", plain, map[string][]string{"folk/Blue": {"cover.jpg"}}, noEmb, false},
	} {
		if _, none := issue(group(c.files, c.images, c.rules)[0].Issues, NoCover); none == c.want {
			t.Errorf("%s: no_cover=%v", c.name, none)
		}
	}
	summ := indexed(t, map[string]map[string][]string{
		"folk/Blue/01.flac": tagged(nil), "folk/Blue/02.flac": tagged(map[string][]string{"TRACKNUMBER": {"2"}}), "folk/Blue/03.flac": tagged(map[string][]string{"TRACKNUMBER": {"3"}}),
	})
	for _, f := range summ {
		f.Facts.Codec, f.Facts.BitDepth, f.Facts.SampleRate, f.Facts.LengthMS = "flac", 24, 96000, 1000
		if f.Path == "folk/Blue/03.flac" {
			f.Facts.BitDepth, f.Facts.SampleRate = 16, 44100
		}
	}
	summ = append(summ, &file{Path: "folk/Blue/04.flac", Error: "broken"})
	if a := group(summ, map[string][]string{"folk/Blue": {"cover.jpg"}}, tagio.DefaultRules())[0]; len(a.Files) != 3 || a.Quality != "FLAC 24/96" || a.LengthMS != 3000 || a.lamp() {
		t.Errorf("summary %+v", a)
	}
}

func TestReissueYearAlbumCheck(t *testing.T) {
	t.Parallel()
	covers := map[string][]string{"rock/Album": {"cover.jpg"}}
	for _, tc := range []struct {
		name   string
		tracks map[string]map[string][]string
		want   bool
	}{
		{
			name: "every track shows reissue year",
			tracks: map[string]map[string][]string{
				"rock/Album/01.flac": tagged(map[string][]string{"DATE": {"1984"}, "ORIGINALDATE": {"1958"}, "RELEASEDATE": {"1984"}}),
				"rock/Album/02.flac": tagged(map[string][]string{"TRACKNUMBER": {"2"}, "DATE": {"1984"}, "ORIGINALDATE": {"1958"}, "RELEASEDATE": {"1984"}}),
			},
			want: true,
		},
		{
			name: "legacy date rule without releasedate",
			tracks: map[string]map[string][]string{
				"rock/Album/01.flac": tagged(map[string][]string{"DATE": {"2006"}, "ORIGINALDATE": {"1958"}, "RELEASEDATE": nil}),
			},
			want: false,
		},
		{
			name: "legitimate reissue keeping original date",
			tracks: map[string]map[string][]string{
				"rock/Album/01.flac": tagged(map[string][]string{"DATE": {"1971"}, "ORIGINALDATE": {"1971-03-19"}, "RELEASEDATE": {"2007-05-19"}, "ALBUMVERSION": {"Special Edition"}}),
			},
			want: false,
		},
		{
			name: "special edition with later bonus track",
			tracks: map[string]map[string][]string{
				"rock/Album/01.flac": tagged(map[string][]string{"DATE": {"1971"}, "ORIGINALDATE": {"1971-03-19"}, "RELEASEDATE": {"2007-05-19"}, "ALBUMVERSION": {"Special Edition"}}),
				"rock/Album/02.flac": tagged(map[string][]string{"TRACKNUMBER": {"2"}, "DATE": {"1996"}, "ORIGINALDATE": {"1971-03-19"}, "RELEASEDATE": {"2007-05-19"}, "ALBUMVERSION": {"Special Edition"}}),
			},
			want: false,
		},
		{
			name: "conflicting original years where one track matches its original",
			tracks: map[string]map[string][]string{
				"rock/Album/01.flac": tagged(map[string][]string{"DATE": {"1990"}, "ORIGINALDATE": {"1990"}, "RELEASEDATE": {"2007"}}),
				"rock/Album/02.flac": tagged(map[string][]string{"TRACKNUMBER": {"2"}, "DATE": {"2000"}, "ORIGINALDATE": {"1980"}, "RELEASEDATE": {"2007"}}),
			},
			want: false,
		},
		{
			name: "track without originaldate beside reissue-year track",
			tracks: map[string]map[string][]string{
				"rock/Album/01.flac": tagged(map[string][]string{"DATE": {"1984"}, "ORIGINALDATE": {"1958"}, "RELEASEDATE": {"1984"}}),
				"rock/Album/02.flac": tagged(map[string][]string{"TRACKNUMBER": {"2"}, "DATE": {"1984"}, "RELEASEDATE": {"1984"}}),
			},
			want: true,
		},
		{
			name: "undated track beside reissue-year track",
			tracks: map[string]map[string][]string{
				"rock/Album/01.flac": tagged(map[string][]string{"DATE": {"1984"}, "ORIGINALDATE": {"1958"}, "RELEASEDATE": {"1984"}}),
				"rock/Album/02.flac": tagged(map[string][]string{"TRACKNUMBER": {"2"}, "DATE": nil, "RELEASEDATE": nil}),
			},
			want: true,
		},
		{
			name: "no originaldate on any track",
			tracks: map[string]map[string][]string{
				"rock/Album/01.flac": tagged(map[string][]string{"DATE": {"2007"}, "RELEASEDATE": {"2007"}}),
			},
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := indexed(t, tc.tracks)
			for _, f := range files {
				if _, ok := issue(f.Facts.Issues, ReissueYear); ok {
					t.Fatalf("%s has track-level reissue_year: %+v", f.Path, f.Facts.Issues)
				}
			}
			a := group(files, covers, tagio.DefaultRules())[0]
			got, ok := issue(a.Issues, ReissueYear)
			if ok != tc.want {
				t.Fatalf("reissue_year = %v, want %v (issues %+v)", ok, tc.want, a.Issues)
			}
			if tc.want && !slices.Equal(got.Fields, []string{"originaldate", "recordingdate", "releasedate"}) {
				t.Fatalf("fields = %q", got.Fields)
			}
		})
	}
}

type folderSource struct{ id, name, folder string }

func (s folderSource) ID() string                           { return s.id }
func (s folderSource) Name() string                         { return s.name }
func (s folderSource) Health(context.Context) source.Health { return source.Health{OK: true} }
func (s folderSource) Folder() string                       { return s.folder }

const blockText = "Music Shelf download 418\nSource: Apple Music\nKind: album\nSource ID: 1440000000\nSource link: https://music.apple.com/ru/album/example/1440000000\nDelivered: FLAC 24-bit 48 kHz\nFinished: 2026-11-03T14:05:11+03:00\nTracks:\n  1  01. Shoreline.flac  song 1440000001  FLAC 24/48  done\n"

func TestSourcesAndWalkSources(t *testing.T) {
	at1 := time.Date(2026, 11, 3, 11, 5, 11, 0, time.UTC)
	block := parseProvenance([]byte(blockText))
	infos := []sourceInfo{{id: "qobuz", name: "Qobuz", folder: "qobuz"}, {id: "applemusic", name: "Apple Music", folder: "music/apple"}}
	for _, c := range []struct {
		name, folder string
		others       []string
		recs         []Record
		blocks       []provenance
		want         AlbumSource
	}{
		{name: "download", folder: "qobuz/Blue", recs: []Record{{Source: "qobuz", Kind: "album", ItemID: "a1", Folder: "qobuz/Blue", DownloadID: 7, Quality: "FLAC 24/96", At: at1}},
			want: AlbumSource{ID: "qobuz", Name: "Qobuz", By: byDownload, Kind: "album", ItemID: "a1", DownloadID: 7, Quality: "FLAC 24/96", At: "2026-11-03T11:05:11Z"}},
		{name: "import", folder: "qobuz/Blue", recs: []Record{{Source: "qobuz", Kind: "album", ItemID: "a1", Folder: "qobuz/Blue", Imported: true, At: at1}},
			want: AlbumSource{ID: "qobuz", Name: "Qobuz", By: byImport, Kind: "album", ItemID: "a1"}},
		{name: "album over track", folder: "qobuz/Blue", recs: []Record{{Source: "qobuz", Kind: "track", ItemID: "t1", Folder: "qobuz/Blue", DownloadID: 9, At: at1.Add(time.Hour)}, {Source: "qobuz", Kind: "album", ItemID: "a1", Folder: "qobuz/Blue", DownloadID: 8, At: at1}},
			want: AlbumSource{ID: "qobuz", Name: "Qobuz", By: byDownload, Kind: "album", ItemID: "a1", DownloadID: 8, At: "2026-11-03T11:05:11Z"}},
		{name: "moved", folder: "jazz/Blue", recs: []Record{{Source: "qobuz", Kind: "album", ItemID: "a1", Folder: "qobuz/Blue", Imported: true}},
			want: AlbumSource{ID: "qobuz", Name: "Qobuz", By: byImport, Kind: "album", ItemID: "a1", Recorded: "qobuz/Blue"}},
		{name: "ambiguous album name", folder: "jazz/Blue", others: []string{"rock/Blue"}, recs: []Record{{Source: "qobuz", Kind: "album", ItemID: "a1", Folder: "qobuz/Blue", Imported: true}}},
		{name: "ambiguous records", folder: "jazz/Blue", recs: []Record{{Source: "qobuz", Kind: "album", ItemID: "a1", Folder: "qobuz/Blue", Imported: true}, {Source: "applemusic", Kind: "album", ItemID: "a2", Folder: "music/apple/Blue", Imported: true}}},
		{name: "original folder still exists", folder: "jazz/Blue", others: []string{"qobuz/Blue"}, recs: []Record{{Source: "qobuz", Kind: "album", ItemID: "a1", Folder: "qobuz/Blue", Imported: true}}},
		{name: "shelf.txt alone", folder: "rock/Shoreline", blocks: block,
			want: AlbumSource{ID: "applemusic", Name: "Apple Music", By: byFile, Kind: "album", ItemID: "1440000000", DownloadID: 418, Quality: "FLAC 24-bit 48 kHz", At: "2026-11-03T11:05:11Z", Link: "https://music.apple.com/ru/album/example/1440000000"}},
		{name: "shelf.txt link", folder: "rock/Shoreline", blocks: block, recs: []Record{{Source: "applemusic", Kind: "album", ItemID: "1440000000", Folder: "rock/Shoreline", DownloadID: 418, At: at1}},
			want: AlbumSource{ID: "applemusic", Name: "Apple Music", By: byDownload, Kind: "album", ItemID: "1440000000", DownloadID: 418, At: "2026-11-03T11:05:11Z", Link: "https://music.apple.com/ru/album/example/1440000000"}},
		{name: "shelf.txt other item", folder: "rock/Shoreline", blocks: block, recs: []Record{{Source: "applemusic", Kind: "album", ItemID: "other", Folder: "rock/Shoreline", Imported: true}},
			want: AlbumSource{ID: "applemusic", Name: "Apple Music", By: byImport, Kind: "album", ItemID: "other"}},
		{name: "shelf.txt unknown source", folder: "rock/Shoreline", blocks: parseProvenance([]byte("Music Shelf download 1\nSource: Tidal\nKind: album\n"))},
		{name: "source folder", folder: "qobuz/Old", want: AlbumSource{ID: "qobuz", Name: "Qobuz", By: byFolder}},
		{name: "nested source folder", folder: "music/apple/Court", want: AlbumSource{ID: "applemusic", Name: "Apple Music", By: byFolder}},
		{name: "prefix mismatch", folder: "qobuz-old/Hejira"},
		{name: "unregistered source record", folder: "rock/Old", recs: []Record{{Source: "tidal", Kind: "album", ItemID: "x", Folder: "rock/Old", Imported: true}},
			want: AlbumSource{ID: "tidal", Name: "tidal", By: byImport, Kind: "album", ItemID: "x"}},
		{name: "plain", folder: "rock/Plain"},
		{name: "upload folder", folder: "uploads/Custom", want: AlbumSource{ID: UploadSourceID, Name: UploadSourceName, By: byFolder}},
	} {
		a := &album{Folder: c.folder, Source: AlbumSource{ID: "stale"}}
		albs := []*album{a}
		for _, f := range c.others {
			albs = append(albs, &album{Folder: f})
		}
		bm := map[string][]provenance{}
		if c.blocks != nil {
			bm[c.folder] = c.blocks
		}
		tellSources(albs, c.recs, bm, infos, "uploads")
		if a.Source != c.want {
			t.Errorf("%s: got %+v want %+v", c.name, a.Source, c.want)
		}
	}

	r := newRig(t)
	reg := source.NewRegistry()
	for _, s := range []folderSource{{"qobuz", "Qobuz", "qobuz"}, {"applemusic", "Apple Music", "apple-music"}} {
		_ = reg.Add(s)
	}
	r.m.sources, r.m.ix.sources = reg, reg
	var fail error
	r.m.ix.recs = func(context.Context) ([]Record, error) {
		return []Record{
			{Source: "qobuz", Kind: "album", ItemID: "a1", Folder: "qobuz/Blue", DownloadID: 7, Quality: "FLAC 24/96", At: at1},
			{Source: "qobuz", Kind: "album", ItemID: "a2", Folder: "qobuz/Hejira", Imported: true, At: at1},
		}, fail
	}
	addA := func(folder, title string) {
		r.add(folder+"/01.flac", "track.flac", tagged(map[string][]string{"ALBUM": {title}}))
	}
	addA("qobuz/Blue", "Blue")
	addA("jazz/Hejira", "Hejira")
	addA("apple-music/Court", "Court and Spark")
	addA("rock/Shoreline", "Shoreline")
	r.write("rock/Shoreline/shelf.txt", []byte(blockText))
	addA("rock/Plain", "Plain")
	r.walk()

	titles := func(q string) []string {
		var out []string
		for _, a := range r.albums(q).Albums {
			out = append(out, a.Title)
		}
		return out
	}
	for q, want := range map[string][]string{
		"?source=qobuz": {"Blue", "Hejira"}, "?source=applemusic": {"Court and Spark", "Shoreline"},
		"?source=none": {"Plain"}, "?source=qobuz&q=hejira&folder=jazz": {"Hejira"},
	} {
		if got := titles(q); !slices.Equal(got, want) {
			t.Errorf("%s: %q want %q", q, got, want)
		}
	}
	if rec := r.do(http.MethodGet, "/api/library/albums?source=tidal"); rec.Code != http.StatusBadRequest {
		t.Errorf("unknown source: %d", rec.Code)
	}
	blue := r.albums("?q=blue").Albums[0]
	var detail detailJSON
	r.getJSON("/api/library/albums/"+itoa(blue.ID), &detail)
	if blue.Source.By != byDownload || blue.Source.DownloadID != 7 || detail.Source != blue.Source ||
		r.albums("?q=hejira").Albums[0].Source.Recorded != "qobuz/Hejira" || r.albums("?q=shoreline").Albums[0].Source.Link == "" {
		t.Fatalf("sources mismatch: %+v", blue.Source)
	}
	var f filtersJSON
	r.getJSON("/api/library/filters", &f)
	if !slices.Equal(f.Sources, []sourceCountJSON{{"qobuz", "Qobuz", 2}, {"applemusic", "Apple Music", 2}}) || f.NoSource != 1 {
		t.Errorf("filters: %+v %d", f.Sources, f.NoSource)
	}
	if p := r.preview(runBody{Selection: selection{All: true, Source: "qobuz"}, Fixes: []string{FixReplayGain}}); p.Selected != 2 {
		t.Errorf("selected %d", p.Selected)
	}
	if rec := r.post("/api/library/runs/preview", runBody{Selection: selection{All: true, Source: "tidal"}, Fixes: []string{FixReplayGain}}); rec.Code != http.StatusBadRequest {
		t.Errorf("bad run source: %d", rec.Code)
	}
	fail = errors.New("database is locked")
	r.walk()
	if got := titles("?source=qobuz"); !slices.Equal(got, []string{"Blue", "Hejira"}) {
		t.Errorf("after failed read: %q", got)
	}
}

func TestMusicBrainzStatus(t *testing.T) {
	r := newRig(t)
	var calls atomic.Int32
	status, busy, retryAfter := http.StatusOK, 1, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		if busy > 0 {
			busy--
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	r.m.MB.Base, r.m.MB.Limit, r.m.MB.PingRetry = srv.URL, musicbrainz.NewLimiter(0), []time.Duration{time.Millisecond}
	ask := func() MusicBrainzJSON {
		var out MusicBrainzJSON
		r.getJSON("/api/library/musicbrainz", &out)
		return out
	}
	stale := func() { r.m.mb.last.CheckedAt = time.Now().Add(-mbFresh) }

	if got := ask(); !got.OK || got.Message != "" || got.CheckedAt.IsZero() {
		t.Fatalf("answers: %+v", got)
	}
	r.m.mb.last.CheckedAt = time.Now().Add(-15 * time.Second)
	ask()
	if calls.Load() != 2 {
		t.Fatalf("healthy probe at 15s: %d calls", calls.Load())
	}
	status = http.StatusServiceUnavailable
	stale()
	if got := ask(); got.OK || got.Message != textMBBusy {
		t.Fatalf("busy: %+v", got)
	}
	failedCalls := calls.Load()
	if got := ask(); got.OK || got.Message != textMBBusy || calls.Load() != failedCalls {
		t.Fatalf("cached failure: %+v", got)
	}
	status = http.StatusOK
	r.m.mb.last.CheckedAt = time.Now().Add(-15 * time.Second)
	if got := ask(); !got.OK || calls.Load() != failedCalls+1 {
		t.Fatalf("recovered at 15s: %+v", got)
	}

	status, retryAfter, r.m.mb.timeout, r.m.MB.PingRetry = http.StatusServiceUnavailable, "6", 40*time.Millisecond, []time.Duration{time.Second, time.Second}
	stale()
	if got := ask(); got.OK || got.Message != textMBBusy {
		t.Fatalf("timeout after 503: %+v", got)
	}
	retryAfter, r.m.MB.PingRetry = "", []time.Duration{time.Millisecond}

	block := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { <-block; w.WriteHeader(http.StatusOK) }))
	t.Cleanup(func() { close(block); slow.Close() })
	origBase := r.m.MB.Base
	r.m.MB.Base = slow.URL
	stale()
	if got := ask(); got.OK || got.Message != textMBDown {
		t.Fatalf("timeout before first response: %+v", got)
	}
	r.m.MB.Base, r.m.mb.timeout, status = origBase, 0, http.StatusInternalServerError
	stale()
	if got := ask(); got.OK || got.Message != textMBFailing {
		t.Fatalf("failing: %+v", got)
	}
	srv.Close()
	stale()
	if got := ask(); got.OK || got.Message != textMBDown {
		t.Fatalf("down: %+v", got)
	}
}

func TestDeleteMigrationKeepsTheHistory(t *testing.T) {
	d := dbtest.Open(t, New())
	dbtest.DownTo(t, d, New(), 6)
	exec := func(q string, args ...any) {
		if _, err := d.W.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	cnt := func(q string) int {
		var n int
		if err := d.W.Get(&n, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	const at = "2026-11-05T10:00:00.000Z"
	ins := `INSERT INTO library_changes (id, kind, target, parent, album_id, folder, title, artist, state, created_at) VALUES (?, ?, ?, ?, 1, 'qobuz/A', 'A', 'B', 'done', ?)`
	exec(ins, 1, "save", nil, nil, at)
	exec(ins, 2, "undo", 1, nil, at)
	exec(ins, 3, "save", nil, nil, at)
	exec(ins, 4, "save", nil, 3, at)
	exec(ins, 5, "save", nil, nil, at)
	exec(`DELETE FROM library_changes WHERE id = 5`)
	exec(`INSERT INTO library_change_files (change_id, path, before, after) VALUES (1, 'qobuz/A/01.flac', '{}', '{}')`)
	exec(`INSERT INTO library_runs (change_id, fixes) VALUES (3, '[]')`)
	exec(`INSERT INTO library_run_albums (run, position, album_id, change_id, title, artist, state) VALUES (3, 0, 1, 4, 'A', 'B', 'done')`)

	if err := db.MigrateUp(bg, d, dbtest.Discard, New()); err != nil {
		t.Fatal(err)
	}
	if cnt(`SELECT count(*) FROM library_changes`) != 4 || cnt(`SELECT count(*) FROM library_change_files`) != 1 || cnt(`SELECT count(*) FROM library_run_albums`) != 1 ||
		cnt(`SELECT count(*) FROM pragma_foreign_key_check`) != 0 || cnt(`PRAGMA foreign_keys`) != 1 {
		t.Fatal("rebuild lost rows or broke foreign keys")
	}
	var id int64
	if err := d.W.Get(&id, `INSERT INTO library_changes (kind, album_id, folder, title, artist, state, created_at) VALUES ('delete', 1, 'qobuz/A', 'A', 'B', 'done', ?) RETURNING id`, at); err != nil || id != 6 {
		t.Fatalf("delete id=%d err=%v", id, err)
	}
	exec(`DELETE FROM library_changes WHERE id = 1`)
	if cnt(`SELECT count(*) FROM library_change_files`) != 0 || cnt(`SELECT count(*) FROM library_changes WHERE id = 2`) != 0 {
		t.Error("save cascade failed")
	}
	exec(`DELETE FROM library_changes WHERE id = 3`)
	if cnt(`SELECT count(*) FROM library_run_albums`) != 0 || cnt(`SELECT count(*) FROM library_changes WHERE id = 4`) != 0 {
		t.Error("run cascade failed")
	}
	exec(ins, 7, "save", nil, nil, at)
	dbtest.DownTo(t, d, New(), 6)
	if cnt(`SELECT count(*) FROM library_changes`) != 1 || cnt(`PRAGMA foreign_keys`) != 1 {
		t.Error("down migration state")
	}
}
