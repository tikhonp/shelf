package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tikhonp/shelf/internal/platform/testwait"
	"github.com/tikhonp/shelf/internal/wrapperapi"
)

type rig struct {
	t      *testing.T
	s      *Supervisor
	data   string
	api    *httptest.Server
	mu     sync.Mutex
	starts []start
	cancel context.CancelFunc
	done   chan error
}

type start struct {
	mode string
	at   time.Time
}

func newRig(t *testing.T, env ...string) *rig {
	t.Helper()
	launcher, err := filepath.Abs("testdata/fake-launcher.sh")
	if err != nil {
		t.Fatal(err)
	}
	data := t.TempDir()
	status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := os.Stat(filepath.Join(data, "listening")); err != nil {
			http.Error(w, "not listening", http.StatusServiceUnavailable)
			return
		}
		regions := []string{}
		if b, err := os.ReadFile(filepath.Join(data, "STOREFRONT_ID")); err == nil {
			regions = append(regions, strings.TrimSpace(string(b)))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "SUCCESS", "data": map[string]any{"regions": regions}})
	}))
	t.Cleanup(status.Close)
	cfg := Config{
		Launcher: launcher, Dir: t.TempDir(), DataDir: data, BaseDir: "/data", Host: "0.0.0.0", Port: 12340,
		StatusURL: status.URL + "/status", Env: append(append(os.Environ(), "FAKE_DATA="+data), env...),
		BackoffMin: 20 * time.Millisecond, BackoffMax: 160 * time.Millisecond, StableAfter: time.Hour,
		StopGrace: 2 * time.Second, CodeWindow: 60 * time.Second, PollEvery: 30 * time.Millisecond, PollStarting: 20 * time.Millisecond,
	}
	r := &rig{t: t, data: data, s: NewSupervisor(cfg, newRing(keepLines, nil))}
	r.s.onStart = func(mode string) { r.mu.Lock(); r.starts = append(r.starts, start{mode, time.Now()}); r.mu.Unlock() }
	r.api = httptest.NewServer(control(r.s, "secret-token", slog.New(slog.NewTextHandler(io.Discard, nil))))
	t.Cleanup(r.api.Close)
	return r
}

func (r *rig) run() *rig {
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel, r.done = cancel, make(chan error, 1)
	go func() { r.done <- r.s.Run(ctx) }()
	r.t.Cleanup(func() {
		cancel()
		select {
		case err := <-r.done:
			if err != nil {
				r.t.Error(err)
			}
		case <-time.After(testwait.For(15 * time.Second)):
			r.t.Error("the supervisor did not stop")
		}
	})
	return r
}

func (r *rig) startsOf(mode string) []start {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []start
	for _, s := range r.starts {
		if s.mode == mode {
			out = append(out, s)
		}
	}
	return out
}

func (r *rig) waitFor(what string, ok func(wrapperapi.Status) bool) wrapperapi.Status {
	r.t.Helper()
	deadline := testwait.Deadline(10 * time.Second)
	for {
		if st := r.s.Status(); ok(st) {
			return st
		} else if time.Now().After(deadline) {
			r.t.Fatalf("waiting for %s; state %+v; log:\n%s", what, st, r.logText())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (r *rig) waitState(want wrapperapi.State) wrapperapi.Status {
	r.t.Helper()
	return r.waitFor(string(want), func(st wrapperapi.Status) bool { return st.State == want })
}

func (r *rig) logText() string {
	var b strings.Builder
	for _, l := range r.s.ring.after(0) {
		b.WriteString(l.Text + "\n")
	}
	return b.String()
}

func (r *rig) call(method, path string, body any) (int, []byte) {
	r.t.Helper()
	return callAPI(r.t, r.api.URL, "Bearer secret-token", method, path, body)
}

func callAPI(t *testing.T, base, auth, method, path string, body any) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, base+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

func (r *rig) signedIn() {
	if err := os.WriteFile(filepath.Join(r.data, "STOREFRONT_ID"), []byte("RU\n"), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) login(user, pass string) {
	r.t.Helper()
	if code, body := r.call(http.MethodPost, wrapperapi.PathLogin, wrapperapi.LoginRequest{Username: user, Password: pass}); code != http.StatusAccepted {
		r.t.Fatalf("login: %d %s", code, body)
	}
}

func (r *rig) request() {
	r.t.Helper()
	path := filepath.Join(r.data, "request")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		r.t.Fatal(err)
	}
	deadline := testwait.Deadline(10 * time.Second)
	for {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("service mode never took the request; log:\n%s", r.logText())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestStatesAndBackoff(t *testing.T) {
	t.Run("running", func(t *testing.T) {
		r := newRig(t)
		r.signedIn()
		r.run()
		st := r.waitState(wrapperapi.Running)
		if st.Storefront != "ru" || st.Since.IsZero() || st.Error != "" {
			t.Fatalf("%+v", st)
		}
		code, body := r.call(http.MethodGet, wrapperapi.PathState, nil)
		var got wrapperapi.Status
		if code != http.StatusOK || json.Unmarshal(body, &got) != nil || got.State != wrapperapi.Running {
			t.Fatalf("%d %s", code, body)
		}
	})
	t.Run("signed-out", func(t *testing.T) {
		r := newRig(t).run()
		if st := r.waitState(wrapperapi.SignedOut); st.Storefront != "" {
			t.Fatalf("%+v", st)
		}
		r.waitFor("listening", func(wrapperapi.Status) bool { return strings.Contains(r.logText(), "listening on") })
		if strings.Contains(r.logText(), "GET /status") {
			t.Fatalf("status request logged:\n%s", r.logText())
		}
	})
	t.Run("backoff", func(t *testing.T) {
		r := newRig(t, "FAKE_SERVICE=exit").run()
		deadline := testwait.Deadline(10 * time.Second)
		for len(r.startsOf("service")) < 6 {
			if time.Now().After(deadline) {
				t.Fatalf("%d starts", len(r.startsOf("service")))
			}
			time.Sleep(5 * time.Millisecond)
		}
		starts := r.startsOf("service")
		for i, w := range []time.Duration{20, 40, 80, 160, 160} {
			if gap := starts[i+1].at.Sub(starts[i].at); gap < w*time.Millisecond {
				t.Errorf("gap %d is %s, want >= %dms", i, gap, w)
			}
		}
		if st := r.s.Status(); st.State != wrapperapi.Error || !strings.Contains(st.Error, "exited with code 3") || !strings.Contains(st.Error, "fake crash") {
			t.Fatalf("%+v", st)
		}
	})
}

func groupRuns(t *testing.T, pgid int) bool {
	t.Helper()
	out, err := exec.Command("ps", "-A", "-o", "pgid=,stat=").Output()
	if err != nil {
		t.Fatal(err)
	}
	for l := range strings.Lines(string(out)) {
		if f := strings.Fields(l); len(f) == 2 && f[0] == fmt.Sprint(pgid) && !strings.HasPrefix(f[1], "Z") {
			return true
		}
	}
	return false
}

func TestStopSequence(t *testing.T) {
	t.Run("SIGINT", func(t *testing.T) {
		r := newRig(t).run()
		r.waitState(wrapperapi.SignedOut)
		begin := time.Now()
		r.cancel()
		if err := <-r.done; err != nil {
			t.Fatal(err)
		}
		r.done <- nil
		if time.Since(begin) > time.Second || !strings.Contains(r.logText(), "received signal 2") {
			t.Fatalf("SIGINT stop failed:\n%s", r.logText())
		}
	})
	t.Run("SIGKILL", func(t *testing.T) {
		r := newRig(t, "FAKE_SERVICE=stubborn")
		r.s.cfg.StopGrace = 300 * time.Millisecond
		r.run()
		r.waitState(wrapperapi.SignedOut)
		r.s.mu.Lock()
		pid := r.s.pid
		r.s.mu.Unlock()
		begin := time.Now()
		r.cancel()
		if err := <-r.done; err != nil {
			t.Fatal(err)
		}
		r.done <- nil
		if took := time.Since(begin); took < 300*time.Millisecond {
			t.Fatalf("killed early after %s", took)
		}
		deadline := testwait.Deadline(5 * time.Second)
		for groupRuns(t, pid) {
			if time.Now().After(deadline) {
				t.Fatal("process group still alive")
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !strings.Contains(r.logText(), "did not stop within") {
			t.Fatalf("no kill note:\n%s", r.logText())
		}
	})
}

func TestLoginAndCodeFlows(t *testing.T) {
	t.Run("2fa-success-and-guards", func(t *testing.T) {
		r := newRig(t).run()
		r.waitState(wrapperapi.SignedOut)
		if code, _ := r.call(http.MethodPost, wrapperapi.PathCode, wrapperapi.CodeRequest{Code: "123456"}); code != http.StatusConflict {
			t.Fatalf("code outside awaiting: %d", code)
		}
		for _, bad := range []string{"12345", "1234567", "12a456", ""} {
			if code, _ := r.call(http.MethodPost, wrapperapi.PathCode, wrapperapi.CodeRequest{Code: bad}); code != http.StatusBadRequest {
				t.Errorf("bad code %q: %d", bad, code)
			}
		}
		r.login("me@example.com", "hunter22")
		st := r.waitState(wrapperapi.AwaitingCode)
		if st.CodeDeadline == nil || time.Until(*st.CodeDeadline) < 50*time.Second || time.Until(*st.CodeDeadline) > 60*time.Second {
			t.Fatalf("bad deadline: %+v", st)
		}
		if code, body := r.call(http.MethodPost, wrapperapi.PathLogin, wrapperapi.LoginRequest{Username: "me@example.com", Password: "x"}); code != http.StatusConflict || !strings.Contains(string(body), "sign-in is running") {
			t.Fatalf("concurrent login: %d %s", code, body)
		}
		for _, bad := range []wrapperapi.LoginRequest{{Username: "", Password: "x"}, {Username: "a", Password: ""}} {
			if code, _ := r.call(http.MethodPost, wrapperapi.PathLogin, bad); code != http.StatusBadRequest {
				t.Errorf("bad login %+v: %d", bad, code)
			}
		}
		if code, body := r.call(http.MethodPost, wrapperapi.PathCode, wrapperapi.CodeRequest{Code: "123456"}); code != http.StatusOK {
			t.Fatalf("submit code: %d %s", code, body)
		}
		if st := r.waitState(wrapperapi.Running); st.Storefront != "ru" || len(r.startsOf("service")) != 2 || !strings.Contains(r.logText(), "signed in as me@example.com") {
			t.Fatalf("after login: %+v", st)
		}
	})
	t.Run("direct-login", func(t *testing.T) {
		r := newRig(t, "FAKE_LOGIN=direct").run()
		r.waitState(wrapperapi.SignedOut)
		r.login("me@example.com", "hunter22")
		r.waitState(wrapperapi.Running)
	})
	t.Run("code-file-atomic", func(t *testing.T) {
		r := newRig(t)
		r.s.mu.Lock()
		r.s.setLocked(wrapperapi.AwaitingCode, "", "")
		r.s.mu.Unlock()
		if err := r.s.SubmitCode("654321"); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(r.data, codeFile)
		if b, err := os.ReadFile(path); err != nil || string(b) != "654321\n" {
			t.Fatalf("%q %v", b, err)
		}
		if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
			t.Fatalf("mode %v", fi.Mode().Perm())
		}
		if tmps, _ := filepath.Glob(filepath.Join(r.data, ".2fa-*")); len(tmps) != 0 {
			t.Fatalf("temp left: %v", tmps)
		}
		if err := r.s.SubmitCode("654321"); !errors.Is(err, errNotAwaiting) {
			t.Fatal(err)
		}
	})
	t.Run("failures-and-timeout", func(t *testing.T) {
		for _, tc := range []struct {
			name, env, code, want string
		}{
			{"bad-pass", "FAKE_LOGIN=fail", "", "auth error: code=-20101, message=Your Apple ID or password was entered incorrectly."},
			{"server-msg", "FAKE_LOGIN=server", "", "server message: Your Apple ID or password was incorrect."},
			{"bad-code", "", "000000", "auth error: code=-22421"},
			{"timeout", "FAKE_WAIT=3", "", "2FA code timeout (60s), aborting login"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var args []string
				if tc.env != "" {
					args = append(args, tc.env)
				}
				r := newRig(t, args...).run()
				r.waitState(wrapperapi.SignedOut)
				r.login("me@example.com", "wrong")
				if tc.code != "" {
					r.waitState(wrapperapi.AwaitingCode)
					r.call(http.MethodPost, wrapperapi.PathCode, wrapperapi.CodeRequest{Code: tc.code})
				}
				if st := r.waitState(wrapperapi.Error); !strings.HasPrefix(st.Error, tc.want) {
					t.Fatalf("error=%q, want prefix %q", st.Error, tc.want)
				}
				if tc.name == "bad-pass" {
					deadline := testwait.Deadline(10 * time.Second)
					for len(r.startsOf("service")) < 2 && time.Now().Before(deadline) {
						time.Sleep(5 * time.Millisecond)
					}
					time.Sleep(100 * time.Millisecond)
					if st := r.s.Status(); st.State != wrapperapi.Error {
						t.Fatalf("error cleared: %+v", st)
					}
				}
			})
		}
	})
}

func TestRestartAndSessionExpiry(t *testing.T) {
	t.Run("restart-wakes-poll", func(t *testing.T) {
		r := newRig(t)
		r.s.cfg.PollEvery = time.Hour
		r.run()
		r.waitState(wrapperapi.SignedOut)
		code, body := r.call(http.MethodPost, wrapperapi.PathRestart, nil)
		var st wrapperapi.Status
		if code != http.StatusAccepted || json.Unmarshal(body, &st) != nil || st.State != wrapperapi.Starting {
			t.Fatalf("%d %s", code, body)
		}
		r.waitState(wrapperapi.SignedOut)
		if len(r.startsOf("service")) != 2 {
			t.Fatalf("%d starts", len(r.startsOf("service")))
		}
	})
	t.Run("restart-stops-signin", func(t *testing.T) {
		r := newRig(t).run()
		r.waitState(wrapperapi.SignedOut)
		r.login("me@example.com", "hunter22")
		r.waitState(wrapperapi.AwaitingCode)
		if code, _ := r.call(http.MethodPost, wrapperapi.PathRestart, nil); code != http.StatusAccepted {
			t.Fatalf("restart: %d", code)
		}
		r.waitState(wrapperapi.SignedOut)
		if !strings.Contains(r.logText(), "sign-in stopped by a restart") || len(r.startsOf("service")) != 2 {
			t.Fatal(r.logText())
		}
	})
	t.Run("session-expired-and-recovered", func(t *testing.T) {
		r := newRig(t, "FAKE_SESSION=expired")
		r.signedIn()
		r.run()
		r.waitState(wrapperapi.Running)
		r.request()
		if st := r.waitState(wrapperapi.Error); st.Error != textExpired || st.Storefront != "" {
			t.Fatalf("%+v", st)
		}
		time.Sleep(100 * time.Millisecond)
		if st := r.s.Status(); st.State != wrapperapi.Error || st.Error != textExpired {
			t.Fatalf("%+v", st)
		}
		r.s.mu.Lock()
		r.s.setLocked(wrapperapi.Error, "", "wrapper-lite exited with code 1")
		r.s.mu.Unlock()
		r.waitFor("expired again", func(st wrapperapi.Status) bool { return st.Error == textExpired })
		if code, _ := r.call(http.MethodPost, wrapperapi.PathRestart, nil); code != http.StatusAccepted {
			t.Fatalf("restart: %d", code)
		}
		r.waitState(wrapperapi.Running)
		r.request()
		r.waitState(wrapperapi.Error)
		r.login("me@example.com", "hunter22")
		r.waitState(wrapperapi.AwaitingCode)
		r.call(http.MethodPost, wrapperapi.PathCode, wrapperapi.CodeRequest{Code: "123456"})
		r.waitState(wrapperapi.Running)
		time.Sleep(100 * time.Millisecond)
		if st := r.s.Status(); st.State != wrapperapi.Running {
			t.Fatalf("%+v", st)
		}
	})
	t.Run("session-accepted", func(t *testing.T) {
		r := newRig(t)
		r.signedIn()
		r.run()
		r.waitState(wrapperapi.Running)
		r.request()
		time.Sleep(100 * time.Millisecond)
		if st := r.s.Status(); st.State != wrapperapi.Running {
			t.Fatalf("%+v", st)
		}
	})
}

func TestControlAuthLogRedactionAndHelpers(t *testing.T) {
	r := newRig(t, "FAKE_LOGIN=fail", "FAKE_ECHO=1")
	for _, auth := range []string{"", "Bearer wrong", "secret-token", "Bearer secret-token2"} {
		if code, _ := callAPI(t, r.api.URL, auth, http.MethodGet, wrapperapi.PathState, nil); code != http.StatusUnauthorized {
			t.Errorf("%q: %d", auth, code)
		}
	}
	open := httptest.NewServer(control(r.s, "", slog.New(slog.NewTextHandler(io.Discard, nil))))
	defer open.Close()
	for _, auth := range []string{"", "Bearer ", "Bearer secret-token"} {
		if code, _ := callAPI(t, open.URL, auth, http.MethodGet, wrapperapi.PathState, nil); code != http.StatusUnauthorized {
			t.Errorf("empty token %q: %d", auth, code)
		}
	}
	if code, _ := r.call(http.MethodGet, "/v1/nothing", nil); code != http.StatusNotFound {
		t.Errorf("404: %d", code)
	}

	// Ring cap, token-head redaction, and password redaction.
	ring := newRing(keepLines, nil)
	for i := 1; i <= 1500; i++ {
		ring.add(fmt.Sprintf("line %d", i))
	}
	if ls := ring.after(0); len(ls) != 1000 || ls[0].N != 501 || ls[999].Text != "line 1500" || len(ring.after(1490)) != 10 {
		t.Fatalf("ring bounds failed")
	}
	ring.add("2026-11-04 06:36:41.323 [INFO ] token cache loaded (dev=eyJhbGciOiJFUzI1... music=AbCdEfGh12345678...)")
	if l := ring.after(1500)[0].Text; strings.Contains(l, "eyJ") || strings.Contains(l, "AbCd") || !strings.Contains(l, "music=[redacted]") {
		t.Fatalf("token leaked: %s", l)
	}
	var echoed []string
	var mu sync.Mutex
	r.s.ring.echo = func(l wrapperapi.LogLine) { mu.Lock(); echoed = append(echoed, l.Text); mu.Unlock() }
	r.run()
	r.waitState(wrapperapi.SignedOut)
	r.login("me@example.com", "p4ss:w0rd!")
	r.waitState(wrapperapi.Error)
	if text := r.logText(); strings.Contains(text, "p4ss:w0rd!") || !strings.Contains(text, "--login me@example.com:[redacted]") {
		t.Fatalf("password leaked:\n%s", text)
	}
	if code, body := r.call(http.MethodGet, wrapperapi.PathLog+"?after=0", nil); code != http.StatusOK || bytes.Contains(body, []byte("p4ss")) {
		t.Fatalf("%d %s", code, body)
	}
	mu.Lock()
	for _, l := range echoed {
		if strings.Contains(l, "p4ss") {
			t.Fatalf("echoed %q", l)
		}
	}
	mu.Unlock()

	// Helper checks.
	if got, err := splitArgs(` --device-info "Music/5.0.2/Pixel 8" --log-level 'debug'  -x "" `); err != nil || !slices.Equal(got, []string{"--device-info", "Music/5.0.2/Pixel 8", "--log-level", "debug", "-x", ""}) {
		t.Fatalf("splitArgs: %q %v", got, err)
	}
	if _, err := splitArgs(`--proxy "http://x`); err == nil {
		t.Fatal("open quote accepted")
	}
	if message("2026-11-04 12:00:00.123 [WARN ] auth error: code=1") != "auth error: code=1" || message("plain") != "plain" {
		t.Fatal("message strip failed")
	}
	const server, auth, timeout = "server message: wrong password", "auth error: code=1", "2FA code timeout (60s), aborting login"
	for _, tc := range [][3]string{
		{"", "login failed", ""}, {"", auth, auth}, {auth, server, server},
		{server, auth, server}, {server, timeout, timeout}, {auth, "auth error: code=2", "auth error: code=2"},
	} {
		if got := keepFailure(tc[0], tc[1]); got != tc[2] {
			t.Errorf("keepFailure(%q,%q)=%q want %q", tc[0], tc[1], got, tc[2])
		}
	}
}
