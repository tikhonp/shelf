package library

import (
	"bufio"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	ignore "github.com/sabhiram/go-gitignore"
)

// ignoreChecker applies .ndignore files the way Navidrome's scanner does: each
// folder pushes its lines onto a stack, compiled together with go-gitignore
// and matched against paths relative to the music folder.
type ignoreChecker struct {
	frames []ignoreFrame
}

type ignoreFrame struct {
	patterns []string
	matcher  *ignore.GitIgnore
}

// push reads dir's .ndignore file and pushes its patterns onto the stack.
// skipAll is true when the file exists and has no patterns, which makes
// Navidrome skip the entire folder. pushed reports whether a frame was pushed
// and must later be popped.
func (c *ignoreChecker) push(dir string, log interface{ Warn(string, ...any) }) (pushed bool, skipAll bool) {
	patterns, skipAll := loadIgnorePatterns(dir, log)
	if skipAll || len(patterns) == 0 {
		return false, skipAll
	}
	var prev []string
	if n := len(c.frames); n > 0 {
		prev = c.frames[n-1].patterns
	}
	all := make([]string, 0, len(prev)+len(patterns))
	all = append(all, prev...)
	all = append(all, patterns...)
	c.frames = append(c.frames, ignoreFrame{
		patterns: all,
		matcher:  ignore.CompileIgnoreLines(all...),
	})
	return true, false
}

// pop removes the top frame pushed by push.
func (c *ignoreChecker) pop(pushed bool) {
	if pushed && len(c.frames) > 0 {
		c.frames = c.frames[:len(c.frames)-1]
	}
}

// ignored reports whether rel, a slash-separated path relative to the music
// folder, matches the active .ndignore patterns.
func (c *ignoreChecker) ignored(rel string) bool {
	if rel == "" || rel == "." || len(c.frames) == 0 {
		return false
	}
	return c.frames[len(c.frames)-1].matcher.MatchesPath(rel)
}

// ignoreForDir loads the .ndignore stack from root down to relDir. It reports
// skipAll when relDir or any parent folder is ignored, so a walk would never
// read entries inside relDir.
func ignoreForDir(root, relDir string) (*ignoreChecker, bool) {
	relDir = path.Clean(relDir)
	if relDir == ".." || strings.HasPrefix(relDir, "../") || path.IsAbs(relDir) {
		return nil, true
	}
	var c ignoreChecker
	if _, skipAll := c.push(root, nil); skipAll {
		return nil, true
	}
	if relDir == "." || relDir == "" {
		return &c, false
	}
	cur := ""
	for part := range strings.SplitSeq(relDir, "/") {
		if part == "" || part == "." {
			continue
		}
		cur = path.Join(cur, part)
		if c.ignored(cur) {
			return nil, true
		}
		if _, skipAll := c.push(filepath.Join(root, filepath.FromSlash(cur)), nil); skipAll {
			return nil, true
		}
	}
	return &c, false
}

// loadIgnorePatterns reads dir/.ndignore as Navidrome's IgnoreChecker does.
// A missing or unreadable file yields no patterns, a scanner error keeps the
// patterns read before it, and a file with only blank lines or comments sets
// skipAll.
func loadIgnorePatterns(dir string, log interface{ Warn(string, ...any) }) (patterns []string, skipAll bool) {
	p := filepath.Join(dir, ".ndignore")
	f, err := os.Open(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false
	}
	if err != nil {
		if log != nil {
			log.Warn("library: skip an unreadable .ndignore", "path", p, "error", err)
		}
		return nil, false
	}
	defer func() { _ = f.Close() }()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); line != "" && !strings.HasPrefix(line, "#") {
			patterns = append(patterns, line)
		}
	}
	if err := sc.Err(); err != nil {
		if log != nil {
			log.Warn("library: skip an unreadable .ndignore", "path", p, "error", err)
		}
		return patterns, false
	}
	if len(patterns) == 0 {
		return nil, true
	}
	return patterns, false
}
