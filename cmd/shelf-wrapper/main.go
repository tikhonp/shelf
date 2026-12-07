// Command shelf-wrapper runs wrapper-lite in service mode for amdl, restarts it
// on exit, signs it in on request, and serves the bearer-authenticated control API.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tikhonp/shelf/internal/wrapperapi"
)

var (
	version     = "dev"
	tokenPrefix = regexp.MustCompile(`\b(dev|music)=[^\s)]+`)
	linePrefix  = regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(\.\d+)? \[[A-Z]+ *\] `)
)

const (
	controlAddr = ":12341"
	maxBody     = 64 << 10
	keepLines   = 1000
	redacted    = "[redacted]"
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version", "-v", "--version":
			fmt.Println(version)
			return
		default:
			fmt.Fprintf(os.Stderr, "usage: shelf-wrapper [version]\n")
			os.Exit(2)
		}
	}
	os.Exit(run())
}

func run() int {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	token := strings.TrimSpace(os.Getenv("SHELF_WRAPPER_TOKEN"))
	if token == "" {
		log.Warn("SHELF_WRAPPER_TOKEN is empty: the control API refuses every request")
	}
	cfg := DefaultConfig()
	extra, err := splitArgs(os.Getenv("SHELF_WRAPPER_LITE_ARGS"))
	if err != nil {
		log.Error("SHELF_WRAPPER_LITE_ARGS", "error", err)
		return 1
	}
	cfg.Extra = extra
	sup := NewSupervisor(cfg, newRing(keepLines, func(l wrapperapi.LogLine) { log.Info(l.Text, "from", "wrapper-lite") }))

	ln, err := net.Listen("tcp", controlAddr)
	if err != nil {
		log.Error("listen", "addr", controlAddr, "error", err)
		return 1
	}
	srv := &http.Server{Handler: control(sup, token, log), ReadHeaderTimeout: 10 * time.Second}
	served, done := make(chan error, 1), make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	go func() { done <- sup.Run(ctx) }()
	log.Info("shelf-wrapper started", "version", version, "control", controlAddr)

	code := 0
	select {
	case err := <-served:
		log.Error("control API", "error", err)
		code = 1
		stop()
		if err := <-done; err != nil {
			log.Error("supervisor", "error", err)
		}
	case err := <-done:
		if err != nil {
			log.Error("supervisor", "error", err)
			code = 1
		}
	}
	sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Warn("control API shutdown", "error", err)
	}
	log.Info("shelf-wrapper stopped")
	return code
}

func splitArgs(s string) ([]string, error) {
	var out []string
	var cur strings.Builder
	quote, inArg := rune(0), false
	for _, r := range s {
		switch {
		case quote != 0 && r == quote:
			quote = 0
		case quote != 0:
			cur.WriteRune(r)
		case r == '"' || r == '\'':
			quote, inArg = r, true
		case r == ' ' || r == '\t' || r == '\n':
			if inArg {
				out = append(out, cur.String())
				cur.Reset()
				inArg = false
			}
		default:
			cur.WriteRune(r)
			inArg = true
		}
	}
	if quote != 0 {
		return nil, errors.New("a quote is not closed")
	}
	if inArg {
		out = append(out, cur.String())
	}
	return out, nil
}

func control(s *Supervisor, token string, log *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+wrapperapi.PathState, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusOK, s.Status()) })
	mux.HandleFunc("POST "+wrapperapi.PathLogin, func(w http.ResponseWriter, r *http.Request) {
		var req wrapperapi.LoginRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, `send {"username", "password"}`)
			return
		}
		if req.Username = strings.TrimSpace(req.Username); req.Username == "" || req.Password == "" || strings.Contains(req.Username, ":") {
			writeError(w, http.StatusBadRequest, "the Apple ID and the password are both needed")
			return
		}
		if err := s.Login(req); err != nil {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		log.Info("sign-in requested", "user", req.Username)
		writeJSON(w, http.StatusAccepted, s.Status())
	})
	mux.HandleFunc("POST "+wrapperapi.PathCode, func(w http.ResponseWriter, r *http.Request) {
		var req wrapperapi.CodeRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, `send {"code"}`)
			return
		}
		switch err := s.SubmitCode(strings.TrimSpace(req.Code)); {
		case errors.Is(err, errBadCode):
			writeError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, errNotAwaiting):
			writeError(w, http.StatusConflict, err.Error())
		case err != nil:
			log.Error("write the 2FA code", "error", err)
			writeError(w, http.StatusInternalServerError, "could not write the code file")
		default:
			writeJSON(w, http.StatusOK, s.Status())
		}
	})
	mux.HandleFunc("POST "+wrapperapi.PathRestart, func(w http.ResponseWriter, _ *http.Request) {
		if err := s.Restart(); err != nil {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeJSON(w, http.StatusAccepted, s.Status())
	})
	mux.HandleFunc("GET "+wrapperapi.PathLog, func(w http.ResponseWriter, r *http.Request) {
		var after int64
		if v := r.URL.Query().Get("after"); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 0 {
				writeError(w, http.StatusBadRequest, "after must be a line number")
				return
			}
			after = n
		}
		writeJSON(w, http.StatusOK, wrapperapi.LogPage{Lines: s.ring.after(after)})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { writeError(w, http.StatusNotFound, "no such route") })

	want := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			writeError(w, http.StatusUnauthorized, "wrong or missing token")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, wrapperapi.ErrorBody{Error: msg})
}

// ring keeps the last lines of wrapper-lite output, redacting active passwords and token heads.
type ring struct {
	mu      sync.Mutex
	max     int
	lines   []wrapperapi.LogLine
	n       int64
	secrets map[int]string
	nextKey int
	now     func() time.Time
	echo    func(wrapperapi.LogLine)
}

func newRing(max int, echo func(wrapperapi.LogLine)) *ring {
	return &ring{max: max, secrets: map[int]string{}, now: time.Now, echo: echo}
}

func (r *ring) hide(s string) func() {
	if s == "" {
		return func() {}
	}
	r.mu.Lock()
	k := r.nextKey
	r.nextKey++
	r.secrets[k] = s
	r.mu.Unlock()
	return func() { r.mu.Lock(); delete(r.secrets, k); r.mu.Unlock() }
}

func (r *ring) add(text string) {
	r.mu.Lock()
	for _, s := range r.secrets {
		text = strings.ReplaceAll(text, s, redacted)
	}
	text = tokenPrefix.ReplaceAllString(text, "${1}="+redacted)
	r.n++
	l := wrapperapi.LogLine{N: r.n, Time: r.now().UTC(), Text: text}
	r.lines = append(r.lines, l)
	if len(r.lines) > r.max {
		r.lines = append([]wrapperapi.LogLine(nil), r.lines[len(r.lines)-r.max:]...)
	}
	echo := r.echo
	r.mu.Unlock()
	if echo != nil {
		echo(l)
	}
}

func (r *ring) after(n int64) []wrapperapi.LogLine {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []wrapperapi.LogLine{}
	for _, l := range r.lines {
		if l.N > n {
			out = append(out, l)
		}
	}
	return out
}

func (r *ring) last() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.lines) - 1; i >= 0; i-- {
		if t := strings.TrimSpace(r.lines[i].Text); t != "" {
			return t
		}
	}
	return ""
}

func readLines(r io.Reader, line func(string)) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	sc.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		if atEOF && len(data) == 0 {
			return 0, nil, nil
		}
		if i := bytes.IndexAny(data, "\r\n"); i >= 0 {
			return i + 1, data[:i], nil
		}
		if atEOF {
			return len(data), data, nil
		}
		return 0, nil, nil
	})
	for sc.Scan() {
		if t := strings.TrimRight(sc.Text(), " \t"); strings.TrimSpace(t) != "" {
			line(t)
		}
	}
}

func message(line string) string {
	if m := linePrefix.FindStringIndex(line); m != nil {
		return line[m[1]:]
	}
	return line
}
