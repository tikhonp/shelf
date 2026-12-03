package library

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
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
	big := jpegOf(t, 1200, 800)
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
	newer := jpegOf(t, 600, 600)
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
	img := image.NewNRGBA(image.Rect(0, 0, 500, 500))
	for y := range 500 {
		for x := range 500 {
			a := uint8(255)
			if x < 100 {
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
	dir := t.TempDir()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	tc := newThumbCache(dir)
	tc.now = func() time.Time { return now }
	tc.maxBytes = 10 << 10 // 10 KiB cap to exercise eviction

	big := jpegOf(t, 600, 600)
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
	tc := newThumbCache(t.TempDir())
	big := jpegOf(t, 400, 400)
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
	dir := t.TempDir()
	big := jpegOf(t, 400, 400)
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
}

func TestGIFInsetFrameFallsBackUncached(t *testing.T) {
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
