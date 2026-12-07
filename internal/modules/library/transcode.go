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
	"strings"
	"time"
)

const (
	transcodeProfile         = "mp3-256k"
	transcodeMaxBytes  int64 = 256 << 20
	transcodeKeep            = 24 * time.Hour
	transcodeTmpKeep         = time.Hour
	transcodeTmpPrefix       = ".transcode-"
	transcodeStderrMax       = 4 << 10
)

var (
	transcodeFileName    = regexp.MustCompile(`^[0-9a-f]{64}\.mp3$`)
	errTranscodeFailed   = errors.New("ffmpeg can't read this file")
	errInvalidCacheEntry = errors.New("transcode cache entry is not a regular file owned by shelf")
)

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

type transcodeCache struct {
	diskPool
	onWaiterDone func(key string)
	inflight     map[string]*transcodeCall
}

func newTranscodeCache(dir string) *transcodeCache {
	return &transcodeCache{
		diskPool: diskPool{
			dir: dir, maxBytes: transcodeMaxBytes, keep: transcodeKeep, tmpKeep: transcodeTmpKeep,
			tmpPrefix: transcodeTmpPrefix, filePat: transcodeFileName, now: time.Now,
			activeTmp: map[string]struct{}{}, pinned: map[string]int{},
		},
		inflight: map[string]*transcodeCall{},
	}
}

func (tc *transcodeCache) path(key string) string { return filepath.Join(tc.dir, key+".mp3") }

func (tc *transcodeCache) open(ctx context.Context, key string, encode func(context.Context, string) error) (*os.File, error) {
	return tc.openPrepared(ctx, key, func() (func(context.Context, string) error, func(), error) { return encode, nil, nil })
}

func (tc *transcodeCache) openPrepared(ctx context.Context, key string, prepare func() (func(context.Context, string) error, func(), error)) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name, final := key+".mp3", tc.path(key)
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
		if !evicted || ctx.Err() != nil {
			return nil, err
		}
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
			tc.unpinLocked(name)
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

func (tc *transcodeCache) build(ctx context.Context, key, final string, encode func(context.Context, string) error) error {
	tmp, tmpPath, base, err := tc.createTemp(".mp3")
	if err != nil {
		return err
	}
	_ = tmp.Close()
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

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if rem := b.max - b.buf.Len(); rem > 0 {
		_, _ = b.buf.Write(p[:min(len(p), rem)])
	}
	return len(p), nil
}

func isTranscodeOutputErr(stderr, dst string) bool {
	low := strings.ToLower(stderr)
	for _, needle := range []string{"no space left on device", "read-only file system", "disk quota exceeded"} {
		if strings.Contains(low, needle) {
			return true
		}
	}
	if dstLow := strings.ToLower(dst); dstLow != "" && strings.Contains(low, dstLow) {
		for _, needle := range []string{"permission denied", "input/output error", "no such file or directory", "cannot allocate memory"} {
			if strings.Contains(low, needle) {
				return true
			}
		}
	}
	return false
}

func (m *Module) encodeMP3(ctx context.Context, rel string, src *os.File, dst string) error {
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return err
	}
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
