package library

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	transcodeProfile = "mp3-256k"
	// transcodeMaxBytes caps cached MP3 files under /data/library/transcodes.
	transcodeMaxBytes int64 = 256 << 20
	// transcodeKeep is how long an untouched cached transcode stays.
	transcodeKeep = 24 * time.Hour
	// transcodeTmpKeep protects an active encode's temp file during retention.
	transcodeTmpKeep   = time.Hour
	transcodeTmpPrefix = ".transcode-"
	transcodeStderrMax = 4 << 10
)

var (
	transcodeFileName    = regexp.MustCompile(`^[0-9a-f]{64}\.mp3$`)
	errTranscodeFailed   = errors.New("ffmpeg can't read this file")
	errInvalidCacheEntry = errors.New("transcode cache entry is not a regular file owned by shelf")
)

// transcodeKey identifies one source version and output profile. A tag or
// file change moves size or mtime and misses the cache.
func transcodeKey(rel string, size int64, modTime time.Time) string {
	s := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%d\x00%d", transcodeProfile, rel, size, modTime.UnixNano()))
	return hex.EncodeToString(s[:])
}

type transcodeCall struct {
	done    chan struct{}
	err     error
	waiters int
	cancel  context.CancelFunc
}

// transcodeCache keeps transcoded MP3 files under /data/library/transcodes so
// http.ServeContent can answer range requests for seeking. Concurrent requests
// for one key share a single ffmpeg run, which stops if every caller leaves.
type transcodeCache struct {
	dir      string
	maxBytes int64
	keep     time.Duration
	now      func() time.Time
	// onWaiterDone is an optional test hook invoked after a build finishes and
	// before a waiter opens the cached file.
	onWaiterDone func(key string)

	mu        sync.Mutex
	inflight  map[string]*transcodeCall
	activeTmp map[string]struct{}
	pinned    map[string]int
	evictMu   sync.Mutex
}

func newTranscodeCache(dir string) *transcodeCache {
	return &transcodeCache{
		dir:       dir,
		maxBytes:  transcodeMaxBytes,
		keep:      transcodeKeep,
		now:       time.Now,
		inflight:  map[string]*transcodeCall{},
		activeTmp: map[string]struct{}{},
		pinned:    map[string]int{},
	}
}

func (tc *transcodeCache) clock() time.Time {
	if tc.now != nil {
		return tc.now()
	}
	return time.Now()
}

func (tc *transcodeCache) path(key string) string {
	return filepath.Join(tc.dir, key+".mp3")
}

// open returns a readable MP3 file for key, encoding it once on a miss.
func (tc *transcodeCache) open(ctx context.Context, key string, encode func(context.Context, string) error) (*os.File, error) {
	return tc.openPrepared(ctx, key, func() (func(context.Context, string) error, func(), error) {
		return encode, nil, nil
	})
}

// openPrepared is open with a prepare callback invoked synchronously right
// before launching an encode worker, so callers can duplicate open file
// descriptors for the worker's independent lifetime.
func (tc *transcodeCache) openPrepared(ctx context.Context, key string, prepare func() (func(context.Context, string) error, func(), error)) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name := key + ".mp3"
	final := tc.path(key)
	var lastErr error
	for range 2 {
		f, err := tc.openCached(name)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		f, evicted, err := tc.waitOrBuild(ctx, key, name, final, prepare)
		if err == nil {
			return f, nil
		}
		lastErr = err
		if evicted && ctx.Err() == nil {
			continue
		}
		return nil, err
	}
	return nil, lastErr
}

func (tc *transcodeCache) openCached(name string) (*os.File, error) {
	f, st, err := openNoFollowUnder(tc.dir, name)
	if err != nil {
		if isSymlinkLoop(err) || errors.Is(err, fs.ErrInvalid) {
			return nil, errInvalidCacheEntry
		}
		return nil, err
	}
	if !ownedBySelf(st) {
		_ = f.Close()
		return nil, errInvalidCacheEntry
	}
	_ = touchFile(f, tc.clock())
	return f, nil
}

func (tc *transcodeCache) pinLocked(name string) {
	if tc.pinned == nil {
		tc.pinned = map[string]int{}
	}
	tc.pinned[name]++
}

func (tc *transcodeCache) unpin(name string) {
	tc.mu.Lock()
	if n := tc.pinned[name]; n <= 1 {
		delete(tc.pinned, name)
	} else {
		tc.pinned[name] = n - 1
	}
	tc.mu.Unlock()
}

func (tc *transcodeCache) isPinned(name string) bool {
	tc.mu.Lock()
	n := tc.pinned[name]
	tc.mu.Unlock()
	return n > 0
}

// waitOrBuild joins or starts the encode for key and opens the result. The
// entry stays pinned until this waiter opens its descriptor or leaves, so
// concurrent builds near maxBytes cannot evict each other's output first.
func (tc *transcodeCache) waitOrBuild(ctx context.Context, key, name, final string, prepare func() (func(context.Context, string) error, func(), error)) (*os.File, bool, error) {
	tc.mu.Lock()
	if err := ctx.Err(); err != nil {
		tc.mu.Unlock()
		return nil, false, err
	}
	if f, err := tc.openCached(name); err == nil {
		tc.mu.Unlock()
		return f, false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		tc.mu.Unlock()
		return nil, false, err
	}
	tc.pinLocked(name)
	call := tc.inflight[key]
	if call != nil {
		call.waiters++
	} else {
		encode, release, err := prepare()
		if err != nil {
			if n := tc.pinned[name]; n <= 1 {
				delete(tc.pinned, name)
			} else {
				tc.pinned[name] = n - 1
			}
			tc.mu.Unlock()
			return nil, false, err
		}
		runCtx, cancel := context.WithCancel(context.Background())
		call = &transcodeCall{done: make(chan struct{}), waiters: 1, cancel: cancel}
		if tc.inflight == nil {
			tc.inflight = map[string]*transcodeCall{}
		}
		tc.inflight[key] = call
		go tc.run(runCtx, key, final, call, encode, release)
	}
	tc.mu.Unlock()
	defer tc.unpin(name)

	select {
	case <-call.done:
		if call.err != nil {
			return nil, false, call.err
		}
		if tc.onWaiterDone != nil {
			tc.onWaiterDone(key)
		}
		f, err := tc.openCached(name)
		return f, errors.Is(err, fs.ErrNotExist), err
	case <-ctx.Done():
		tc.mu.Lock()
		call.waiters--
		if call.waiters == 0 {
			// Detach before canceling so a new caller starts a fresh encode
			// rather than joining one that is stopping.
			if tc.inflight[key] == call {
				delete(tc.inflight, key)
			}
			call.cancel()
		}
		tc.mu.Unlock()
		return nil, false, ctx.Err()
	}
}

func (tc *transcodeCache) run(ctx context.Context, key, final string, call *transcodeCall, encode func(context.Context, string) error, release func()) {
	if release != nil {
		defer release()
	}
	err := tc.build(ctx, key, final, encode)
	tc.mu.Lock()
	if tc.inflight[key] == call {
		delete(tc.inflight, key)
	}
	call.err = err
	close(call.done)
	call.cancel()
	tc.mu.Unlock()
}

// createTemp creates a temp output file and marks it active under evictMu so
// neither sweepTmp nor evict can remove a live encode's file.
func (tc *transcodeCache) createTemp() (string, string, error) {
	tc.evictMu.Lock()
	defer tc.evictMu.Unlock()

	if err := os.MkdirAll(tc.dir, 0o755); err != nil {
		return "", "", err
	}
	tmp, err := os.CreateTemp(tc.dir, transcodeTmpPrefix+"*.mp3")
	if err != nil {
		return "", "", err
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	base := filepath.Base(tmpPath)
	tc.mu.Lock()
	if tc.activeTmp == nil {
		tc.activeTmp = map[string]struct{}{}
	}
	tc.activeTmp[base] = struct{}{}
	tc.mu.Unlock()
	return tmpPath, base, nil
}

func (tc *transcodeCache) releaseTemp(base string) {
	tc.mu.Lock()
	delete(tc.activeTmp, base)
	tc.mu.Unlock()
}

func (tc *transcodeCache) isTempActive(base string) bool {
	tc.mu.Lock()
	_, ok := tc.activeTmp[base]
	tc.mu.Unlock()
	return ok
}

func (tc *transcodeCache) build(ctx context.Context, key, final string, encode func(context.Context, string) error) error {
	tmpPath, base, err := tc.createTemp()
	if err != nil {
		return err
	}
	defer tc.releaseTemp(base)

	if err := encode(ctx, tmpPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	f, st, err := openNoFollowUnder(tc.dir, base)
	if err != nil || !ownedBySelf(st) || st.Size() == 0 {
		if f != nil {
			_ = f.Close()
		}
		_ = os.Remove(tmpPath)
		return errTranscodeFailed
	}
	now := tc.clock()
	_ = touchFile(f, now)
	_ = f.Close()
	if err := os.Rename(tmpPath, final); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	_, _ = tc.evict(key+".mp3", now, false)
	return nil
}

type cachedTranscode struct {
	name    string
	size    int64
	modTime time.Time
}

// evict removes expired entries and trims the cache down to maxBytes, oldest
// first, keeping keepName. When removeOldTmp is true it also removes stale
// temp files left behind by interrupted encodes.
func (tc *transcodeCache) evict(keepName string, now time.Time, removeOldTmp bool) (int, error) {
	tc.evictMu.Lock()
	defer tc.evictMu.Unlock()

	entries, err := os.ReadDir(tc.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	removed := 0
	var kept []cachedTranscode
	var total int64
	for _, e := range entries {
		name := e.Name()
		if !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || !ownedBySelf(info) {
			continue
		}
		if strings.HasPrefix(name, transcodeTmpPrefix) {
			if removeOldTmp && !tc.isTempActive(name) && now.Sub(info.ModTime()) >= transcodeTmpKeep {
				if os.Remove(filepath.Join(tc.dir, name)) == nil {
					removed++
				}
			}
			continue
		}
		if !transcodeFileName.MatchString(name) {
			continue
		}
		if name != keepName && !tc.isPinned(name) && tc.keep > 0 && now.Sub(info.ModTime()) >= tc.keep {
			if os.Remove(filepath.Join(tc.dir, name)) == nil {
				removed++
			}
			continue
		}
		kept = append(kept, cachedTranscode{name: name, size: info.Size(), modTime: info.ModTime()})
		total += info.Size()
	}
	if tc.maxBytes <= 0 || total <= tc.maxBytes {
		return removed, nil
	}
	slices.SortFunc(kept, func(a, b cachedTranscode) int {
		if c := a.modTime.Compare(b.modTime); c != 0 {
			return c
		}
		return strings.Compare(a.name, b.name)
	})
	for _, item := range kept {
		if total <= tc.maxBytes {
			break
		}
		if item.name == keepName || tc.isPinned(item.name) {
			continue
		}
		if os.Remove(filepath.Join(tc.dir, item.name)) == nil {
			total -= item.size
			removed++
		}
	}
	return removed, nil
}

// sweepTmp removes every inactive temp file left behind by a crash before start.
func (tc *transcodeCache) sweepTmp() (int, error) {
	tc.evictMu.Lock()
	defer tc.evictMu.Unlock()

	entries, err := os.ReadDir(tc.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, e := range entries {
		name := e.Name()
		if !e.Type().IsRegular() || !strings.HasPrefix(name, transcodeTmpPrefix) || tc.isTempActive(name) {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || !ownedBySelf(info) {
			continue
		}
		if os.Remove(filepath.Join(tc.dir, name)) == nil {
			removed++
		}
	}
	return removed, nil
}

// sweep trims expired and over-budget cached transcodes during retention.
func (tc *transcodeCache) sweep(now time.Time) (int, error) {
	return tc.evict("", now, true)
}

// limitedBuffer keeps up to max bytes so a noisy stderr cannot grow unbounded.
type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	rem := b.max - b.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			_, _ = b.buf.Write(p[:rem])
		} else {
			_, _ = b.buf.Write(p)
		}
	}
	return len(p), nil
}

// isTranscodeOutputErr reports whether ffmpeg's stderr indicates a server-side
// failure opening or writing dst rather than unreadable source audio.
func isTranscodeOutputErr(stderr, dst string) bool {
	low := strings.ToLower(stderr)
	for _, needle := range []string{"no space left on device", "read-only file system", "disk quota exceeded"} {
		if strings.Contains(low, needle) {
			return true
		}
	}
	dstLow := strings.ToLower(dst)
	if dstLow != "" && strings.Contains(low, dstLow) {
		for _, needle := range []string{"permission denied", "input/output error", "no such file or directory", "cannot allocate memory"} {
			if strings.Contains(low, needle) {
				return true
			}
		}
	}
	return false
}

// encodeMP3 transcodes the already-opened source file src to a seekable 256 kbps
// MP3 at dst. Passing src through ExtraFiles keeps ffmpeg bound to the validated
// descriptor even if the path is swapped on disk, while writing to a regular file
// lets ffmpeg emit a Xing header for accurate range seeking.
func (m *Module) encodeMP3(ctx context.Context, rel string, src *os.File, dst string) error {
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return err
	}
	// "file:" keeps a path that starts with a dash or holds a colon from
	// reading as an option or a protocol.
	cmd := exec.CommandContext(ctx, m.FFmpeg, "-nostdin", "-y", "-v", "error", "-i", "file:/dev/fd/3",
		"-map", "0:a:0", "-vn", "-map_metadata", "-1", "-c:a", "libmp3lame", "-b:a", "256k", "-f", "mp3", "file:"+dst)
	cmd.ExtraFiles = []*os.File{src}
	stderr := &limitedBuffer{max: transcodeStderrMax}
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		raw := strings.TrimSpace(stderr.buf.String())
		detail, _, _ := strings.Cut(raw, "\n")
		if m.log != nil {
			m.log.Warn("library: transcode", "path", rel, "error", err, "stderr", detail)
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			if isTranscodeOutputErr(raw, dst) {
				return fmt.Errorf("transcode output failed: %w", err)
			}
			return errTranscodeFailed
		}
		return err
	}
	return nil
}
