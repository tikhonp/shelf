package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	qobuzdl "github.com/tikhonp/qobuz-dl-go"
	"github.com/tikhonp/qobuz-dl-go/downloadsdb"
	"github.com/tikhonp/shelf/internal/modules/agents"
	"github.com/tikhonp/shelf/internal/platform/config"
	"github.com/tikhonp/shelf/internal/platform/db"
	"github.com/tikhonp/shelf/internal/platform/httpx"
	"github.com/tikhonp/shelf/internal/platform/module"
	"github.com/tikhonp/shelf/internal/platform/obs"
	"go.senan.xyz/taglib"
	"golang.org/x/crypto/argon2"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func local(t *testing.T, extra map[string]string) map[string]string {
	t.Helper()
	m := map[string]string{"SHELF_DATA_DIR": filepath.Join(t.TempDir(), "data"), "SHELF_HTTP_ADDR": "127.0.0.1:0"}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func testCLI(vars map[string]string, out io.Writer, mods ...module.Module) cli {
	return cli{lookup: env(vars), stdout: out, stderr: out, modules: func(*config.Config) []module.Module { return mods }}
}

type src struct {
	name  string
	files fstest.MapFS
}

func (s src) Name() string      { return s.name }
func (s src) Migrations() fs.FS { return s.files }

func migration(up, down string) *fstest.MapFile {
	return &fstest.MapFile{Data: []byte("-- +goose Up\n" + up + "\n-- +goose Down\n" + down + "\n")}
}

func regexpMatch(s, pattern string) bool { return regexp.MustCompile(pattern).MatchString(s) }

func startServe(t *testing.T, c cli) (net.Addr, context.CancelFunc, <-chan int, *syncBuffer) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	var out syncBuffer
	addrs := make(chan net.Addr, 1)
	c.stdout, c.stderr, c.listening = &out, &out, func(a net.Addr) { addrs <- a }
	done := make(chan int, 1)
	go func() { done <- c.run(ctx, []string{"serve"}) }()
	select {
	case addr := <-addrs:
		return addr, cancel, done, &out
	case code := <-done:
		t.Fatalf("serve exited %d:\n%s", code, out.String())
	case <-time.After(10 * time.Second):
		t.Fatalf("serve did not start:\n%s", out.String())
	}
	return nil, nil, nil, nil
}

func TestRunUsageAndVersion(t *testing.T) {
	for args, want := range map[string]int{"": 2, "nope": 2, "serve now": 2, "healthcheck please": 2, "help": 0, "--help": 0} {
		var out bytes.Buffer
		if got := testCLI(nil, &out).run(context.Background(), strings.Fields(args)); got != want {
			t.Errorf("run(%q) = %d, want %d", args, got, want)
		}
	}
	defer func(v string) { obs.AppVersion = v }(obs.AppVersion)
	obs.AppVersion = "main-abc1234"
	for _, arg := range []string{"version", "--version", "-v"} {
		var out bytes.Buffer
		if code := testCLI(nil, &out).run(context.Background(), []string{arg}); code != 0 || out.String() != "main-abc1234\n" {
			t.Errorf("%s: exit %d, %q", arg, code, out.String())
		}
	}
}

func TestHealthcheckCommand(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	addr := srv.Listener.Addr().String()
	check := func(vars map[string]string) int {
		var out bytes.Buffer
		return testCLI(vars, &out).run(context.Background(), []string{"healthcheck"})
	}
	for _, tc := range []struct {
		name string
		vars map[string]string
		want int
		pre  func()
	}{
		{"healthy", map[string]string{"SHELF_HTTP_ADDR": addr}, 0, nil},
		{":port", map[string]string{"SHELF_HTTP_ADDR": addr[strings.LastIndex(addr, ":"):]}, 0, nil},
		{"other bad var", map[string]string{"SHELF_HTTP_ADDR": addr, "SHELF_TIMEZONE": "Mars/Olympus"}, 0, nil},
		{"unhealthy", map[string]string{"SHELF_HTTP_ADDR": addr}, 1, func() { status = http.StatusServiceUnavailable }},
		{"closed", map[string]string{"SHELF_HTTP_ADDR": addr}, 1, srv.Close},
		{"bad addr", map[string]string{"SHELF_HTTP_ADDR": "not an address"}, 1, nil},
	} {
		if tc.pre != nil {
			tc.pre()
		}
		if got := check(tc.vars); got != tc.want {
			t.Fatalf("%s: exit %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestServeLifecycleAndErrors(t *testing.T) {
	t.Run("stops cleanly", func(t *testing.T) {
		addr, cancel, done, out := startServe(t, testCLI(local(t, nil), nil))
		client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		for _, p := range []string{"/healthz", "/api/version", "/"} {
			resp, err := client.Get("http://" + addr.String() + p)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("%s: %s", p, resp.Status)
			}
		}
		cancel()
		start := time.Now()
		select {
		case code := <-done:
			if code != 0 || time.Since(start) > httpx.ShutdownGrace || !strings.Contains(out.String(), `"msg":"stopped"`) {
				t.Errorf("exit=%d dur=%s\n%s", code, time.Since(start), out.String())
			}
		case <-time.After(httpx.ShutdownGrace + 5*time.Second):
			t.Fatal("serve still runs after grace period")
		}
	})
	t.Run("refuses bad config", func(t *testing.T) {
		var out bytes.Buffer
		code := testCLI(local(t, map[string]string{"SHELF_TIMEZONE": "Mars/Olympus", "SHELF_LOG_LEVEL": "loud"}), &out).
			run(context.Background(), []string{"serve"})
		if code != 1 {
			t.Fatalf("exit %d", code)
		}
		for _, want := range []string{"invalid configuration", "SHELF_TIMEZONE", "SHELF_LOG_LEVEL"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("output misses %s:\n%s", want, out.String())
			}
		}
	})
	t.Run("exits on failing migration", func(t *testing.T) {
		vars := local(t, nil)
		bad := src{"broken", fstest.MapFS{
			"00001_ok.sql":  migration("CREATE TABLE broken_ok (id INTEGER PRIMARY KEY) STRICT;", "DROP TABLE broken_ok;"),
			"00002_bad.sql": migration("SELECT * FROM no_such_table;", "SELECT 1;"),
		}}
		var out syncBuffer
		c := testCLI(vars, &out, bad)
		c.listening = func(net.Addr) { t.Error("serve listened despite failed migration") }
		if code := c.run(context.Background(), []string{"serve"}); code != 1 || !strings.Contains(out.String(), "00002_bad.sql") {
			t.Fatalf("exit %d:\n%s", code, out.String())
		}
		d, err := db.Open(filepath.Join(vars["SHELF_DATA_DIR"], "shelf.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = d.Close() }()
		var n int
		if err := d.R.Get(&n, `SELECT count(*) FROM sqlite_schema WHERE name = 'broken_ok'`); err != nil || n != 1 {
			t.Errorf("first migration not kept: %d, %v", n, err)
		}
	})
	t.Run("default modules", func(t *testing.T) {
		vars := local(t, map[string]string{"SHELF_MUSIC_DIR": t.TempDir(), "SHELF_NAVIDROME_URL": ""})
		addr, cancel, done, out := startServe(t, cli{lookup: env(vars), modules: modules})
		client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		for _, p := range []string{"/healthz", "/api/version", "/api/library/index", "/api/library/filters", "/api/library/albums", "/api/library/scan"} {
			resp, err := client.Get("http://" + addr.String() + p)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("GET %s: %s", p, resp.Status)
			}
		}
		for _, p := range []string{"/api/downloads", "/api/sources", "/api/search", "/api/telegram", "/api/applemusic/wrapper", "/api/inbox"} {
			resp, err := client.Get("http://" + addr.String() + p)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound {
				t.Errorf("GET %s = %s, want 404", p, resp.Status)
			}
		}
		resp, err := client.Get("http://" + addr.String() + "/api/events")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
			t.Errorf("GET /api/events: %s %s", resp.Status, resp.Header.Get("Content-Type"))
		}
		cancel()
		if _, err := io.ReadAll(resp.Body); err != nil {
			t.Errorf("read /api/events EOF: %v", err)
		}
		if code := <-done; code != 0 {
			t.Errorf("exit %d:\n%s", code, out.String())
		}
	})
}

func TestManageMigrate(t *testing.T) {
	vars := local(t, nil)
	things := src{"things", fstest.MapFS{
		"00001_a.sql": migration("CREATE TABLE things_a (id INTEGER PRIMARY KEY) STRICT;", "DROP TABLE things_a;"),
		"00002_b.sql": migration("CREATE TABLE things_b (id INTEGER PRIMARY KEY) STRICT;", "DROP TABLE things_b;"),
	}}
	bare := src{"bare", nil}
	manage := func(args ...string) (int, string) {
		var out bytes.Buffer
		code := testCLI(vars, &out, things, bare).run(context.Background(), append([]string{"manage"}, args...))
		return code, out.String()
	}
	if code, out := manage("migrate", "status"); code != 0 || !regexpMatch(out, `platform\s+1\s+pending\s+00001_jobs.sql`) ||
		!regexpMatch(out, `bare\s+-\s+no migrations`) || !regexpMatch(out, `things\s+2\s+pending\s+00002_b.sql`) {
		t.Fatalf("status before up: %d\n%s", code, out)
	}
	if code, out := manage("migrate", "up"); code != 0 {
		t.Fatalf("up: %d\n%s", code, out)
	}
	if code, out := manage("migrate", "down", "things"); code != 0 {
		t.Fatalf("down: %d\n%s", code, out)
	}
	if code, out := manage("migrate", "status"); code != 0 ||
		!regexpMatch(out, `things\s+1\s+applied\s+00001_a.sql`) || !regexpMatch(out, `things\s+2\s+pending\s+00002_b.sql`) {
		t.Fatalf("status after down: %d\n%s", code, out)
	}
	if code, out := manage("migrate", "down", "bare"); code != 1 || !strings.Contains(out, "has no migrations") {
		t.Errorf("down bare: %d\n%s", code, out)
	}
	if code, out := manage("migrate", "down", "ghost"); code != 1 || !strings.Contains(out, `no module "ghost"`) {
		t.Errorf("down ghost: %d\n%s", code, out)
	}
	for _, args := range [][]string{nil, {"migrate"}, {"migrate", "sideways"}, {"create-admin"}} {
		if code, _ := manage(args...); code != 2 {
			t.Errorf("manage %v: exit %d", args, code)
		}
	}
	vars["SHELF_TIMEZONE"] = "Mars/Olympus"
	if code, out := manage("migrate", "status"); code != 1 || !strings.Contains(out, "SHELF_TIMEZONE") {
		t.Errorf("bad config: %d\n%s", code, out)
	}
}

func TestAgentCommandsPersistAndRevokeWhileDisabled(t *testing.T) {
	vars := local(t, nil)
	var out bytes.Buffer
	runCmd := func(args ...string) int {
		t.Helper()
		out.Reset()
		return testCLI(vars, &out, agents.New()).run(context.Background(), args)
	}
	if code := runCmd("manage", "migrate", "up"); code != 0 {
		t.Fatalf("migrate %d: %s", code, &out)
	}
	if code := runCmd("manage", "agents", "add", "Local agent", "--ops", "library.read,memory.write"); code != 0 || !strings.Contains(out.String(), "SHELF_AGENT_TOKEN=shelf_agent_") {
		t.Fatalf("add %d: %s", code, &out)
	}
	if code := runCmd("manage", "agents", "list"); code != 0 || !strings.Contains(out.String(), "Local agent") || strings.Contains(out.String(), "shelf_agent_") {
		t.Fatalf("list %d: %s", code, &out)
	}
	if code := runCmd("manage", "agents", "secret", "1"); code != 0 || !strings.Contains(out.String(), "The old secret no longer works.\nConnection 1: Local agent\nSHELF_AGENT_TOKEN=shelf_agent_") {
		t.Fatalf("secret %d: %s", code, &out)
	}
	if code := runCmd("manage", "agents", "revoke", "1"); code != 0 {
		t.Fatalf("revoke %d: %s", code, &out)
	}
	if code := runCmd("manage", "agents", "secret", "1"); code != 1 || strings.Contains(out.String(), "shelf_agent_") {
		t.Fatalf("secret revoked %d: %s", code, &out)
	}
	if code := runCmd("manage", "agents", "add", "Wrong", "--ops", "library.apply"); code != 1 || strings.Contains(out.String(), "shelf_agent_") {
		t.Fatalf("invalid scope %d: %s", code, &out)
	}
	for _, args := range [][]string{{"manage", "agents", "add"}, {"manage", "agents", "revoke", "0"}, {"manage", "agents", "list", "extra"}, {"manage", "agents", "secret"}, {"manage", "agents", "secret", "x"}} {
		if code := runCmd(args...); code != 2 {
			t.Fatalf("invalid %v returned %d", args, code)
		}
	}
}

func TestManageTags(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "internal", "modules", "library", "tagio", "testdata", "track.flac"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "01 Moanin'.flac")
	if err := os.WriteFile(p, src, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := taglib.WriteTags(p, map[string][]string{
		"TITLE": {"Moanin'"}, "ARTISTS": {"Art Blakey", "The Jazz Messengers"}, "MUSICBRAINZ_RELEASETRACKID": {"r-1"},
		"UPC": {"123"}, "LYRICS": {strings.Repeat("la ", 100)},
	}, 0); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(p)
	manage := func(args ...string) (int, string, string) {
		var out, errs bytes.Buffer
		code := cli{lookup: env(nil), stdout: &out, stderr: &errs, modules: modules}.run(context.Background(), append([]string{"manage"}, args...))
		return code, out.String(), errs.String()
	}
	code, out, e := manage("tags", p)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, e)
	}
	for _, want := range []string{
		"Format    FLAC 16-bit 44.1 kHz, 2 channels, 0:01", "Pictures  none", "Standard: 4 keys Navidrome reads",
		"TITLE                       title                Moanin'", "ARTISTS                     artists              Art Blakey\n",
		"The Jazz Messengers", "MUSICBRAINZ_RELEASETRACKID  musicbrainz_trackid  r-1",
		"… (300 characters)", "Extended: 1 key Navidrome never reads\n  UPC  123\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	if after, _ := os.ReadFile(p); !bytes.Equal(before, after) {
		t.Error("view changed file")
	}
	if code, _, e := manage("tags", filepath.Join(dir, "notes.txt")); code != 1 || !strings.Contains(e, "not an audio file") {
		t.Errorf("text file: %d %s", code, e)
	}
	if code, _, _ := manage("tags"); code != 2 {
		t.Errorf("no file: exit %d", code)
	}
}

func TestManageImportQobuzDBAndDownload(t *testing.T) {
	t.Run("import-qobuz-db", func(t *testing.T) {
		vars := local(t, map[string]string{"SHELF_MUSIC_DIR": t.TempDir()})
		manage := func(args ...string) (int, string, string) {
			var out, errs bytes.Buffer
			code := cli{lookup: env(vars), stdout: &out, stderr: &errs, modules: modules}.run(context.Background(), append([]string{"manage"}, args...))
			return code, out.String(), errs.String()
		}
		if code, _, e := manage("migrate", "up"); code != 0 {
			t.Fatalf("migrate: %d %s", code, e)
		}
		file := filepath.Join(t.TempDir(), "qobuz_dl.db")
		old, err := downloadsdb.Open(context.Background(), file)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range []qobuzdl.DownloadRecord{
			{ID: "a1", MediaType: "album", Quality: 27, FileFormat: "FLAC", SavedPath: "/downloads/One", Status: "downloaded"},
			{ID: "t1", MediaType: "track", Quality: 27, FileFormat: "MP3", SavedPath: "/elsewhere/Two", Status: "downloaded"},
			{ID: "p1", MediaType: "playlist", Quality: 27, FileFormat: "FLAC", Status: "downloaded"},
		} {
			if err := old.Add(context.Background(), r); err != nil {
				t.Fatal(err)
			}
		}
		if err := old.Close(); err != nil {
			t.Fatal(err)
		}
		if code, _, e := manage("import-qobuz-db", file); code != 1 || !strings.Contains(e, "SHELF_DOWNLOADS_ENABLED=true") {
			t.Fatalf("disabled import: %d %s", code, e)
		}
		vars["SHELF_DOWNLOADS_ENABLED"] = "true"
		if code, out, e := manage("import-qobuz-db", file); code != 0 ||
			out != "Read 3 rows: 2 added, 0 already on record, 1 of another kind, 1 with a path outside the music folder.\n" ||
			!strings.Contains(e, "/elsewhere/Two") {
			t.Fatalf("%d %q %s", code, out, e)
		}
		if code, out, _ := manage("import-qobuz-db", file); code != 0 || !strings.Contains(out, "0 added, 2 already on record") {
			t.Fatalf("%d %q", code, out)
		}
		vars["SHELF_QOBUZ_TOKEN"] = "not-used"
		if code, out, e := manage("download", "https://play.qobuz.com/album/a1"); code != 0 || !strings.Contains(out, "already in the library at qobuz/One") {
			t.Fatalf("%d %q %s", code, out, e)
		}
		if code, _, _ := manage("import-qobuz-db"); code != 2 {
			t.Errorf("no file: %d", code)
		}
		if code, _, e := manage("import-qobuz-db", filepath.Join(t.TempDir(), "nothing.db")); code != 1 || !strings.Contains(e, "nothing.db") {
			t.Errorf("missing file: %d %s", code, e)
		}
	})
	t.Run("download", func(t *testing.T) {
		vars := local(t, map[string]string{"SHELF_DOWNLOADS_ENABLED": "true", "SHELF_DEV_FAKE_SOURCE": "true", "SHELF_MUSIC_DIR": t.TempDir()})
		manage := func(args ...string) (int, string, string) {
			var out, errs bytes.Buffer
			code := cli{lookup: env(vars), stdout: &out, stderr: &errs, modules: modules}.run(context.Background(), append([]string{"manage"}, args...))
			return code, out.String(), errs.String()
		}
		if code, _, e := manage("migrate", "up"); code != 0 {
			t.Fatalf("migrate: %d %s", code, e)
		}
		if code, out, e := manage("download", "--format", "mp3", "https://fake.test/album/album-1"); code != 0 || out != "Download 1 queued: fake:album:album-1 in format fake:mp3\n" {
			t.Fatalf("%d %q %s", code, out, e)
		}
		if code, out, _ := manage("download", "https://fake.test/album/album-1", "--force", "--format=fake:flac"); code != 0 || !strings.HasPrefix(out, "Download 2 queued") {
			t.Fatalf("%d %q", code, out)
		}
		d, err := db.Open(filepath.Join(vars["SHELF_DATA_DIR"], "shelf.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = d.Close() }()
		var rows []struct {
			Origin    string `db:"origin"`
			Format    string `db:"format"`
			Force     bool   `db:"force"`
			CreatedBy string `db:"created_by"`
			Queue     string `db:"queue"`
		}
		if err := d.R.Select(&rows, `SELECT d.origin, d.format, d.force, j.created_by, j.queue FROM downloads d JOIN jobs j ON j.id = d.job_id ORDER BY d.id`); err != nil {
			t.Fatal(err)
		}
		if len(rows) != 2 || rows[0].Origin != "cli" || rows[0].CreatedBy != "cli" || rows[0].Format != "fake:mp3" || rows[0].Force ||
			rows[1].Format != "fake:flac" || !rows[1].Force || rows[1].Queue != "system" {
			t.Fatalf("%+v", rows)
		}
		for _, args := range [][]string{{"download"}, {"download", "a", "b"}, {"download", "--format"}, {"download", "x", "--loud"}} {
			if code, _, _ := manage(args...); code != 2 {
				t.Errorf("%v: %d", args, code)
			}
		}
		if code, _, e := manage("download", "https://example.com/album/1"); code != 1 || !strings.Contains(e, "link not from a known source") {
			t.Errorf("unknown link: %d %s", code, e)
		}
		if code, _, e := manage("download", "https://fake.test/album/album-1", "--format", "ogg"); code != 1 || !strings.Contains(e, "no such format") {
			t.Errorf("unknown format: %d %s", code, e)
		}
		vars["SHELF_DOWNLOADS_ENABLED"] = "false"
		if code, _, e := manage("download", "https://fake.test/album/album-1"); code != 1 || !strings.Contains(e, "SHELF_DOWNLOADS_ENABLED=true") {
			t.Errorf("disabled: %d %s", code, e)
		}
	})
}

func TestManageUsers(t *testing.T) {
	t.Run("interactive", func(t *testing.T) {
		vars := local(t, nil)
		password := "a sufficiently long password"
		invoke := func(read func(string) (string, error), args ...string) (int, string) {
			var out, errs bytes.Buffer
			c := cli{lookup: env(vars), stdout: &out, stderr: &errs, modules: func(*config.Config) []module.Module { return nil }, passwordReader: read}
			return c.run(context.Background(), append([]string{"manage"}, args...)), out.String() + errs.String()
		}
		reader := func(string) (string, error) { return password, nil }
		if code, out := invoke(reader, "users", "add", "Alice"); code != 1 || !strings.Contains(out, "migrate up") {
			t.Fatalf("before migrations %d %s", code, out)
		}
		if code, out := invoke(reader, "migrate", "up"); code != 0 {
			t.Fatal(code, out)
		}
		for _, name := range []string{"Alice", "alice"} {
			if code, out := invoke(reader, "users", "add", name); code != 0 {
				t.Fatal(code, out)
			}
		}
		if code, out := invoke(reader, "users", "add", "Alice"); code != 1 || !strings.Contains(out, "exists") {
			t.Fatal(code, out)
		}
		if code, out := invoke(reader, "users", "list"); code != 0 || !strings.Contains(out, "Alice") || !strings.Contains(out, "alice") || strings.Contains(out, password) || strings.Contains(out, "argon2") {
			t.Fatal(code, out)
		}
		for _, args := range [][]string{{"users", "set-password", "Alice"}, {"users", "reset-passkeys", "Alice"}, {"users", "delete", "Alice"}} {
			if code, out := invoke(reader, args...); code != 0 {
				t.Fatal(args, code, out)
			}
		}
		if code, out := invoke(reader, "users", "set-password", "ALICE"); code != 1 || !strings.Contains(out, "not found") {
			t.Fatal(code, out)
		}
		if code, out := invoke(func(string) (string, error) { return "", errors.New("no terminal") }, "users", "add", "Bob"); code != 1 || !strings.Contains(out, "no terminal") {
			t.Fatal(code, out)
		}
		n := 0
		if code, out := invoke(func(string) (string, error) {
			n++
			if n == 1 {
				return password, nil
			}
			return "different password", nil
		}, "users", "add", "Bob"); code != 1 || !strings.Contains(out, "do not match") {
			t.Fatal(code, out)
		}
		for _, args := range [][]string{{"users"}, {"users", "add"}, {"users", "list", "extra"}, {"users", "add", "Bob", "exposed-password"}} {
			if code, _ := invoke(reader, args...); code != 2 {
				t.Fatalf("bad args accepted %v", args)
			}
		}
	})
	t.Run("password-stdin", func(t *testing.T) {
		vars := local(t, nil)
		invoke := func(stdin string, args ...string) (int, string) {
			var out, errs bytes.Buffer
			noTerminal := func(string) (string, error) { return "", errors.New("prompted for a terminal") }
			c := cli{lookup: env(vars), stdin: strings.NewReader(stdin), stdout: &out, stderr: &errs, modules: func(*config.Config) []module.Module { return nil }, passwordReader: noTerminal}
			return c.run(context.Background(), append([]string{"manage"}, args...)), out.String() + errs.String()
		}
		if code, out := invoke("", "migrate", "up"); code != 0 {
			t.Fatal(code, out)
		}
		d, err := db.Open(filepath.Join(vars["SHELF_DATA_DIR"], "shelf.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = d.Close() }()
		matches := func(name, password string) bool {
			var hash string
			if err := d.R.Get(&hash, `SELECT password_hash FROM accounts WHERE username = ?`, name); err != nil {
				t.Fatal(err)
			}
			parts := strings.Split(hash, "$")
			salt, _ := base64.RawStdEncoding.DecodeString(parts[4])
			want, _ := base64.RawStdEncoding.DecodeString(parts[5])
			return bytes.Equal(argon2.IDKey([]byte(password), salt, 3, 64*1024, 1, 32), want)
		}
		if code, out := invoke(" piped password \n", "users", "add", "Alice", "--password-stdin"); code != 0 || strings.Contains(out, "piped password") || !matches("Alice", " piped password ") {
			t.Fatal(code, out)
		}
		if code, out := invoke("windows password\r\n", "users", "set-password", "--password-stdin", "Alice"); code != 0 || !matches("Alice", "windows password") {
			t.Fatal(code, out)
		}
		if code, out := invoke("no line ending", "users", "add", "Bob", "--password-stdin"); code != 0 || !matches("Bob", "no line ending") {
			t.Fatal(code, out)
		}
		for stdin, want := range map[string]string{
			"": "no password on standard input", "\n": "no password on standard input",
			"first password\nsecond line\n": "more than one line", "first password\n\n": "more than one line",
			"short\n": "8 to 128", strings.Repeat("x", 5000): "too long",
		} {
			if code, out := invoke(stdin, "users", "add", "Carol", "--password-stdin"); code != 1 || !strings.Contains(out, want) {
				t.Fatalf("%q: %d %s", stdin, code, out)
			}
		}
		if code, out := invoke("", "users", "list"); code != 0 || strings.Contains(out, "Carol") {
			t.Fatal(code, out)
		}
		if code, _ := invoke("one\ntwo\n", "users", "set-password", "Alice", "--password-stdin"); code != 1 || !matches("Alice", "windows password") {
			t.Fatal("failed set-password changed password")
		}
		for _, args := range [][]string{
			{"users", "list", "--password-stdin"}, {"users", "delete", "Bob", "--password-stdin"},
			{"users", "reset-passkeys", "Bob", "--password-stdin"}, {"users", "add", "--password-stdin"},
			{"users", "add", "Bob", "--password-stdin", "--password-stdin"}, {"users", "add", "Bob", "--password-stdin", "exposed-password"},
		} {
			if code, _ := invoke("long enough password\n", args...); code != 2 {
				t.Fatalf("bad args accepted %v", args)
			}
		}
	})
}
