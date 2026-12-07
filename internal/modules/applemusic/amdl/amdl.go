// Package amdl runs the upstream amdl binary for the applemusic module:
// renders amdl's config from the base file, runs one download, and parses its output.
package amdl

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	Version             = "0.1.4"
	tailLines           = 50
	maxLine             = 16 << 20
	lineExists          = "Track already exists locally."
	lineConvertedExists = "Converted track already exists locally."
	lineErrorExit       = "Error detected, exiting..."
)

type Base struct {
	Language   string
	Storefront string
}

type Settings struct {
	LiteServer string
	Folder     string
}

func Render(base []byte, s Settings) ([]byte, Base, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(base, &doc); err != nil {
		return nil, Base{}, fmt.Errorf("not valid YAML: %w", err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, Base{}, errors.New("not a YAML mapping of amdl's sections")
	}
	root := doc.Content[0]
	general, err := section(root, "general")
	if err != nil {
		return nil, Base{}, err
	}
	paths, err := section(root, "paths")
	if err != nil {
		return nil, Base{}, err
	}
	b := Base{Language: scalar(general, "language"), Storefront: scalar(general, "storefront")}
	set(general, "lite-server", str(s.LiteServer))
	set(general, "exit-on-error", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "true"})
	set(general, "proxy", str(""))
	for _, k := range []string{"alac", "atmos", "aac", "mv"} {
		set(paths, k, str(s.Folder))
	}
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, Base{}, err
	}
	if err := enc.Close(); err != nil {
		return nil, Base{}, err
	}
	return out.Bytes(), b, nil
}

func str(v string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: v, Style: yaml.DoubleQuotedStyle}
}

func section(root *yaml.Node, key string) (*yaml.Node, error) {
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == key {
			v := root.Content[i+1]
			if v.Kind == yaml.ScalarNode && v.Tag == "!!null" {
				*v = yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			}
			if v.Kind != yaml.MappingNode {
				return nil, fmt.Errorf("%s is not a mapping", key)
			}
			return v, nil
		}
	}
	v := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, v)
	return v, nil
}

func set(m *yaml.Node, key string, v *yaml.Node) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			old := m.Content[i+1]
			v.LineComment, v.HeadComment, v.FootComment = old.LineComment, old.HeadComment, old.FootComment
			m.Content[i+1] = v
			return
		}
	}
	m.Content = append(m.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, v)
}

func scalar(m *yaml.Node, key string) string {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key && m.Content[i+1].Kind == yaml.ScalarNode {
			return m.Content[i+1].Value
		}
	}
	return ""
}

type Renderer struct {
	BasePath string
	Path     string
	Settings Settings

	mu      sync.Mutex
	written struct {
		mod  time.Time
		size int64
	}
	base Base
}

func (r *Renderer) renderBase() ([]byte, Base, error) {
	data, err := os.ReadFile(r.BasePath)
	if err != nil {
		return nil, Base{}, fmt.Errorf("the amdl config %s can't be read: %w", r.BasePath, err)
	}
	out, b, err := Render(data, r.Settings)
	if err != nil {
		return nil, Base{}, fmt.Errorf("the amdl config %s is broken: %w", r.BasePath, err)
	}
	return out, b, nil
}

func (r *Renderer) Load() (Base, error) {
	_, b, err := r.renderBase()
	return b, err
}

func (r *Renderer) Ensure() (Base, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fi, err := os.Stat(r.BasePath)
	if err != nil {
		return Base{}, fmt.Errorf("the amdl config %s can't be read: %w", r.BasePath, err)
	}
	now := struct {
		mod  time.Time
		size int64
	}{fi.ModTime(), fi.Size()}
	if _, err := os.Stat(r.Path); err == nil && now == r.written {
		return r.base, nil
	}
	out, b, err := r.renderBase()
	if err != nil {
		return Base{}, err
	}
	if err := writeFile(r.Path, out); err != nil {
		return Base{}, err
	}
	r.written, r.base = now, b
	return b, nil
}

func writeFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, 0o600)
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

type Runner struct {
	Bin, Config, WorkDir string
	Timeout, KillAfter   time.Duration
	Env                  []string
}

type Track struct {
	Path     string `json:"path"`
	Artist   string `json:"artist"`
	ArtistID string `json:"artist_id"`
	Album    string `json:"album"`
	Song     string `json:"song"`
}

type Result struct {
	Tracks []Track
	Listed bool
	Tail   []string
}

type ExitError struct {
	Code  int
	Lines []string
}

func (e *ExitError) Error() string {
	msg := fmt.Sprintf("amdl exited with code %d", e.Code)
	if len(e.Lines) > 0 {
		msg += ": " + strings.Join(e.Lines, " | ")
	}
	return msg
}

var ErrTimeout = errors.New("amdl took too long")

func (r *Runner) Run(ctx context.Context, link string, flags []string, line func(string)) (Result, error) {
	cache, tmp := filepath.Join(r.WorkDir, ".cache"), filepath.Join(r.WorkDir, "tmp")
	for _, d := range []string{cache, tmp} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return Result{}, err
		}
	}
	args := append(append([]string{"--config", r.Config, "--json"}, flags...), link)
	cmd := exec.Command(r.Bin, args...)
	cmd.Dir = r.WorkDir
	cmd.Env = append(append(os.Environ(), "XDG_CACHE_HOME="+cache, "TMPDIR="+tmp), r.Env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	pr, pw, err := os.Pipe()
	if err != nil {
		return Result{}, err
	}
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return Result{}, fmt.Errorf("start amdl: %w", err)
	}
	_ = pw.Close()
	pid := cmd.Process.Pid

	tctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	ended, killed := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(killed)
		select {
		case <-ended:
			return
		case <-tctx.Done():
		}
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		t := time.NewTimer(r.KillAfter)
		defer t.Stop()
		select {
		case <-ended:
		case <-t.C:
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
	}()

	var tail, listed []string
	readLines(pr, func(l string) {
		tail = append(tail, l)
		if len(tail) > tailLines {
			tail = tail[1:]
		}
		if t := strings.TrimSpace(l); strings.HasPrefix(t, "[") || t == "null" {
			listed = append(listed, t)
			if len(listed) > 5 {
				listed = listed[1:]
			}
			var probe []Track
			if json.Unmarshal([]byte(t), &probe) == nil {
				return
			}
		}
		if line != nil {
			line(l)
		}
	})
	_ = pr.Close()
	werr := cmd.Wait()
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	close(ended)
	<-killed

	res := Result{Tail: tail}
	for i := len(listed) - 1; i >= 0; i-- {
		var tracks []Track
		if json.Unmarshal([]byte(listed[i]), &tracks) == nil {
			res.Tracks, res.Listed = tracks, true
			break
		}
	}
	switch {
	case ctx.Err() != nil:
		return res, ctx.Err()
	case tctx.Err() != nil:
		return res, fmt.Errorf("%w: it ran longer than %s", ErrTimeout, r.Timeout)
	}
	if werr != nil {
		var ee *exec.ExitError
		if errors.As(werr, &ee) {
			return res, &ExitError{Code: ee.ExitCode(), Lines: ErrorLines(tail)}
		}
		return res, werr
	}
	return res, nil
}

func ErrorLines(tail []string) []string {
	var out []string
	for _, l := range tail {
		if isFailure(l) {
			out = append(out, Text(l))
		}
	}
	if len(out) > 3 {
		out = out[len(out)-3:]
	}
	if len(out) == 0 {
		for i := len(tail) - 1; i >= 0; i-- {
			if t := strings.TrimSpace(tail[i]); t != "" {
				return []string{t}
			}
		}
	}
	return out
}

func splitLines(data []byte, atEOF bool) (int, []byte, error) {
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
}

func readLines(r io.Reader, line func(string)) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), maxLine)
	sc.Split(splitLines)
	for sc.Scan() {
		if t := strings.TrimRight(sc.Text(), " \t"); strings.TrimSpace(t) != "" {
			line(t)
		}
	}
	_, _ = io.Copy(io.Discard, r)
}

var (
	queueLine     = regexp.MustCompile(`^Queue \d+ of \d+:`)
	trackLine     = regexp.MustCompile(`^Track (\d+) of (\d+)(?::|$)`)
	convertedLine = regexp.MustCompile(`^Conversion completed in [^:]+:\s+(.+)$`)
	bitRateLine   = regexp.MustCompile(`^\d+-bit / \d+ Hz$`)
	barLine       = regexp.MustCompile(`^(Decrypting|Downloading)\.\.\.\s`)
	barCount      = regexp.MustCompile(`\((\d+(?:\.\d+)?)\s*([kMGT]?B)?(?:/(\d+(?:\.\d+)?)\s*([kMGT]?B))?,`)
	barPrefix     = regexp.MustCompile(`^(?:Decrypting|Downloading)\.\.\.[^(]*\([^)]*\)\s*(?:\[[^\]]*\]\s*)?`)
	siUnits       = map[string]float64{"B": 1, "kB": 1e3, "MB": 1e6, "GB": 1e9, "TB": 1e12}
)

type Tracker struct {
	mu           sync.Mutex
	current      int
	first        int
	last         string
	wantFolder   bool
	folder       string
	started      map[int]bool
	earlier      map[int]bool
	skipped      map[int]bool
	completed    map[int]bool
	titles       map[int]string
	files        map[int]string
	failures     map[int]string
	prevFailures map[int]string
}

func NewTracker() *Tracker {
	return &Tracker{
		started: map[int]bool{}, earlier: map[int]bool{}, skipped: map[int]bool{}, completed: map[int]bool{},
		titles: map[int]string{}, files: map[int]string{}, failures: map[int]string{}, prevFailures: map[int]string{},
	}
}

func (t *Tracker) Again() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for n := range t.started {
		t.earlier[n] = true
	}
	for n, msg := range t.failures {
		t.prevFailures[n] = msg
	}
	t.current, t.last, t.wantFolder = 0, "", false
	t.failures = map[int]string{}
}

func (t *Tracker) Line(l string) int {
	bar, rest := SplitBar(l)
	if l = rest; l == "" {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if queueLine.MatchString(l) {
		t.wantFolder = true
		return 0
	}
	if m := trackLine.FindStringSubmatch(l); m != nil {
		t.wantFolder = false
		n, _ := strconv.Atoi(m[1])
		t.current, t.started[n] = n, true
		delete(t.prevFailures, n)
		if t.first == 0 {
			t.first = n
		}
		return n
	}
	if t.wantFolder {
		t.wantFolder = false
		if !strings.HasPrefix(l, "=======") && !isFailure(l) {
			t.folder = l
		}
		return 0
	}
	if t.current == 0 {
		return 0
	}
	switch {
	case l == lineExists || l == lineConvertedExists:
		t.completed[t.current] = true
		if !t.earlier[t.current] {
			t.skipped[t.current] = true
		}
	case convertedLine.MatchString(l):
		if m := convertedLine.FindStringSubmatch(l); m != nil {
			t.files[t.current] = strings.TrimSpace(m[1])
		}
		t.completed[t.current] = true
	case bar != "" && (l == "Decrypted" || l == "Downloaded"):
		t.completed[t.current] = true
	case isFailure(l):
		t.failures[t.current], t.last = l, l
		delete(t.completed, t.current)
	default:
		if t.titles[t.current] == "" && !isTrackNote(l) {
			t.titles[t.current] = l
		}
	}
	return 0
}

func (t *Tracker) Folder() string       { t.mu.Lock(); defer t.mu.Unlock(); return t.folder }
func (t *Tracker) Started(n int) bool   { t.mu.Lock(); defer t.mu.Unlock(); return t.started[n] }
func (t *Tracker) Completed(n int) bool { t.mu.Lock(); defer t.mu.Unlock(); return t.completed[n] }
func (t *Tracker) Title(n int) string   { t.mu.Lock(); defer t.mu.Unlock(); return t.titles[n] }
func (t *Tracker) File(n int) string    { t.mu.Lock(); defer t.mu.Unlock(); return t.files[n] }
func (t *Tracker) First() int           { t.mu.Lock(); defer t.mu.Unlock(); return t.first }
func (t *Tracker) LastFailure() string  { t.mu.Lock(); defer t.mu.Unlock(); return t.last }
func (t *Tracker) Skipped(n int) bool   { t.mu.Lock(); defer t.mu.Unlock(); return t.skipped[n] }
func (t *Tracker) Failure(n int) string { t.mu.Lock(); defer t.mu.Unlock(); return t.failures[n] }
func (t *Tracker) PrevFailure(n int) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.prevFailures[n]
}

func IsBar(l string) bool { return barLine.MatchString(strings.TrimSpace(l)) }

func SplitBar(l string) (bar, rest string) {
	l = strings.TrimSpace(l)
	if !IsBar(l) {
		return "", l
	}
	m := barPrefix.FindStringIndex(l)
	if m == nil {
		return l, ""
	}
	return strings.TrimSpace(l[:m[1]]), strings.TrimSpace(l[m[1]:])
}

func Text(l string) string { _, rest := SplitBar(l); return rest }

func FailedPass(tail []string) bool {
	for _, l := range tail {
		if strings.TrimSpace(l) == lineErrorExit {
			return true
		}
	}
	return false
}

func Bar(l string) (int64, bool) {
	if !IsBar(l) {
		return 0, false
	}
	m := barCount.FindStringSubmatch(l)
	if m == nil {
		return 0, false
	}
	unit := cmp.Or(m[2], m[4])
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil || unit == "" {
		return 0, false
	}
	return int64(v * siUnits[unit]), true
}

func isTrackNote(l string) bool {
	return strings.HasPrefix(l, "Unavailable, trying") ||
		strings.Contains(l, "will use m3u8 from Web API") ||
		strings.HasPrefix(l, "=======") ||
		strings.HasPrefix(l, "Error detected") ||
		strings.HasPrefix(l, "Converting ->") ||
		strings.HasPrefix(l, "Original removed") ||
		strings.HasPrefix(l, "Audio integrity") ||
		strings.HasPrefix(l, "No lyrics") ||
		strings.HasPrefix(l, "Repaired ") ||
		strings.HasPrefix(l, "MV ") ||
		bitRateLine.MatchString(l)
}

func isFailure(l string) bool {
	l = Text(l)
	switch {
	case l == "", strings.HasPrefix(l, "======="), strings.HasPrefix(l, "Unavailable, trying"),
		strings.HasPrefix(l, "Error detected"), strings.Contains(l, "will use m3u8 from Web API"):
		return false
	case l == "Unavailable", strings.HasPrefix(l, "⚠"), strings.HasPrefix(l, "panic:"):
		return true
	}
	low := strings.ToLower(l)
	return strings.Contains(low, "failed") || strings.Contains(low, "error") ||
		strings.Contains(low, "requires lite-server") || strings.Contains(low, "webplayback rejected")
}
