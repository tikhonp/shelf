package library

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tikhonp/shelf/internal/platform/testwait"
)

func TestTranscodeCacheHitAndInvalidation(t *testing.T) {
	tc := newTranscodeCache(t.TempDir())
	mod := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	var calls atomic.Int32
	encode := func(body []byte) func(context.Context, string) error {
		return func(_ context.Context, dst string) error {
			calls.Add(1)
			return os.WriteFile(dst, body, 0o600)
		}
	}

	k1 := transcodeKey("a/01.m4a", 1000, mod)
	f, err := tc.open(bg, k1, encode([]byte("mp3-v1")))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(f)
	_ = f.Close()
	if string(got) != "mp3-v1" || calls.Load() != 1 {
		t.Fatalf("first open: %q calls=%d", got, calls.Load())
	}

	// Same key hits disk cache without re-encoding.
	f, err = tc.open(bg, k1, encode([]byte("unexpected")))
	if err != nil {
		t.Fatal(err)
	}
	got, _ = io.ReadAll(f)
	_ = f.Close()
	if string(got) != "mp3-v1" || calls.Load() != 1 {
		t.Fatalf("cache hit: %q calls=%d", got, calls.Load())
	}

	// Different size or modTime produces a distinct key and encodes again.
	kSize := transcodeKey("a/01.m4a", 1001, mod)
	kTime := transcodeKey("a/01.m4a", 1000, mod.Add(time.Nanosecond))
	if kSize == k1 || kTime == k1 || kSize == kTime {
		t.Fatalf("keys collided: %s %s %s", k1, kSize, kTime)
	}
	f, err = tc.open(bg, kTime, encode([]byte("mp3-v2")))
	if err != nil {
		t.Fatal(err)
	}
	got, _ = io.ReadAll(f)
	_ = f.Close()
	if string(got) != "mp3-v2" || calls.Load() != 2 {
		t.Fatalf("after modTime change: %q calls=%d", got, calls.Load())
	}
}

func waitForWaiters(t *testing.T, tc *transcodeCache, key string, want int) {
	t.Helper()
	deadline := testwait.Deadline(2 * time.Second)
	for time.Now().Before(deadline) {
		tc.mu.Lock()
		c := tc.inflight[key]
		w := 0
		if c != nil {
			w = c.waiters
		}
		tc.mu.Unlock()
		if w == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("inflight[%s].waiters did not reach %d", key, want)
}

func TestTranscodeCacheSingleflightAndCancel(t *testing.T) {
	tc := newTranscodeCache(t.TempDir())
	mod := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	t.Run("encode ErrNotExist is returned without retry", func(t *testing.T) {
		k := transcodeKey("a/missing-bin.m4a", 7, mod)
		want := fmt.Errorf("missing binary: %w", fs.ErrNotExist)
		var calls atomic.Int32
		f, err := tc.open(bg, k, func(context.Context, string) error {
			calls.Add(1)
			return want
		})
		if f != nil {
			_ = f.Close()
		}
		if !errors.Is(err, want) {
			t.Fatalf("err = %v, want %v", err, want)
		}
		if calls.Load() != 1 {
			t.Fatalf("encode ran %d times, want 1", calls.Load())
		}
	})

	t.Run("canceled context skips encode", func(t *testing.T) {
		k := transcodeKey("a/precanceled.m4a", 5, mod)
		var calls atomic.Int32
		ctx, cancel := context.WithCancel(bg)
		cancel()
		f, err := tc.open(ctx, k, func(_ context.Context, dst string) error {
			calls.Add(1)
			return os.WriteFile(dst, []byte("should-not-run"), 0o600)
		})
		if f != nil {
			_ = f.Close()
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("encode ran %d times on canceled context", calls.Load())
		}
	})

	t.Run("shared encode survives one canceled waiter", func(t *testing.T) {
		k := transcodeKey("a/shared.m4a", 10, mod)
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		encode := func(ctx context.Context, dst string) error {
			calls.Add(1)
			close(started)
			select {
			case <-release:
				return os.WriteFile(dst, []byte("shared-mp3"), 0o600)
			case <-ctx.Done():
				return ctx.Err()
			}
		}

		ctx1, cancel1 := context.WithCancel(bg)
		defer cancel1()
		var wg sync.WaitGroup
		var err1, err2 error
		var b2 []byte

		wg.Add(1)
		go func() {
			defer wg.Done()
			f, err := tc.open(ctx1, k, encode)
			err1 = err
			if f != nil {
				_ = f.Close()
			}
		}()
		<-started

		wg.Add(1)
		go func() {
			defer wg.Done()
			f, err := tc.open(bg, k, encode)
			err2 = err
			if f != nil {
				b2, _ = io.ReadAll(f)
				_ = f.Close()
			}
		}()

		waitForWaiters(t, tc, k, 2)
		cancel1()
		waitForWaiters(t, tc, k, 1)
		close(release)
		wg.Wait()

		if !errors.Is(err1, context.Canceled) {
			t.Errorf("canceled waiter err = %v, want context.Canceled", err1)
		}
		if err2 != nil || string(b2) != "shared-mp3" {
			t.Errorf("surviving waiter: err=%v body=%q", err2, b2)
		}
		if calls.Load() != 1 {
			t.Errorf("encode calls = %d, want 1", calls.Load())
		}
	})

	t.Run("canceling all waiters stops encode and cleans up temp", func(t *testing.T) {
		k := transcodeKey("a/cancel.m4a", 20, mod)
		started := make(chan struct{})
		canceled := make(chan struct{})
		var calls atomic.Int32
		encode := func(ctx context.Context, dst string) error {
			n := calls.Add(1)
			if n == 1 {
				close(started)
				<-ctx.Done()
				close(canceled)
				return ctx.Err()
			}
			return os.WriteFile(dst, []byte("fresh-mp3"), 0o600)
		}

		ctx, cancel := context.WithCancel(bg)
		errCh := make(chan error, 1)
		go func() {
			f, err := tc.open(ctx, k, encode)
			if f != nil {
				_ = f.Close()
			}
			errCh <- err
		}()
		<-started
		tc.mu.Lock()
		firstCall := tc.inflight[k]
		tc.mu.Unlock()
		if firstCall == nil {
			t.Fatal("expected in-flight call")
		}
		cancel()
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("open err = %v, want context.Canceled", err)
		}
		select {
		case <-canceled:
		case <-time.After(testwait.For(2 * time.Second)):
			t.Fatal("encode context was not canceled when last waiter left")
		}
		select {
		case <-firstCall.done:
		case <-time.After(testwait.For(2 * time.Second)):
			t.Fatal("canceled encode did not finish cleanup")
		}

		// A fresh request right after succeeds and leaves no temp files.
		f, err := tc.open(bg, k, encode)
		if err != nil {
			t.Fatalf("fresh open: %v", err)
		}
		got, _ := io.ReadAll(f)
		_ = f.Close()
		if string(got) != "fresh-mp3" || calls.Load() != 2 {
			t.Fatalf("fresh open: %q calls=%d", got, calls.Load())
		}
		entries, err := os.ReadDir(tc.dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if bytes.HasPrefix([]byte(e.Name()), []byte(transcodeTmpPrefix)) {
				t.Errorf("leftover temp file: %s", e.Name())
			}
		}
	})

	t.Run("sweepTmp skips active encode temp file", func(t *testing.T) {
		dir := t.TempDir()
		live := newTranscodeCache(dir)
		k := transcodeKey("a/active.m4a", 30, mod)
		orphan := filepath.Join(dir, transcodeTmpPrefix+"orphan.mp3")
		if err := os.WriteFile(orphan, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}

		started := make(chan string, 1)
		release := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			f, err := live.open(bg, k, func(_ context.Context, dst string) error {
				started <- dst
				<-release
				return os.WriteFile(dst, []byte("live-mp3"), 0o600)
			})
			if f != nil {
				_ = f.Close()
			}
			done <- err
		}()

		activePath := <-started
		n, err := live.sweepTmp()
		if err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Errorf("sweepTmp removed = %d, want 1 (orphan only)", n)
		}
		if _, err := os.Stat(orphan); !os.IsNotExist(err) {
			t.Error("orphan temp file stayed after sweepTmp")
		}
		if _, err := os.Stat(activePath); err != nil {
			t.Errorf("sweepTmp removed active temp file: %v", err)
		}

		close(release)
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("live encode failed after sweepTmp: %v", err)
			}
		case <-time.After(testwait.For(2 * time.Second)):
			t.Fatal("live encode did not finish")
		}
	})
}

func TestTranscodeCacheEvictionAndSweep(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	tc := newTranscodeCache(dir)
	tc.maxBytes = 100
	tc.keep = 24 * time.Hour
	tc.now = func() time.Time { return now }

	write := func(key string, n int) {
		t.Helper()
		f, err := tc.open(bg, key, func(_ context.Context, dst string) error {
			return os.WriteFile(dst, bytes.Repeat([]byte("a"), n), 0o600)
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
	}
	exists := func(key string) bool {
		_, err := os.Stat(tc.path(key))
		return err == nil
	}

	k1 := transcodeKey("t1.m4a", 1, now)
	k2 := transcodeKey("t2.m4a", 2, now)
	k3 := transcodeKey("t3.m4a", 3, now)
	kHuge := transcodeKey("huge.m4a", 4, now)

	write(k1, 40)
	now = now.Add(time.Minute)
	write(k2, 40)
	// Touch k1 so k2 becomes the oldest entry.
	now = now.Add(time.Minute)
	f, err := tc.open(bg, k1, func(context.Context, string) error {
		t.Fatal("expected cache hit for k1")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	// Adding k3 (40 bytes) brings total to 120 > 100 and evicts k2 (oldest), keeping k1 and k3.
	now = now.Add(time.Minute)
	write(k3, 40)
	if !exists(k1) || exists(k2) || !exists(k3) {
		t.Fatalf("after LRU evict: k1=%v k2=%v k3=%v, want true/false/true", exists(k1), exists(k2), exists(k3))
	}

	// An entry larger than maxBytes evicts all others but keeps itself.
	now = now.Add(time.Minute)
	write(kHuge, 150)
	if exists(k1) || exists(k3) || !exists(kHuge) {
		t.Fatalf("after huge entry: k1=%v k3=%v kHuge=%v, want false/false/true", exists(k1), exists(k3), exists(kHuge))
	}

	// Retention sweep removes entries past keep and stale temp files, keeping young temp files.
	staleTmp := filepath.Join(dir, transcodeTmpPrefix+"stale.mp3")
	freshTmp := filepath.Join(dir, transcodeTmpPrefix+"fresh.mp3")
	if err := os.WriteFile(staleTmp, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(freshTmp, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := now.Add(-2 * time.Hour)
	_ = os.Chtimes(staleTmp, oldTime, oldTime)
	_ = os.Chtimes(freshTmp, now, now)

	now = now.Add(25 * time.Hour)
	_ = os.Chtimes(freshTmp, now, now)
	removed, err := tc.sweep(now)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 2 {
		t.Errorf("sweep removed = %d, want 2 (kHuge + staleTmp)", removed)
	}
	if exists(kHuge) {
		t.Error("expired kHuge stayed after sweep")
	}
	if _, err := os.Stat(staleTmp); !os.IsNotExist(err) {
		t.Error("stale temp file stayed after sweep")
	}
	if _, err := os.Stat(freshTmp); err != nil {
		t.Error("fresh temp file was removed by sweep")
	}

	// Startup sweepTmp removes every leftover temp file but keeps cached MP3s.
	write(k1, 40)
	n, err := tc.sweepTmp()
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("sweepTmp removed = %d, want 1", n)
	}
	if _, err := os.Stat(freshTmp); !os.IsNotExist(err) {
		t.Error("freshTmp stayed after sweepTmp")
	}
	if !exists(k1) {
		t.Error("sweepTmp removed cached MP3")
	}
}
