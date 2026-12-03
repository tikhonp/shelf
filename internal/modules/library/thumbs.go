package library

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// thumbMaxBytes caps cached cover thumbnails under /data/library/thumbs.
	thumbMaxBytes int64 = 256 << 20
	// thumbMemBytes caps hot cover thumbnails kept in memory.
	thumbMemBytes int64 = 32 << 20
	// thumbKeep is how long an untouched cached thumbnail stays on disk.
	thumbKeep = 30 * 24 * time.Hour
	// thumbTmpKeep protects an active build's temp file during retention.
	thumbTmpKeep   = time.Hour
	thumbTmpPrefix = ".thumb-"
	// thumbMaxRequested is the largest ?size= value accepted on cover routes.
	thumbMaxRequested = 4096
	// thumbMaxPixels caps decoded source pixels (64 MP, ~256 MiB RGBA) so a
	// highly compressed cover cannot exhaust memory during downscaling.
	thumbMaxPixels   uint64 = 64_000_000
	thumbJPEGQuality        = 85
	thumbTouchWindow        = time.Hour
	thumbEvictStride        = 64
	thumbFFmpegLimit        = 20 * time.Second
)

var (
	thumbFileName    = regexp.MustCompile(`^[0-9a-f]{64}\.(jpg|png)$`)
	thumbTmpFileName = regexp.MustCompile(`^\.thumb-[^/]+\.(jpg|png)$`)
)

// thumbBucket snaps a requested pixel edge to a fixed tier so caches stay warm
// across screen densities and layout variations.
func thumbBucket(requested int) int {
	switch {
	case requested <= 128:
		return 128
	case requested <= 256:
		return 256
	case requested <= 512:
		return 512
	default:
		return 1024
	}
}

// coverVersion hashes a cover's kind, relative path, and stat identity without
// reading image bytes, so album cover URLs can carry ?v= and cache immutably
// until the cover file or track changes.
func coverVersion(kind, rel, identity string) string {
	s := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%s", kind, rel, identity))
	return hex.EncodeToString(s[:8])
}

func thumbKey(fingerprint string, bucket int) string {
	s := sha256.Sum256(fmt.Appendf(nil, "v1\x00%s\x00%d", fingerprint, bucket))
	return hex.EncodeToString(s[:])
}

type thumbBlob struct {
	data     []byte
	mime     string
	fallback bool
}

type byteLRUEntry struct {
	key  string
	val  thumbBlob
	size int64
}

// byteLRU is a concurrency-safe byte-bounded LRU cache for small binary blobs.
type byteLRU struct {
	mu    sync.Mutex
	limit int64
	used  int64
	order *list.List
	items map[string]*list.Element
}

func newByteLRU(limit int64) *byteLRU {
	return &byteLRU{limit: limit, order: list.New(), items: map[string]*list.Element{}}
}

func (c *byteLRU) get(key string) (thumbBlob, bool) {
	if c == nil || c.limit <= 0 {
		return thumbBlob{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return thumbBlob{}, false
	}
	c.order.MoveToFront(el)
	return el.Value.(*byteLRUEntry).val, true
}

func (c *byteLRU) put(key string, val thumbBlob) {
	if c == nil || c.limit <= 0 {
		return
	}
	sz := int64(len(val.data))
	if sz <= 0 || sz > c.limit {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		ent := el.Value.(*byteLRUEntry)
		c.used += sz - ent.size
		ent.val, ent.size = val, sz
		c.order.MoveToFront(el)
	} else {
		el := c.order.PushFront(&byteLRUEntry{key: key, val: val, size: sz})
		c.items[key] = el
		c.used += sz
	}
	for c.used > c.limit {
		back := c.order.Back()
		if back == nil {
			break
		}
		ent := back.Value.(*byteLRUEntry)
		delete(c.items, ent.key)
		c.order.Remove(back)
		c.used -= ent.size
	}
}

type thumbCall struct {
	done    chan struct{}
	waiters int
	cancel  context.CancelFunc
	blob    thumbBlob
	err     error
}

// thumbCache serves resized cover thumbnails with an in-memory LRU in front of
// a bounded disk cache under /data/library/thumbs. Concurrent misses for the
// same key coalesce, and overall concurrent resize work is bounded.
type thumbCache struct {
	dir      string
	maxBytes int64
	keep     time.Duration
	now      func() time.Time
	sem      chan struct{}
	mem      *byteLRU

	mu          sync.Mutex
	inflight    map[string]*thumbCall
	activeTmp   map[string]struct{}
	writes      int
	approxBytes int64
	evictMu     sync.Mutex
}

func newThumbCache(dir string) *thumbCache {
	workers := max(2, runtime.NumCPU()/2)
	return &thumbCache{
		dir:       dir,
		maxBytes:  thumbMaxBytes,
		keep:      thumbKeep,
		now:       time.Now,
		sem:       make(chan struct{}, workers),
		mem:       newByteLRU(thumbMemBytes),
		inflight:  map[string]*thumbCall{},
		activeTmp: map[string]struct{}{},
	}
}

func (tc *thumbCache) clock() time.Time {
	if tc.now != nil {
		return tc.now()
	}
	return time.Now()
}

// get returns the cached thumbnail for (fingerprint, bucket), building and
// caching it on a miss using loadSrc. Shared work runs with a detached context
// canceled only when the last waiter leaves, so one canceled caller cannot fail
// other live callers waiting on the same key.
func (tc *thumbCache) get(ctx context.Context, fingerprint string, bucket int, loadSrc func() ([]byte, error), ffmpeg string) (thumbBlob, error) {
	if err := ctx.Err(); err != nil {
		return thumbBlob{}, err
	}
	key := thumbKey(fingerprint, bucket)
	if b, ok := tc.mem.get(key); ok {
		return b, nil
	}
	if b, ok := tc.readDisk(key); ok {
		tc.mem.put(key, b)
		return b, nil
	}

	tc.mu.Lock()
	if err := ctx.Err(); err != nil {
		tc.mu.Unlock()
		return thumbBlob{}, err
	}
	if b, ok := tc.mem.get(key); ok {
		tc.mu.Unlock()
		return b, nil
	}
	call := tc.inflight[key]
	if call != nil {
		call.waiters++
	} else {
		runCtx, cancel := context.WithCancel(context.Background())
		call = &thumbCall{done: make(chan struct{}), waiters: 1, cancel: cancel}
		if tc.inflight == nil {
			tc.inflight = map[string]*thumbCall{}
		}
		tc.inflight[key] = call
		go tc.run(runCtx, key, bucket, call, loadSrc, ffmpeg)
	}
	tc.mu.Unlock()

	select {
	case <-call.done:
		return call.blob, call.err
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
		return thumbBlob{}, ctx.Err()
	}
}

func (tc *thumbCache) run(ctx context.Context, key string, bucket int, call *thumbCall, loadSrc func() ([]byte, error), ffmpeg string) {
	var blob thumbBlob
	var err error
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("library: thumbnail build failed: %v", r)
		}
		tc.mu.Lock()
		if tc.inflight[key] == call {
			delete(tc.inflight, key)
		}
		call.blob, call.err = blob, err
		close(call.done)
		call.cancel()
		tc.mu.Unlock()
	}()

	select {
	case tc.sem <- struct{}{}:
		defer func() { <-tc.sem }()
		blob, err = tc.build(ctx, key, bucket, loadSrc, ffmpeg)
	case <-ctx.Done():
		err = ctx.Err()
	}
}

func (tc *thumbCache) readDisk(key string) (thumbBlob, bool) {
	if tc.dir == "" {
		return thumbBlob{}, false
	}
	for _, spec := range []struct{ ext, mime string }{
		{".jpg", "image/jpeg"},
		{".png", "image/png"},
	} {
		f, st, err := openNoFollowUnder(tc.dir, key+spec.ext)
		if err != nil {
			continue
		}
		if !ownedBySelf(st) {
			_ = f.Close()
			continue
		}
		b, err := io.ReadAll(f)
		if err == nil && len(b) > 0 {
			now := tc.clock()
			if now.Sub(st.ModTime()) >= thumbTouchWindow {
				_ = touchFile(f, now)
			}
		}
		_ = f.Close()
		if err != nil || len(b) == 0 {
			continue
		}
		return thumbBlob{data: b, mime: spec.mime}, true
	}
	return thumbBlob{}, false
}

func (tc *thumbCache) build(ctx context.Context, key string, bucket int, loadSrc func() ([]byte, error), ffmpeg string) (thumbBlob, error) {
	if b, ok := tc.readDisk(key); ok {
		tc.mem.put(key, b)
		return b, nil
	}
	raw, err := loadSrc()
	if err != nil {
		return thumbBlob{}, err
	}
	if len(raw) == 0 {
		return thumbBlob{}, errNotFound
	}
	data, mime, cacheable := renderThumb(ctx, raw, bucket, ffmpeg)
	blob := thumbBlob{data: data, mime: mime, fallback: !cacheable}
	if cacheable {
		tc.mem.put(key, blob)
		tc.writeDisk(key, blob)
	}
	return blob, nil
}

func (tc *thumbCache) createTemp(ext string) (*os.File, string, string, error) {
	tc.evictMu.Lock()
	defer tc.evictMu.Unlock()

	if err := os.MkdirAll(tc.dir, 0o755); err != nil {
		return nil, "", "", err
	}
	tmp, err := os.CreateTemp(tc.dir, thumbTmpPrefix+"*"+ext)
	if err != nil {
		return nil, "", "", err
	}
	tmpPath := tmp.Name()
	base := filepath.Base(tmpPath)
	tc.mu.Lock()
	if tc.activeTmp == nil {
		tc.activeTmp = map[string]struct{}{}
	}
	tc.activeTmp[base] = struct{}{}
	tc.mu.Unlock()
	return tmp, tmpPath, base, nil
}

func (tc *thumbCache) releaseTemp(base string) {
	tc.mu.Lock()
	delete(tc.activeTmp, base)
	tc.mu.Unlock()
}

func (tc *thumbCache) isTempActive(base string) bool {
	tc.mu.Lock()
	_, ok := tc.activeTmp[base]
	tc.mu.Unlock()
	return ok
}

func (tc *thumbCache) writeDisk(key string, blob thumbBlob) {
	if tc.dir == "" || (tc.maxBytes > 0 && int64(len(blob.data)) > tc.maxBytes) {
		return
	}
	var ext string
	switch blob.mime {
	case "image/jpeg":
		ext = ".jpg"
	case "image/png":
		ext = ".png"
	default:
		return
	}
	tmp, tmpPath, base, err := tc.createTemp(ext)
	if err != nil {
		return
	}
	defer tc.releaseTemp(base)

	now := tc.clock()
	_, err = tmp.Write(blob.data)
	if err == nil {
		_ = touchFile(tmp, now)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	final := filepath.Join(tc.dir, key+ext)
	tc.evictMu.Lock()
	if err := os.Rename(tmpPath, final); err != nil {
		tc.evictMu.Unlock()
		_ = os.Remove(tmpPath)
		return
	}

	tc.mu.Lock()
	tc.writes++
	tc.approxBytes += int64(len(blob.data))
	shouldEvict := tc.maxBytes > 0 && (tc.writes%thumbEvictStride == 0 || tc.approxBytes > tc.maxBytes)
	tc.mu.Unlock()
	tc.evictMu.Unlock()
	if shouldEvict {
		_, _ = tc.evict(key+ext, now, false)
	}
}

type cachedThumb struct {
	name    string
	size    int64
	modTime time.Time
}

func (tc *thumbCache) evict(keepName string, now time.Time, removeOldTmp bool) (int, error) {
	if tc.dir == "" {
		return 0, nil
	}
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
	var kept []cachedThumb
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
		if thumbTmpFileName.MatchString(name) {
			if removeOldTmp && !tc.isTempActive(name) && now.Sub(info.ModTime()) >= thumbTmpKeep {
				if os.Remove(filepath.Join(tc.dir, name)) == nil {
					removed++
				}
			}
			continue
		}
		if !thumbFileName.MatchString(name) {
			continue
		}
		if name != keepName && tc.keep > 0 && now.Sub(info.ModTime()) >= tc.keep {
			err := os.Remove(filepath.Join(tc.dir, name))
			if err == nil {
				removed++
				continue
			}
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
		}
		kept = append(kept, cachedThumb{name: name, size: info.Size(), modTime: info.ModTime()})
		total += info.Size()
	}
	if tc.maxBytes > 0 && total > tc.maxBytes {
		slices.SortFunc(kept, func(a, b cachedThumb) int {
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
			err := os.Remove(filepath.Join(tc.dir, item.name))
			if err == nil {
				total -= item.size
				removed++
			} else if errors.Is(err, fs.ErrNotExist) {
				total -= item.size
			}
		}
	}
	tc.mu.Lock()
	tc.approxBytes = total
	tc.mu.Unlock()
	return removed, nil
}

// sweepTmp removes temp files left behind by a crash before start and
// initializes approxBytes from existing thumbnails on disk.
func (tc *thumbCache) sweepTmp() (int, error) {
	if tc.dir == "" {
		return 0, nil
	}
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
		if thumbTmpFileName.MatchString(name) {
			if !tc.isTempActive(name) && os.Remove(filepath.Join(tc.dir, name)) == nil {
				removed++
			}
			continue
		}
		if thumbFileName.MatchString(name) {
			total += info.Size()
		}
	}
	tc.mu.Lock()
	tc.approxBytes = total
	tc.mu.Unlock()
	return removed, nil
}

// sweep trims expired and over-budget thumbnails during retention.
func (tc *thumbCache) sweep(now time.Time) (int, error) {
	return tc.evict("", now, true)
}

// renderThumb downscales raw so its longest side fits bucket pixels. It returns
// encoded bytes, their MIME type, and whether the result should be cached.
func renderThumb(ctx context.Context, raw []byte, bucket int, ffmpeg string) ([]byte, string, bool) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err == nil && cfg.Width > 0 && cfg.Height > 0 {
		if cfg.Width <= bucket && cfg.Height <= bucket {
			switch format {
			case "jpeg":
				return raw, "image/jpeg", true
			case "png":
				return raw, "image/png", true
			case "gif":
				return raw, "image/gif", false
			}
		}
		if uint64(cfg.Width) > thumbMaxPixels/uint64(cfg.Height) {
			return raw, http.DetectContentType(raw), false
		}
		if src, _, err := image.Decode(bytes.NewReader(raw)); err == nil {
			if format == "gif" && src.Bounds() != image.Rect(0, 0, cfg.Width, cfg.Height) {
				return raw, "image/gif", false
			}
			w, h := fitDimensions(cfg.Width, cfg.Height, bucket)
			dst, hasAlpha := shrinkFast(src, w, h)
			if format == "jpeg" {
				dst = applyOrientation(dst, jpegOrientation(raw))
			}
			var out bytes.Buffer
			if hasAlpha {
				enc := png.Encoder{CompressionLevel: png.BestSpeed}
				if enc.Encode(&out, dst) == nil && out.Len() > 0 {
					return out.Bytes(), "image/png", true
				}
			} else {
				if jpeg.Encode(&out, dst, &jpeg.Options{Quality: thumbJPEGQuality}) == nil && out.Len() > 0 {
					return out.Bytes(), "image/jpeg", true
				}
			}
		}
	}
	// Formats outside Go's standard library (WebP, AVIF, BMP, TIFF) fall back to ffmpeg.
	if ffmpeg != "" {
		if out, mime, err := resizeFFmpeg(ctx, ffmpeg, raw, bucket); err == nil && len(out) > 0 {
			return out, mime, true
		}
	}
	return raw, detectImageMIME(raw), false
}

func isAVIF(raw []byte) bool {
	if len(raw) < 12 || string(raw[4:8]) != "ftyp" {
		return false
	}
	end := min(len(raw), int(binary.BigEndian.Uint32(raw[:4])))
	if end < 12 {
		return false
	}
	for off := 8; off+4 <= end; off += 4 {
		if off == 12 {
			continue // skip minor_version
		}
		brand := string(raw[off : off+4])
		if brand == "avif" || brand == "avis" {
			return true
		}
	}
	return false
}

func isAlphaAVIF(raw []byte) bool {
	return isAVIF(raw) && (bytes.Contains(raw, []byte("urn:mpeg:mpegB:cicp:systems:auxiliary:alpha")) ||
		bytes.Contains(raw, []byte("urn:mpeg:hevc:2015:auxid:1")))
}

func detectImageMIME(raw []byte) string {
	if isAVIF(raw) {
		return "image/avif"
	}
	return http.DetectContentType(raw)
}

func fitDimensions(w, h, limit int) (int, int) {
	if w <= limit && h <= limit {
		return w, h
	}
	if w >= h {
		return limit, max(1, h*limit/w)
	}
	return max(1, w*limit/h), limit
}

func imageHasAlpha(img image.Image) bool {
	if op, ok := img.(interface{ Opaque() bool }); ok {
		return !op.Opaque()
	}
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if _, _, _, a := img.At(x, y).RGBA(); a != 0xffff {
				return true
			}
		}
	}
	return false
}

func resizeFFmpeg(ctx context.Context, ffmpeg string, raw []byte, bucket int) ([]byte, string, error) {
	ctx, cancel := context.WithTimeout(ctx, thumbFFmpegLimit)
	defer cancel()
	// Decode without -vf so formats whose demuxer builds a complex filtergraph
	// (such as alpha-bearing AVIF in FFmpeg 9+) composite cleanly, then scale in Go.
	cmd := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-xerror",
		"-max_pixels", strconv.FormatUint(thumbMaxPixels, 10), "-i", "pipe:0",
		"-frames:v", "1", "-c:v", "png", "-f", "image2pipe", "pipe:1")
	cmd.Stdin = bytes.NewReader(raw)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil, "", err
	}
	pngBytes := out.Bytes()
	if len(pngBytes) == 0 {
		return nil, "", errors.New("empty ffmpeg thumbnail")
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(pngBytes))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || uint64(cfg.Width) > thumbMaxPixels/uint64(cfg.Height) {
		return nil, "", errors.New("decoded ffmpeg image outside bounds")
	}
	img, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		return nil, "", err
	}
	expectAlpha := isAlphaAVIF(raw)
	if cfg.Width <= bucket && cfg.Height <= bucket {
		if imageHasAlpha(img) {
			return pngBytes, "image/png", nil
		}
		if expectAlpha {
			return nil, "", errors.New("ffmpeg stripped AVIF alpha")
		}
		var jpg bytes.Buffer
		if err := jpeg.Encode(&jpg, img, &jpeg.Options{Quality: thumbJPEGQuality}); err != nil {
			return nil, "", err
		}
		return jpg.Bytes(), "image/jpeg", nil
	}
	w, h := fitDimensions(cfg.Width, cfg.Height, bucket)
	dst, hasAlpha := shrinkFast(img, w, h)
	if expectAlpha && !hasAlpha && !imageHasAlpha(img) {
		return nil, "", errors.New("ffmpeg stripped AVIF alpha")
	}
	var encoded bytes.Buffer
	if hasAlpha {
		enc := png.Encoder{CompressionLevel: png.BestSpeed}
		if err := enc.Encode(&encoded, dst); err != nil {
			return nil, "", err
		}
		return encoded.Bytes(), "image/png", nil
	}
	if err := jpeg.Encode(&encoded, dst, &jpeg.Options{Quality: thumbJPEGQuality}); err != nil {
		return nil, "", err
	}
	return encoded.Bytes(), "image/jpeg", nil
}

// jpegOrientation extracts the EXIF Orientation tag (1..8) from a JPEG's APP1
// segment, returning 1 when absent or unreadable.
func jpegOrientation(raw []byte) int {
	if len(raw) < 4 || raw[0] != 0xff || raw[1] != 0xd8 {
		return 1
	}
	pos := 2
	for pos+2 <= len(raw) {
		for pos < len(raw) && raw[pos] == 0xff {
			pos++
		}
		if pos >= len(raw) {
			return 1
		}
		marker := raw[pos]
		pos++
		if marker == 0xd9 || marker == 0xda {
			return 1
		}
		if marker == 0x01 || (marker >= 0xd0 && marker <= 0xd8) {
			continue
		}
		if pos+2 > len(raw) {
			return 1
		}
		segLen := int(binary.BigEndian.Uint16(raw[pos : pos+2]))
		if segLen < 2 || pos+segLen > len(raw) {
			return 1
		}
		payload := raw[pos+2 : pos+segLen]
		pos += segLen
		if marker != 0xe1 || len(payload) < 14 || string(payload[:6]) != "Exif\x00\x00" {
			continue
		}
		tiff := payload[6:]
		var order binary.ByteOrder
		switch string(tiff[:2]) {
		case "II":
			order = binary.LittleEndian
		case "MM":
			order = binary.BigEndian
		default:
			continue
		}
		if order.Uint16(tiff[2:4]) != 42 {
			continue
		}
		ifdU32 := order.Uint32(tiff[4:8])
		if ifdU32 < 8 || uint64(ifdU32)+2 > uint64(len(tiff)) {
			continue
		}
		ifd := int(ifdU32)
		entries := int(order.Uint16(tiff[ifd : ifd+2]))
		for i := range entries {
			off := ifd + 2 + i*12
			if off+12 > len(tiff) {
				break
			}
			tag := order.Uint16(tiff[off : off+2])
			typ := order.Uint16(tiff[off+2 : off+4])
			cnt := order.Uint32(tiff[off+4 : off+8])
			if tag == 0x0112 && typ == 3 && cnt == 1 {
				v := int(order.Uint16(tiff[off+8 : off+10]))
				if v >= 1 && v <= 8 {
					return v
				}
			}
		}
	}
	return 1
}

// applyOrientation transforms src according to EXIF Orientation values 1..8 so
// downscaled JPEGs display upright after EXIF headers are stripped.
func applyOrientation(src *image.NRGBA, orient int) *image.NRGBA {
	if orient <= 1 || orient > 8 {
		return src
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	dw, dh := w, h
	if orient >= 5 {
		dw, dh = h, w
	}
	dst := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	for y := range h {
		for x := range w {
			var dx, dy int
			switch orient {
			case 2:
				dx, dy = w-1-x, y
			case 3:
				dx, dy = w-1-x, h-1-y
			case 4:
				dx, dy = x, h-1-y
			case 5:
				dx, dy = y, x
			case 6:
				dx, dy = h-1-y, x
			case 7:
				dx, dy = h-1-y, w-1-x
			case 8:
				dx, dy = y, w-1-x
			}
			si := y*src.Stride + x*4
			di := dy*dst.Stride + dx*4
			copy(dst.Pix[di:di+4], src.Pix[si:si+4])
		}
	}
	return dst
}

// shrinkFast downscales src to w by h using area averaging with zero
// per-pixel interface allocations for common Go image types. It also reports
// whether any destination pixel is non-opaque.
func shrinkFast(src image.Image, w, h int) (*image.NRGBA, bool) {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	if sw <= 0 || sh <= 0 || w <= 0 || h <= 0 {
		return dst, false
	}

	switch img := src.(type) {
	case *image.YCbCr:
		return shrinkYCbCr(img, dst, b, sw, sh, w, h), false
	case *image.NRGBA:
		return dst, shrinkNRGBA(img, dst, sw, sh, w, h)
	case *image.RGBA:
		return dst, shrinkRGBA(img, dst, sw, sh, w, h)
	case *image.Gray:
		shrinkGray(img, dst, sw, sh, w, h)
		return dst, false
	case *image.Paletted:
		return dst, shrinkPaletted(img, dst, sw, sh, w, h)
	default:
		return dst, shrinkGeneric(src, dst, b, sw, sh, w, h)
	}
}

func shrinkYCbCr(src *image.YCbCr, dst *image.NRGBA, b image.Rectangle, sw, sh, w, h int) *image.NRGBA {
	minX, minY := b.Min.X, b.Min.Y
	yStride, cStride := src.YStride, src.CStride
	yPix, cbPix, crPix := src.Y, src.Cb, src.Cr
	ratio := src.SubsampleRatio
	zeroOrigin := minX == 0 && minY == 0

	for y := range h {
		y0 := y * sh / h
		y1 := max((y+1)*sh/h, y0+1)
		dstRow := dst.Pix[y*dst.Stride:]
		for x := range w {
			x0 := x * sw / w
			x1 := max((x+1)*sw/w, x0+1)
			var sumY, sumCb, sumCr uint64
			n := uint64((y1 - y0) * (x1 - x0))
			switch {
			case zeroOrigin && ratio == image.YCbCrSubsampleRatio420:
				for sy := y0; sy < y1; sy++ {
					yRow := yPix[sy*yStride:]
					cOff := (sy >> 1) * cStride
					cbRow := cbPix[cOff:]
					crRow := crPix[cOff:]
					for sx := x0; sx < x1; sx++ {
						cx := sx >> 1
						sumY += uint64(yRow[sx])
						sumCb += uint64(cbRow[cx])
						sumCr += uint64(crRow[cx])
					}
				}
			case zeroOrigin && ratio == image.YCbCrSubsampleRatio422:
				for sy := y0; sy < y1; sy++ {
					yRow := yPix[sy*yStride:]
					cOff := sy * cStride
					cbRow := cbPix[cOff:]
					crRow := crPix[cOff:]
					for sx := x0; sx < x1; sx++ {
						cx := sx >> 1
						sumY += uint64(yRow[sx])
						sumCb += uint64(cbRow[cx])
						sumCr += uint64(crRow[cx])
					}
				}
			case zeroOrigin && ratio == image.YCbCrSubsampleRatio444:
				for sy := y0; sy < y1; sy++ {
					yRow := yPix[sy*yStride:]
					cOff := sy * cStride
					cbRow := cbPix[cOff:]
					crRow := crPix[cOff:]
					for sx := x0; sx < x1; sx++ {
						sumY += uint64(yRow[sx])
						sumCb += uint64(cbRow[sx])
						sumCr += uint64(crRow[sx])
					}
				}
			default:
				for sy := y0; sy < y1; sy++ {
					yRow := yPix[sy*yStride:]
					for sx := x0; sx < x1; sx++ {
						ci := src.COffset(minX+sx, minY+sy)
						sumY += uint64(yRow[sx])
						sumCb += uint64(cbPix[ci])
						sumCr += uint64(crPix[ci])
					}
				}
			}
			r, g, bl := color.YCbCrToRGB(uint8(sumY/n), uint8(sumCb/n), uint8(sumCr/n))
			di := x * 4
			dstRow[di] = r
			dstRow[di+1] = g
			dstRow[di+2] = bl
			dstRow[di+3] = 255
		}
	}
	return dst
}

func shrinkNRGBA(src, dst *image.NRGBA, sw, sh, w, h int) bool {
	hasAlpha := false
	for y := range h {
		y0 := y * sh / h
		y1 := max((y+1)*sh/h, y0+1)
		dstRow := dst.Pix[y*dst.Stride:]
		for x := range w {
			x0 := x * sw / w
			x1 := max((x+1)*sw/w, x0+1)
			var r, g, bl, a uint64
			n := uint64((y1 - y0) * (x1 - x0))
			for sy := y0; sy < y1; sy++ {
				row := src.Pix[sy*src.Stride:]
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
			di := x * 4
			if a > 0 {
				dstRow[di] = uint8((r + a/2) / a)
				dstRow[di+1] = uint8((g + a/2) / a)
				dstRow[di+2] = uint8((bl + a/2) / a)
			}
			dstRow[di+3] = outA
		}
	}
	return hasAlpha
}

func shrinkRGBA(src *image.RGBA, dst *image.NRGBA, sw, sh, w, h int) bool {
	hasAlpha := false
	for y := range h {
		y0 := y * sh / h
		y1 := max((y+1)*sh/h, y0+1)
		dstRow := dst.Pix[y*dst.Stride:]
		for x := range w {
			x0 := x * sw / w
			x1 := max((x+1)*sw/w, x0+1)
			var r, g, bl, a uint64
			n := uint64((y1 - y0) * (x1 - x0))
			for sy := y0; sy < y1; sy++ {
				row := src.Pix[sy*src.Stride:]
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
			di := x * 4
			if a > 0 {
				dstRow[di] = uint8(min(255, (r*255+a/2)/a))
				dstRow[di+1] = uint8(min(255, (g*255+a/2)/a))
				dstRow[di+2] = uint8(min(255, (bl*255+a/2)/a))
			}
			dstRow[di+3] = outA
		}
	}
	return hasAlpha
}

func shrinkGray(src *image.Gray, dst *image.NRGBA, sw, sh, w, h int) {
	for y := range h {
		y0 := y * sh / h
		y1 := max((y+1)*sh/h, y0+1)
		dstRow := dst.Pix[y*dst.Stride:]
		for x := range w {
			x0 := x * sw / w
			x1 := max((x+1)*sw/w, x0+1)
			var sum uint64
			n := uint64((y1 - y0) * (x1 - x0))
			for sy := y0; sy < y1; sy++ {
				row := src.Pix[sy*src.Stride:]
				for sx := x0; sx < x1; sx++ {
					sum += uint64(row[sx])
				}
			}
			v := uint8(sum / n)
			di := x * 4
			dstRow[di] = v
			dstRow[di+1] = v
			dstRow[di+2] = v
			dstRow[di+3] = 255
		}
	}
}

func shrinkPaletted(src *image.Paletted, dst *image.NRGBA, sw, sh, w, h int) bool {
	type premul struct{ r, g, b, a uint64 }
	pal := make([]premul, len(src.Palette))
	for i, c := range src.Palette {
		nc := color.NRGBAModel.Convert(c).(color.NRGBA)
		pa := uint64(nc.A)
		pal[i] = premul{uint64(nc.R) * pa, uint64(nc.G) * pa, uint64(nc.B) * pa, pa}
	}
	hasAlpha := false
	for y := range h {
		y0 := y * sh / h
		y1 := max((y+1)*sh/h, y0+1)
		dstRow := dst.Pix[y*dst.Stride:]
		for x := range w {
			x0 := x * sw / w
			x1 := max((x+1)*sw/w, x0+1)
			var r, g, bl, a uint64
			n := uint64((y1 - y0) * (x1 - x0))
			for sy := y0; sy < y1; sy++ {
				row := src.Pix[sy*src.Stride:]
				for sx := x0; sx < x1; sx++ {
					c := pal[row[sx]]
					r += c.r
					g += c.g
					bl += c.b
					a += c.a
				}
			}
			outA := uint8((a + n/2) / n)
			if outA != 255 {
				hasAlpha = true
			}
			di := x * 4
			if a > 0 {
				dstRow[di] = uint8((r + a/2) / a)
				dstRow[di+1] = uint8((g + a/2) / a)
				dstRow[di+2] = uint8((bl + a/2) / a)
			}
			dstRow[di+3] = outA
		}
	}
	return hasAlpha
}

func shrinkGeneric(src image.Image, dst *image.NRGBA, b image.Rectangle, sw, sh, w, h int) bool {
	hasAlpha := false
	for y := range h {
		y0 := b.Min.Y + y*sh/h
		y1 := b.Min.Y + max((y+1)*sh/h, y*sh/h+1)
		dstRow := dst.Pix[y*dst.Stride:]
		for x := range w {
			x0 := b.Min.X + x*sw/w
			x1 := b.Min.X + max((x+1)*sw/w, x*sw/w+1)
			var r, g, bl, a, n uint64
			for sy := y0; sy < y1; sy++ {
				for sx := x0; sx < x1; sx++ {
					r16, g16, b16, a16 := src.At(sx, sy).RGBA()
					r += uint64(r16)
					g += uint64(g16)
					bl += uint64(b16)
					a += uint64(a16)
					n++
				}
			}
			outA := uint8(((a + n/2) / n) >> 8)
			if outA != 255 {
				hasAlpha = true
			}
			di := x * 4
			if a > 0 {
				dstRow[di] = uint8(min(255, (r*255+a/2)/a))
				dstRow[di+1] = uint8(min(255, (g*255+a/2)/a))
				dstRow[di+2] = uint8(min(255, (bl*255+a/2)/a))
			}
			dstRow[di+3] = outA
		}
	}
	return hasAlpha
}
