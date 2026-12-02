package library

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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
	transcodeFileName  = regexp.MustCompile(`^[0-9a-f]{64}\.mp3$`)
	errTranscodeFailed = errors.New("ffmpeg can't read this file")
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

	mu        sync.Mutex
	inflight  map[string]*transcodeCall
	activeTmp map[string]struct{}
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
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	final := tc.path(key)
	var lastErr error
	for range 2 {
		if f, err := tc.openCached(final); err == nil {
			return f, nil
		}
		f, evicted, err := tc.waitOrBuild(ctx, key, final, encode)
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

func (tc *transcodeCache) openCached(final string) (*os.File, error) {
	f, err := os.Open(final)
	if err != nil {
		return nil, err
	}
	now := tc.clock()
	_ = os.Chtimes(final, now, now)
	return f, nil
}

// waitOrBuild joins or starts the encode for key and opens the result. evicted
// is true only when the encode succeeded and another request's eviction
// unlinked final before this caller could open it.
func (tc *transcodeCache) waitOrBuild(ctx context.Context, key, final string, encode func(context.Context, string) error) (*os.File, bool, error) {
	tc.mu.Lock()
	if err := ctx.Err(); err != nil {
		tc.mu.Unlock()
		return nil, false, err
	}
	if f, err := tc.openCached(final); err == nil {
		tc.mu.Unlock()
		return f, false, nil
	}
	call := tc.inflight[key]
	if call != nil {
		call.waiters++
	} else {
		runCtx, cancel := context.WithCancel(context.Background())
		call = &transcodeCall{done: make(chan struct{}), waiters: 1, cancel: cancel}
		if tc.inflight == nil {
			tc.inflight = map[string]*transcodeCall{}
		}
		tc.inflight[key] = call
		go tc.run(runCtx, key, final, call, encode)
	}
	tc.mu.Unlock()

	select {
	case <-call.done:
		if call.err != nil {
			return nil, false, call.err
		}
		f, err := tc.openCached(final)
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

func (tc *transcodeCache) run(ctx context.Context, key, final string, call *transcodeCall, encode func(context.Context, string) error) {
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
	st, err := os.Stat(tmpPath)
	if err != nil || st.Size() == 0 {
		_ = os.Remove(tmpPath)
		return errTranscodeFailed
	}
	now := tc.clock()
	_ = os.Chtimes(tmpPath, now, now)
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
		if err != nil {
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
		if name != keepName && tc.keep > 0 && now.Sub(info.ModTime()) >= tc.keep {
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
		if item.name == keepName {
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
		if e.Type().IsRegular() && strings.HasPrefix(name, transcodeTmpPrefix) && !tc.isTempActive(name) {
			if os.Remove(filepath.Join(tc.dir, name)) == nil {
				removed++
			}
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

// encodeMP3 transcodes src to a seekable 256 kbps MP3 at dst. Writing to a
// regular file lets ffmpeg write the Xing header so browsers know the duration
// and can seek accurately with byte ranges.
func (m *Module) encodeMP3(ctx context.Context, src, dst string) error {
	// "file:" keeps a path that starts with a dash or holds a colon from
	// reading as an option or a protocol.
	cmd := exec.CommandContext(ctx, m.FFmpeg, "-nostdin", "-y", "-v", "error", "-i", "file:"+src,
		"-map", "0:a:0", "-vn", "-map_metadata", "-1", "-c:a", "libmp3lame", "-b:a", "256k", "-f", "mp3", "file:"+dst)
	stderr := &limitedBuffer{max: transcodeStderrMax}
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		detail, _, _ := strings.Cut(strings.TrimSpace(stderr.buf.String()), "\n")
		if m.log != nil {
			m.log.Warn("library: transcode", "path", src, "error", err, "stderr", detail)
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return errTranscodeFailed
		}
		return err
	}
	return nil
}
