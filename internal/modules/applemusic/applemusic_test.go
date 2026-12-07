package applemusic

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/platform/config"
	"github.com/tikhonp/shelf/internal/platform/hub"
	"github.com/tikhonp/shelf/internal/platform/module"
	"github.com/tikhonp/shelf/internal/platform/testwait"
	"github.com/tikhonp/shelf/internal/platform/web"
	"github.com/tikhonp/shelf/internal/source"
	"github.com/tikhonp/shelf/internal/wrapperapi"
)

var bg = context.Background()

func TestMain(m *testing.M) {
	if mode := os.Getenv("SHELF_FAKE_AMDL"); mode != "" {
		os.Exit(fakeAMDL(mode, os.Args[1:]))
	}
	os.Exit(m.Run())
}

func makeToken(exp time.Time, salt string) string {
	enc := base64.RawURLEncoding
	head := enc.EncodeToString([]byte(`{"alg":"ES256","kid":"WebPlayKid","typ":"JWT"}`))
	body := enc.EncodeToString(fmt.Appendf(nil, `{"iss":"AMPWebPlay","iat":%d,"exp":%d}`, exp.Add(-time.Hour).Unix(), exp.Unix()))
	return "eyJ" + strings.TrimPrefix(head, "eyJ") + "." + body + "." + enc.EncodeToString([]byte("sig-"+salt))
}

type fakeApple struct {
	t             *testing.T
	srv           *httptest.Server
	mu            sync.Mutex
	token         string
	tokens        int
	scrapes       int
	requests      []string
	fail401       int
	fail429       int
	retryAfter    string
	refuseViews   bool
	upcomingStage int
}

func newFakeApple(t *testing.T) *fakeApple {
	f := &fakeApple{t: t}
	f.rotate()
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeApple) rotate() {
	f.tokens++
	f.token = makeToken(time.Now().Add(48*time.Hour), fmt.Sprint(f.tokens))
}

func (f *fakeApple) currentToken() string { f.mu.Lock(); defer f.mu.Unlock(); return f.token }
func (f *fakeApple) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

func (f *fakeApple) fixture(w http.ResponseWriter, name string) {
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		f.t.Errorf("fixture %s: %v", name, err)
		http.Error(w, "no fixture", http.StatusInternalServerError)
		return
	}
	_, _ = w.Write(b)
}

func (f *fakeApple) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/":
		f.fixture(w, "page.html")
		return
	case "/assets/index~4f2a9c1b7e.js":
		f.scrapes++
		_, _ = fmt.Fprintf(w, `var e=1;const k="%s";var other="eyJbm90IHRoaXM.eyJub3Q.c2ln";`, f.token)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+f.token || r.Header.Get("Origin") != f.srv.URL {
		http.Error(w, "{}", http.StatusUnauthorized)
		return
	}
	f.requests = append(f.requests, r.URL.Path+"?"+r.URL.RawQuery)
	if f.fail401 > 0 {
		f.fail401--
		f.rotate()
		http.Error(w, "{}", http.StatusUnauthorized)
		return
	}
	if f.fail429 > 0 {
		f.fail429--
		if f.retryAfter != "" {
			w.Header().Set("Retry-After", f.retryAfter)
		}
		http.Error(w, "{}", http.StatusTooManyRequests)
		return
	}
	q := r.URL.Query()
	p := strings.TrimPrefix(r.URL.Path, "/v1/catalog/ru/")
	switch {
	case p == "search":
		f.fixture(w, "search-"+q.Get("types")+".json")
	case p == "albums/1440000000" && q.Get("include") == "tracks,artists":
		f.fixture(w, "album.json")
	case p == "albums/1440000000/tracks" && q.Get("offset") == "2":
		f.fixture(w, "album-tracks-2.json")
	case p == "albums/1440000090" && q.Get("include") == "tracks,artists":
		stage := max(f.upcomingStage, 1)
		pp := func(id string, avail bool) string {
			if !avail {
				return ""
			}
			return fmt.Sprintf(`,"playParams":{"id":"%s","kind":"song"}`, id)
		}
		_, _ = fmt.Fprintf(w, `{"data":[{"id":"1440000090","type":"albums","attributes":{"name":"Upcoming Score","artistName":"Northern Static","releaseDate":"2026-12-11","trackCount":3,"isComplete":%t,"isPrerelease":%t,"audioTraits":["atmos","lossless","lossy-stereo"]},"relationships":{"tracks":{"data":[`+
			`{"id":"1440000091","type":"songs","attributes":{"name":"Shoreline","artistName":"Northern Static","trackNumber":1,"discNumber":1,"durationInMillis":201500,"audioTraits":["lossless"]%s}},`+
			`{"id":"1440000092","type":"songs","attributes":{"name":"Undertow","artistName":"Northern Static","trackNumber":2,"discNumber":1,"audioTraits":["atmos","lossless"]%s}},`+
			`{"id":"1440000093","type":"songs","attributes":{"name":"Breakwater","artistName":"Northern Static","trackNumber":3,"discNumber":1,"audioTraits":["lossless"]%s}}`+
			`]}}}]}`, stage >= 3, stage < 3, pp("1440000091", stage >= 1), pp("1440000092", stage >= 2), pp("1440000093", stage >= 3))
	case p == "albums/1440000099" && q.Get("include") == "tracks,artists":
		_, _ = w.Write([]byte(`{"data":[{"id":"1440000099","type":"albums","attributes":{"name":"Unreleased Album","artistName":"Northern Static","releaseDate":"2027-01-01","trackCount":2,"isComplete":false,"isPrerelease":true,"audioTraits":["lossless"]},"relationships":{"tracks":{"data":[` +
			`{"id":"1440000991","type":"songs","attributes":{"name":"Track 1","artistName":"Northern Static","trackNumber":1,"discNumber":1,"audioTraits":["lossless"]}},` +
			`{"id":"1440000992","type":"songs","attributes":{"name":"Track 2","artistName":"Northern Static","trackNumber":2,"discNumber":1,"audioTraits":["lossless"]}}` +
			`]}}}]}`))
	case p == "songs/1440000092":
		_, _ = w.Write([]byte(`{"data":[{"id":"1440000092","type":"songs","attributes":{"name":"Track 2","artistName":"Northern Static","albumName":"Upcoming Score","trackNumber":2,"discNumber":1,"audioTraits":["lossless"]}}]}`))
	case p == "albums/1109714933" && q.Get("include") == "tracks,artists":
		f.fixture(w, "live/album-1109714933.json")
	case p == "songs/1440000002":
		f.fixture(w, "song.json")
	case p == "playlists/pl.0123456789abcdef":
		f.fixture(w, "playlist.json")
	case p == "artists/657515" && q.Get("views") != "":
		f.fixture(w, "live/artist-657515-views.json")
	case p == "artists/657515/view/full-albums" && q.Get("offset") == "10":
		f.fixture(w, "live/artist-657515-view-full-albums-10.json")
	case p == "artists/657515/view/singles" && (q.Get("offset") == "10" || q.Get("offset") == "20"):
		f.fixture(w, "live/artist-657515-view-singles-"+q.Get("offset")+".json")
	case p == "playlists/pl.videos":
		_, _ = w.Write([]byte(`{"data":[{"id":"pl.videos","type":"playlists","attributes":{"name":"Videos"},"relationships":{"tracks":{"data":[{"id":"1500000001","type":"music-videos","attributes":{"name":"Shoreline (Video)"}}]}}}]}`))
	case p == "artists/111" && q.Get("views") != "":
		f.fixture(w, "artist-views.json")
	case p == "artists/111/view/full-albums" && q.Get("offset") == "1":
		f.fixture(w, "artist-view-2.json")
	case p == "artists/222" && q.Get("views") != "" && f.refuseViews:
		http.Error(w, `{"errors":[{"status":"400"}]}`, http.StatusBadRequest)
	case p == "artists/222" && q.Get("views") != "":
		_, _ = w.Write([]byte(`{"data":[{"id":"222","type":"artists","attributes":{"name":"Harbor Lights"}}]}`))
	case p == "artists/222":
		f.fixture(w, "artist.json")
	case p == "artists/222/albums" && q.Get("offset") == "0":
		f.fixture(w, "artist-albums.json")
	case p == "artists/222/albums" && q.Get("offset") == "100":
		f.fixture(w, "artist-albums-2.json")
	default:
		http.Error(w, `{"errors":[{"status":"404"}]}`, http.StatusNotFound)
	}
}

type fakeWrapper struct {
	srv      *httptest.Server
	mu       sync.Mutex
	regions  []string
	state    wrapperapi.Status
	down     bool
	statuses int
	logins   []wrapperapi.LoginRequest
	codes    []string
	restarts int
}

const wrapperToken = "wrapper-secret"

func newFakeWrapper(t *testing.T) *fakeWrapper {
	f := &fakeWrapper{regions: []string{"ru"}, state: wrapperapi.Status{State: wrapperapi.Running, Storefront: "ru", Since: time.Now().UTC()}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeWrapper) set(fn func(f *fakeWrapper)) { f.mu.Lock(); defer f.mu.Unlock(); fn(f) }

func (f *fakeWrapper) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		if hj, ok := w.(http.Hijacker); ok {
			if c, _, err := hj.Hijack(); err == nil {
				_ = c.Close()
				return
			}
		}
		http.Error(w, "down", http.StatusBadGateway)
		return
	}
	if r.URL.Path == "/status" {
		f.statuses++
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "SUCCESS", "data": map[string]any{"regions": f.regions}})
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+wrapperToken {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(wrapperapi.ErrorBody{Error: "wrong or missing token"})
		return
	}
	answer := func(code int) { w.WriteHeader(code); _ = json.NewEncoder(w).Encode(f.state) }
	switch r.Method + " " + r.URL.Path {
	case "GET " + wrapperapi.PathState:
		answer(http.StatusOK)
	case "POST " + wrapperapi.PathLogin:
		var req wrapperapi.LoginRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if f.state.Busy() {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(wrapperapi.ErrorBody{Error: "a sign-in is running"})
			return
		}
		f.logins = append(f.logins, req)
		f.state = wrapperapi.Status{State: wrapperapi.SigningIn, Since: time.Now().UTC()}
		answer(http.StatusAccepted)
	case "POST " + wrapperapi.PathCode:
		var req wrapperapi.CodeRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if f.state.State != wrapperapi.AwaitingCode {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(wrapperapi.ErrorBody{Error: "the wrapper is not waiting for a code"})
			return
		}
		f.codes = append(f.codes, req.Code)
		f.state = wrapperapi.Status{State: wrapperapi.SigningIn, Since: time.Now().UTC()}
		answer(http.StatusOK)
	case "POST " + wrapperapi.PathRestart:
		f.restarts++
		f.state = wrapperapi.Status{State: wrapperapi.Starting, Since: time.Now().UTC()}
		answer(http.StatusAccepted)
	case "GET " + wrapperapi.PathLog:
		_ = json.NewEncoder(w).Encode(wrapperapi.LogPage{Lines: []wrapperapi.LogLine{{N: 7, Text: "wrapper-lite listening on 0.0.0.0:12340"}}})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

const baseConfig = `general:
  lite-server: "http://127.0.0.1:12340"
  language: "en-GB"
  storefront: "us"
  exit-on-error: false
paths:
  alac: "/downloads"
  album-folder: "{ArtistName} - {AlbumName} ({ReleaseYear})[{Quality}]"
convert:
  after-download: true
  format: "flac"
`

type rig struct {
	t                  *testing.T
	m                  *Module
	s                  *Source
	apple              *fakeApple
	wrap               *fakeWrapper
	hub                *hub.Hub
	data, music, cfgPt string
}

func newRig(t *testing.T, env ...string) *rig {
	t.Helper()
	r := &rig{t: t, apple: newFakeApple(t), wrap: newFakeWrapper(t), hub: hub.New(), data: t.TempDir(), music: t.TempDir()}
	r.cfgPt = filepath.Join(t.TempDir(), "amdl.yaml")
	if err := os.WriteFile(r.cfgPt, []byte(baseConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{
		"SHELF_DATA_DIR": r.data, "SHELF_MUSIC_DIR": r.music, "SHELF_AMDL_CONFIG": r.cfgPt,
		"SHELF_WRAPPER_URL": r.wrap.srv.URL, "SHELF_WRAPPER_CONTROL_URL": r.wrap.srv.URL,
		"SHELF_WRAPPER_TOKEN": wrapperToken, "SHELF_AMDL_TIMEOUT": "1m", "SHELF_DOWNLOADS_ENABLED": "true",
	}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		vars[k] = v
	}
	cfg, err := config.Load(func(k string) (string, bool) { v, ok := vars[k]; return v, ok })
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	r.m = New()
	r.m.AMDL = exe
	r.m.PollEvery, r.m.PollBusy = 20*time.Millisecond, 10*time.Millisecond
	if err := r.m.Init(module.Deps{Cfg: cfg, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Hub: r.hub}); err != nil {
		t.Fatal(err)
	}
	r.s = r.m.Source()
	if r.s.catalog != nil {
		r.s.catalog.api, r.s.catalog.web = r.apple.srv.URL, r.apple.srv.URL
		r.s.catalog.sleep = func(context.Context, time.Duration) error { return nil }
	}
	return r
}

func (r *rig) item(kind source.Kind, id string) source.Item {
	r.t.Helper()
	it, err := r.s.Item(bg, source.Ref{Source: ID, Kind: kind, ID: id})
	if err != nil {
		r.t.Fatal(err)
	}
	return it
}

func (r *rig) do(method, path, body string) *httptest.ResponseRecorder {
	e := echo.New()
	e.HTTPErrorHandler = web.ErrorHandler
	r.m.Routes(e.Group("/api"))
	rec := httptest.NewRecorder()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("Content-Type", "application/json")
	e.ServeHTTP(rec, req)
	return rec
}

func decodeStatus(t *testing.T, rec *httptest.ResponseRecorder) wrapperapi.Status {
	t.Helper()
	var st wrapperapi.Status
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("%v: %s", err, rec.Body)
	}
	return st
}

func flacHeader(bits, rate int) []byte {
	b := []byte("fLaC")
	b = append(b, 0x80, 0, 0, 34)
	si := make([]byte, 34)
	binary.BigEndian.PutUint16(si[0:], 4096)
	binary.BigEndian.PutUint16(si[2:], 4096)
	v := uint32(rate)<<12 | uint32(1)<<9 | uint32(bits-1)<<4
	si[10], si[11], si[12], si[13] = byte(v>>24), byte(v>>16), byte(v>>8), byte(v)
	return append(b, si...)
}

func am(kind source.Kind, id string) source.Ref { return source.Ref{Source: ID, Kind: kind, ID: id} }

func TestModuleAndConfig(t *testing.T) {
	t.Run("enabled", func(t *testing.T) {
		r := newRig(t)
		if !r.s.Enabled() || r.s.ID() != "applemusic" || r.s.Name() != "Apple Music" || len(r.m.Sources()) != 1 {
			t.Fatal("not enabled")
		}
		if f, ok := source.DefaultFormat(r.s.Formats()); !ok || f.ID != "applemusic:alac" {
			t.Fatalf("%+v", f)
		}
		if _, err := os.Stat(filepath.Join(r.data, "amdl")); !os.IsNotExist(err) {
			t.Fatalf("Init wrote %v", err)
		}
	})
	t.Run("missing or broken config", func(t *testing.T) {
		r := newRig(t, "SHELF_AMDL_CONFIG=/nowhere/amdl.yaml")
		if r.s.Enabled() || r.do(http.MethodGet, "/api/applemusic/wrapper", "").Code != http.StatusOK {
			t.Fatal("missing config state")
		}
		broken := filepath.Join(t.TempDir(), "broken.yaml")
		if err := os.WriteFile(broken, []byte("general: [\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if newRig(t, "SHELF_AMDL_CONFIG="+broken).s.Enabled() {
			t.Fatal("enabled with broken config")
		}
		r = newRig(t, "SHELF_AMDL_CONFIG=")
		if r.s.Enabled() {
			t.Fatal("enabled")
		}
		if rec := r.do(http.MethodGet, "/api/applemusic/wrapper", ""); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "not set up") {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		if err := r.m.Run(bg); err != nil {
			t.Fatal(err)
		}
		if _, ok := r.s.ParseLink("https://music.apple.com/ru/album/1"); !ok {
			t.Fatal("switched-off source forgot its links")
		}
	})
	t.Run("downloads disabled", func(t *testing.T) {
		r := newRig(t, "SHELF_DOWNLOADS_ENABLED=false", "SHELF_AMDL_CONFIG=/nonexistent/amdl.yaml")
		if r.s.Enabled() || r.m.Run(bg) != nil || r.do(http.MethodGet, "/api/applemusic/wrapper", "").Code != http.StatusNotFound {
			t.Fatal("should stay off")
		}
	})
}

func TestWrapperRoutesAndHealth(t *testing.T) {
	t.Run("routes and password redaction", func(t *testing.T) {
		r := newRig(t)
		if rec := r.do(http.MethodGet, "/api/applemusic/wrapper", ""); rec.Code != http.StatusOK || decodeStatus(t, rec).Storefront != "ru" {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		rec := r.do(http.MethodPost, "/api/applemusic/wrapper/login", `{"username":" me@example.com ","password":"p4ss w0rd"}`)
		if rec.Code != http.StatusAccepted || decodeStatus(t, rec).State != wrapperapi.SigningIn ||
			len(r.wrap.logins) != 1 || r.wrap.logins[0] != (wrapperapi.LoginRequest{Username: "me@example.com", Password: "p4ss w0rd"}) {
			t.Fatalf("%d %s %+v", rec.Code, rec.Body, r.wrap.logins)
		}
		if rec = r.do(http.MethodPost, "/api/applemusic/wrapper/login", `{"username":"me@example.com","password":"x"}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "a sign-in is running") {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		for _, bad := range []string{`{"username":"","password":"x"}`, `{"username":"a"}`, `not json`} {
			if rec := r.do(http.MethodPost, "/api/applemusic/wrapper/login", bad); rec.Code != http.StatusBadRequest {
				t.Errorf("%s: %d", bad, rec.Code)
			}
		}
		r.wrap.set(func(f *fakeWrapper) { f.state = wrapperapi.Status{State: wrapperapi.AwaitingCode} })
		if rec = r.do(http.MethodPost, "/api/applemusic/wrapper/code", `{"code":" 123456 "}`); rec.Code != http.StatusOK || len(r.wrap.codes) != 1 || r.wrap.codes[0] != "123456" {
			t.Fatalf("%d %s %v", rec.Code, rec.Body, r.wrap.codes)
		}
		if rec = r.do(http.MethodPost, "/api/applemusic/wrapper/code", `{"code":"123456"}`); rec.Code != http.StatusConflict {
			t.Fatalf("%d", rec.Code)
		}
		if rec = r.do(http.MethodPost, "/api/applemusic/wrapper/restart", ""); rec.Code != http.StatusAccepted || r.wrap.restarts != 1 || decodeStatus(t, rec).State != wrapperapi.Starting {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		if rec = r.do(http.MethodGet, "/api/applemusic/wrapper/log?after=3", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "wrapper-lite listening") {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		if rec = r.do(http.MethodGet, "/api/applemusic/wrapper/log?after=x", ""); rec.Code != http.StatusBadRequest {
			t.Fatalf("%d", rec.Code)
		}

		r2 := newRig(t, "SHELF_WRAPPER_TOKEN=wrong")
		if rec = r2.do(http.MethodGet, "/api/applemusic/wrapper", ""); rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "SHELF_WRAPPER_TOKEN") {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		if h := r2.s.Health(bg); h.OK || !strings.Contains(h.Message, "refused") {
			t.Fatalf("%+v", h)
		}
		var buf bytes.Buffer
		r.m.log = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		r.wrap.set(func(f *fakeWrapper) { f.state = wrapperapi.Status{State: wrapperapi.SigningIn} })
		r.do(http.MethodPost, "/api/applemusic/wrapper/login", `{"username":"me@example.com","password":"hunter2-secret"}`)
		r.wrap.set(func(f *fakeWrapper) { f.down = true })
		if rec = r.do(http.MethodGet, "/api/applemusic/wrapper", ""); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "does not answer") {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		r.do(http.MethodPost, "/api/applemusic/wrapper/login", `{"username":"me@example.com","password":"hunter2-secret"}`)
		if strings.Contains(buf.String(), "hunter2") {
			t.Fatalf("password leaked in log:\n%s", buf.String())
		}
	})
	t.Run("health follows wrapper", func(t *testing.T) {
		r := newRig(t)
		if h := r.s.Health(bg); h.OK || h.Message != "Waiting for the wrapper" {
			t.Fatalf("%+v", h)
		}
		events, stop := r.hub.Subscribe(SourceTopic)
		defer stop()
		ctx, cancel := context.WithCancel(bg)
		done := make(chan error, 1)
		go func() { done <- r.m.Run(ctx) }()
		defer func() {
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		}()
		next := func() SourceEvent {
			t.Helper()
			select {
			case e := <-events:
				return e.Data.(SourceEvent)
			case <-time.After(testwait.For(5 * time.Second)):
				t.Fatal("no source event")
				return SourceEvent{}
			}
		}
		if e := next(); !e.OK || e.Message != "Signed in, storefront RU" || e.Wrapper == nil || e.Wrapper.State != wrapperapi.Running || e.ID != ID {
			t.Fatalf("%+v", e)
		}
		if h := r.s.Health(bg); !h.OK || h.Detail.(wrapperapi.Status).Storefront != "ru" {
			t.Fatalf("%+v", h)
		}
		r.wrap.set(func(f *fakeWrapper) { f.state = wrapperapi.Status{State: wrapperapi.SignedOut} })
		if e := next(); e.OK || e.Message != "The wrapper is signed out" {
			t.Fatalf("%+v", e)
		}
		r.wrap.set(func(f *fakeWrapper) {
			f.state = wrapperapi.Status{State: wrapperapi.Error, Error: "auth error: code=-20101, message=Wrong password."}
		})
		if e := next(); e.OK || e.Message != "auth error: code=-20101, message=Wrong password." {
			t.Fatalf("%+v", e)
		}
		r.wrap.set(func(f *fakeWrapper) { f.down = true })
		if e := next(); e.OK || e.Message != "The wrapper does not answer" || e.Wrapper != nil {
			t.Fatalf("%+v", e)
		}
		select {
		case e := <-events:
			t.Fatalf("repeat %+v", e)
		case <-time.After(100 * time.Millisecond):
		}
	})
}

func TestLinks(t *testing.T) {
	s := &Source{}
	for link, want := range map[string]source.Ref{
		"https://music.apple.com/ru/album/low-tide-hymns/1440000000":                     am(source.KindAlbum, "1440000000"),
		"https://music.apple.com/ru/album/1440000000":                                    am(source.KindAlbum, "1440000000"),
		"https://music.apple.com/us/album/low-tide-hymns/1440000000?l=en-GB":             am(source.KindAlbum, "1440000000"),
		"https://music.apple.com/ru/album/low-tide-hymns/1440000000?i=1440000002":        am(source.KindTrack, "1440000002"),
		"https://music.apple.com/album/low-tide-hymns/1440000000/":                       am(source.KindAlbum, "1440000000"),
		"https://itunes.apple.com/ru/album/low-tide-hymns/id1440000000?i=1440000002":     am(source.KindTrack, "1440000002"),
		"http://itunes.apple.com/us/album/id1440000000":                                  am(source.KindAlbum, "1440000000"),
		"https://classical.music.apple.com/ru/album/1440000000":                          am(source.KindAlbum, "1440000000"),
		"  https://MUSIC.apple.com/ru/song/undertow/1440000002  ":                        am(source.KindTrack, "1440000002"),
		"https://music.apple.com/ru/song/1440000002":                                     am(source.KindTrack, "1440000002"),
		"https://music.apple.com/ru/playlist/ambient-essentials/pl.0123456789abcdef":     am(source.KindPlaylist, "pl.0123456789abcdef"),
		"https://music.apple.com/ru/playlist/my-mix/pl.u-AbC_d-1":                        am(source.KindPlaylist, "pl.u-AbC_d-1"),
		"https://music.apple.com/ru/artist/northern-static/111":                          am(source.KindArtist, "111"),
		"https://music.apple.com/ru/artist/111":                                          am(source.KindArtist, "111"),
		"https://beta.music.apple.com/gb/artist/northern-static/111?see-all=full-albums": am(source.KindArtist, "111"),
	} {
		if got, ok := s.ParseLink(link); !ok || got != want {
			t.Errorf("%s: %+v %v, want %+v", link, got, ok, want)
		}
	}
	for _, link := range []string{
		"https://open.qobuz.com/album/1440000000", "https://music.apple.com/ru/album/low-tide-hymns/",
		"https://music.apple.com/ru/album/low-tide-hymns/abc", "https://music.apple.com/ru/playlist/x/12345",
		"https://music.apple.com/ru/artist/x/pl.abc", "https://music.apple.com/ru/browse", "https://music.apple.com/ru/new",
		"https://music.apple.com/ru/curator/apple-music-ambient/976439528", "https://music.apple.com/ru/a/b/c/1",
		"ftp://music.apple.com/ru/album/1", "music.apple.com/ru/album/1",
		"https://evil.example/music.apple.com/ru/album/1", "https://music.apple.com.evil.example/ru/album/1",
	} {
		if ref, ok := s.ParseLink(link); ok {
			t.Errorf("%s claimed as %+v", link, ref)
		}
	}
	for _, link := range []string{
		"https://music.apple.com/ru/music-video/shoreline/1500000001", "https://music.apple.com/ru/music-video/1500000001",
		"https://music.apple.com/ru/station/northern-static-station/ra.1440000000", "https://music.apple.com/station/ra.978194965",
	} {
		if _, ok := s.ParseLink(link); ok || !s.RefuseLink(link) {
			t.Errorf("%s: claimed %v, refused %v", link, ok, s.RefuseLink(link))
		}
	}
	for _, link := range []string{"https://music.apple.com/ru/album/1440000000", "https://example.com/ru/music-video/x/1", "https://music.apple.com/ru/music-video"} {
		if s.RefuseLink(link) {
			t.Errorf("%s refused", link)
		}
	}
	for ref, want := range map[source.Ref]string{
		am(source.KindAlbum, "1440000000"):             "https://music.apple.com/ru/album/1440000000",
		am(source.KindTrack, "1440000002"):             "https://music.apple.com/ru/song/1440000002",
		am(source.KindPlaylist, "pl.0123456789abcdef"): "https://music.apple.com/ru/playlist/pl.0123456789abcdef",
	} {
		if got := downloadLink("ru", ref); got != want {
			t.Errorf("%s, want %s", got, want)
		}
	}
}

func TestTokensAndBackoff(t *testing.T) {
	t.Run("scrape", func(t *testing.T) {
		r := newRig(t)
		tok, err := r.s.catalog.scrape(bg)
		if err != nil || tok != r.apple.currentToken() {
			t.Fatalf("%q %v", tok, err)
		}
		if d := time.Until(expiry(tok)); d < 47*time.Hour || d > 49*time.Hour {
			t.Fatalf("exp %v", d)
		}
		for page, want := range map[string]string{
			"<html>no script</html>":                     "no index script",
			`<script src="/assets/index~1.js"></script>`: "no token",
		} {
			bare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/" {
					_, _ = w.Write([]byte(page))
					return
				}
				_, _ = w.Write([]byte("const nothing = 1;"))
			}))
			c := newCatalog(&http.Client{}, nil, nil)
			c.web = bare.URL
			if _, err := c.scrape(bg); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v", want, err)
			}
			bare.Close()
		}
	})
	t.Run("cached and 401 refresh", func(t *testing.T) {
		now := time.Now()
		fetches := 0
		exp := now.Add(time.Hour)
		tk := &tokens{fetch: func(context.Context) (string, error) { fetches++; return makeToken(exp, "x"), nil }, now: func() time.Time { return now }}
		for range 3 {
			if _, err := tk.get(bg); err != nil {
				t.Fatal(err)
			}
		}
		now = exp.Add(-11 * time.Minute)
		_, _ = tk.get(bg)
		if fetches != 1 {
			t.Fatalf("fetches=%d before window", fetches)
		}
		now = exp.Add(-9 * time.Minute)
		_, _ = tk.get(bg)
		if fetches != 2 {
			t.Fatalf("fetches=%d in refresh window", fetches)
		}
		tk = &tokens{fetch: func(context.Context) (string, error) { fetches++; return "eyJa.eyJb.c", nil }, now: func() time.Time { return now }}
		fetches = 0
		_, _ = tk.get(bg)
		now = now.Add(59 * time.Minute)
		_, _ = tk.get(bg)
		if fetches != 1 {
			t.Fatalf("fetches=%d without exp", fetches)
		}

		r := newRig(t)
		r.item(source.KindTrack, "1440000002")
		r.item(source.KindTrack, "1440000002")
		if r.apple.scrapes != 1 {
			t.Fatalf("%d scrapes", r.apple.scrapes)
		}
		r.apple.mu.Lock()
		r.apple.fail401 = 1
		r.apple.mu.Unlock()
		if it := r.item(source.KindTrack, "1440000002"); it.Title != "Undertow" || r.apple.scrapes != 2 {
			t.Fatalf("%q after %d scrapes", it.Title, r.apple.scrapes)
		}
		r.apple.mu.Lock()
		r.apple.fail401 = 2
		r.apple.mu.Unlock()
		_, err := r.s.Item(bg, am(source.KindTrack, "1440000002"))
		var se *statusError
		if !errors.As(err, &se) || se.status != 401 || strings.Contains(err.Error(), "eyJ") {
			t.Fatalf("%v", err)
		}
	})
	t.Run("backoff on 429", func(t *testing.T) {
		r := newRig(t)
		var waits []time.Duration
		r.s.catalog.sleep = func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }
		r.apple.mu.Lock()
		r.apple.fail429 = 3
		r.apple.mu.Unlock()
		if it := r.item(source.KindTrack, "1440000002"); it.Title != "Undertow" || !slices.Equal(waits, []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second}) {
			t.Fatalf("waits %v", waits)
		}
		waits = nil
		r.apple.mu.Lock()
		r.apple.fail429 = 4
		r.apple.mu.Unlock()
		if _, err := r.s.Item(bg, am(source.KindTrack, "1440000002")); !errors.Is(err, ErrRateLimited) || len(waits) != 3 {
			t.Fatalf("%v after %v", err, waits)
		}
		waits = nil
		r.apple.mu.Lock()
		r.apple.fail429, r.apple.retryAfter = 2, "600"
		r.apple.mu.Unlock()
		r.item(source.KindTrack, "1440000002")
		if !slices.Equal(waits, []time.Duration{time.Minute, time.Minute}) {
			t.Fatalf("waits %v", waits)
		}
		r.s.catalog.sleep = sleepCtx
		r.apple.mu.Lock()
		r.apple.fail429, r.apple.retryAfter = 1, ""
		r.apple.mu.Unlock()
		ctx, cancel := context.WithTimeout(bg, 50*time.Millisecond)
		defer cancel()
		if _, err := r.s.Item(ctx, am(source.KindTrack, "1440000002")); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	})
}

func sectionIDs(it source.Item) map[string][]string {
	out := map[string][]string{}
	for _, s := range it.Sections {
		out[s.ID] = []string{}
		for _, a := range s.Items {
			out[s.ID] = append(out[s.ID], a.Ref.ID)
		}
	}
	return out
}

func TestCatalog(t *testing.T) {
	t.Run("search and traits", func(t *testing.T) {
		for _, tc := range []struct {
			traits []string
			want   source.Quality
		}{
			{[]string{"atmos", "hi-res-lossless", "lossless", "lossy-stereo", "spatial"}, source.Quality{Codec: "alac", HiRes: true, Atmos: true, Badge: "Hi-Res Lossless"}},
			{[]string{"lossless", "lossy-stereo"}, source.Quality{Codec: "alac", Badge: "Lossless"}},
			{[]string{"atmos", "lossy-stereo", "spatial"}, source.Quality{Codec: "aac", Atmos: true, Badge: "AAC"}},
			{[]string{"lossy-stereo"}, source.Quality{Codec: "aac", Badge: "AAC"}},
			{nil, source.Quality{}},
		} {
			if got := qualityFromTraits(tc.traits); got != tc.want {
				t.Errorf("%v: %+v, want %+v", tc.traits, got, tc.want)
			}
		}

		r := newRig(t)
		p, err := r.s.Search(bg, source.Query{Kind: source.KindAlbum, Text: "northern", Limit: 2})
		if err != nil || len(p.Items) != 2 || p.Total != 3 || p.Limit != 2 {
			t.Fatalf("%+v %v", p, err)
		}
		want := source.Item{
			Ref: am(source.KindAlbum, "1440000000"), Title: "Low Tide Hymns", Artist: "Northern Static",
			Year: 2019, ReleaseDate: "2019-03-01", Label: "Example Label", UPC: "0000000000017", Genre: "Electronic", Explicit: true,
			TrackCount: 3, CoverURL: "https://is1-ssl.mzstatic.com/image/thumb/Music/v4/aa/bb/cc/source/600x600bb.jpg",
			URL: "https://music.apple.com/ru/album/low-tide-hymns/1440000000", Quality: source.Quality{Codec: "alac", HiRes: true, Atmos: true, Badge: "Hi-Res Lossless"},
		}
		if !reflect.DeepEqual(p.Items[0], want) {
			t.Fatalf("got %+v\nwant %+v", p.Items[0], want)
		}
		if s := p.Items[1]; s.Year != 2021 || s.Quality.Badge != "AAC" || !strings.HasSuffix(s.CoverURL, "/600x600bb.jpg") {
			t.Fatalf("%+v", s)
		}
		if c0 := r.apple.calls()[0]; !strings.Contains(c0, "types=albums") || !strings.Contains(c0, "l=en-GB") || !strings.Contains(c0, "limit=2") {
			t.Fatalf("%q", c0)
		}
		p, _ = r.s.Search(bg, source.Query{Kind: source.KindTrack, Text: "shoreline"})
		if s := p.Items[0]; s.Ref.Kind != source.KindTrack || s.Album != "Low Tide Hymns" || s.Duration != 202 || s.ISRC != "XX0000000001" || s.TrackCount != 1 || p.Total != 1 {
			t.Fatalf("%+v %d", s, p.Total)
		}
		p, _ = r.s.Search(bg, source.Query{Kind: source.KindArtist, Text: "northern"})
		if len(p.Items) != 2 || p.Items[0].Ref != am(source.KindArtist, "111") || p.Items[1].CoverURL != "" {
			t.Fatalf("%+v", p.Items)
		}
		p, _ = r.s.Search(bg, source.Query{Kind: source.KindPlaylist, Text: "ambient"})
		if pl := p.Items[0]; pl.Ref.ID != "pl.0123456789abcdef" || pl.Artist != "Apple Music Ambient" || !strings.HasSuffix(pl.CoverURL, "600x600cc.jpg") {
			t.Fatalf("%+v", pl)
		}
		before := len(r.apple.calls())
		if p, err := r.s.Search(bg, source.Query{Kind: source.KindAlbum, Text: "  "}); err != nil || len(p.Items) != 0 || len(r.apple.calls()) != before {
			t.Fatalf("%+v %v", p, err)
		}
		_, _ = r.s.Search(bg, source.Query{Kind: source.KindAlbum, Text: "x", Limit: 100, Offset: 50})
		if last := r.apple.calls()[len(r.apple.calls())-1]; !strings.Contains(last, "limit=25") || !strings.Contains(last, "offset=50") {
			t.Fatal(last)
		}
		if _, err := r.s.Search(bg, source.Query{Kind: source.KindLabel, Text: "x"}); err == nil {
			t.Fatal("label search accepted")
		}
	})
	t.Run("album playlist song paging", func(t *testing.T) {
		r := newRig(t)
		it := r.item(source.KindAlbum, "1440000000")
		want := source.Track{ID: "1440000003", Position: 3, Disc: 2, Title: "Breakwater", Artist: "Northern Static", ISRC: "XX0000000003", Duration: 240, Quality: source.Quality{Codec: "alac", Badge: "Lossless"}}
		if len(it.Tracks) != 3 || it.TrackCount != 3 || it.Duration != 202+180+240 || it.Tracks[2] != want ||
			!it.Tracks[0].Explicit || it.Tracks[1].Artist != "Northern Static feat. Harbor Lights" ||
			it.Label != "Example Label" || it.Year != 2019 || it.Quality.Badge != "Hi-Res Lossless" {
			t.Fatalf("%+v", it)
		}
		rel, err := r.s.release(bg, am(source.KindPlaylist, "pl.0123456789abcdef"))
		if err != nil || len(rel.item.Tracks) != 2 || rel.item.Tracks[1].Title != "Salt" || rel.position(1) != 1 || rel.position(2) != 0 || rel.position(3) != 2 {
			t.Fatalf("%+v %v %v", rel.item.Tracks, rel.positions, err)
		}
		if s := r.item(source.KindTrack, "1440000002"); s.Album != "Low Tide Hymns" || s.Label != "Example Label" || len(s.Tracks) != 1 || s.Tracks[0].Position != 1 {
			t.Fatalf("%+v", s)
		}
		if _, err := r.s.Item(bg, am(source.KindAlbum, "999")); !errors.Is(err, source.ErrNotFound) {
			t.Fatal(err)
		}
		if _, err := r.s.Item(bg, am(source.KindLabel, "1")); !errors.Is(err, source.ErrNotFound) {
			t.Fatal(err)
		}
	})
	t.Run("artist views live and fallback", func(t *testing.T) {
		r := newRig(t)
		it := r.item(source.KindArtist, "111")
		want := map[string][]string{"albums": {"1440000000", "1440000400"}, "eps": {"1440000100"}, "compilations": {}, "appears_on": {"1440000300"}}
		if !reflect.DeepEqual(sectionIDs(it), want) || it.Title != "Northern Static" || it.TrackCount != 4 || it.Sections[1].Title != "EPs and singles" ||
			!strings.Contains(r.apple.calls()[0], "views=full-albums%2Csingles%2Ccompilation-albums%2Cappears-on-albums") ||
			it.Sections[0].Items[0].Ref.Source != ID || it.Sections[0].Items[0].Ref.Kind != source.KindAlbum || len(it.Sections[0].Items[0].Tracks) != 0 {
			t.Fatalf("%+v", it)
		}

		rLive := newRig(t)
		live := rLive.item(source.KindArtist, "657515")
		var counts []int
		for _, s := range live.Sections {
			counts = append(counts, len(s.Items))
		}
		if !slices.Equal(counts, []int{11, 26, 3, 1}) || live.TrackCount != 41 || live.Title != "Radiohead" {
			t.Fatalf("%v %q", counts, live.Title)
		}
		if a := live.Sections[0].Items[0]; a.Title != "A Moon Shaped Pool" || a.Year != 2016 || a.Quality.Badge != "Lossless" || !strings.HasSuffix(a.CoverURL, "/600x600bb.jpg") {
			t.Fatalf("%+v", a)
		}
		pages := 0
		for _, c := range rLive.apple.calls() {
			if strings.Contains(c, "/view/") {
				pages++
			}
		}
		if pages != 3 {
			t.Fatalf("%d view pages", pages)
		}

		wantFB := map[string][]string{"albums": {"1440000500"}, "eps": {"1440000501"}, "compilations": {"1440000502"}}
		for _, refuse := range []bool{false, true} {
			r.apple.mu.Lock()
			r.apple.refuseViews = refuse
			r.apple.mu.Unlock()
			fb := r.item(source.KindArtist, "222")
			if !reflect.DeepEqual(sectionIDs(fb), wantFB) || fb.Title != "Harbor Lights" || fb.TrackCount != 3 {
				t.Fatalf("refused %v: %+v", refuse, fb)
			}
		}
	})
	t.Run("storefront", func(t *testing.T) {
		r := newRig(t)
		if got := r.s.store.get(bg); got != "ru" {
			t.Fatal(got)
		}
		r.wrap.set(func(f *fakeWrapper) { f.regions = []string{"jp"} })
		if got := r.s.store.get(bg); got != "ru" || r.wrap.statuses != 1 {
			t.Fatalf("%s after %d reads", got, r.wrap.statuses)
		}
		now := time.Now().Add(11 * time.Minute)
		r.s.store.now = func() time.Time { return now }
		if got := r.s.store.get(bg); got != "jp" {
			t.Fatal(got)
		}
		r2 := newRig(t)
		r2.wrap.set(func(f *fakeWrapper) { f.down = true })
		if got := r2.s.store.get(bg); got != "us" {
			t.Fatal(got)
		}
		r2.wrap.set(func(f *fakeWrapper) { f.down = false })
		if got := r2.s.store.get(bg); got != "us" || r2.wrap.statuses != 0 {
			t.Fatalf("%s after %d reads", got, r2.wrap.statuses)
		}
		r3 := newRig(t)
		r3.wrap.set(func(f *fakeWrapper) { f.regions = []string{} })
		if got := r3.s.store.get(bg); got != "us" {
			t.Fatal(got)
		}
		r.s.store.now = func() time.Time { return now.Add(20 * time.Minute) }
		r.wrap.set(func(f *fakeWrapper) { f.regions = []string{"RU"} })
		r.item(source.KindTrack, "1440000002")
		for _, c := range r.apple.calls() {
			if !strings.HasPrefix(c, "/v1/catalog/ru/") {
				t.Fatalf("%q", c)
			}
		}
	})
}
