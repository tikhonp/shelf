package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tikhonp/shelf/internal/wrapperapi"
)

type Config struct {
	Launcher, Dir, DataDir, BaseDir, Host, StatusURL string
	Port                                             int
	Extra, Env                                       []string
	BackoffMin, BackoffMax, StableAfter              time.Duration
	StopGrace, CodeWindow, PollEvery, PollStarting   time.Duration
}

func DefaultConfig() Config {
	return Config{
		Launcher: "/app/wrapper-lite-rootless", Dir: "/app", DataDir: "/app/rootfs/data", BaseDir: "/data",
		Host: "0.0.0.0", Port: 12340, StatusURL: "http://127.0.0.1:12340/status",
		BackoffMin: time.Second, BackoffMax: time.Minute, StableAfter: time.Minute,
		StopGrace: 10 * time.Second, CodeWindow: 60 * time.Second, PollEvery: 15 * time.Second, PollStarting: time.Second,
	}
}

const (
	codeFile          = "2fa.txt"
	lineStatusRequest = "request: GET /status"
	lineCredential    = "credentialHandler:"
	lineAskCode       = "Enter your 2FA code"
	lineGotCode       = "Code file detected"
	lineComplete      = "login complete, exiting"
	lineAuthError     = "auth error"
	lineServerMessage = "server message"
	textExpired       = "Apple no longer accepts the wrapper's sign-in. Sign in again."
)

var (
	errBusy         = errors.New("a sign-in is running")
	errNotAwaiting  = errors.New("the wrapper is not waiting for a code")
	errBadCode      = errors.New("the code must be six digits")
	errQueued       = errors.New("the wrapper is busy with the last request; try again")
	failurePrefixes = []string{lineAuthError, lineServerMessage, "2FA code timeout", "auth failed"}
)

type phase int
type cmdKind int

const (
	phaseIdle phase = iota
	phaseService
	phaseLogin
	cmdRestart cmdKind = iota
	cmdLogin
)

type command struct {
	kind  cmdKind
	login wrapperapi.LoginRequest
}

type Supervisor struct {
	cfg               Config
	ring              *ring
	http              *http.Client
	cmds              chan command
	wake              chan struct{}
	now               func() time.Time
	mu                sync.Mutex
	st                wrapperapi.Status
	phase             phase
	gen               int
	loginErr, expired bool
	pid               int
	onStart           func(mode string)
}

func NewSupervisor(cfg Config, r *ring) *Supervisor {
	s := &Supervisor{
		cfg: cfg, ring: r, now: time.Now, http: &http.Client{Timeout: 3 * time.Second},
		cmds: make(chan command, 1), wake: make(chan struct{}, 1),
	}
	s.st = wrapperapi.Status{State: wrapperapi.Starting, Since: s.now().UTC()}
	return s
}

func (s *Supervisor) Status() wrapperapi.Status { s.mu.Lock(); defer s.mu.Unlock(); return s.st }

func (s *Supervisor) setLocked(st wrapperapi.State, storefront, msg string) {
	if s.st.State != st {
		s.st.Since = s.now().UTC()
	}
	s.st.State, s.st.Storefront, s.st.Error, s.st.CodeDeadline = st, storefront, msg, nil
}

func (s *Supervisor) set(st wrapperapi.State, msg string) {
	s.mu.Lock()
	s.setLocked(st, "", msg)
	s.loginErr = false
	s.mu.Unlock()
}

func (s *Supervisor) note(format string, a ...any) {
	s.ring.add("shelf-wrapper: " + fmt.Sprintf(format, a...))
}

func (s *Supervisor) Login(req wrapperapi.LoginRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.st.Busy() {
		return errBusy
	}
	select {
	case s.cmds <- command{kind: cmdLogin, login: req}:
	default:
		return errQueued
	}
	s.setLocked(wrapperapi.SigningIn, "", "")
	s.loginErr, s.expired = false, false
	return nil
}

func (s *Supervisor) Restart() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case s.cmds <- command{kind: cmdRestart}:
	default:
		return errQueued
	}
	s.setLocked(wrapperapi.Starting, "", "")
	s.loginErr, s.expired = false, false
	return nil
}

func (s *Supervisor) SubmitCode(code string) error {
	if !wrapperapi.CodePattern.MatchString(code) {
		return errBadCode
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.st.State != wrapperapi.AwaitingCode {
		return errNotAwaiting
	}
	if err := writeCode(s.cfg.DataDir, code); err != nil {
		return err
	}
	s.setLocked(wrapperapi.SigningIn, "", "")
	return nil
}

func writeCode(dir, code string) error {
	f, err := os.CreateTemp(dir, ".2fa-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.WriteString(code + "\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, 0o600)
	}
	if err == nil {
		err = os.Rename(tmp, filepath.Join(dir, codeFile))
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

type proc struct {
	cmd     *exec.Cmd
	started time.Time
	done    chan struct{}
	err     error
}

func (p *proc) exitCode() int {
	var ee *exec.ExitError
	if errors.As(p.err, &ee) {
		return ee.ExitCode()
	}
	if p.err != nil {
		return -1
	}
	return 0
}

func (s *Supervisor) start(mode string, args []string, line func(string)) (*proc, error) {
	cmd := exec.Command(s.cfg.Launcher, args...)
	cmd.Dir, cmd.Env, cmd.SysProcAttr = s.cfg.Dir, s.cfg.Env, &syscall.SysProcAttr{Setpgid: true}
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return nil, err
	}
	_ = pw.Close()
	p := &proc{cmd: cmd, started: s.now(), done: make(chan struct{})}
	s.mu.Lock()
	s.pid = cmd.Process.Pid
	s.mu.Unlock()
	if s.onStart != nil {
		s.onStart(mode)
	}
	read := make(chan struct{})
	go func() {
		defer close(read)
		readLines(pr, func(l string) {
			if message(l) != lineStatusRequest {
				s.ring.add(l)
			}
			if line != nil {
				line(l)
			}
		})
	}()
	go func() {
		p.err = cmd.Wait()
		select {
		case <-read:
		case <-time.After(2 * time.Second):
			_ = pr.Close()
			<-read
		}
		_ = pr.Close()
		close(p.done)
	}()
	return p, nil
}

func (s *Supervisor) stop(p *proc) {
	if p == nil {
		return
	}
	pid := p.cmd.Process.Pid
	select {
	case <-p.done:
	default:
		_ = p.cmd.Process.Signal(syscall.SIGINT)
		t := time.NewTimer(s.cfg.StopGrace)
		select {
		case <-p.done:
			t.Stop()
		case <-t.C:
			s.note("wrapper-lite did not stop within %s of SIGINT; killing it", s.cfg.StopGrace)
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			<-p.done
		}
	}
	// Kill any orphaned child processes in the process group so the port is freed.
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

func (s *Supervisor) startService() (*proc, error) {
	s.mu.Lock()
	s.gen++
	gen := s.gen
	s.phase = phaseService
	s.mu.Unlock()
	s.note("starting wrapper-lite in service mode")
	args := append([]string{"--base-dir", s.cfg.BaseDir, "--host", s.cfg.Host, "--port", strconv.Itoa(s.cfg.Port)}, s.cfg.Extra...)
	p, err := s.start("service", args, func(l string) {
		if strings.HasPrefix(message(l), lineCredential) {
			s.sessionRejected(gen)
		}
	})
	select {
	case s.wake <- struct{}{}:
	default:
	}
	if err != nil {
		s.mu.Lock()
		s.phase = phaseIdle
		s.mu.Unlock()
	}
	return p, err
}

func (s *Supervisor) handleCommand(ctx context.Context, c command) {
	if c.kind == cmdLogin {
		s.signIn(ctx, c.login)
		return
	}
	s.note("restarting service mode")
	s.set(wrapperapi.Starting, "")
}

func (s *Supervisor) Run(ctx context.Context) error {
	go s.poll(ctx)
	backoff := s.cfg.BackoffMin
	for {
		p, err := s.startService()
		if err != nil {
			s.note("can't start wrapper-lite: %v", err)
			s.set(wrapperapi.Error, "can't start wrapper-lite: "+err.Error())
		} else {
			select {
			case <-ctx.Done():
				s.stop(p)
				return nil
			case c := <-s.cmds:
				s.stop(p)
				backoff = s.cfg.BackoffMin
				s.handleCommand(ctx, c)
				continue
			case <-p.done:
			}
			s.stop(p)
			if s.now().Sub(p.started) >= s.cfg.StableAfter {
				backoff = s.cfg.BackoffMin
			}
			why := fmt.Sprintf("wrapper-lite exited with code %d", p.exitCode())
			if l := message(s.ring.last()); l != "" {
				why += ": " + l
			}
			s.mu.Lock()
			s.phase = phaseIdle
			if !s.st.Busy() {
				s.setLocked(wrapperapi.Error, "", why)
				s.loginErr = false
			}
			s.mu.Unlock()
		}
		s.note("service mode stopped; starting it again in %s", backoff)
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case c := <-s.cmds:
			t.Stop()
			backoff = s.cfg.BackoffMin
			s.handleCommand(ctx, c)
			continue
		case <-t.C:
		}
		backoff = min(2*backoff, s.cfg.BackoffMax)
	}
}

func keepFailure(kept, msg string) string {
	if strings.HasPrefix(kept, lineServerMessage) && strings.HasPrefix(msg, lineAuthError) {
		return kept
	}
	for _, pre := range failurePrefixes {
		if strings.HasPrefix(msg, pre) {
			return msg
		}
	}
	return kept
}

func (s *Supervisor) signIn(ctx context.Context, req wrapperapi.LoginRequest) {
	defer s.ring.hide(req.Password)()
	s.mu.Lock()
	s.phase = phaseLogin
	s.mu.Unlock()
	_ = os.Remove(filepath.Join(s.cfg.DataDir, codeFile))
	args := append([]string{"--login", req.Username + ":" + req.Password, "--code-from-file", "--base-dir", s.cfg.BaseDir}, s.cfg.Extra...)
	s.note("signing in as %s: %s --login %s:%s --code-from-file --base-dir %s", req.Username, s.cfg.Launcher, req.Username, redacted, s.cfg.BaseDir)

	var failure string
	complete := false
	p, err := s.start("login", args, func(l string) {
		msg := message(l)
		switch {
		case strings.Contains(msg, lineAskCode):
			s.mu.Lock()
			if s.st.State == wrapperapi.SigningIn {
				s.setLocked(wrapperapi.AwaitingCode, "", "")
				d := s.now().UTC().Add(s.cfg.CodeWindow)
				s.st.CodeDeadline = &d
			}
			s.mu.Unlock()
		case strings.HasPrefix(msg, lineGotCode):
			s.mu.Lock()
			if s.st.State == wrapperapi.AwaitingCode {
				s.setLocked(wrapperapi.SigningIn, "", "")
			}
			s.mu.Unlock()
		case strings.Contains(msg, lineComplete):
			complete = true
		}
		failure = keepFailure(failure, msg)
	})
	if err != nil {
		s.loginFailed("can't start wrapper-lite: " + err.Error())
		return
	}
	select {
	case <-p.done:
	case <-ctx.Done():
		s.stop(p)
		return
	case <-s.cmds:
		s.stop(p)
		s.note("sign-in stopped by a restart")
		s.set(wrapperapi.Starting, "")
		return
	}
	s.stop(p)
	_ = os.Remove(filepath.Join(s.cfg.DataDir, codeFile))
	if complete && p.exitCode() == 0 {
		s.note("signed in as %s", req.Username)
		s.set(wrapperapi.Starting, "")
		return
	}
	if failure == "" {
		failure = fmt.Sprintf("the sign-in did not finish (exit code %d)", p.exitCode())
	}
	s.loginFailed(failure)
}

func (s *Supervisor) sessionRejected(gen int) {
	s.mu.Lock()
	first := gen == s.gen && s.phase == phaseService && !s.st.Busy() && !s.expired
	if first {
		s.expired = true
		s.setLocked(wrapperapi.Error, "", textExpired)
	}
	s.mu.Unlock()
	if first {
		s.note("Apple asked for the Apple ID password again; the session has expired")
	}
}

func (s *Supervisor) loginFailed(msg string) {
	s.note("sign-in failed: %s", msg)
	s.mu.Lock()
	s.phase = phaseIdle
	s.setLocked(wrapperapi.Error, "", msg)
	s.loginErr = true
	s.mu.Unlock()
}

func (s *Supervisor) poll(ctx context.Context) {
	t := time.NewTimer(s.cfg.PollStarting)
	defer t.Stop()
	answered := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
			t.Reset(s.cfg.PollStarting)
			continue
		case <-t.C:
		}
		s.mu.Lock()
		gen, ph := s.gen, s.phase
		s.mu.Unlock()
		if ph == phaseService {
			regions, err := s.regions(ctx)
			s.observe(gen, regions, err)
			if err == nil {
				answered = gen
			}
		}
		if ph == phaseService && answered == gen {
			t.Reset(s.cfg.PollEvery)
		} else {
			t.Reset(s.cfg.PollStarting)
		}
	}
}

func (s *Supervisor) observe(gen int, regions []string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil || gen != s.gen || s.phase != phaseService || s.st.Busy() {
		return
	}
	switch {
	case s.expired:
		s.setLocked(wrapperapi.Error, "", textExpired)
	case len(regions) > 0:
		s.setLocked(wrapperapi.Running, strings.ToLower(regions[0]), "")
		s.loginErr = false
	case s.st.State == wrapperapi.Error && s.loginErr:
	default:
		s.setLocked(wrapperapi.SignedOut, "", "")
	}
}

func (s *Supervisor) regions(ctx context.Context) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.cfg.StatusURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status answered %s", resp.Status)
	}
	var ls struct {
		Data struct {
			Regions []string `json:"regions"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&ls); err != nil {
		return nil, err
	}
	return ls.Data.Regions, nil
}
