package library

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/platform/testwait"
	"github.com/tikhonp/shelf/internal/platform/web"
)

func (r *rig) doHeaders(method, target string, headers map[string]string) *httptest.ResponseRecorder {
	e := echo.New()
	e.HTTPErrorHandler = web.ErrorHandler
	r.m.Routes(e.Group("/api"))
	req := httptest.NewRequest(method, target, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

func TestCoverThumbnailsETagAndVersioning(t *testing.T) {
	r := newRig(t)
	r.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
	big := jpegOf(t, 300, 200)
	r.write("folk/Blue/cover.jpg", big)
	r.walk()

	list := r.albums("")
	if len(list.Albums) != 1 {
		t.Fatalf("albums = %d", len(list.Albums))
	}
	al := list.Albums[0]
	if al.CoverV == "" {
		t.Fatal("cover_v was not indexed")
	}

	// While the cover file is inside the racily-clean ctime window, responses
	// use content-addressed ETags and private, no-cache instead of immutable.
	young := r.doHeaders(http.MethodGet, "/api/library/albums/"+itoa(al.ID)+"/cover?size=100&v="+al.CoverV, nil)
	if young.Code != http.StatusOK || young.Header().Get("Cache-Control") != "private, no-cache" {
		t.Fatalf("young thumb: code=%d cc=%q", young.Code, young.Header().Get("Cache-Control"))
	}
	if young.Header().Get("ETag") == "" {
		t.Fatal("young thumb missing content ETag")
	}

	// Advance clock past the racily-clean window so stat-based immutable caching activates.
	future := time.Now().Add(5 * time.Second)
	r.m.thumbs.now = func() time.Time { return future }

	// Raw cover keeps exact bytes, sends ETag and private, no-cache without ?v=.
	raw := r.doHeaders(http.MethodGet, "/api/library/albums/"+itoa(al.ID)+"/cover", nil)
	if raw.Code != http.StatusOK || !bytes.Equal(raw.Body.Bytes(), big) {
		t.Fatalf("raw: code=%d len=%d", raw.Code, raw.Body.Len())
	}
	if raw.Header().Get("Cache-Control") != "private, no-cache" {
		t.Errorf("raw Cache-Control = %q", raw.Header().Get("Cache-Control"))
	}
	rawETag := raw.Header().Get("ETag")
	if rawETag == "" {
		t.Fatal("raw missing ETag")
	}
	if notMod := r.doHeaders(http.MethodGet, "/api/library/albums/"+itoa(al.ID)+"/cover", map[string]string{"If-None-Match": rawETag}); notMod.Code != http.StatusNotModified || notMod.Body.Len() != 0 {
		t.Fatalf("raw 304: code=%d len=%d", notMod.Code, notMod.Body.Len())
	}

	// A sized request with matching ?v= returns a resized JPEG, a distinct ETag, and an immutable cache header.
	thumbURL := "/api/library/albums/" + itoa(al.ID) + "/cover?size=100&v=" + al.CoverV
	th := r.doHeaders(http.MethodGet, thumbURL, nil)
	if th.Code != http.StatusOK {
		t.Fatalf("thumb: code=%d %s", th.Code, th.Body)
	}
	if th.Header().Get("Cache-Control") != "private, max-age=31536000, immutable" {
		t.Errorf("versioned thumb Cache-Control = %q", th.Header().Get("Cache-Control"))
	}
	if th.Header().Get("Content-Type") != "image/jpeg" {
		t.Errorf("thumb MIME = %q", th.Header().Get("Content-Type"))
	}
	if w, h := size(t, th.Body.Bytes()); w != 128 || h != 85 {
		t.Errorf("thumb dims = %dx%d, want 128x85", w, h)
	}
	if th.Header().Get("ETag") == rawETag {
		t.Error("thumb ETag collided with raw ETag")
	}
	if notMod := r.doHeaders(http.MethodGet, thumbURL, map[string]string{"If-None-Match": th.Header().Get("ETag")}); notMod.Code != http.StatusNotModified {
		t.Fatalf("thumb 304: code=%d", notMod.Code)
	}

	// Stale ?v= must not get immutable cache control.
	stale := r.doHeaders(http.MethodGet, "/api/library/albums/"+itoa(al.ID)+"/cover?size=128&v=stale", nil)
	if stale.Code != http.StatusOK || stale.Header().Get("Cache-Control") != "private, no-cache" {
		t.Errorf("stale v: code=%d cc=%q", stale.Code, stale.Header().Get("Cache-Control"))
	}

	// Invalid ?size= returns 400.
	if bad := r.doHeaders(http.MethodGet, "/api/library/albums/"+itoa(al.ID)+"/cover?size=0", nil); bad.Code != http.StatusBadRequest {
		t.Errorf("size=0: %d", bad.Code)
	}
	if bad := r.doHeaders(http.MethodGet, "/api/library/albums/"+itoa(al.ID)+"/cover?size=abc", nil); bad.Code != http.StatusBadRequest {
		t.Errorf("size=abc: %d", bad.Code)
	}

	// Changing the cover on disk changes cover_v and invalidates stale ?v=.
	newer := jpegOf(t, 300, 300)
	r.write("folk/Blue/cover.jpg", newer)
	r.walk()
	al2 := r.albums("").Albums[0]
	if al2.CoverV == "" || al2.CoverV == al.CoverV {
		t.Fatalf("cover_v did not change: old=%q new=%q", al.CoverV, al2.CoverV)
	}
	after := r.doHeaders(http.MethodGet, "/api/library/albums/"+itoa(al.ID)+"/cover?size=128&v="+al.CoverV, nil)
	if after.Code != http.StatusOK || after.Header().Get("Cache-Control") != "private, no-cache" {
		t.Errorf("after replace with old v: code=%d cc=%q", after.Code, after.Header().Get("Cache-Control"))
	}
	if w, h := size(t, after.Body.Bytes()); w != 128 || h != 128 {
		t.Errorf("after replace dims = %dx%d, want 128x128", w, h)
	}
}

func TestStoredCoverThumbnailsAndAlphaPreservation(t *testing.T) {
	r := newRig(t)
	// Transparent PNG stays PNG when downscaled.
	img := image.NewNRGBA(image.Rect(0, 0, 300, 300))
	for y := range 300 {
		for x := range 300 {
			a := uint8(255)
			if x < 60 {
				a = 0
			}
			img.SetNRGBA(x, y, color.NRGBA{R: 200, G: 100, B: 50, A: a})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	info := r.upload(buf.Bytes())

	rec := r.doHeaders(http.MethodGet, "/api/library/covers/"+info.ID+"?size=200", nil)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("alpha thumb: code=%d ct=%q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if w, h := size(t, rec.Body.Bytes()); w != 256 || h != 256 {
		t.Errorf("alpha thumb dims = %dx%d, want 256x256", w, h)
	}
	if rec.Header().Get("Cache-Control") != "private, max-age=31536000, immutable" {
		t.Errorf("stored thumb Cache-Control = %q", rec.Header().Get("Cache-Control"))
	}
	notMod := r.doHeaders(http.MethodGet, "/api/library/covers/"+info.ID+"?size=200", map[string]string{"If-None-Match": rec.Header().Get("ETag")})
	if notMod.Code != http.StatusNotModified {
		t.Fatalf("stored thumb 304: code=%d", notMod.Code)
	}
}

func TestThumbCacheCoalescesAndEvicts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	tc := newThumbCache(dir)
	tc.now = func() time.Time { return now }
	tc.maxBytes = 10 << 10 // 10 KiB cap to exercise eviction

	big := jpegOf(t, 300, 300)
	var loads atomic.Int32
	gate := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			_, err := tc.get(context.Background(), "same", 128, func() ([]byte, error) {
				loads.Add(1)
				<-gate
				return big, nil
			}, "")
			if err != nil {
				t.Errorf("get: %v", err)
			}
		})
	}
	time.Sleep(20 * time.Millisecond)
	close(gate)
	wg.Wait()
	if loads.Load() != 1 {
		t.Fatalf("coalesced loads = %d, want 1", loads.Load())
	}

	// Add several entries advancing clock so oldest are evicted under maxBytes.
	for i := range 6 {
		now = now.Add(time.Minute)
		if _, err := tc.get(context.Background(), "k-"+itoa(int64(i)), 256, func() ([]byte, error) {
			return big, nil
		}, ""); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, e := range entries {
		info, _ := e.Info()
		total += info.Size()
	}
	if total > tc.maxBytes {
		t.Errorf("disk cache size %d exceeds cap %d", total, tc.maxBytes)
	}

	// An oversized entry exceeding maxBytes must not be written to disk or evict others.
	beforeCount := len(entries)
	tc.writeDisk(thumbKey("oversized", 256), thumbBlob{data: bytes.Repeat([]byte("a"), int(tc.maxBytes)+1), mime: "image/jpeg"})
	afterEntries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(afterEntries) != beforeCount {
		t.Errorf("oversized write changed disk cache entries from %d to %d", beforeCount, len(afterEntries))
	}

	// Concurrent writes and sweeps must not lose byte accounting or leave disk usage over cap.
	var cwWg sync.WaitGroup
	payload := bytes.Repeat([]byte("b"), 4<<10)
	for i := range 24 {
		i := i
		cwWg.Go(func() {
			tc.writeDisk(thumbKey("conc-"+itoa(int64(i)), 256), thumbBlob{data: payload, mime: "image/jpeg"})
		})
		if i%3 == 0 {
			cwWg.Go(func() {
				_, _ = tc.sweep(now)
			})
		}
	}
	cwWg.Wait()
	concEntries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var concTotal int64
	for _, e := range concEntries {
		if thumbFileName.MatchString(e.Name()) {
			info, _ := e.Info()
			concTotal += info.Size()
		}
	}
	tc.mu.Lock()
	gotApprox := tc.approxBytes
	tc.mu.Unlock()
	if concTotal > tc.maxBytes {
		t.Errorf("concurrent disk cache size %d exceeds cap %d", concTotal, tc.maxBytes)
	}
	if gotApprox < concTotal {
		t.Errorf("approxBytes %d undercounted disk total %d", gotApprox, concTotal)
	}

	// An expired thumbnail that fails os.Remove must remain counted in approxBytes.
	if os.Geteuid() > 0 {
		roDir := t.TempDir()
		roTC := newThumbCache(roDir)
		roTC.keep = time.Hour
		roTC.now = func() time.Time { return now }
		expired := filepath.Join(roDir, thumbKey("stuck-expired", 128)+".jpg")
		stuckData := bytes.Repeat([]byte("x"), 2048)
		if err := os.WriteFile(expired, stuckData, 0o644); err != nil {
			t.Fatal(err)
		}
		oldTime := now.Add(-2 * time.Hour)
		if err := os.Chtimes(expired, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(roDir, 0o555); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(roDir, 0o755) }()
		removed, err := roTC.sweep(now)
		if err != nil {
			t.Fatalf("sweep read-only dir: %v", err)
		}
		if removed != 0 {
			t.Errorf("removed = %d, want 0", removed)
		}
		roTC.mu.Lock()
		roApprox := roTC.approxBytes
		roTC.mu.Unlock()
		if roApprox != int64(len(stuckData)) {
			t.Errorf("approxBytes = %d, want %d after failed expired removal", roApprox, len(stuckData))
		}
	}

	// Leftover temp files are cleaned by sweepTmp, while unrelated .thumb- files stay.
	leftover := filepath.Join(dir, thumbTmpPrefix+"crash.jpg")
	unrelated := filepath.Join(dir, thumbTmpPrefix+"keep.txt")
	if err := os.WriteFile(leftover, []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unrelated, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if n, err := tc.sweepTmp(); err != nil || n != 1 {
		t.Fatalf("sweepTmp = %d, %v", n, err)
	}
	if _, err := os.Stat(leftover); !os.IsNotExist(err) {
		t.Error("temp file remained after sweepTmp")
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Error("unrelated .thumb- file was deleted by sweepTmp")
	}

	// Symlinks placed inside the thumbnail directory must never be served.
	secret := filepath.Join(t.TempDir(), "secret.jpg")
	if err := os.WriteFile(secret, big, 0o644); err != nil {
		t.Fatal(err)
	}
	symKey := thumbKey("symlink-test", 128)
	if err := os.Symlink(secret, filepath.Join(dir, symKey+".jpg")); err != nil {
		t.Fatal(err)
	}
	if _, ok := tc.readDisk(symKey); ok {
		t.Fatal("readDisk followed symlink outside thumb dir")
	}
}

func TestThumbCacheLeaderCancelDoesNotFailWaiter(t *testing.T) {
	t.Parallel()
	tc := newThumbCache(t.TempDir())
	big := jpegOf(t, 200, 200)
	started := make(chan struct{})
	release := make(chan struct{})
	var loads atomic.Int32

	c1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()

	err1 := make(chan error, 1)
	go func() {
		_, err := tc.get(c1, "shared-key", 128, func() ([]byte, error) {
			if loads.Add(1) == 1 {
				close(started)
				<-release
			}
			return big, nil
		}, "")
		err1 <- err
	}()

	<-started
	err2 := make(chan error, 1)
	go func() {
		_, err := tc.get(context.Background(), "shared-key", 128, func() ([]byte, error) {
			loads.Add(1)
			return big, nil
		}, "")
		err2 <- err
	}()
	time.Sleep(20 * time.Millisecond)

	// Cancel leader while waiter is still waiting on the same key.
	cancel1()
	if err := <-err1; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader err = %v, want context.Canceled", err)
	}
	close(release)
	if err := <-err2; err != nil {
		t.Fatalf("live waiter failed after leader canceled: %v", err)
	}
}

func TestJudgeHashCancelDoesNotPoisonCache(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	if r.m.FFmpeg == "" {
		t.Skip("ffmpeg not configured")
	}
	if _, err := exec.LookPath(r.m.FFmpeg); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	img := jpegOf(t, 64, 64)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.m.judge(canceled, img); err == nil {
		t.Fatal("expected error on canceled context")
	}
	if err := r.m.judge(context.Background(), img); err != nil {
		t.Fatalf("healthy image poisoned after canceled judge: %v", err)
	}
}

func TestThumbCacheSweepTmpInitializesApproxBytes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	big := jpegOf(t, 200, 200)
	tc1 := newThumbCache(dir)
	if _, err := tc1.get(context.Background(), "persisted", 128, func() ([]byte, error) { return big, nil }, ""); err != nil {
		t.Fatal(err)
	}
	// Simulate restart with a fresh thumbCache pointed at the populated dir.
	tc2 := newThumbCache(dir)
	if _, err := tc2.sweepTmp(); err != nil {
		t.Fatal(err)
	}
	tc2.mu.Lock()
	got := tc2.approxBytes
	tc2.mu.Unlock()
	if got <= 0 {
		t.Fatalf("approxBytes after startup sweepTmp = %d, want > 0", got)
	}
}

func TestStoredGIFThumbnailIfNoneMatchWildcardUsesFallbackHeaders(t *testing.T) {
	r := newRig(t)
	var buf bytes.Buffer
	img := image.NewPaletted(image.Rect(0, 0, 16, 16), color.Palette{color.Black, color.White})
	if err := gif.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	id, err := r.m.covers.put(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	rec := r.doHeaders(http.MethodGet, "/api/library/covers/"+id+"?size=128", map[string]string{"If-None-Match": "*"})
	if rec.Code != http.StatusNotModified {
		t.Fatalf("gif wildcard 304: code=%d", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, no-cache" {
		t.Errorf("gif fallback Cache-Control = %q, want private, no-cache", cc)
	}
	if etag := rec.Header().Get("ETag"); etag != "" {
		t.Errorf("gif fallback should not emit thumbnail ETag, got %q", etag)
	}
}

func TestAlbumCoverServesEmbeddedArt(t *testing.T) {
	r := newRig(t)
	r.startJobs()
	r.album("Embedded", map[string][]string{"RELEASEDATE": {"1971"}, "DATE": {"1971"}})
	r.walk()
	id := r.albumID("Embedded")
	pic := jpegOf(t, 120, 120)
	up := r.upload(pic)
	d := r.open(id)
	r.saved(id, saveBody{Tracks: everyTrack(d), Cover: &coverEdit{Upload: up.ID, EveryTrack: true}})
	// Remove folder cover so albumCover falls back to embedded front cover.
	_ = os.Remove(filepath.Join(r.root, d.Folder, "cover.jpg"))
	r.walk()
	al := r.albums("").Albums[0]
	if al.CoverV != "" {
		t.Fatalf("embedded-only album should not set folder cover_v, got %q", al.CoverV)
	}
	rec := r.doHeaders(http.MethodGet, "/api/library/albums/"+itoa(id)+"/cover?size=128", nil)
	if rec.Code != http.StatusOK || len(rec.Body.Bytes()) == 0 {
		t.Fatalf("embedded cover = %d len=%d", rec.Code, rec.Body.Len())
	}
	if rec.Header().Get("Cache-Control") != "private, no-cache" {
		t.Errorf("embedded cover Cache-Control = %q", rec.Header().Get("Cache-Control"))
	}
	if etag := rec.Header().Get("ETag"); etag == "" {
		t.Error("embedded cover missing ETag")
	} else if notMod := r.doHeaders(http.MethodGet, "/api/library/albums/"+itoa(id)+"/cover?size=128", map[string]string{"If-None-Match": etag}); notMod.Code != http.StatusNotModified {
		t.Fatalf("embedded cover 304 = %d", notMod.Code)
	}
}

func TestCountsCacheGenerationPreventsStalePublish(t *testing.T) {
	r := newRig(t)
	r.album("Blue", map[string][]string{"RELEASEDATE": {"1971"}, "DATE": {"1971"}})
	r.walk()

	first, err := r.m.store.counts(context.Background())
	if err != nil || first.Albums != 1 {
		t.Fatalf("first counts = %+v, %v", first, err)
	}
	r.m.store.invalidateCounts()
	// Simulate an in-flight read whose captured gen is stale when publishing.
	r.m.store.countsCache.mu.Lock()
	oldGen := r.m.store.countsCache.gen
	r.m.store.countsCache.gen = oldGen + 1
	r.m.store.countsCache.ok = false
	r.m.store.countsCache.mu.Unlock()

	r.album("Hejira", map[string][]string{"RELEASEDATE": {"1976"}, "DATE": {"1976"}})
	r.walk()
	second, err := r.m.store.counts(context.Background())
	if err != nil || second.Albums != 2 {
		t.Fatalf("second counts = %+v, %v", second, err)
	}
}

func TestAlbumCoverIfNoneMatchWildcardWithoutFrontCover(t *testing.T) {
	r := newRig(t)
	r.album("NoCover", map[string][]string{"RELEASEDATE": {"1971"}, "DATE": {"1971"}})
	r.walk()
	id := r.albumID("NoCover")
	rec := r.doHeaders(http.MethodGet, "/api/library/albums/"+itoa(id)+"/cover", map[string]string{"If-None-Match": "*"})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("If-None-Match: * on coverless album = %d, want 404", rec.Code)
	}

	// A stable zero-byte cover.jpg must also return 404 on If-None-Match: *, not 304.
	d := r.open(id)
	r.write(d.Folder+"/cover.jpg", nil)
	r.walk()
	future := time.Now().Add(5 * time.Second)
	r.m.thumbs.now = func() time.Time { return future }
	emptyRec := r.doHeaders(http.MethodGet, "/api/library/albums/"+itoa(id)+"/cover", map[string]string{"If-None-Match": "*"})
	if emptyRec.Code != http.StatusNotFound {
		t.Fatalf("If-None-Match: * on zero-byte cover.jpg = %d, want 404", emptyRec.Code)
	}
}

func TestFFmpegFallbackPreservesWebPAlpha(t *testing.T) {
	t.Parallel()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	// Spec-compliant 400x301 lossless VP8L WebP with constant RGBA=(20,180,90,128).
	webpBytes, err := base64.StdEncoding.DecodeString("UklGRhoAAABXRUJQVlA4TA0AAAAvjwFLEChtKapVwAIAAA==")
	if err != nil {
		t.Fatal(err)
	}

	out, mime, cacheable := renderThumb(context.Background(), webpBytes, 128, ffmpeg)
	if !cacheable || mime != "image/png" {
		t.Fatalf("webp alpha thumb: cacheable=%v mime=%q, want true image/png", cacheable, mime)
	}
	dec, err := png.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("decode thumb png: %v", err)
	}
	if b := dec.Bounds(); b.Dx() != 128 || b.Dy() != 96 {
		t.Errorf("webp thumb dims = %dx%d, want 128x96", b.Dx(), b.Dy())
	}
	if !imageHasAlpha(dec) {
		t.Error("webp thumb lost alpha transparency")
	}
}

func TestFFmpegFallbackPreservesAVIFAlpha(t *testing.T) {
	t.Parallel()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	// 400x301 transparent AVIF with separate alpha auxiliary stream.
	avifBytes, err := base64.StdEncoding.DecodeString(
		"AAAAGGZ0eXBhdmlmAAAAAGF2aWZtaWYxAAAB4W1ldGEAAAAAAAAAIWhkbHIAAAAAAAAAAHBpY3QAAAAAAAAAAAAAAAAAAAAAJGRpbmYAAAAcZHJlZgAAAAAAAAABAAAADHVybCAAAAABAAAADnBpdG0AAAAAAAEAAAA4aWluZgAAAAAAAgAAABVpbmZlAgAAAAABAABhdjAxAAAAABVpbmZlAgAAAQACAABhdjAxAAAAABppcmVmAAAAAAAAAA5hdXhsAAIAAQABAAABBGlwcnAAAADZaXBjbwAAABNjb2xybmNseAACAAIABoAAAAAMY2xsaQDLAEAAAAAUaXNwZQAAAAAAAAGQAAABLgAAAChjbGFwAAABkAAAAAEAAAEtAAAAAQAAAAAAAAAB/8AAAACAAAAAAAAJaXJvdAAAAAAQcGl4aQAAAAADCAgIAAAADnBpeGkAAAAAAQgAAAA3YXV4QwAAAAB1cm46bXBlZzpoZXZjOjIwMTU6YXV4aWQ6MQAAAAAMAAAACE4BpQQAAf5AAAAADGF2MUOBAAwAAAAADGF2MUOBABwAAAAAI2lwbWEAAAAAAAAAAgABB4ECAwaJhIUAAgYDB4iKhIUAAAAsaWxvYwAAAABEAAACAAEAAAABAAACCQAAAIYAAgAAAAEAAAKPAAAAZAAAAAFtZGF0AAAAAAAAAPoSAAoOAAAABEY+Wn/8CBAQNCAychABhIACCCCItFVcCkKoRkgTK7BX/ZswlfPkzo2E2yTOPtaqYl9GtBoxY060mepQBjDgJ9ePf+AkS2aqNX81J38KRGpUR8YfkKNOveOZA8ZkZWkFp6Q2pkSRP+RMNbvF0NSRYlMhgVEIIbjfjIJSEB0dqBIACgoAAAAERj5af/wVMlQQAYOACCIAwi8KSRv337TkkpwL4Z3chp1xWMsk+rFC1ajlvgSBJITg+/mmnGOaq27WYykYbg6xfuQwmxvR3RdiOVCiHlrhc2RfXLSu2INglSWYVRo=",
	)
	if err != nil {
		t.Fatal(err)
	}
	if !isAlphaAVIF(avifBytes) {
		t.Fatal("fixture was not detected as alpha-bearing AVIF")
	}
	out, mime, cacheable := renderThumb(context.Background(), avifBytes, 128, ffmpeg)
	if !cacheable {
		// Older FFmpeg builds that drop AVIF auxiliary alpha must fall back
		// uncached to the original AVIF instead of caching an opaque JPEG.
		if mime != "image/avif" || !bytes.Equal(out, avifBytes) {
			t.Fatalf("alpha-stripped fallback: mime=%q len=%d, want image/avif original", mime, len(out))
		}
		return
	}
	if mime != "image/png" {
		t.Fatalf("avif alpha thumb: mime=%q, want image/png", mime)
	}
	dec, err := png.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("decode avif thumb png: %v", err)
	}
	if b := dec.Bounds(); b.Dx() != 128 || b.Dy() != 96 {
		t.Errorf("avif thumb dims = %dx%d, want 128x96", b.Dx(), b.Dy())
	}
	if !imageHasAlpha(dec) {
		t.Error("avif thumb lost alpha transparency")
	}
}

func TestShrinkPreservesTransparentEdgeColorWithoutFringe(t *testing.T) {
	t.Parallel()
	// Opaque red beside fully transparent blue must average to red at ~half
	// opacity without picking up blue fringe from the invisible pixel.
	src := image.NewNRGBA(image.Rect(0, 0, 2, 1))
	src.SetNRGBA(0, 0, color.NRGBA{R: 255, G: 0, B: 0, A: 255})
	src.SetNRGBA(1, 0, color.NRGBA{R: 0, G: 0, B: 255, A: 0})
	dst, hasAlpha := shrinkFast(src, 1, 1)
	if !hasAlpha {
		t.Fatal("expected hasAlpha=true")
	}
	got := dst.NRGBAAt(0, 0)
	if got.R != 255 || got.G != 0 || got.B != 0 || got.A < 127 || got.A > 128 {
		t.Fatalf("mixed-opacity edge pixel = %+v, want R=255 G=0 B=0 A=127..128", got)
	}
	// Grayscale thumbnails truncate the average (0+255)/2 == 127 to preserve ETags.
	gray := image.NewGray(image.Rect(0, 0, 2, 1))
	gray.SetGray(0, 0, color.Gray{Y: 0})
	gray.SetGray(1, 0, color.Gray{Y: 255})
	gdst, gAlpha := shrinkFast(gray, 1, 1)
	if gAlpha || gdst.NRGBAAt(0, 0) != (color.NRGBA{R: 127, G: 127, B: 127, A: 255}) {
		t.Fatalf("gray pixel = %+v hasAlpha=%v, want 127 opaque", gdst.NRGBAAt(0, 0), gAlpha)
	}
}

func TestGIFInsetFrameFallsBackUncached(t *testing.T) {
	t.Parallel()
	// Logical canvas is 400x400, while the first frame is inset at (100,100)-(200,200).
	pal := color.Palette{color.Black, color.White}
	frame := image.NewPaletted(image.Rect(100, 100, 200, 200), pal)
	var buf bytes.Buffer
	err := gif.EncodeAll(&buf, &gif.GIF{
		Image: []*image.Paletted{frame},
		Delay: []int{0},
		Config: image.Config{
			ColorModel: pal,
			Width:      400,
			Height:     400,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	out, mime, cacheable := renderThumb(context.Background(), raw, 128, "")
	if cacheable || mime != "image/gif" || !bytes.Equal(out, raw) {
		t.Fatalf("inset gif: cacheable=%v mime=%q same=%v, want false image/gif original", cacheable, mime, bytes.Equal(out, raw))
	}
}

func TestJPEGThumbnailAppliesEXIFOrientation(t *testing.T) {
	t.Parallel()
	// Create a 400x200 landscape image with a bright red top-left quadrant and
	// blue elsewhere, then inject an EXIF Orientation=6 (90 deg CW) APP1 segment.
	src := image.NewNRGBA(image.Rect(0, 0, 400, 200))
	for y := range 200 {
		for x := range 400 {
			c := color.NRGBA{R: 20, G: 40, B: 220, A: 255}
			if x < 100 && y < 100 {
				c = color.NRGBA{R: 230, G: 20, B: 20, A: 255}
			}
			src.SetNRGBA(x, y, c)
		}
	}
	var jpg bytes.Buffer
	if err := jpeg.Encode(&jpg, src, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	raw := jpg.Bytes()
	// Minimal big-endian EXIF APP1 segment with IFD0 Orientation=6.
	exifPayload := []byte{
		'E', 'x', 'i', 'f', 0, 0,
		'M', 'M', 0, 42, 0, 0, 0, 8,
		0, 1,
		0x01, 0x12, 0x00, 0x03, 0x00, 0x00, 0x00, 0x01, 0x00, 0x06, 0x00, 0x00,
		0, 0, 0, 0,
	}
	segLen := len(exifPayload) + 2
	var withEXIF bytes.Buffer
	withEXIF.Write(raw[:2]) // SOI
	withEXIF.Write([]byte{0xff, 0xe1, byte(segLen >> 8), byte(segLen)})
	withEXIF.Write(exifPayload)
	withEXIF.Write(raw[2:])

	out, mime, cacheable := renderThumb(context.Background(), withEXIF.Bytes(), 128, "")
	if !cacheable || mime != "image/jpeg" {
		t.Fatalf("exif thumb: cacheable=%v mime=%q", cacheable, mime)
	}
	dec, err := jpeg.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("decode exif thumb: %v", err)
	}
	// 400x200 rotated 90 deg CW -> 64x128 portrait.
	if b := dec.Bounds(); b.Dx() != 64 || b.Dy() != 128 {
		t.Fatalf("exif thumb dims = %dx%d, want 64x128", b.Dx(), b.Dy())
	}
	// Original top-left red quadrant moves to top-right after 90 deg CW rotation.
	trR, _, trB, _ := dec.At(56, 8).RGBA()
	tlR, _, tlB, _ := dec.At(8, 8).RGBA()
	if trR <= trB {
		t.Errorf("expected top-right pixel to be red after rotation, got R=%d B=%d", trR, trB)
	}
	if tlB <= tlR {
		t.Errorf("expected top-left pixel to be blue after rotation, got R=%d B=%d", tlR, tlB)
	}
}

func TestTranscodeCache(t *testing.T) {
	t.Parallel()
	mod := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	t.Run("hit and invalidation", func(t *testing.T) {
		t.Parallel()
		tc := newTranscodeCache(t.TempDir())
		var calls atomic.Int32
		encode := func(body []byte) func(context.Context, string) error {
			return func(_ context.Context, dst string) error { calls.Add(1); return os.WriteFile(dst, body, 0o600) }
		}
		k1 := transcodeKey("a/01.m4a", 1000, mod)
		readOpen := func(k string, body []byte) string {
			f, err := tc.open(bg, k, encode(body))
			if err != nil {
				t.Fatal(err)
			}
			got, _ := io.ReadAll(f)
			_ = f.Close()
			return string(got)
		}
		if readOpen(k1, []byte("mp3-v1")) != "mp3-v1" || calls.Load() != 1 || readOpen(k1, []byte("unexpected")) != "mp3-v1" || calls.Load() != 1 {
			t.Fatalf("cache hit failed: calls=%d", calls.Load())
		}
		kSize, kTime := transcodeKey("a/01.m4a", 1001, mod), transcodeKey("a/01.m4a", 1000, mod.Add(time.Nanosecond))
		if kSize == k1 || kTime == k1 || kSize == kTime || readOpen(kTime, []byte("mp3-v2")) != "mp3-v2" || calls.Load() != 2 {
			t.Fatalf("invalidation failed: calls=%d", calls.Load())
		}
	})

	t.Run("singleflight, cancel, sweep active", func(t *testing.T) {
		t.Parallel()
		tc := newTranscodeCache(t.TempDir())
		waitWaiters := func(k string, want int) {
			deadline := testwait.Deadline(2 * time.Second)
			for time.Now().Before(deadline) {
				tc.mu.Lock()
				c := tc.inflight[k]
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
			t.Fatalf("waiters did not reach %d", want)
		}

		// ErrNotExist returned without retry.
		wantErr := fmt.Errorf("missing binary: %w", fs.ErrNotExist)
		var calls atomic.Int32
		if f, err := tc.open(bg, transcodeKey("a/missing.m4a", 7, mod), func(context.Context, string) error { calls.Add(1); return wantErr }); f != nil || !errors.Is(err, wantErr) || calls.Load() != 1 {
			t.Fatalf("ErrNotExist: %v calls=%d", err, calls.Load())
		}
		// Pre-canceled context skips encode.
		ctxC, cancelC := context.WithCancel(bg)
		cancelC()
		if f, err := tc.open(ctxC, transcodeKey("a/pre.m4a", 5, mod), func(context.Context, string) error { calls.Add(1); return nil }); f != nil || !errors.Is(err, context.Canceled) || calls.Load() != 1 {
			t.Fatalf("pre-canceled: %v calls=%d", err, calls.Load())
		}

		// Shared encode survives one canceled waiter.
		kShared := transcodeKey("a/shared.m4a", 10, mod)
		started, release := make(chan struct{}), make(chan struct{})
		var sharedCalls atomic.Int32
		encShared := func(ctx context.Context, dst string) error {
			sharedCalls.Add(1)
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
		wg.Go(func() {
			f, err := tc.open(ctx1, kShared, encShared)
			err1 = err
			if f != nil {
				_ = f.Close()
			}
		})
		<-started
		wg.Go(func() {
			f, err := tc.open(bg, kShared, encShared)
			err2 = err
			if f != nil {
				b2, _ = io.ReadAll(f)
				_ = f.Close()
			}
		})
		waitWaiters(kShared, 2)
		cancel1()
		waitWaiters(kShared, 1)
		close(release)
		wg.Wait()
		if !errors.Is(err1, context.Canceled) || err2 != nil || string(b2) != "shared-mp3" || sharedCalls.Load() != 1 {
			t.Fatalf("shared: err1=%v err2=%v b2=%q calls=%d", err1, err2, b2, sharedCalls.Load())
		}

		// Canceling all waiters stops encode and cleans temp.
		kAll := transcodeKey("a/cancel.m4a", 20, mod)
		st2, can2 := make(chan struct{}), make(chan struct{})
		var allCalls atomic.Int32
		encAll := func(ctx context.Context, dst string) error {
			if allCalls.Add(1) == 1 {
				close(st2)
				<-ctx.Done()
				close(can2)
				return ctx.Err()
			}
			return os.WriteFile(dst, []byte("fresh-mp3"), 0o600)
		}
		ctx2, cancel2 := context.WithCancel(bg)
		errCh := make(chan error, 1)
		go func() {
			f, err := tc.open(ctx2, kAll, encAll)
			if f != nil {
				_ = f.Close()
			}
			errCh <- err
		}()
		<-st2
		tc.mu.Lock()
		firstCall := tc.inflight[kAll]
		tc.mu.Unlock()
		cancel2()
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v", err)
		}
		<-can2
		<-firstCall.done
		f, err := tc.open(bg, kAll, encAll)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(f)
		_ = f.Close()
		if string(got) != "fresh-mp3" || allCalls.Load() != 2 {
			t.Fatalf("fresh: %q calls=%d", got, allCalls.Load())
		}
		for _, e := range mustReadDir(t, tc.dir) {
			if bytes.HasPrefix([]byte(e.Name()), []byte(transcodeTmpPrefix)) {
				t.Errorf("leftover temp: %s", e.Name())
			}
		}

		// sweepTmp skips active encode temp.
		dir := t.TempDir()
		live := newTranscodeCache(dir)
		orphan := filepath.Join(dir, transcodeTmpPrefix+"orphan.mp3")
		_ = os.WriteFile(orphan, []byte("old"), 0o600)
		st3, rel3, done3 := make(chan string, 1), make(chan struct{}), make(chan error, 1)
		go func() {
			f, err := live.open(bg, transcodeKey("a/active.m4a", 30, mod), func(_ context.Context, dst string) error {
				st3 <- dst
				<-rel3
				return os.WriteFile(dst, []byte("live-mp3"), 0o600)
			})
			if f != nil {
				_ = f.Close()
			}
			done3 <- err
		}()
		activePath := <-st3
		if n, err := live.sweepTmp(); err != nil || n != 1 {
			t.Fatalf("sweepTmp: %d %v", n, err)
		}
		if _, err := os.Stat(orphan); !os.IsNotExist(err) {
			t.Error("orphan stayed")
		}
		if _, err := os.Stat(activePath); err != nil {
			t.Errorf("active temp removed: %v", err)
		}
		close(rel3)
		if err := <-done3; err != nil {
			t.Fatalf("live encode: %v", err)
		}
	})

	t.Run("eviction, sweep, symlinks, pinning, error classification", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		tc := newTranscodeCache(dir)
		tc.maxBytes, tc.keep, tc.now = 100, 24*time.Hour, func() time.Time { return now }
		write := func(key string, n int) {
			f, err := tc.open(bg, key, func(_ context.Context, dst string) error {
				return os.WriteFile(dst, bytes.Repeat([]byte("a"), n), 0o600)
			})
			if err != nil {
				t.Fatal(err)
			}
			_ = f.Close()
		}
		ex := func(key string) bool { _, err := os.Stat(tc.path(key)); return err == nil }
		k1, k2, k3, kHuge := transcodeKey("t1.m4a", 1, now), transcodeKey("t2.m4a", 2, now), transcodeKey("t3.m4a", 3, now), transcodeKey("huge.m4a", 4, now)
		write(k1, 40)
		now = now.Add(time.Minute)
		write(k2, 40)
		now = now.Add(time.Minute)
		f, err := tc.open(bg, k1, func(context.Context, string) error { return errors.New("expected hit") })
		if err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
		now = now.Add(time.Minute)
		write(k3, 40)
		if !ex(k1) || ex(k2) || !ex(k3) {
			t.Fatalf("LRU evict: %v %v %v", ex(k1), ex(k2), ex(k3))
		}
		now = now.Add(time.Minute)
		write(kHuge, 150)
		if ex(k1) || ex(k3) || !ex(kHuge) {
			t.Fatalf("huge entry: %v %v %v", ex(k1), ex(k3), ex(kHuge))
		}
		staleTmp, freshTmp := filepath.Join(dir, transcodeTmpPrefix+"stale.mp3"), filepath.Join(dir, transcodeTmpPrefix+"fresh.mp3")
		_ = os.WriteFile(staleTmp, []byte("x"), 0o600)
		_ = os.WriteFile(freshTmp, []byte("x"), 0o600)
		_ = os.Chtimes(staleTmp, now.Add(-2*time.Hour), now.Add(-2*time.Hour))
		now = now.Add(25 * time.Hour)
		_ = os.Chtimes(freshTmp, now, now)
		if removed, err := tc.sweep(now); err != nil || removed != 2 || ex(kHuge) {
			t.Fatalf("sweep: %d %v", removed, err)
		}
		write(k1, 40)
		if n, err := tc.sweepTmp(); err != nil || n != 1 || !ex(k1) {
			t.Fatalf("sweepTmp: %d %v", n, err)
		}

		// Symlinks refused and untouched.
		symDir, outside := t.TempDir(), t.TempDir()
		oldTime := now.Add(-48 * time.Hour)
		target := filepath.Join(outside, "secret.txt")
		_ = os.WriteFile(target, []byte("outside-data"), 0o600)
		_ = os.Chtimes(target, oldTime, oldTime)
		stc := newTranscodeCache(symDir)
		stc.now = func() time.Time { return now }
		ks := transcodeKey("a/sym.m4a", 12, now)
		_ = os.Symlink(target, stc.path(ks))
		symTmp := filepath.Join(symDir, transcodeTmpPrefix+"symlink.mp3")
		_ = os.Symlink(target, symTmp)
		var symCalls atomic.Int32
		if f, err := stc.open(bg, ks, func(context.Context, string) error { symCalls.Add(1); return nil }); f != nil || !errors.Is(err, errInvalidCacheEntry) || symCalls.Load() != 0 {
			t.Fatalf("symlink open: %v calls=%d", err, symCalls.Load())
		}
		if st, _ := os.Stat(target); !st.ModTime().Equal(oldTime) {
			t.Fatal("symlink target modified")
		}
		if n, err := stc.sweepTmp(); err != nil || n != 0 {
			t.Fatalf("sweepTmp symlink: %d %v", n, err)
		}
		if n, err := stc.sweep(now); err != nil || n != 0 {
			t.Fatalf("sweep symlink: %d %v", n, err)
		}
		if _, err := os.Lstat(symTmp); err != nil {
			t.Fatal("symlink temp removed")
		}

		// Pinning completed entry for waiters.
		pinDir := t.TempDir()
		ptc := newTranscodeCache(pinDir)
		ptc.maxBytes, ptc.keep, ptc.now = 100, 24*time.Hour, func() time.Time { return now }
		pk1, pk2 := transcodeKey("a/one.m4a", 70, now), transcodeKey("a/two.m4a", 70, now)
		k1Ready, releaseK1 := make(chan struct{}), make(chan struct{})
		ptc.onWaiterDone = func(key string) {
			if key == pk1 {
				close(k1Ready)
				<-releaseK1
			}
		}
		var c1, c2 atomic.Int32
		done1 := make(chan error, 1)
		go func() {
			f, err := ptc.open(bg, pk1, func(_ context.Context, dst string) error {
				c1.Add(1)
				return os.WriteFile(dst, bytes.Repeat([]byte("1"), 70), 0o600)
			})
			if err != nil {
				done1 <- err
				return
			}
			got, rerr := io.ReadAll(f)
			_ = f.Close()
			if rerr != nil || len(got) != 70 {
				done1 <- fmt.Errorf("len=%d err=%v", len(got), rerr)
				return
			}
			done1 <- nil
		}()
		<-k1Ready
		f2, err := ptc.open(bg, pk2, func(_ context.Context, dst string) error {
			c2.Add(1)
			return os.WriteFile(dst, bytes.Repeat([]byte("2"), 70), 0o600)
		})
		if err != nil {
			close(releaseK1)
			t.Fatal(err)
		}
		_ = f2.Close()
		close(releaseK1)
		if err := <-done1; err != nil || c1.Load() != 1 || c2.Load() != 1 {
			t.Fatalf("pin waiter: err=%v c1=%d c2=%d", err, c1.Load(), c2.Load())
		}
		if n, err := ptc.sweep(now.Add(time.Minute)); err != nil || n != 1 {
			t.Fatalf("sweep after unpin: %d %v", n, err)
		}

		// Error classification.
		dst := "/data/library/transcodes/.transcode-123.mp3"
		if !isTranscodeOutputErr("av_interleaved_write_frame(): No space left on device", dst) ||
			!isTranscodeOutputErr("file:"+dst+": Permission denied", dst) ||
			isTranscodeOutputErr("file:/dev/fd/3: Invalid data found when processing input", dst) {
			t.Error("output error classification failed")
		}
	})
}

func mustReadDir(t *testing.T, dir string) []os.DirEntry {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return es
}

// shrinkRef mirrors main's reference area-averaging math for bit-exact checks.
func shrinkRef(src image.Image, w, h int) (*image.NRGBA, bool) {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	if sw <= 0 || sh <= 0 || w <= 0 || h <= 0 {
		return dst, false
	}
	switch img := src.(type) {
	case *image.YCbCr:
		for y := range h {
			y0, y1 := y*sh/h, max((y+1)*sh/h, y*sh/h+1)
			for x := range w {
				x0, x1 := x*sw/w, max((x+1)*sw/w, x*sw/w+1)
				var sySum, cbSum, crSum uint64
				n := uint64((y1 - y0) * (x1 - x0))
				for sy := y0; sy < y1; sy++ {
					for sx := x0; sx < x1; sx++ {
						yi := img.YOffset(b.Min.X+sx, b.Min.Y+sy)
						ci := img.COffset(b.Min.X+sx, b.Min.Y+sy)
						sySum += uint64(img.Y[yi])
						cbSum += uint64(img.Cb[ci])
						crSum += uint64(img.Cr[ci])
					}
				}
				r, g, bl := color.YCbCrToRGB(uint8(sySum/n), uint8(cbSum/n), uint8(crSum/n))
				dst.SetNRGBA(x, y, color.NRGBA{R: r, G: g, B: bl, A: 255})
			}
		}
		return dst, false
	case *image.NRGBA:
		hasAlpha := false
		for y := range h {
			y0, y1 := y*sh/h, max((y+1)*sh/h, y*sh/h+1)
			for x := range w {
				x0, x1 := x*sw/w, max((x+1)*sw/w, x*sw/w+1)
				var r, g, bl, a uint64
				n := uint64((y1 - y0) * (x1 - x0))
				for sy := y0; sy < y1; sy++ {
					row := img.Pix[sy*img.Stride:]
					for sx := x0; sx < x1; sx++ {
						i := sx * 4
						pa := uint64(row[i+3])
						r += uint64(row[i]) * pa
						g += uint64(row[i+1]) * pa
						bl += uint64(row[i+2]) * pa
						a += pa
					}
				}
				outA := uint8((a + n/2) / n)
				if outA != 255 {
					hasAlpha = true
				}
				var outR, outG, outB uint8
				if a > 0 {
					outR, outG, outB = uint8((r+a/2)/a), uint8((g+a/2)/a), uint8((bl+a/2)/a)
				}
				dst.SetNRGBA(x, y, color.NRGBA{R: outR, G: outG, B: outB, A: outA})
			}
		}
		return dst, hasAlpha
	case *image.RGBA:
		hasAlpha := false
		for y := range h {
			y0, y1 := y*sh/h, max((y+1)*sh/h, y*sh/h+1)
			for x := range w {
				x0, x1 := x*sw/w, max((x+1)*sw/w, x*sw/w+1)
				var r, g, bl, a uint64
				n := uint64((y1 - y0) * (x1 - x0))
				for sy := y0; sy < y1; sy++ {
					row := img.Pix[sy*img.Stride:]
					for sx := x0; sx < x1; sx++ {
						i := sx * 4
						r += uint64(row[i])
						g += uint64(row[i+1])
						bl += uint64(row[i+2])
						a += uint64(row[i+3])
					}
				}
				outA := uint8((a + n/2) / n)
				if outA != 255 {
					hasAlpha = true
				}
				var outR, outG, outB uint8
				if a > 0 {
					outR = uint8(min(255, (r*255+a/2)/a))
					outG = uint8(min(255, (g*255+a/2)/a))
					outB = uint8(min(255, (bl*255+a/2)/a))
				}
				dst.SetNRGBA(x, y, color.NRGBA{R: outR, G: outG, B: outB, A: outA})
			}
		}
		return dst, hasAlpha
	case *image.Gray:
		for y := range h {
			y0, y1 := y*sh/h, max((y+1)*sh/h, y*sh/h+1)
			for x := range w {
				x0, x1 := x*sw/w, max((x+1)*sw/w, x*sw/w+1)
				var sum uint64
				n := uint64((y1 - y0) * (x1 - x0))
				for sy := y0; sy < y1; sy++ {
					row := img.Pix[sy*img.Stride:]
					for sx := x0; sx < x1; sx++ {
						sum += uint64(row[sx])
					}
				}
				v := uint8(sum / n)
				dst.SetNRGBA(x, y, color.NRGBA{R: v, G: v, B: v, A: 255})
			}
		}
		return dst, false
	case *image.Paletted:
		hasAlpha := false
		for y := range h {
			y0, y1 := y*sh/h, max((y+1)*sh/h, y*sh/h+1)
			for x := range w {
				x0, x1 := x*sw/w, max((x+1)*sw/w, x*sw/w+1)
				var r, g, bl, a uint64
				n := uint64((y1 - y0) * (x1 - x0))
				for sy := y0; sy < y1; sy++ {
					row := img.Pix[sy*img.Stride:]
					for sx := x0; sx < x1; sx++ {
						nc := color.NRGBAModel.Convert(img.Palette[row[sx]]).(color.NRGBA)
						pa := uint64(nc.A)
						r += uint64(nc.R) * pa
						g += uint64(nc.G) * pa
						bl += uint64(nc.B) * pa
						a += pa
					}
				}
				outA := uint8((a + n/2) / n)
				if outA != 255 {
					hasAlpha = true
				}
				var outR, outG, outB uint8
				if a > 0 {
					outR, outG, outB = uint8((r+a/2)/a), uint8((g+a/2)/a), uint8((bl+a/2)/a)
				}
				dst.SetNRGBA(x, y, color.NRGBA{R: outR, G: outG, B: outB, A: outA})
			}
		}
		return dst, hasAlpha
	default:
		hasAlpha := false
		for y := range h {
			y0, y1 := b.Min.Y+y*sh/h, b.Min.Y+max((y+1)*sh/h, y*sh/h+1)
			for x := range w {
				x0, x1 := b.Min.X+x*sw/w, b.Min.X+max((x+1)*sw/w, x*sw/w+1)
				var r, g, bl, a, n uint64
				for sy := y0; sy < y1; sy++ {
					for sx := x0; sx < x1; sx++ {
						r16, g16, b16, a16 := src.At(sx, sy).RGBA()
						r, g, bl, a, n = r+uint64(r16), g+uint64(g16), bl+uint64(b16), a+uint64(a16), n+1
					}
				}
				outA := uint8(((a + n/2) / n) >> 8)
				if outA != 255 {
					hasAlpha = true
				}
				var outR, outG, outB uint8
				if a > 0 {
					outR = uint8(min(255, (r*255+a/2)/a))
					outG = uint8(min(255, (g*255+a/2)/a))
					outB = uint8(min(255, (bl*255+a/2)/a))
				}
				dst.SetNRGBA(x, y, color.NRGBA{R: outR, G: outG, B: outB, A: outA})
			}
		}
		return dst, hasAlpha
	}
}

func makeBenchYCbCr(w, h int, ratio image.YCbCrSubsampleRatio) *image.YCbCr {
	img := image.NewYCbCr(image.Rect(0, 0, w, h), ratio)
	for i := range img.Y {
		img.Y[i] = uint8((i*37 + i/w*13) & 0xff)
	}
	for i := range img.Cb {
		img.Cb[i] = uint8((i*17 + 64) & 0xff)
		img.Cr[i] = uint8((i*29 + 128) & 0xff)
	}
	return img
}

func makeBenchNRGBA(w, h int, withAlpha bool) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			a := uint8(255)
			if withAlpha && (x+y)%5 == 0 {
				a = uint8((x*7 + y*11) & 0xff)
			}
			i := y*img.Stride + x*4
			img.Pix[i] = uint8((x*3 + y*5) & 0xff)
			img.Pix[i+1] = uint8((x*7 + y*2) & 0xff)
			img.Pix[i+2] = uint8((x*11 + y*13) & 0xff)
			img.Pix[i+3] = a
		}
	}
	return img
}

func makeBenchRGBA(w, h int, withAlpha bool) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			a := uint8(255)
			if withAlpha && (x+y)%5 == 0 {
				a = uint8((x*7 + y*11) & 0xff)
			}
			r := uint8((uint32((x*3+y*5)&0xff) * uint32(a)) / 255)
			g := uint8((uint32((x*7+y*2)&0xff) * uint32(a)) / 255)
			b := uint8((uint32((x*11+y*13)&0xff) * uint32(a)) / 255)
			i := y*img.Stride + x*4
			img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = r, g, b, a
		}
	}
	return img
}

func makeBenchGray(w, h int) *image.Gray {
	img := image.NewGray(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = uint8((i*31 + 7) & 0xff)
	}
	return img
}

func makeBenchPaletted(w, h int, withAlpha bool) *image.Paletted {
	pal := make(color.Palette, 256)
	for i := range pal {
		a := uint8(255)
		if withAlpha && i%7 == 0 {
			a = uint8(i)
		}
		pal[i] = color.NRGBA{R: uint8((i * 5) & 0xff), G: uint8((i * 11) & 0xff), B: uint8((i * 17) & 0xff), A: a}
	}
	img := image.NewPaletted(image.Rect(0, 0, w, h), pal)
	for i := range img.Pix {
		img.Pix[i] = uint8((i*23 + 3) & 0xff)
	}
	return img
}

func TestShrinkFastBitExact(t *testing.T) {
	t.Parallel()
	y420 := makeBenchYCbCr(67, 53, image.YCbCrSubsampleRatio420)
	y422 := makeBenchYCbCr(67, 53, image.YCbCrSubsampleRatio422)
	y444 := makeBenchYCbCr(67, 53, image.YCbCrSubsampleRatio444)
	y440 := makeBenchYCbCr(67, 53, image.YCbCrSubsampleRatio440)
	y410 := makeBenchYCbCr(67, 53, image.YCbCrSubsampleRatio410)
	y411 := makeBenchYCbCr(67, 53, image.YCbCrSubsampleRatio411)
	ySub := y420.SubImage(image.Rect(5, 7, 61, 49))
	// Zero-origin sub-images mirror JPEG decoder outputs (Min=(0,0) with padded strides).
	y420Pad := y420.SubImage(image.Rect(0, 0, 51, 41))
	y422Pad := y422.SubImage(image.Rect(0, 0, 51, 41))
	y444Pad := y444.SubImage(image.Rect(0, 0, 51, 41))

	nrgbaOpaque := makeBenchNRGBA(67, 53, false)
	nrgbaAlpha := makeBenchNRGBA(67, 53, true)
	nrgbaSub := nrgbaAlpha.SubImage(image.Rect(5, 7, 61, 49))
	nrgbaZeroAlpha := image.NewNRGBA(image.Rect(0, 0, 17, 13))

	rgbaOpaque := makeBenchRGBA(67, 53, false)
	rgbaAlpha := makeBenchRGBA(67, 53, true)
	rgbaSub := rgbaAlpha.SubImage(image.Rect(5, 7, 61, 49))
	// Malformed premultiplied RGBA where R,G,B exceed A across every box.
	rgbaMalformed := image.NewRGBA(image.Rect(0, 0, 67, 53))
	for i := 0; i < len(rgbaMalformed.Pix); i += 4 {
		rgbaMalformed.Pix[i] = uint8(180 + (i % 76))
		rgbaMalformed.Pix[i+1] = uint8(150 + ((i * 3) % 106))
		rgbaMalformed.Pix[i+2] = uint8(200 + ((i * 7) % 56))
		rgbaMalformed.Pix[i+3] = uint8(1 + ((i * 5) % 90))
	}

	gray := makeBenchGray(67, 53)
	graySub := gray.SubImage(image.Rect(5, 7, 61, 49))

	palOpaque := makeBenchPaletted(67, 53, false)
	palAlpha := makeBenchPaletted(67, 53, true)
	palSub := palAlpha.SubImage(image.Rect(5, 7, 61, 49))
	palShort := image.NewPaletted(image.Rect(0, 0, 29, 23), color.Palette{
		color.NRGBA{R: 10, G: 20, B: 30, A: 255},
		color.NRGBA{R: 200, G: 100, B: 50, A: 120},
		color.NRGBA{R: 255, G: 255, B: 255, A: 255},
	})
	for i := range palShort.Pix {
		palShort.Pix[i] = uint8(i % len(palShort.Palette))
	}
	palLongEntries := make(color.Palette, 300)
	for i := range palLongEntries {
		palLongEntries[i] = color.NRGBA{R: uint8(i), G: uint8(255 - i), B: uint8((i * 3) & 0xff), A: 255}
	}
	palLong := image.NewPaletted(image.Rect(0, 0, 29, 23), palLongEntries)
	for i := range palLong.Pix {
		palLong.Pix[i] = uint8((i * 19) & 0xff)
	}

	generic := image.NewNRGBA64(image.Rect(3, 4, 40, 35))
	for y := 4; y < 35; y++ {
		for x := 3; x < 40; x++ {
			generic.SetNRGBA64(x, y, color.NRGBA64{
				R: uint16((x * 1300) & 0xffff),
				G: uint16((y * 1700) & 0xffff),
				B: uint16(((x + y) * 900) & 0xffff),
				A: uint16(((x*5 + y*7) * 257) & 0xffff),
			})
		}
	}

	cases := []struct {
		name string
		img  image.Image
	}{
		{"YCbCr420", y420},
		{"YCbCr422", y422},
		{"YCbCr444", y444},
		{"YCbCr440", y440},
		{"YCbCr410", y410},
		{"YCbCr411", y411},
		{"YCbCrSub", ySub},
		{"YCbCr420Pad", y420Pad},
		{"YCbCr422Pad", y422Pad},
		{"YCbCr444Pad", y444Pad},
		{"NRGBAOpaque", nrgbaOpaque},
		{"NRGBAAlpha", nrgbaAlpha},
		{"NRGBASub", nrgbaSub},
		{"NRGBAZeroAlpha", nrgbaZeroAlpha},
		{"RGBAOpaque", rgbaOpaque},
		{"RGBAAlpha", rgbaAlpha},
		{"RGBASub", rgbaSub},
		{"RGBAMalformed", rgbaMalformed},
		{"Gray", gray},
		{"GraySub", graySub},
		{"PalettedOpaque", palOpaque},
		{"PalettedAlpha", palAlpha},
		{"PalettedSub", palSub},
		{"PalettedShort", palShort},
		{"PalettedLong", palLong},
		{"GenericNRGBA64", generic},
	}
	dims := [][2]int{{1, 1}, {2, 3}, {7, 5}, {19, 17}, {32, 32}, {67, 53}, {80, 70}}
	for _, tc := range cases {
		for _, d := range dims {
			got, gotAlpha := shrinkFast(tc.img, d[0], d[1])
			want, wantAlpha := shrinkRef(tc.img, d[0], d[1])
			if gotAlpha != wantAlpha || !bytes.Equal(got.Pix, want.Pix) {
				t.Fatalf("%s -> %dx%d mismatch: hasAlpha=%v want=%v", tc.name, d[0], d[1], gotAlpha, wantAlpha)
			}
		}
	}

	// Pin arithmetic cutoffs with max-channel (255) inputs on both sides of each guard.
	assertSame := func(label string, img image.Image, w, h int) {
		t.Helper()
		got, ga := shrinkFast(img, w, h)
		want, wa := shrinkRef(img, w, h)
		if ga != wa || !bytes.Equal(got.Pix, want.Pix) {
			t.Fatalf("%s -> %dx%d mismatch: got=%v(%v) want=%v(%v)", label, w, h, got.Pix[:min(16, len(got.Pix))], ga, want.Pix[:min(16, len(want.Pix))], wa)
		}
	}
	fillNRGBA := func(w, h int, c color.NRGBA) *image.NRGBA {
		img := image.NewNRGBA(image.Rect(0, 0, w, h))
		for i := 0; i < len(img.Pix); i += 4 {
			img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = c.R, c.G, c.B, c.A
		}
		return img
	}
	fillRGBA := func(w, h int, c color.RGBA) *image.RGBA {
		img := image.NewRGBA(image.Rect(0, 0, w, h))
		for i := 0; i < len(img.Pix); i += 4 {
			img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = c.R, c.G, c.B, c.A
		}
		return img
	}
	// SWAR guard boundary: dy*((q+2)>>1) == 255 (29x17) and 256 (30x16).
	assertSame("SWAR_255_NRGBA", fillNRGBA(29, 17, color.NRGBA{255, 254, 253, 255}), 1, 1)
	assertSame("SWAR_256_NRGBA", fillNRGBA(30, 16, color.NRGBA{255, 254, 253, 255}), 1, 1)
	assertSame("SWAR_255_RGBA", fillRGBA(29, 17, color.RGBA{255, 254, 253, 255}), 1, 1)
	assertSame("SWAR_256_RGBA", fillRGBA(30, 16, color.RGBA{255, 254, 253, 255}), 1, 1)

	// Inside SWAR (20x20 -> 1x1, dy*((q+2)>>1)=220 <= 255) with a == 65535 and a > 65535.
	swarAlphaExact := fillNRGBA(20, 20, color.NRGBA{200, 150, 100, 0})
	for i := range 257 {
		swarAlphaExact.Pix[i*4+3] = 255 // 257 * 255 = 65535
	}
	assertSame("SWAR_a65535_NRGBA", swarAlphaExact, 1, 1)
	swarAlphaOver := fillNRGBA(20, 20, color.NRGBA{200, 150, 100, 200}) // a = 80000 > 65535
	assertSame("SWAR_a80000_NRGBA", swarAlphaOver, 1, 1)
	swarRGBAOver := fillRGBA(20, 20, color.RGBA{250, 180, 100, 200}) // malformed R > A, a = 80000
	assertSame("SWAR_a80000_RGBA", swarRGBAOver, 1, 1)

	// Opaque palette 21-bit lane boundary (256-entry palette):
	// 63x257 -> 2x1 has q=31, n1=257*32=8224 (box 1 hits exact packed max 8224*255);
	// 65x257 -> 2x1 has q=32, n1=257*33=8481 (slow path).
	maxPalOpaque := make(color.Palette, 256)
	for i := range maxPalOpaque {
		maxPalOpaque[i] = color.RGBA{255, 255, 255, 255}
	}
	assertSame("PalOpaque_n1_8224", image.NewPaletted(image.Rect(0, 0, 63, 257), maxPalOpaque), 2, 1)
	assertSame("PalOpaque_n1_8481", image.NewPaletted(image.Rect(0, 0, 65, 257), maxPalOpaque), 2, 1)

	// Reciprocal & 32-bit alpha-palette lane boundary:
	// 509x257 -> 2x1 has q=254, n1=257*255=65535 (box 1 hits exact max 65535*255^2);
	// 511x257 -> 2x1 has q=255, n1=257*256=65792 (slow path).
	maxPalAlpha := make(color.Palette, 256)
	for i := range maxPalAlpha {
		maxPalAlpha[i] = color.RGBA{255, 255, 255, 255}
	}
	maxPalAlpha[1] = color.RGBA{0, 0, 0, 0} // forces !allOpaque while all pixels use index 0
	assertSame("PalAlpha_n1_65535", image.NewPaletted(image.Rect(0, 0, 509, 257), maxPalAlpha), 2, 1)
	assertSame("PalAlpha_n1_65792", image.NewPaletted(image.Rect(0, 0, 511, 257), maxPalAlpha), 2, 1)

	// Also verify color.RGBA palette entries with non-trivial translucent premultiplied values.
	rgbaPalEntries := make(color.Palette, 256)
	for i := range rgbaPalEntries {
		a := uint8(i)
		r := uint8((uint32((i*5)&0xff) * uint32(a)) / 255)
		g := uint8((uint32((i*11)&0xff) * uint32(a)) / 255)
		b := uint8((uint32((i*17)&0xff) * uint32(a)) / 255)
		rgbaPalEntries[i] = color.RGBA{R: r, G: g, B: b, A: a}
	}
	rgbaPalImg := image.NewPaletted(image.Rect(0, 0, 67, 53), rgbaPalEntries)
	for i := range rgbaPalImg.Pix {
		rgbaPalImg.Pix[i] = uint8((i*23 + 3) & 0xff)
	}
	assertSame("Paletted_RGBAEntries", rgbaPalImg, 19, 17)

	maxGray65535 := image.NewGray(image.Rect(0, 0, 509, 257))
	for i := range maxGray65535.Pix {
		maxGray65535.Pix[i] = 255
	}
	assertSame("Gray_n1_65535", maxGray65535, 2, 1)
	maxGray65792 := image.NewGray(image.Rect(0, 0, 511, 257))
	for i := range maxGray65792.Pix {
		maxGray65792.Pix[i] = 255
	}
	assertSame("Gray_n1_65792", maxGray65792, 2, 1)
	maxY65535 := image.NewYCbCr(image.Rect(0, 0, 509, 257), image.YCbCrSubsampleRatio420)
	for i := range maxY65535.Y {
		maxY65535.Y[i] = 255
	}
	for i := range maxY65535.Cb {
		maxY65535.Cb[i], maxY65535.Cr[i] = 255, 255
	}
	assertSame("YCbCr_n1_65535", maxY65535, 2, 1)
	maxY65792 := image.NewYCbCr(image.Rect(0, 0, 511, 257), image.YCbCrSubsampleRatio420)
	for i := range maxY65792.Y {
		maxY65792.Y[i] = 255
	}
	for i := range maxY65792.Cb {
		maxY65792.Cb[i], maxY65792.Cr[i] = 255, 255
	}
	assertSame("YCbCr_n1_65792", maxY65792, 2, 1)

	// Large box (n > 65535 and > 8224) to test overflow-safe and slow-div paths.
	for _, img := range []image.Image{
		makeBenchYCbCr(300, 300, image.YCbCrSubsampleRatio420),
		makeBenchNRGBA(300, 300, false),
		makeBenchNRGBA(300, 300, true),
		makeBenchRGBA(300, 300, false),
		makeBenchRGBA(300, 300, true),
		makeBenchPaletted(300, 300, false),
		makeBenchPaletted(300, 300, true),
		makeBenchGray(300, 300),
	} {
		assertSame(fmt.Sprintf("large_%T", img), img, 1, 1)
	}

	// Striped NRGBA (opaque -> transparent -> opaque bands) exercises useSWAR toggling.
	striped := makeBenchNRGBA(64, 48, false)
	for y := 16; y < 32; y++ {
		for x := range 64 {
			striped.Pix[y*striped.Stride+x*4+3] = uint8((x * 13) & 0xff)
		}
	}
	if got, ga := shrinkFast(striped, 16, 12); !ga {
		t.Fatalf("striped NRGBA hasAlpha = %v, want true", ga)
	} else if want, wa := shrinkRef(striped, 16, 12); ga != wa || !bytes.Equal(got.Pix, want.Pix) {
		t.Fatal("striped NRGBA mismatch")
	}

	// Wide outputs (w > shrinkTileW) exercise multi-tile row processing (downscale & upscale).
	for _, img := range []image.Image{
		makeBenchYCbCr(1050, 4, image.YCbCrSubsampleRatio420),
		makeBenchYCbCr(1050, 4, image.YCbCrSubsampleRatio422),
		makeBenchYCbCr(1050, 4, image.YCbCrSubsampleRatio444),
		makeBenchNRGBA(1050, 4, true),
		makeBenchRGBA(1050, 4, true),
		makeBenchGray(1050, 4),
		makeBenchPaletted(1050, 4, false),
		makeBenchPaletted(1050, 4, true),
	} {
		assertSame(fmt.Sprintf("wide_down_%T", img), img, 1030, 2)
		assertSame(fmt.Sprintf("wide_up_%T", img), img, 1100, 6)
	}

	// Out-of-range and empty palette indices panic identically to the reference.
	for _, tc := range []struct {
		name string
		pal  color.Palette
		idx  uint8
	}{
		{"empty_palette", color.Palette{}, 0},
		{"short_opaque_oob", color.Palette{color.NRGBA{10, 20, 30, 255}}, 1},
		{"short_alpha_oob", color.Palette{color.NRGBA{10, 20, 30, 128}}, 1},
	} {
		img := image.NewPaletted(image.Rect(0, 0, 1, 1), tc.pal)
		img.Pix[0] = tc.idx
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			_, _ = shrinkFast(img, 1, 1)
		}()
		if !panicked {
			t.Fatalf("%s: expected panic on out-of-range palette index", tc.name)
		}
	}

	// Empty bounds return empty image without panicking.
	if got, ga := shrinkFast(image.NewNRGBA(image.Rect(0, 0, 0, 0)), 10, 10); ga || got.Bounds() != image.Rect(0, 0, 10, 10) {
		t.Fatalf("empty src: bounds=%v hasAlpha=%v", got.Bounds(), ga)
	}
	if got, ga := shrinkFast(nrgbaOpaque, 0, 10); ga || got.Bounds() != image.Rect(0, 0, 0, 10) {
		t.Fatalf("zero dst: bounds=%v hasAlpha=%v", got.Bounds(), ga)
	}
}

func TestWriteYCbCrRowMatchesStdlib(t *testing.T) {
	t.Parallel()
	var yAcc, cbAcc, crAcc [256]uint32
	var xs [257]int
	for i := range 257 {
		xs[i] = i
	}
	inv := shrinkRecip(1)
	dst := make([]byte, 256*4)
	for yv := range 256 {
		for i := range 256 {
			yAcc[i] = uint32(yv)
		}
		for cbv := range 256 {
			for crv := range 256 {
				cbAcc[crv] = uint32(cbv)
				crAcc[crv] = uint32(crv)
			}
			writeYCbCrRow(dst, yAcc[:], cbAcc[:], crAcc[:], xs[:], 1, inv, inv)
			for crv := range 256 {
				wr, wg, wb := color.YCbCrToRGB(uint8(yv), uint8(cbv), uint8(crv))
				d := dst[crv*4 : crv*4+4]
				if d[0] != wr || d[1] != wg || d[2] != wb || d[3] != 255 {
					t.Fatalf("YCbCr(%d,%d,%d) = %v, want [%d %d %d 255]", yv, cbv, crv, d, wr, wg, wb)
				}
			}
		}
	}
}

func TestShrinkFastNoExtraAllocs(t *testing.T) {
	// Not parallel: testing.AllocsPerRun requires no concurrent goroutines.
	rgbaPalOpaque := make(color.Palette, 256)
	rgbaPalAlpha := make(color.Palette, 256)
	for i := range 256 {
		rgbaPalOpaque[i] = color.RGBA{R: uint8(i), G: uint8(255 - i), B: uint8((i * 3) & 0xff), A: 255}
		a := uint8(i)
		rgbaPalAlpha[i] = color.RGBA{R: a, G: a / 2, B: a / 3, A: a}
	}
	palRGBAOpaque := image.NewPaletted(image.Rect(0, 0, 1100, 8), rgbaPalOpaque)
	palRGBAAlpha := image.NewPaletted(image.Rect(0, 0, 1100, 8), rgbaPalAlpha)

	cases := []struct {
		name string
		img  image.Image
		w, h int
	}{
		{"YCbCr420_300", makeBenchYCbCr(400, 8, image.YCbCrSubsampleRatio420), 300, 4},
		{"YCbCr420_1025", makeBenchYCbCr(1100, 8, image.YCbCrSubsampleRatio420), 1025, 4},
		{"NRGBA_Opaque_1025", makeBenchNRGBA(1100, 8, false), 1025, 4},
		{"NRGBA_Alpha_1025", makeBenchNRGBA(1100, 8, true), 1025, 4},
		{"RGBA_1025", makeBenchRGBA(1100, 8, true), 1025, 4},
		{"Gray_1025", makeBenchGray(1100, 8), 1025, 4},
		{"Paletted_NRGBA_Opaque_1025", makeBenchPaletted(1100, 8, false), 1025, 4},
		{"Paletted_NRGBA_Alpha_1025", makeBenchPaletted(1100, 8, true), 1025, 4},
		{"Paletted_RGBA_Opaque_1025", palRGBAOpaque, 1025, 4},
		{"Paletted_RGBA_Alpha_1025", palRGBAAlpha, 1025, 4},
	}
	for _, tc := range cases {
		allocs := testing.AllocsPerRun(10, func() {
			_, _ = shrinkFast(tc.img, tc.w, tc.h)
		})
		if allocs > 2 {
			t.Errorf("%s: allocs = %.0f, want <= 2 (destination image only)", tc.name, allocs)
		}
	}
}

func BenchmarkShrinkFast(b *testing.B) {
	cases := []struct {
		name string
		img  image.Image
		w, h int
	}{
		{"YCbCr420_2000to300", makeBenchYCbCr(2000, 2000, image.YCbCrSubsampleRatio420), 300, 300},
		{"YCbCr420_2000to128", makeBenchYCbCr(2000, 2000, image.YCbCrSubsampleRatio420), 128, 128},
		{"YCbCr422_2000to300", makeBenchYCbCr(2000, 2000, image.YCbCrSubsampleRatio422), 300, 300},
		{"YCbCr444_2000to300", makeBenchYCbCr(2000, 2000, image.YCbCrSubsampleRatio444), 300, 300},
		{"NRGBA_Opaque_2000to300", makeBenchNRGBA(2000, 2000, false), 300, 300},
		{"NRGBA_Alpha_2000to300", makeBenchNRGBA(2000, 2000, true), 300, 300},
		{"RGBA_Opaque_2000to300", makeBenchRGBA(2000, 2000, false), 300, 300},
		{"RGBA_Alpha_2000to300", makeBenchRGBA(2000, 2000, true), 300, 300},
		{"Paletted_Opaque_2000to300", makeBenchPaletted(2000, 2000, false), 300, 300},
		{"Paletted_Alpha_2000to300", makeBenchPaletted(2000, 2000, true), 300, 300},
		{"Gray_2000to300", makeBenchGray(2000, 2000), 300, 300},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_, _ = shrinkFast(tc.img, tc.w, tc.h)
			}
		})
	}
}
