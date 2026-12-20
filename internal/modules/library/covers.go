package library

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/shelf/internal/modules/library/tagio"
	"github.com/tikhonp/shelf/internal/platform/web"
)

const (
	coverMax      = 1000
	uploadLimit   = 32 << 20
	judgeTimeout  = 20 * time.Second
	uploadKeep    = 24 * time.Hour
	judgeCacheMax = 4096
	BadCover      = Kind("bad_cover")
)

var (
	coverID         = regexp.MustCompile(`^[0-9a-f]{64}$`)
	coverName       = regexp.MustCompile(`(?i)^cover\.(jpe?g|png|gif|webp|bmp|avif)$`)
	storeExts       = []string{".jpg", ".png", ".bin"}
	errCorrupt      = errors.New("ffmpeg can't decode the picture")
	errCoverChanged = errors.New("library: cover changed during read")
)

func (*Module) BodyLimits() map[string]int64 {
	return map[string]int64{
		"/api/library/covers":                  uploadLimit,
		"/api/library/albums/:id/save":         8 << 20,
		"/api/library/uploads/:id/files/:file": uploadChunkLimit,
	}
}

type coverStore struct{ dir string }

func hashOf(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func storeExt(b []byte) string {
	if ext := map[string]string{"image/jpeg": ".jpg", "image/png": ".png"}[http.DetectContentType(b)]; ext != "" {
		return ext
	}
	return ".bin"
}

func (cs coverStore) put(b []byte) (string, error) {
	id := hashOf(b)
	p := filepath.Join(cs.dir, id+storeExt(b))
	if _, err := os.Stat(p); err == nil {
		return id, nil
	}
	if err := os.MkdirAll(cs.dir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(cs.dir, ".put-*")
	if err != nil {
		return "", err
	}
	if _, err = tmp.Write(b); err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), p)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return id, err
}

func (cs coverStore) exists(id string) bool {
	if !coverID.MatchString(id) {
		return false
	}
	for _, ext := range storeExts {
		if _, err := os.Stat(filepath.Join(cs.dir, id+ext)); err == nil {
			return true
		}
	}
	return false
}

func (cs coverStore) get(id string) ([]byte, error) {
	if !coverID.MatchString(id) {
		return nil, errNotFound
	}
	for _, ext := range storeExts {
		if b, err := os.ReadFile(filepath.Join(cs.dir, id+ext)); err == nil {
			return b, nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	return nil, errNotFound
}

func (cs coverStore) sweep(used map[string]bool, now time.Time) (int, error) {
	entries, err := os.ReadDir(cs.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range entries {
		id := strings.TrimSuffix(e.Name(), path.Ext(e.Name()))
		if !coverID.MatchString(id) || used[id] {
			continue
		}
		if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) >= uploadKeep {
			if os.Remove(filepath.Join(cs.dir, e.Name())) == nil {
				n++
			}
		}
	}
	return n, nil
}

func coverHash(b []byte) string {
	if b == nil {
		return ""
	}
	return hashOf(b)
}

type imageInfo struct {
	ID     string `json:"id"`
	MIME   string `json:"mime"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Size   int    `json:"size"`
}

func inspect(b []byte) (imageInfo, error) {
	mime := http.DetectContentType(b)
	if mime != "image/jpeg" && mime != "image/png" {
		return imageInfo{}, fmt.Errorf("%w: a cover is JPEG or PNG, not %s", tagio.ErrRefused, mime)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil {
		return imageInfo{}, fmt.Errorf("%w: the image can't be read: %w", tagio.ErrRefused, err)
	}
	return imageInfo{ID: hashOf(b), MIME: mime, Width: cfg.Width, Height: cfg.Height, Size: len(b)}, nil
}

func embedded(b []byte) ([]byte, error) {
	info, err := inspect(b)
	if err != nil {
		return nil, err
	}
	if info.Width <= coverMax && info.Height <= coverMax {
		return b, nil
	}
	src, _, err := image.Decode(bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("%w: the image can't be read: %w", tagio.ErrRefused, err)
	}
	w, h := fitDimensions(info.Width, info.Height, coverMax)
	dst := shrink(src, w, h)
	var out bytes.Buffer
	if info.MIME == "image/png" {
		err = png.Encode(&out, dst)
	} else {
		err = jpeg.Encode(&out, dst, &jpeg.Options{Quality: 90})
	}
	return out.Bytes(), err
}

// shrink scales src down to w by h, each pixel the straight-channel average of
// the source pixels it covers, preserving persisted embedded-cover hashes.
func shrink(src image.Image, w, h int) *image.NRGBA {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		y0, y1 := b.Min.Y+y*sh/h, b.Min.Y+max((y+1)*sh/h, y*sh/h+1)
		for x := range w {
			x0, x1 := b.Min.X+x*sw/w, b.Min.X+max((x+1)*sw/w, x*sw/w+1)
			var r, g, bl, a, n uint64
			for sy := y0; sy < y1; sy++ {
				for sx := x0; sx < x1; sx++ {
					c := color.NRGBAModel.Convert(src.At(sx, sy)).(color.NRGBA)
					r, g, bl, a = r+uint64(c.R), g+uint64(c.G), bl+uint64(c.B), a+uint64(c.A)
					n++
				}
			}
			dst.SetNRGBA(x, y, color.NRGBA{R: uint8(r / n), G: uint8(g / n), B: uint8(bl / n), A: uint8(a / n)})
		}
	}
	return dst
}

func (m *Module) embeddedCover(uploadID string, full []byte) ([]byte, error) {
	if uploadID != "" && m.embCache != nil {
		if b, ok := m.embCache.get(uploadID); ok {
			return b.data, nil
		}
	}
	emb, err := embedded(full)
	if err != nil {
		return nil, err
	}
	if uploadID != "" && m.embCache != nil {
		m.embCache.put(uploadID, thumbBlob{data: emb})
	}
	return emb, nil
}

type judgeFileVerdict struct {
	hash string
	msg  string
}

func (m *Module) judge(ctx context.Context, b []byte) error { return m.judgeHash(ctx, hashOf(b), b) }

func (m *Module) judgeHash(ctx context.Context, h string, b []byte) error {
	key := m.FFmpeg + "\x00" + h
	m.judgeMu.Lock()
	msg, ok := m.judgeRes[key]
	m.judgeMu.Unlock()
	if ok {
		switch msg {
		case "":
			return nil
		case "\x00":
			return errCorrupt
		default:
			return fmt.Errorf("%w: %s", errCorrupt, msg)
		}
	}
	jctx, cancel := context.WithTimeout(ctx, judgeTimeout)
	defer cancel()
	cmd := exec.CommandContext(jctx, m.FFmpeg, "-nostdin", "-v", "error", "-i", "pipe:0", "-f", "null", "-")
	cmd.Stdin = bytes.NewReader(b)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if jctx.Err() != nil {
		return jctx.Err()
	}
	put := func(v string) {
		m.judgeMu.Lock()
		if m.judgeRes == nil {
			m.judgeRes = map[string]string{}
		}
		if len(m.judgeRes) >= judgeCacheMax {
			clear(m.judgeRes)
		}
		m.judgeRes[key] = v
		m.judgeMu.Unlock()
	}
	if out := strings.TrimSpace(stderr.String()); out != "" {
		line, _, _ := strings.Cut(out, "\n")
		put(line)
		return fmt.Errorf("%w: %s", errCorrupt, line)
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		put("\x00")
		return errCorrupt
	}
	if err == nil {
		put("")
	}
	return err
}

func (m *Module) albumCovers(folder string, paths []string) (from []string, pics [][]byte) {
	return m.albumCoversFor(folder, paths, paths)
}

func (m *Module) albumCoversFor(folder string, allPaths, frontPaths []string) (from []string, pics [][]byte) {
	seen := map[string]bool{}
	add := func(src string, b []byte) {
		if b != nil {
			if h := hashOf(b); !seen[h] {
				seen[h] = true
				from, pics = append(from, src), append(pics, b)
			}
		}
	}
	for _, dir := range albumFolders(folder, allPaths) {
		checker, skipAll := ignoreForDir(m.root, dir)
		if skipAll {
			continue
		}
		for _, name := range m.folderCovers(dir) {
			if rel := path.Join(dir, name); !checker.ignored(rel) {
				if b, err := os.ReadFile(m.abs(rel)); err == nil {
					add(rel, b)
				}
			}
		}
	}
	sorted := slices.Clone(frontPaths)
	slices.Sort(sorted)
	for _, p := range sorted {
		if b, err := tagio.FrontCover(m.abs(p)); err == nil {
			add(p, b)
		}
	}
	return from, pics
}

func (m *Module) badCoversFor(ctx context.Context, folder string, allPaths, frontPaths []string) []string {
	var bad []string
	seen := map[string]bool{}
	cacheFile := func(key string, v judgeFileVerdict) {
		m.judgeMu.Lock()
		if m.judgeFileRes == nil {
			m.judgeFileRes = map[string]judgeFileVerdict{}
		}
		if len(m.judgeFileRes) >= judgeCacheMax {
			clear(m.judgeFileRes)
		}
		m.judgeFileRes[key] = v
		m.judgeMu.Unlock()
	}
	for _, dir := range albumFolders(folder, allPaths) {
		checker, skipAll := ignoreForDir(m.root, dir)
		if skipAll {
			continue
		}
		for _, name := range m.folderCovers(dir) {
			rel := path.Join(dir, name)
			if checker.ignored(rel) {
				continue
			}
			abs := m.abs(rel)
			var statKey, stampBefore string
			if st, err := os.Stat(abs); err == nil && st.Mode().IsRegular() {
				if stamp, stable := tagio.FileStamp(st); stable {
					stampBefore, statKey = stamp, m.FFmpeg+"\x00"+abs+"\x00"+stamp
					m.judgeMu.Lock()
					v, ok := m.judgeFileRes[statKey]
					m.judgeMu.Unlock()
					if ok {
						if !seen[v.hash] {
							seen[v.hash] = true
							if v.msg != "" {
								bad = append(bad, rel)
							}
						}
						continue
					}
				}
			}
			b, err := os.ReadFile(abs)
			if err != nil {
				continue
			}
			h := hashOf(b)
			if seen[h] {
				continue
			}
			seen[h] = true
			err = m.judgeHash(ctx, h, b)
			canCache := statKey != ""
			if canCache {
				if stAfter, sErr := os.Stat(abs); sErr != nil || tagio.FileIdentity(stAfter) != stampBefore {
					canCache = false
				}
			}
			if errors.Is(err, errCorrupt) {
				if canCache {
					cacheFile(statKey, judgeFileVerdict{hash: h, msg: err.Error()})
				}
				bad = append(bad, rel)
			} else if err != nil {
				m.log.Warn("library: judge a cover", "error", err)
				return nil
			} else if canCache {
				cacheFile(statKey, judgeFileVerdict{hash: h})
			}
		}
	}
	sorted := slices.Clone(frontPaths)
	slices.Sort(sorted)
	for _, p := range sorted {
		b, err := tagio.FrontCover(m.abs(p))
		if err != nil || b == nil {
			continue
		}
		h := hashOf(b)
		if seen[h] {
			continue
		}
		seen[h] = true
		if err := m.judgeHash(ctx, h, b); errors.Is(err, errCorrupt) {
			bad = append(bad, p)
		} else if err != nil {
			m.log.Warn("library: judge a cover", "error", err)
			return nil
		}
	}
	return bad
}

func (m *Module) repair(c *echo.Context) error {
	id, err := idParam(c, "album")
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	row, err := m.store.album(ctx, id)
	if errors.Is(err, errNotFound) {
		return echo.NewHTTPError(http.StatusNotFound, "no such album")
	}
	if err != nil {
		return err
	}
	files, err := m.store.albumFiles(ctx, id)
	if err != nil {
		return err
	}
	_, pics := m.albumCovers(row.Folder, pathsOf(files))
	var good, bad []byte
	for _, b := range pics {
		switch err := m.judge(ctx, b); {
		case err == nil && good == nil:
			good = b
		case errors.Is(err, errCorrupt) && bad == nil:
			bad = b
		case err != nil && !errors.Is(err, errCorrupt):
			return err
		}
	}
	switch {
	case bad == nil:
		return echo.NewHTTPError(http.StatusUnprocessableEntity, "no cover of this album is damaged")
	case good == nil:
		fixed, err := m.reencode(ctx, bad)
		if err != nil || m.judge(ctx, fixed) != nil || len(fixed) == 0 {
			return echo.NewHTTPError(http.StatusUnprocessableEntity, "ffmpeg can't repair this cover; upload another")
		}
		good = fixed
	}
	info, err := inspect(good)
	if err != nil {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, "the album's good cover is neither JPEG nor PNG; upload another")
	}
	if _, err := m.covers.put(good); err != nil {
		return err
	}
	return c.JSON(http.StatusCreated, info)
}

func (m *Module) reencode(ctx context.Context, b []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, judgeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, m.FFmpeg, "-nostdin", "-v", "error", "-i", "pipe:0", "-frames:v", "1",
		"-c:v", "mjpeg", "-q:v", "2", "-f", "image2pipe", "pipe:1")
	cmd.Stdin = bytes.NewReader(b)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func (m *Module) damaged(ctx context.Context, rel string) bool {
	b, err := os.ReadFile(m.abs(rel))
	return err == nil && errors.Is(m.judge(ctx, b), errCorrupt)
}

func (m *Module) folderCoversErr(folder string) ([]string, error) {
	entries, err := os.ReadDir(m.abs(folder))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.Type().IsRegular() && coverName.MatchString(e.Name()) {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

func (m *Module) folderCovers(folder string) []string {
	out, _ := m.folderCoversErr(folder)
	return out
}

func fileHash(p string) (string, []byte, error) {
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	return hashOf(b), b, nil
}

func (m *Module) upload(c *echo.Context) error {
	b, err := io.ReadAll(c.Request().Body)
	if err != nil {
		return err
	}
	info, err := inspect(b)
	if err != nil {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, strings.TrimPrefix(err.Error(), tagio.ErrRefused.Error()+": "))
	}
	if _, err := m.covers.put(b); err != nil {
		return err
	}
	return c.JSON(http.StatusCreated, info)
}

func parseCoverSize(c *echo.Context) (int, error) {
	v := c.QueryParam("size")
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > thumbMaxRequested {
		return 0, echo.NewHTTPError(http.StatusBadRequest, "size must be 1 to "+strconv.Itoa(thumbMaxRequested))
	}
	return thumbBucket(n), nil
}

func coverETag(version string, bucket int) string {
	if bucket > 0 {
		return `"` + version + `-s` + strconv.Itoa(bucket) + `"`
	}
	return `"` + version + `"`
}

func etagHasWildcard(inm string) bool {
	for part := range strings.SplitSeq(inm, ",") {
		if strings.TrimSpace(part) == "*" {
			return true
		}
	}
	return false
}

func (m *Module) coverClock() time.Time {
	if m.thumbs != nil {
		return m.thumbs.clock()
	}
	return time.Now()
}

// sendCoverBlob writes a cover or thumbnail response with ETag/Cache-Control and 304 handling.
func sendCoverBlob(c *echo.Context, inm string, wildcard bool, etag, cc string, data []byte, mime string, fallback bool) error {
	h := c.Response().Header()
	if fallback {
		h.Set("Cache-Control", "private, no-cache")
		if wildcard {
			return c.NoContent(http.StatusNotModified)
		}
		return c.Blob(http.StatusOK, mime, data)
	}
	h.Set("Cache-Control", cc)
	if etag != "" {
		h.Set("ETag", etag)
		if web.ETagMatches(inm, etag) {
			return c.NoContent(http.StatusNotModified)
		}
	} else if wildcard {
		return c.NoContent(http.StatusNotModified)
	}
	return c.Blob(http.StatusOK, mime, data)
}

func (m *Module) getCover(c *echo.Context) error {
	bucket, err := parseCoverSize(c)
	if err != nil {
		return err
	}
	id := c.Param("id")
	if !m.covers.exists(id) {
		return echo.NewHTTPError(http.StatusNotFound, "no such cover")
	}
	inm := strings.Join(c.Request().Header.Values("If-None-Match"), ",")
	wildcard := etagHasWildcard(inm)
	etag := coverETag(id, bucket)
	const cc = "private, max-age=31536000, immutable"
	if (bucket <= 0 || !wildcard) && web.ETagMatches(inm, etag) {
		c.Response().Header().Set("Cache-Control", cc)
		c.Response().Header().Set("ETag", etag)
		return c.NoContent(http.StatusNotModified)
	}
	if bucket > 0 && m.thumbs != nil {
		blob, err := m.thumbs.get(c.Request().Context(), "stored:"+id, bucket, func() ([]byte, error) { return m.covers.get(id) }, m.FFmpeg)
		if errors.Is(err, errNotFound) {
			return echo.NewHTTPError(http.StatusNotFound, "no such cover")
		}
		if err != nil {
			return err
		}
		return sendCoverBlob(c, inm, wildcard, etag, cc, blob.data, blob.mime, blob.fallback)
	}
	b, err := m.covers.get(id)
	if errors.Is(err, errNotFound) {
		return echo.NewHTTPError(http.StatusNotFound, "no such cover")
	}
	if err != nil {
		return err
	}
	return sendCoverBlob(c, inm, wildcard, etag, cc, b, detectImageMIME(b), false)
}

func (m *Module) albumCover(c *echo.Context) error {
	bucket, err := parseCoverSize(c)
	if err != nil {
		return err
	}
	id, err := idParam(c, "album")
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	row, err := m.store.album(ctx, id)
	if errors.Is(err, errNotFound) {
		return echo.NewHTTPError(http.StatusNotFound, "no such album")
	}
	if err != nil {
		return err
	}
	files, err := m.store.albumFiles(ctx, id)
	if err != nil {
		return err
	}
	inm := strings.Join(c.Request().Header.Values("If-None-Match"), ",")
	wildcard := etagHasWildcard(inm)
	reqV := c.QueryParam("v")
	rules := m.currentRules()
	dirs := albumFolders(row.Folder, pathsOf(files))
	now := m.coverClock()

	serveStable := func(version string, load func() ([]byte, error)) (bool, error) {
		etag := coverETag(version, bucket)
		cc := "private, no-cache"
		if reqV != "" && reqV == version {
			cc = "private, max-age=31536000, immutable"
		}
		if !wildcard && web.ETagMatches(inm, etag) {
			c.Response().Header().Set("Cache-Control", cc)
			c.Response().Header().Set("ETag", etag)
			return true, c.NoContent(http.StatusNotModified)
		}
		var data []byte
		var mime string
		var fallback bool
		if bucket > 0 && m.thumbs != nil {
			blob, err := m.thumbs.get(ctx, "album:"+version, bucket, load, m.FFmpeg)
			if errors.Is(err, errNotFound) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			data, mime, fallback = blob.data, blob.mime, blob.fallback
		} else {
			b, err := load()
			if errors.Is(err, errNotFound) || (err == nil && len(b) == 0) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			data, mime = b, detectImageMIME(b)
		}
		return true, sendCoverBlob(c, inm, wildcard, etag, cc, data, mime, fallback)
	}

	serveDirect := func(raw []byte, unstable bool) error {
		if len(raw) == 0 {
			return echo.NewHTTPError(http.StatusNotFound, "the album has no cover")
		}
		var etag string
		var contentHash string
		if unstable {
			contentHash = hashOf(raw)
			etag = coverETag(contentHash[:16], bucket)
			if (bucket <= 0 || !wildcard) && web.ETagMatches(inm, etag) {
				c.Response().Header().Set("Cache-Control", "private, no-cache")
				c.Response().Header().Set("ETag", etag)
				return c.NoContent(http.StatusNotModified)
			}
		}
		data, mime, fallback := raw, detectImageMIME(raw), false
		if bucket > 0 {
			if unstable && m.thumbs != nil {
				blob, err := m.thumbs.get(ctx, "content:"+contentHash, bucket, func() ([]byte, error) { return raw, nil }, m.FFmpeg)
				if err != nil {
					return err
				}
				data, mime, fallback = blob.data, blob.mime, blob.fallback
			} else {
				var cacheable bool
				data, mime, cacheable = renderThumb(ctx, raw, bucket, m.FFmpeg)
				fallback = !cacheable
			}
		}
		return sendCoverBlob(c, inm, wildcard, etag, "private, no-cache", data, mime, fallback)
	}

	tryCandidate := func(kind, rel string, readRaw func() ([]byte, error), readChecked func(idBefore string) ([]byte, error)) (bool, error) {
		abs := m.abs(rel)
		for attempt := range 2 {
			st, err := os.Stat(abs)
			if err != nil || !st.Mode().IsRegular() {
				return false, nil
			}
			if _, stable := tagio.FileStampAt(st, now); !stable {
				b, err := readRaw()
				if err != nil || len(b) == 0 {
					return false, nil
				}
				return true, serveDirect(b, true)
			}
			idBefore := tagio.FileIdentity(st)
			served, err := serveStable(coverVersion(kind, rel, idBefore), func() ([]byte, error) { return readChecked(idBefore) })
			if errors.Is(err, errCoverChanged) {
				if attempt == 0 {
					continue
				}
				if b, rErr := readRaw(); rErr == nil && len(b) > 0 {
					return true, serveDirect(b, false)
				}
				return false, nil
			}
			return served, err
		}
		return false, nil
	}

	names := map[string][]string{}
	for _, dir := range dirs {
		names[dir] = m.folderImageNames(dir)
	}
	for _, p := range rules.CoverNames() {
		for _, dir := range dirs {
			for _, name := range names[dir] {
				if ok, _ := path.Match(p, strings.ToLower(name)); !ok {
					continue
				}
				rel := path.Join(dir, name)
				abs := m.abs(rel)
				served, err := tryCandidate("file", rel, func() ([]byte, error) { return os.ReadFile(abs) }, func(idBefore string) ([]byte, error) {
					fh, err := os.Open(abs)
					if err != nil {
						return nil, errNotFound
					}
					defer func() { _ = fh.Close() }()
					if stOpen, err := fh.Stat(); err != nil || !stOpen.Mode().IsRegular() {
						return nil, errNotFound
					} else if tagio.FileIdentity(stOpen) != idBefore {
						return nil, errCoverChanged
					}
					b, err := io.ReadAll(fh)
					if err != nil {
						return nil, errNotFound
					}
					if stAfter, err := fh.Stat(); err != nil || tagio.FileIdentity(stAfter) != idBefore {
						return nil, errCoverChanged
					}
					return b, nil
				})
				if err != nil || served {
					return err
				}
			}
		}
	}
	if rules.EmbeddedCovers() {
		sorted := slices.Clone(files)
		slices.SortFunc(sorted, func(a, b *file) int { return strings.Compare(a.Path, b.Path) })
		for _, f := range sorted {
			abs := m.abs(f.Path)
			served, err := tryCandidate("embed", f.Path, func() ([]byte, error) { return tagio.FrontCover(abs) }, func(idBefore string) ([]byte, error) {
				b, err := tagio.FrontCover(abs)
				if err != nil || len(b) == 0 {
					return nil, errNotFound
				}
				if stAfter, err := os.Stat(abs); err != nil || tagio.FileIdentity(stAfter) != idBefore {
					return nil, errCoverChanged
				}
				return b, nil
			})
			if err != nil || served {
				return err
			}
		}
	}
	return echo.NewHTTPError(http.StatusNotFound, "the album has no cover")
}

func (m *Module) shownCover(folder string, files []*file) []byte {
	rules := m.currentRules()
	paths := pathsOf(files)
	dirs := albumFolders(folder, paths)
	names := map[string][]string{}
	for _, dir := range dirs {
		names[dir] = m.folderImageNames(dir)
	}
	for _, p := range rules.CoverNames() {
		for _, dir := range dirs {
			for _, name := range names[dir] {
				if ok, _ := path.Match(p, strings.ToLower(name)); ok {
					if b, err := os.ReadFile(m.abs(path.Join(dir, name))); err == nil {
						return b
					}
				}
			}
		}
	}
	if rules.EmbeddedCovers() {
		slices.Sort(paths)
		for _, p := range paths {
			if b, err := tagio.FrontCover(m.abs(p)); err == nil && b != nil {
				return b
			}
		}
	}
	return nil
}

func (m *Module) folderImageNames(folder string) []string {
	checker, skipAll := ignoreForDir(m.root, folder)
	if skipAll {
		return nil
	}
	entries, err := os.ReadDir(m.abs(folder))
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		n := e.Name()
		if e.Type().IsRegular() && !dotEntry(n) && imageExts[strings.ToLower(path.Ext(n))] && !checker.ignored(path.Join(folder, n)) {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}
