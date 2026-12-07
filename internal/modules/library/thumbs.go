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
	thumbMaxBytes     int64  = 256 << 20
	thumbMemBytes     int64  = 32 << 20
	thumbKeep                = 30 * 24 * time.Hour
	thumbTmpKeep             = time.Hour
	thumbTmpPrefix           = ".thumb-"
	thumbMaxRequested        = 4096
	thumbMaxPixels    uint64 = 64_000_000
	thumbJPEGQuality         = 85
	thumbTouchWindow         = time.Hour
	thumbEvictStride         = 64
	thumbFFmpegLimit         = 20 * time.Second
)

var (
	thumbFileName    = regexp.MustCompile(`^[0-9a-f]{64}\.(jpg|png)$`)
	thumbTmpFileName = regexp.MustCompile(`^\.thumb-[^/]+\.(jpg|png)$`)
)

func thumbBucket(requested int) int {
	for _, b := range []int{128, 256, 512} {
		if requested <= b {
			return b
		}
	}
	return 1024
}

func coverVersion(kind, rel, identity string) string {
	s := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%s", kind, rel, identity))
	return hex.EncodeToString(s[:8])
}

func thumbKey(fingerprint string, bucket int) string {
	s := sha256.Sum256(fmt.Appendf(nil, "v1\x00%s\x00%d", fingerprint, bucket))
	return hex.EncodeToString(s[:])
}

// diskPool manages temp-file tracking, pinning, and bounded LRU-by-mtime disk
// eviction shared by thumbCache and transcodeCache.
type diskPool struct {
	dir       string
	maxBytes  int64
	keep      time.Duration
	tmpKeep   time.Duration
	tmpPrefix string
	filePat   *regexp.Regexp
	tmpPat    *regexp.Regexp
	now       func() time.Time

	mu          sync.Mutex
	activeTmp   map[string]struct{}
	pinned      map[string]int
	approxBytes int64
	evictMu     sync.Mutex
}

func (d *diskPool) clock() time.Time {
	if d.now != nil {
		return d.now()
	}
	return time.Now()
}

func (d *diskPool) createTemp(ext string) (*os.File, string, string, error) {
	d.evictMu.Lock()
	defer d.evictMu.Unlock()
	if err := os.MkdirAll(d.dir, 0o755); err != nil {
		return nil, "", "", err
	}
	tmp, err := os.CreateTemp(d.dir, d.tmpPrefix+"*"+ext)
	if err != nil {
		return nil, "", "", err
	}
	tmpPath := tmp.Name()
	base := filepath.Base(tmpPath)
	d.mu.Lock()
	if d.activeTmp == nil {
		d.activeTmp = map[string]struct{}{}
	}
	d.activeTmp[base] = struct{}{}
	d.mu.Unlock()
	return tmp, tmpPath, base, nil
}

func (d *diskPool) releaseTemp(base string) {
	d.mu.Lock()
	delete(d.activeTmp, base)
	d.mu.Unlock()
}

func (d *diskPool) isTempActive(base string) bool {
	d.mu.Lock()
	_, ok := d.activeTmp[base]
	d.mu.Unlock()
	return ok
}

func (d *diskPool) isTmpName(name string) bool {
	if d.tmpPat != nil {
		return d.tmpPat.MatchString(name)
	}
	return strings.HasPrefix(name, d.tmpPrefix)
}

func (d *diskPool) pinLocked(name string) {
	if d.pinned == nil {
		d.pinned = map[string]int{}
	}
	d.pinned[name]++
}

func (d *diskPool) unpinLocked(name string) {
	if n := d.pinned[name]; n <= 1 {
		delete(d.pinned, name)
	} else {
		d.pinned[name] = n - 1
	}
}

func (d *diskPool) unpin(name string) { d.mu.Lock(); d.unpinLocked(name); d.mu.Unlock() }

func (d *diskPool) isPinned(name string) bool {
	d.mu.Lock()
	n := d.pinned[name]
	d.mu.Unlock()
	return n > 0
}

type diskEntry struct {
	name    string
	size    int64
	modTime time.Time
}

func (d *diskPool) evict(keepName string, now time.Time, removeOldTmp bool) (int, error) {
	if d.dir == "" {
		return 0, nil
	}
	d.evictMu.Lock()
	defer d.evictMu.Unlock()

	entries, err := os.ReadDir(d.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	removed := 0
	var kept []diskEntry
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
		if d.isTmpName(name) {
			if removeOldTmp && !d.isTempActive(name) && now.Sub(info.ModTime()) >= d.tmpKeep {
				if os.Remove(filepath.Join(d.dir, name)) == nil {
					removed++
				}
			}
			continue
		}
		if !d.filePat.MatchString(name) {
			continue
		}
		if name != keepName && !d.isPinned(name) && d.keep > 0 && now.Sub(info.ModTime()) >= d.keep {
			if err := os.Remove(filepath.Join(d.dir, name)); err == nil {
				removed++
				continue
			} else if errors.Is(err, fs.ErrNotExist) {
				continue
			}
		}
		kept = append(kept, diskEntry{name: name, size: info.Size(), modTime: info.ModTime()})
		total += info.Size()
	}
	if d.maxBytes > 0 && total > d.maxBytes {
		slices.SortFunc(kept, func(a, b diskEntry) int {
			if c := a.modTime.Compare(b.modTime); c != 0 {
				return c
			}
			return strings.Compare(a.name, b.name)
		})
		for _, item := range kept {
			if total <= d.maxBytes {
				break
			}
			if item.name == keepName || d.isPinned(item.name) {
				continue
			}
			if err := os.Remove(filepath.Join(d.dir, item.name)); err == nil {
				total -= item.size
				removed++
			} else if errors.Is(err, fs.ErrNotExist) {
				total -= item.size
			}
		}
	}
	d.mu.Lock()
	d.approxBytes = total
	d.mu.Unlock()
	return removed, nil
}

func (d *diskPool) sweepTmp() (int, error) {
	if d.dir == "" {
		return 0, nil
	}
	d.evictMu.Lock()
	defer d.evictMu.Unlock()

	entries, err := os.ReadDir(d.dir)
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
		if d.isTmpName(name) {
			if !d.isTempActive(name) && os.Remove(filepath.Join(d.dir, name)) == nil {
				removed++
			}
			continue
		}
		if d.filePat.MatchString(name) {
			total += info.Size()
		}
	}
	d.mu.Lock()
	d.approxBytes = total
	d.mu.Unlock()
	return removed, nil
}

func (d *diskPool) sweep(now time.Time) (int, error) { return d.evict("", now, true) }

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
		c.items[key] = c.order.PushFront(&byteLRUEntry{key: key, val: val, size: sz})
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

type thumbCache struct {
	diskPool
	sem      chan struct{}
	mem      *byteLRU
	inflight map[string]*thumbCall
	writes   int
}

func newThumbCache(dir string) *thumbCache {
	return &thumbCache{
		diskPool: diskPool{
			dir: dir, maxBytes: thumbMaxBytes, keep: thumbKeep, tmpKeep: thumbTmpKeep,
			tmpPrefix: thumbTmpPrefix, filePat: thumbFileName, tmpPat: thumbTmpFileName, now: time.Now,
			activeTmp: map[string]struct{}{},
		},
		sem:      make(chan struct{}, max(2, runtime.NumCPU()/2)),
		mem:      newByteLRU(thumbMemBytes),
		inflight: map[string]*thumbCall{},
	}
}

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
	for _, spec := range []struct{ ext, mime string }{{".jpg", "image/jpeg"}, {".png", "image/png"}} {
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
			if now := tc.clock(); now.Sub(st.ModTime()) >= thumbTouchWindow {
				_ = touchFile(f, now)
			}
		}
		_ = f.Close()
		if err == nil && len(b) > 0 {
			return thumbBlob{data: b, mime: spec.mime}, true
		}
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

func (tc *thumbCache) writeDisk(key string, blob thumbBlob) {
	if tc.dir == "" || (tc.maxBytes > 0 && int64(len(blob.data)) > tc.maxBytes) {
		return
	}
	ext := map[string]string{"image/jpeg": ".jpg", "image/png": ".png"}[blob.mime]
	if ext == "" {
		return
	}
	tmp, tmpPath, base, err := tc.createTemp(ext)
	if err != nil {
		return
	}
	defer tc.releaseTemp(base)
	now := tc.clock()
	if _, err = tmp.Write(blob.data); err == nil {
		_ = touchFile(tmp, now)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	tc.evictMu.Lock()
	if err := os.Rename(tmpPath, filepath.Join(tc.dir, key+ext)); err != nil {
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

func encodeThumb(img image.Image, hasAlpha bool) ([]byte, string, error) {
	var out bytes.Buffer
	if hasAlpha {
		enc := png.Encoder{CompressionLevel: png.BestSpeed}
		if err := enc.Encode(&out, img); err != nil {
			return nil, "", err
		}
		return out.Bytes(), "image/png", nil
	}
	if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: thumbJPEGQuality}); err != nil {
		return nil, "", err
	}
	return out.Bytes(), "image/jpeg", nil
}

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
			if out, mime, err := encodeThumb(dst, hasAlpha); err == nil && len(out) > 0 {
				return out, mime, true
			}
		}
	}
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
	for off := 8; off+4 <= end; off += 4 {
		if off != 12 && (string(raw[off:off+4]) == "avif" || string(raw[off:off+4]) == "avis") {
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
	// Decode without -vf so alpha-bearing AVIF demuxers composite cleanly, then scale in Go.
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
		return encodeThumb(img, false)
	}
	w, h := fitDimensions(cfg.Width, cfg.Height, bucket)
	dst, hasAlpha := shrinkFast(img, w, h)
	if expectAlpha && !hasAlpha && !imageHasAlpha(img) {
		return nil, "", errors.New("ffmpeg stripped AVIF alpha")
	}
	return encodeThumb(dst, hasAlpha)
}

func jpegOrientation(raw []byte) int {
	if len(raw) < 4 || raw[0] != 0xff || raw[1] != 0xd8 {
		return 1
	}
	for pos := 2; pos+2 <= len(raw); {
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
		for i := range int(order.Uint16(tiff[ifd : ifd+2])) {
			off := ifd + 2 + i*12
			if off+12 > len(tiff) {
				break
			}
			if order.Uint16(tiff[off:off+2]) == 0x0112 && order.Uint16(tiff[off+2:off+4]) == 3 && order.Uint32(tiff[off+4:off+8]) == 1 {
				if v := int(order.Uint16(tiff[off+8 : off+10])); v >= 1 && v <= 8 {
					return v
				}
			}
		}
	}
	return 1
}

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
			copy(dst.Pix[dy*dst.Stride+dx*4:dy*dst.Stride+dx*4+4], src.Pix[y*src.Stride+x*4:y*src.Stride+x*4+4])
		}
	}
	return dst
}

const (
	// shrinkRecipShift / shrinkRecipMaxN enable exact fixed-point division
	// uint8((t * ceil(2^40/d)) >> 40) == uint8(t / d) for 1 <= d <= 65535
	// and numerator t <= 255*d + d/2: max(t*e) = 1.0966e12 < 2^40 = 1.0995e12
	// and t*m < 2^48 << 2^64.
	shrinkRecipShift = 40
	shrinkRecipMaxN  = 65535

	// shrinkTileW caps combined stack scratch (~6-12 KiB per fast path) while
	// keeping every output width (including w > 1024) free of scratch heap allocations.
	shrinkTileW = 512

	// shrinkSWARMaxLanes bounds per-lane additions in 16-bit SWAR accumulators:
	// 255 * 255 = 65025 <= 65535, and also implies n1 <= 510 <= shrinkRecipMaxN.
	shrinkSWARMaxLanes = 255

	// shrinkPalOpaqueMaxN bounds 21-bit packed RGB lanes in opaque Paletted:
	// 8224 * 255 = 2,097,120 <= 2^21 - 1.
	shrinkPalOpaqueMaxN = (1<<21 - 1) / 255
)

func shrinkRecip(n uint64) uint64 { return ((uint64(1) << shrinkRecipShift) + n - 1) / n }

func shrinkCoord(i, src, dst int) int { return int(uint64(i) * uint64(src) / uint64(dst)) }

func fillXBounds(sw, w, xStart, tw int, buf *[shrinkTileW + 1]int) []int {
	xs := buf[:tw+1]
	for i := range tw + 1 {
		xs[i] = shrinkCoord(xStart+i, sw, w)
	}
	return xs
}

func accumByteRow32(acc []uint32, row []byte, xs []int, downscale bool) {
	n := len(acc)
	if n == 0 {
		return
	}
	_ = xs[n]
	if downscale {
		x0 := xs[0]
		for x := range acc {
			x1 := xs[x+1]
			p := row[x0:x1]
			x0 = x1
			var s uint32
			for ; len(p) >= 4; p = p[4:] {
				s += (uint32(p[0]) + uint32(p[1])) + (uint32(p[2]) + uint32(p[3]))
			}
			for _, b := range p {
				s += uint32(b)
			}
			acc[x] += s
		}
		return
	}
	for x := range acc {
		acc[x] += uint32(row[xs[x]])
	}
}

func accumByteRows32(acc []uint32, pix []byte, stride, y0, y1 int, xs []int, sw int, downscale bool) {
	clear(acc)
	n := len(acc)
	if n == 0 {
		return
	}
	if !downscale {
		for sy := y0; sy < y1; sy++ {
			accumByteRow32(acc, pix[sy*stride:sy*stride+sw], xs, false)
		}
		return
	}
	_ = xs[n]
	sy := y0
	for ; sy+1 < y1; sy += 2 {
		r0 := pix[sy*stride : sy*stride+sw]
		r1 := pix[(sy+1)*stride : (sy+1)*stride+sw]
		x0 := xs[0]
		for x := range acc {
			x1 := xs[x+1]
			p0, p1 := r0[x0:x1], r1[x0:x1]
			x0 = x1
			var s uint32
			for len(p0) >= 8 {
				_ = p1[7]
				s += (uint32(p0[0]) + uint32(p0[1])) + (uint32(p0[2]) + uint32(p0[3])) +
					(uint32(p0[4]) + uint32(p0[5])) + (uint32(p0[6]) + uint32(p0[7])) +
					(uint32(p1[0]) + uint32(p1[1])) + (uint32(p1[2]) + uint32(p1[3])) +
					(uint32(p1[4]) + uint32(p1[5])) + (uint32(p1[6]) + uint32(p1[7]))
				p0, p1 = p0[8:], p1[8:]
			}
			if len(p0) >= 4 {
				_ = p1[3]
				s += (uint32(p0[0]) + uint32(p0[1])) + (uint32(p0[2]) + uint32(p0[3])) +
					(uint32(p1[0]) + uint32(p1[1])) + (uint32(p1[2]) + uint32(p1[3]))
				p0, p1 = p0[4:], p1[4:]
			}
			for i := range p0 {
				s += uint32(p0[i]) + uint32(p1[i])
			}
			acc[x] += s
		}
	}
	if sy < y1 {
		accumByteRow32(acc, pix[sy*stride:sy*stride+sw], xs, true)
	}
}

func accumChromaHalfPair32(cbAcc, crAcc []uint32, cbRow, crRow []byte, xs []int, downscale bool) {
	n := len(cbAcc)
	if n == 0 {
		return
	}
	_ = crAcc[n-1]
	_ = xs[n]
	if downscale {
		x0 := xs[0]
		for x := range cbAcc {
			x1 := xs[x+1]
			// Complete chroma pairs [ix0, ix1) contribute twice; odd endpoints once.
			ix0, ix1 := (x0+1)>>1, x1>>1
			var scb, scr uint32
			if ix0 < ix1 {
				pb, pr := cbRow[ix0:ix1], crRow[ix0:ix1]
				_ = pr[len(pb)-1]
				for i := range pb {
					scb += uint32(pb[i])
					scr += uint32(pr[i])
				}
				scb <<= 1
				scr <<= 1
			}
			if x0&1 != 0 {
				lx := x0 >> 1
				scb += uint32(cbRow[lx])
				scr += uint32(crRow[lx])
			}
			if x1&1 != 0 {
				rx := x1 >> 1
				scb += uint32(cbRow[rx])
				scr += uint32(crRow[rx])
			}
			cbAcc[x] += scb
			crAcc[x] += scr
			x0 = x1
		}
		return
	}
	for x := range cbAcc {
		cx := xs[x] >> 1
		cbAcc[x] += uint32(cbRow[cx])
		crAcc[x] += uint32(crRow[cx])
	}
}

// writeYCbCrRow mirrors stdlib color.YCbCrToRGB's non-inlined integer math
// with branchless clamping so the pixel loop stays register-resident.
func writeYCbCrRow(dstRow []byte, yAcc, cbAcc, crAcc []uint32, xs []int, q int, inv0, inv1 uint64) {
	n := len(yAcc)
	if n == 0 {
		return
	}
	_ = xs[n]
	_ = cbAcc[n-1]
	_ = crAcc[n-1]
	x0 := xs[0]
	for x := range n {
		x1 := xs[x+1]
		dx := max(x1, x0+1) - x0
		x0 = x1
		inv := inv0
		if dx != q {
			inv = inv1
		}
		yy1 := int32((uint64(yAcc[x])*inv)>>shrinkRecipShift) * 0x10101
		cb1 := int32((uint64(cbAcc[x])*inv)>>shrinkRecipShift) - 128
		cr1 := int32((uint64(crAcc[x])*inv)>>shrinkRecipShift) - 128

		r := min(max((yy1+91881*cr1)>>16, 0), 255)
		g := min(max((yy1-22554*cb1-46802*cr1)>>16, 0), 255)
		b := min(max((yy1+116130*cb1)>>16, 0), 255)
		d := dstRow[x*4 : x*4+4 : x*4+4]
		d[0], d[1], d[2], d[3] = uint8(r), uint8(g), uint8(b), 255
	}
}

func accumRGBASWAR(acc [][2]uint64, pix []byte, stride, y0, y1 int, xs []int, sw int, downscale bool) {
	clear(acc)
	n := len(acc)
	if n == 0 {
		return
	}
	_ = xs[n]
	if downscale {
		for sy := y0; sy < y1; sy++ {
			row := pix[sy*stride : sy*stride+sw*4]
			b0 := xs[0] << 2
			for x := range acc {
				b1 := xs[x+1] << 2
				p := row[b0:b1]
				b0 = b1
				var rb, ga uint64
				for ; len(p) >= 16; p = p[16:] {
					v0 := binary.LittleEndian.Uint64(p)
					v1 := binary.LittleEndian.Uint64(p[8:])
					rb += (v0 & 0x00ff00ff00ff00ff) + (v1 & 0x00ff00ff00ff00ff)
					ga += ((v0 >> 8) & 0x00ff00ff00ff00ff) + ((v1 >> 8) & 0x00ff00ff00ff00ff)
				}
				if len(p) >= 8 {
					v := binary.LittleEndian.Uint64(p)
					rb += v & 0x00ff00ff00ff00ff
					ga += (v >> 8) & 0x00ff00ff00ff00ff
					p = p[8:]
				}
				if len(p) == 4 {
					v := uint64(binary.LittleEndian.Uint32(p))
					rb += v & 0x00ff00ff
					ga += (v >> 8) & 0x00ff00ff
				}
				acc[x][0] += rb
				acc[x][1] += ga
			}
		}
		return
	}
	for sy := y0; sy < y1; sy++ {
		row := pix[sy*stride : sy*stride+sw*4]
		for x := range acc {
			off := xs[x] << 2
			v := uint64(binary.LittleEndian.Uint32(row[off : off+4]))
			acc[x][0] += v & 0x00ff00ff
			acc[x][1] += (v >> 8) & 0x00ff00ff
		}
	}
}

func sumNRGBAAlphaBox(pix []byte, stride, y0, y1, x0, x1 int) (r, g, bl, a uint64) {
	for sy := y0; sy < y1; sy++ {
		p := pix[sy*stride+x0*4 : sy*stride+x1*4]
		for ; len(p) >= 8; p = p[8:] {
			pa0, pa1 := uint64(p[3]), uint64(p[7])
			r += uint64(p[0])*pa0 + uint64(p[4])*pa1
			g += uint64(p[1])*pa0 + uint64(p[5])*pa1
			bl += uint64(p[2])*pa0 + uint64(p[6])*pa1
			a += pa0 + pa1
		}
		if len(p) == 4 {
			pa := uint64(p[3])
			r, g, bl, a = r+uint64(p[0])*pa, g+uint64(p[1])*pa, bl+uint64(p[2])*pa, a+pa
		}
	}
	return r, g, bl, a
}

func divByAlphaSlow(d []byte, r, g, bl, a uint64, premul bool) {
	ha := a >> 1
	if premul {
		d[0] = uint8(min(255, (r*255+ha)/a))
		d[1] = uint8(min(255, (g*255+ha)/a))
		d[2] = uint8(min(255, (bl*255+ha)/a))
		return
	}
	d[0], d[1], d[2] = uint8((r+ha)/a), uint8((g+ha)/a), uint8((bl+ha)/a)
}

func writeWeightedRecip(d []byte, r, g, bl, a uint64) {
	ha := a >> 1
	invA := shrinkRecip(a)
	d[0] = uint8(((r + ha) * invA) >> shrinkRecipShift)
	d[1] = uint8(((g + ha) * invA) >> shrinkRecipShift)
	d[2] = uint8(((bl + ha) * invA) >> shrinkRecipShift)
}

func writePremulRecip(d []byte, r, g, bl, a uint64) {
	ha := a >> 1
	invA := shrinkRecip(a)
	// Clamping malformed premultiplied channels to a keeps numerator <= 255*a + a/2
	// and preserves min(255, (r*255+a/2)/a) saturation at 255.
	d[0] = uint8(((min(r, a)*255 + ha) * invA) >> shrinkRecipShift)
	d[1] = uint8(((min(g, a)*255 + ha) * invA) >> shrinkRecipShift)
	d[2] = uint8(((min(bl, a)*255 + ha) * invA) >> shrinkRecipShift)
}

// shrinkFast downscales src to w by h using area averaging with fast zero-alloc
// paths for JPEG (YCbCr) and PNG (NRGBA/RGBA/Paletted/Gray) images.
func shrinkFast(src image.Image, w, h int) (*image.NRGBA, bool) {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	if sw <= 0 || sh <= 0 || w <= 0 || h <= 0 {
		return dst, false
	}
	switch img := src.(type) {
	case *image.YCbCr:
		shrinkYCbCr(img, dst, b, sw, sh, w, h)
		return dst, false
	case *image.NRGBA:
		return dst, shrink4Byte(img.Pix, img.Stride, dst, sw, sh, w, h, false)
	case *image.RGBA:
		return dst, shrink4Byte(img.Pix, img.Stride, dst, sw, sh, w, h, true)
	case *image.Gray:
		shrinkGray(img, dst, sw, sh, w, h)
		return dst, false
	case *image.Paletted:
		return dst, shrinkPaletted(img, dst, sw, sh, w, h)
	default:
		hasAlpha := false
		for y := range h {
			y0 := b.Min.Y + shrinkCoord(y, sh, h)
			y1 := b.Min.Y + max(shrinkCoord(y+1, sh, h), shrinkCoord(y, sh, h)+1)
			dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+w*4]
			for x := range w {
				x0 := b.Min.X + shrinkCoord(x, sw, w)
				x1 := b.Min.X + max(shrinkCoord(x+1, sw, w), shrinkCoord(x, sw, w)+1)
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
				d := dstRow[x*4 : x*4+4 : x*4+4]
				if a > 0 {
					d[0], d[1], d[2] = uint8(min(255, (r*255+a/2)/a)), uint8(min(255, (g*255+a/2)/a)), uint8(min(255, (bl*255+a/2)/a))
				}
				d[3] = outA
			}
		}
		return dst, hasAlpha
	}
}

func shrink4Byte(pix []byte, stride int, dst *image.NRGBA, sw, sh, w, h int, premul bool) bool {
	var xBuf [shrinkTileW + 1]int
	var swarBuf [shrinkTileW][2]uint64
	q := max(1, sw/w)
	downscale := sw >= w
	hasAlpha := false

	for xStart := 0; xStart < w; xStart += shrinkTileW {
		tw := min(shrinkTileW, w-xStart)
		xs := fillXBounds(sw, w, xStart, tw, &xBuf)
		swarAcc := swarBuf[:tw]
		useSWAR := true

		for y := range h {
			y0 := shrinkCoord(y, sh, h)
			y1 := max(shrinkCoord(y+1, sh, h), y0+1)
			dy := y1 - y0
			n0, n1 := uint64(dy)*uint64(q), uint64(dy)*(uint64(q)+1)
			// Each 16-bit SWAR lane accumulates at most dy*ceil(dx/2) <= dy*((q+2)>>1) bytes.
			swarSafe := uint64(dy)*((uint64(q)+2)>>1) <= shrinkSWARMaxLanes
			dstRow := dst.Pix[y*dst.Stride+xStart*4 : y*dst.Stride+(xStart+tw)*4]

			if (premul || useSWAR) && swarSafe {
				inv0, inv1 := shrinkRecip(n0), shrinkRecip(n1)
				accumRGBASWAR(swarAcc, pix, stride, y0, y1, xs, sw, downscale)
				alphaBoxes := 0
				for x := range tw {
					x0 := xs[x]
					x1 := max(xs[x+1], x0+1)
					dx := x1 - x0
					n := uint64(dy) * uint64(dx)
					half := n >> 1
					inv := inv0
					if dx != q {
						inv = inv1
					}
					rb, ga := swarAcc[x][0], swarAcc[x][1]
					a := ((ga >> 16) & 0xffff) + (ga >> 48)
					d := dstRow[x*4 : x*4+4 : x*4+4]
					// When a == 255*n, every pixel is opaque so weighted/premul averages equal (sum+n/2)/n.
					if a == n*255 {
						r := (rb & 0xffff) + ((rb >> 32) & 0xffff)
						bl := ((rb >> 16) & 0xffff) + (rb >> 48)
						g := (ga & 0xffff) + ((ga >> 32) & 0xffff)
						d[0] = uint8(((r + half) * inv) >> shrinkRecipShift)
						d[1] = uint8(((g + half) * inv) >> shrinkRecipShift)
						d[2] = uint8(((bl + half) * inv) >> shrinkRecipShift)
						d[3] = 255
						continue
					}
					var r, g, bl uint64
					if premul {
						r = (rb & 0xffff) + ((rb >> 32) & 0xffff)
						bl = ((rb >> 16) & 0xffff) + (rb >> 48)
						g = (ga & 0xffff) + ((ga >> 32) & 0xffff)
					} else {
						alphaBoxes++
						r, g, bl, a = sumNRGBAAlphaBox(pix, stride, y0, y1, x0, x1)
					}
					outA := uint8(((a + half) * inv) >> shrinkRecipShift)
					if outA != 255 {
						hasAlpha = true
					}
					if a > 0 {
						if a <= shrinkRecipMaxN {
							if premul {
								writePremulRecip(d, r, g, bl, a)
							} else {
								writeWeightedRecip(d, r, g, bl, a)
							}
						} else {
							divByAlphaSlow(d, r, g, bl, a, premul)
						}
					}
					d[3] = outA
				}
				if !premul && alphaBoxes > tw>>1 {
					useSWAR = false
				}
				continue
			}

			fastDiv := n1 <= shrinkRecipMaxN
			var inv0, inv1 uint64
			if fastDiv {
				inv0, inv1 = shrinkRecip(n0), shrinkRecip(n1)
			}
			rowAllOpaque := true
			for x := range tw {
				x0 := xs[x]
				x1 := max(xs[x+1], x0+1)
				dx := x1 - x0
				n := uint64(dy) * uint64(dx)
				half := n >> 1
				var r, g, bl, a uint64
				if premul {
					for sy := y0; sy < y1; sy++ {
						p := pix[sy*stride+x0*4 : sy*stride+x1*4]
						for ; len(p) >= 4; p = p[4:] {
							r, g, bl, a = r+uint64(p[0]), g+uint64(p[1]), bl+uint64(p[2]), a+uint64(p[3])
						}
					}
				} else {
					r, g, bl, a = sumNRGBAAlphaBox(pix, stride, y0, y1, x0, x1)
					if a != n*255 {
						rowAllOpaque = false
					}
				}
				var outA uint8
				if fastDiv {
					inv := inv0
					if dx != q {
						inv = inv1
					}
					outA = uint8(((a + half) * inv) >> shrinkRecipShift)
				} else {
					outA = uint8((a + half) / n)
				}
				if outA != 255 {
					hasAlpha = true
				}
				d := dstRow[x*4 : x*4+4 : x*4+4]
				if a > 0 {
					if a <= shrinkRecipMaxN {
						if premul {
							writePremulRecip(d, r, g, bl, a)
						} else {
							writeWeightedRecip(d, r, g, bl, a)
						}
					} else {
						divByAlphaSlow(d, r, g, bl, a, premul)
					}
				}
				d[3] = outA
			}
			if !premul && rowAllOpaque {
				useSWAR = true
			}
		}
	}
	return hasAlpha
}

func shrinkGray(img *image.Gray, dst *image.NRGBA, sw, sh, w, h int) {
	var xBuf [shrinkTileW + 1]int
	var sumBuf [shrinkTileW]uint32
	q := max(1, sw/w)
	downscale := sw >= w
	stride, pix := img.Stride, img.Pix

	for xStart := 0; xStart < w; xStart += shrinkTileW {
		tw := min(shrinkTileW, w-xStart)
		xs := fillXBounds(sw, w, xStart, tw, &xBuf)
		acc := sumBuf[:tw]

		for y := range h {
			y0 := shrinkCoord(y, sh, h)
			y1 := max(shrinkCoord(y+1, sh, h), y0+1)
			dy := y1 - y0
			n0, n1 := uint64(dy)*uint64(q), uint64(dy)*(uint64(q)+1)
			dstRow := dst.Pix[y*dst.Stride+xStart*4 : y*dst.Stride+(xStart+tw)*4]
			if n1 <= shrinkRecipMaxN {
				inv0, inv1 := shrinkRecip(n0), shrinkRecip(n1)
				accumByteRows32(acc, pix, stride, y0, y1, xs, sw, downscale)
				_ = xs[tw]
				x0 := xs[0]
				for x := range tw {
					x1 := xs[x+1]
					dx := max(x1, x0+1) - x0
					x0 = x1
					inv := inv0
					if dx != q {
						inv = inv1
					}
					v := uint8((uint64(acc[x]) * inv) >> shrinkRecipShift)
					d := dstRow[x*4 : x*4+4 : x*4+4]
					d[0], d[1], d[2], d[3] = v, v, v, 255
				}
				continue
			}
			for x := range tw {
				x0 := xs[x]
				x1 := max(xs[x+1], x0+1)
				var sum uint64
				for sy := y0; sy < y1; sy++ {
					for _, b := range pix[sy*stride+x0 : sy*stride+x1] {
						sum += uint64(b)
					}
				}
				v := uint8(sum / (uint64(dy) * uint64(x1-x0)))
				d := dstRow[x*4 : x*4+4 : x*4+4]
				d[0], d[1], d[2], d[3] = v, v, v, 255
			}
		}
	}
}

// toNRGBA converts c to color.NRGBA by value so palette conversion avoids the
// per-entry interface boxing allocation of color.NRGBAModel.Convert on PNG/GIF
// color.RGBA palettes while preserving identical channel arithmetic.
func toNRGBA(c color.Color) color.NRGBA {
	if nc, ok := c.(color.NRGBA); ok {
		return nc
	}
	if rc, ok := c.(color.RGBA); ok && rc.A == 0xff {
		return color.NRGBA{R: rc.R, G: rc.G, B: rc.B, A: 0xff}
	}
	r, g, b, a := c.RGBA()
	switch a {
	case 0xffff:
		return color.NRGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(b >> 8), A: 0xff}
	case 0:
		return color.NRGBA{}
	default:
		return color.NRGBA{
			R: uint8(((r * 0xffff) / a) >> 8),
			G: uint8(((g * 0xffff) / a) >> 8),
			B: uint8(((b * 0xffff) / a) >> 8),
			A: uint8(a >> 8),
		}
	}
}

func shrinkPaletted(img *image.Paletted, dst *image.NRGBA, sw, sh, w, h int) bool {
	var xBuf [shrinkTileW + 1]int
	q := max(1, sw/w)
	stride, pix := img.Stride, img.Pix

	palN := min(len(img.Palette), 256)
	allOpaque := true
	var palAlpha [256][2]uint64
	var palOpaque [256]uint64
	for i := range palN {
		nc := toNRGBA(img.Palette[i])
		if nc.A != 255 {
			allOpaque = false
		}
		pa := uint64(nc.A)
		palOpaque[i] = uint64(nc.R) | uint64(nc.G)<<21 | uint64(nc.B)<<42
		palAlpha[i] = [2]uint64{
			(uint64(nc.R) * pa) | (uint64(nc.G)*pa)<<32,
			(uint64(nc.B) * pa) | pa<<32,
		}
	}
	palO, palA := palOpaque[:palN], palAlpha[:palN]

	if allOpaque {
		for xStart := 0; xStart < w; xStart += shrinkTileW {
			tw := min(shrinkTileW, w-xStart)
			xs := fillXBounds(sw, w, xStart, tw, &xBuf)
			for y := range h {
				y0 := shrinkCoord(y, sh, h)
				y1 := max(shrinkCoord(y+1, sh, h), y0+1)
				dy := y1 - y0
				n0, n1 := uint64(dy)*uint64(q), uint64(dy)*(uint64(q)+1)
				dstRow := dst.Pix[y*dst.Stride+xStart*4 : y*dst.Stride+(xStart+tw)*4]
				if n1 <= shrinkPalOpaqueMaxN {
					inv0, inv1 := shrinkRecip(n0), shrinkRecip(n1)
					for x := range tw {
						x0 := xs[x]
						x1 := max(xs[x+1], x0+1)
						dx := x1 - x0
						half := (uint64(dy) * uint64(dx)) >> 1
						inv := inv0
						if dx != q {
							inv = inv1
						}
						var sum uint64
						if palN == 256 {
							for sy := y0; sy < y1; sy++ {
								p := pix[sy*stride+x0 : sy*stride+x1]
								for ; len(p) >= 4; p = p[4:] {
									sum += palOpaque[p[0]] + palOpaque[p[1]] + palOpaque[p[2]] + palOpaque[p[3]]
								}
								for _, idx := range p {
									sum += palOpaque[idx]
								}
							}
						} else {
							for sy := y0; sy < y1; sy++ {
								for _, idx := range pix[sy*stride+x0 : sy*stride+x1] {
									sum += palO[idx]
								}
							}
						}
						d := dstRow[x*4 : x*4+4 : x*4+4]
						d[0] = uint8(((sum&0x1fffff + half) * inv) >> shrinkRecipShift)
						d[1] = uint8((((sum>>21)&0x1fffff + half) * inv) >> shrinkRecipShift)
						d[2] = uint8(((sum>>42 + half) * inv) >> shrinkRecipShift)
						d[3] = 255
					}
					continue
				}
				for x := range tw {
					x0 := xs[x]
					x1 := max(xs[x+1], x0+1)
					n := uint64(dy) * uint64(x1-x0)
					half := n >> 1
					var r, g, bl uint64
					for sy := y0; sy < y1; sy++ {
						for _, idx := range pix[sy*stride+x0 : sy*stride+x1] {
							pe := palO[idx]
							r, g, bl = r+pe&0x1fffff, g+(pe>>21)&0x1fffff, bl+pe>>42
						}
					}
					d := dstRow[x*4 : x*4+4 : x*4+4]
					d[0], d[1], d[2], d[3] = uint8((r+half)/n), uint8((g+half)/n), uint8((bl+half)/n), 255
				}
			}
		}
		return false
	}

	hasAlpha := false
	for xStart := 0; xStart < w; xStart += shrinkTileW {
		tw := min(shrinkTileW, w-xStart)
		xs := fillXBounds(sw, w, xStart, tw, &xBuf)
		for y := range h {
			y0 := shrinkCoord(y, sh, h)
			y1 := max(shrinkCoord(y+1, sh, h), y0+1)
			dy := y1 - y0
			n0, n1 := uint64(dy)*uint64(q), uint64(dy)*(uint64(q)+1)
			dstRow := dst.Pix[y*dst.Stride+xStart*4 : y*dst.Stride+(xStart+tw)*4]
			// Each 32-bit lane accumulates at most 65535 * 255^2 = 4,261,413,375 <= 2^32 - 1.
			if n1 <= shrinkRecipMaxN {
				inv0, inv1 := shrinkRecip(n0), shrinkRecip(n1)
				for x := range tw {
					x0 := xs[x]
					x1 := max(xs[x+1], x0+1)
					dx := x1 - x0
					half := (uint64(dy) * uint64(dx)) >> 1
					inv := inv0
					if dx != q {
						inv = inv1
					}
					var lo, hi uint64
					if palN == 256 {
						for sy := y0; sy < y1; sy++ {
							p := pix[sy*stride+x0 : sy*stride+x1]
							for ; len(p) >= 4; p = p[4:] {
								c0, c1, c2, c3 := palAlpha[p[0]], palAlpha[p[1]], palAlpha[p[2]], palAlpha[p[3]]
								lo += c0[0] + c1[0] + c2[0] + c3[0]
								hi += c0[1] + c1[1] + c2[1] + c3[1]
							}
							for _, idx := range p {
								c := palAlpha[idx]
								lo += c[0]
								hi += c[1]
							}
						}
					} else {
						for sy := y0; sy < y1; sy++ {
							for _, idx := range pix[sy*stride+x0 : sy*stride+x1] {
								c := palA[idx]
								lo += c[0]
								hi += c[1]
							}
						}
					}
					r, g, bl, a := lo&0xffffffff, lo>>32, hi&0xffffffff, hi>>32
					outA := uint8(((a + half) * inv) >> shrinkRecipShift)
					if outA != 255 {
						hasAlpha = true
					}
					d := dstRow[x*4 : x*4+4 : x*4+4]
					if a > 0 {
						if a <= shrinkRecipMaxN {
							writeWeightedRecip(d, r, g, bl, a)
						} else {
							divByAlphaSlow(d, r, g, bl, a, false)
						}
					}
					d[3] = outA
				}
				continue
			}
			for x := range tw {
				x0 := xs[x]
				x1 := max(xs[x+1], x0+1)
				n := uint64(dy) * uint64(x1-x0)
				half := n >> 1
				var r, g, bl, a uint64
				for sy := y0; sy < y1; sy++ {
					for _, idx := range pix[sy*stride+x0 : sy*stride+x1] {
						pe := palA[idx]
						r, g, bl, a = r+pe[0]&0xffffffff, g+pe[0]>>32, bl+pe[1]&0xffffffff, a+pe[1]>>32
					}
				}
				outA := uint8((a + half) / n)
				if outA != 255 {
					hasAlpha = true
				}
				d := dstRow[x*4 : x*4+4 : x*4+4]
				if a > 0 {
					divByAlphaSlow(d, r, g, bl, a, false)
				}
				d[3] = outA
			}
		}
	}
	return hasAlpha
}

func shrinkYCbCr(src *image.YCbCr, dst *image.NRGBA, b image.Rectangle, sw, sh, w, h int) {
	var xBuf [shrinkTileW + 1]int
	var yBuf, cbBuf, crBuf [shrinkTileW]uint32
	q := max(1, sw/w)
	downscale := sw >= w
	minX, minY, yStride, cStride := b.Min.X, b.Min.Y, src.YStride, src.CStride
	yPix, cbPix, crPix := src.Y, src.Cb, src.Cr
	fastSub := minX == 0 && minY == 0 && (src.SubsampleRatio == image.YCbCrSubsampleRatio420 ||
		src.SubsampleRatio == image.YCbCrSubsampleRatio422 ||
		src.SubsampleRatio == image.YCbCrSubsampleRatio444)
	cw := (sw + 1) >> 1

	for xStart := 0; xStart < w; xStart += shrinkTileW {
		tw := min(shrinkTileW, w-xStart)
		xs := fillXBounds(sw, w, xStart, tw, &xBuf)
		yAcc, cbAcc, crAcc := yBuf[:tw], cbBuf[:tw], crBuf[:tw]

		for y := range h {
			y0 := shrinkCoord(y, sh, h)
			y1 := max(shrinkCoord(y+1, sh, h), y0+1)
			dy := y1 - y0
			n0, n1 := uint64(dy)*uint64(q), uint64(dy)*(uint64(q)+1)
			dstRow := dst.Pix[y*dst.Stride+xStart*4 : y*dst.Stride+(xStart+tw)*4]

			if fastSub && n1 <= shrinkRecipMaxN {
				inv0, inv1 := shrinkRecip(n0), shrinkRecip(n1)
				accumByteRows32(yAcc, yPix, yStride, y0, y1, xs, sw, downscale)
				switch src.SubsampleRatio {
				case image.YCbCrSubsampleRatio420:
					clear(cbAcc)
					clear(crAcc)
					iy0, iy1 := (y0+1)>>1, y1>>1
					if iy0 < iy1 {
						for cy := iy0; cy < iy1; cy++ {
							cOff := cy * cStride
							accumChromaHalfPair32(cbAcc, crAcc, cbPix[cOff:cOff+cw], crPix[cOff:cOff+cw], xs, downscale)
						}
						for x := range tw {
							cbAcc[x] <<= 1
							crAcc[x] <<= 1
						}
					}
					if y0&1 != 0 {
						cOff := (y0 >> 1) * cStride
						accumChromaHalfPair32(cbAcc, crAcc, cbPix[cOff:cOff+cw], crPix[cOff:cOff+cw], xs, downscale)
					}
					if y1&1 != 0 {
						cOff := (y1 >> 1) * cStride
						accumChromaHalfPair32(cbAcc, crAcc, cbPix[cOff:cOff+cw], crPix[cOff:cOff+cw], xs, downscale)
					}
				case image.YCbCrSubsampleRatio422:
					clear(cbAcc)
					clear(crAcc)
					for sy := y0; sy < y1; sy++ {
						cOff := sy * cStride
						accumChromaHalfPair32(cbAcc, crAcc, cbPix[cOff:cOff+cw], crPix[cOff:cOff+cw], xs, downscale)
					}
				case image.YCbCrSubsampleRatio444:
					accumByteRows32(cbAcc, cbPix, cStride, y0, y1, xs, sw, downscale)
					accumByteRows32(crAcc, crPix, cStride, y0, y1, xs, sw, downscale)
				}
				writeYCbCrRow(dstRow, yAcc, cbAcc, crAcc, xs, q, inv0, inv1)
				continue
			}

			for x := range tw {
				x0 := xs[x]
				x1 := max(xs[x+1], x0+1)
				var sumY, sumCb, sumCr uint64
				for sy := y0; sy < y1; sy++ {
					yRow := yPix[sy*yStride:]
					for sx := x0; sx < x1; sx++ {
						ci := src.COffset(minX+sx, minY+sy)
						sumY += uint64(yRow[sx])
						sumCb += uint64(cbPix[ci])
						sumCr += uint64(crPix[ci])
					}
				}
				n := uint64(dy) * uint64(x1-x0)
				r, g, bl := color.YCbCrToRGB(uint8(sumY/n), uint8(sumCb/n), uint8(sumCr/n))
				d := dstRow[x*4 : x*4+4 : x*4+4]
				d[0], d[1], d[2], d[3] = r, g, bl, 255
			}
		}
	}
}
