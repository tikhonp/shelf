package tagio

import (
	"cmp"
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.senan.xyz/taglib"
)

const (
	frontCover        = "Front Cover"
	fileCacheEntries  = 4096
	racilyCleanWindow = 2 * time.Second
)

var ErrNotAudio = errors.New("not an audio file shelf knows")

type File struct {
	Path     string
	Format   *Format
	Size     int64
	ModTime  time.Time
	Tags     map[string][]string
	Pictures []Picture
	Audio    Audio
}

type Picture struct {
	Type        string
	Description string
	MIME        string
}

type Audio struct {
	Codec      string
	Length     time.Duration
	Channels   uint
	SampleRate uint
	BitDepth   uint
	BitRate    uint
}

// guard catches panics from go-taglib's WASM module so one bad file fails alone.
func guard[T any](op, path string, fn func() (T, error)) (v T, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%s %s: taglib panicked: %v", op, path, r)
		}
	}()
	if v, err = fn(); err != nil {
		err = fmt.Errorf("%s %s: %w", op, path, err)
	}
	return v, err
}

func readTags(path string) (map[string][]string, error) {
	return guard("read tags", path, func() (map[string][]string, error) { return taglib.ReadTags(path) })
}

func readProperties(path string) (taglib.Properties, error) {
	return guard("read properties", path, func() (taglib.Properties, error) { return taglib.ReadProperties(path) })
}

func readImage(path string, index int) ([]byte, error) {
	return guard("read picture", path, func() ([]byte, error) { return taglib.ReadImageOptions(path, index) })
}

func writeTags(path string, ops map[string][]string) error {
	_, err := guard("write tags", path, func() (struct{}, error) { return struct{}{}, taglib.WriteTags(path, ops, 0) })
	return err
}

func writeImage(path string, data []byte, index int, desc, mime string) error {
	_, err := guard("write picture", path, func() (struct{}, error) {
		return struct{}{}, taglib.WriteImageOptions(path, data, index, frontCover, desc, mime)
	})
	return err
}

func validKey(k string) bool   { return k != "" && !strings.ContainsAny(k, "\t\v\x00=") }
func validValue(v string) bool { return v != "" && !strings.ContainsAny(v, "\v\x00") }

type fileStamp struct {
	dev, ino             uint64
	size, modNS, ctimeNS int64
}

func (s fileStamp) key() string {
	return fmt.Sprintf("%d:%d:%d:%d:%d", s.dev, s.ino, s.size, s.modNS, s.ctimeNS)
}

func FileIdentity(fi os.FileInfo) string {
	if st, ok := fileStampOf(fi); ok {
		return st.key()
	}
	return fmt.Sprintf("%d:%d", fi.Size(), fi.ModTime().UnixNano())
}

func FileStamp(fi os.FileInfo) (string, bool) { return FileStampAt(fi, time.Now()) }

func FileStampAt(fi os.FileInfo, at time.Time) (string, bool) {
	st, ok := fileStampOf(fi)
	if !ok || at.Sub(time.Unix(0, st.ctimeNS)) <= racilyCleanWindow {
		return "", false
	}
	return st.key(), true
}

type fileCacheEntry struct {
	path  string
	stamp fileStamp
	file  File
}

type fileCache struct {
	mu    sync.Mutex
	limit int
	now   func() time.Time
	order *list.List
	items map[string]*list.Element
}

var globalFileCache = newFileCache(fileCacheEntries)

func newFileCache(limit int) *fileCache {
	return &fileCache{limit: limit, now: time.Now, order: list.New(), items: map[string]*list.Element{}}
}

func (c *fileCache) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *fileCache) stableStamp(st os.FileInfo, at time.Time) (fileStamp, bool) {
	stamp, ok := fileStampOf(st)
	if !ok || at.Sub(time.Unix(0, stamp.ctimeNS)) <= racilyCleanWindow {
		return fileStamp{}, false
	}
	return stamp, true
}

func (c *fileCache) get(path string, st os.FileInfo) (File, bool) {
	stamp, ok := c.stableStamp(st, c.clock())
	if !ok {
		return File{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[path]
	if !ok {
		return File{}, false
	}
	ent := el.Value.(*fileCacheEntry)
	if ent.stamp != stamp {
		return File{}, false
	}
	c.order.MoveToFront(el)
	return cloneFile(ent.file), true
}

func (c *fileCache) put(path string, before, after os.FileInfo, readStart time.Time, f File) {
	stampBefore, ok := c.stableStamp(before, readStart)
	if !ok {
		return
	}
	if stampAfter, ok := fileStampOf(after); !ok || stampAfter != stampBefore {
		return
	}
	saved := cloneFile(f)
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[path]; ok {
		ent := el.Value.(*fileCacheEntry)
		ent.stamp, ent.file = stampBefore, saved
		c.order.MoveToFront(el)
		return
	}
	c.items[path] = c.order.PushFront(&fileCacheEntry{path: path, stamp: stampBefore, file: saved})
	for len(c.items) > c.limit {
		back := c.order.Back()
		if back == nil {
			break
		}
		delete(c.items, back.Value.(*fileCacheEntry).path)
		c.order.Remove(back)
	}
}

func (c *fileCache) invalidate(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[path]; ok {
		delete(c.items, path)
		c.order.Remove(el)
	}
}

func cloneFile(f File) File {
	out := f
	if f.Tags != nil {
		out.Tags = make(map[string][]string, len(f.Tags))
		for k, vs := range f.Tags {
			out.Tags[k] = slices.Clone(vs)
		}
	}
	out.Pictures = slices.Clone(f.Pictures)
	return out
}

type ReadCache struct {
	files  map[string]cachedFile
	covers map[string]cachedCover
	reads  int
}

type cachedFile struct {
	file File
	err  error
}

type cachedCover struct {
	data []byte
	err  error
}

func NewReadCache() *ReadCache {
	return &ReadCache{files: map[string]cachedFile{}, covers: map[string]cachedCover{}}
}

func (c *ReadCache) Read(path string) (File, error) {
	if hit, ok := c.files[path]; ok {
		return hit.file, hit.err
	}
	c.reads++
	f, err := Read(path)
	c.files[path] = cachedFile{file: f, err: err}
	return f, err
}

func (c *ReadCache) Prefetch(paths []string) {
	var missing []string
	seen := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		if _, ok := c.files[p]; ok {
			continue
		}
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			missing = append(missing, p)
		}
	}
	if len(missing) == 0 {
		return
	}
	if len(missing) == 1 {
		_, _ = c.Read(missing[0])
		return
	}
	results := make([]cachedFile, len(missing))
	workers := min(len(missing), min(8, max(2, runtime.NumCPU())))
	jobs := make(chan int, len(missing))
	for i := range missing {
		jobs <- i
	}
	close(jobs)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for i := range jobs {
				f, err := Read(missing[i])
				results[i] = cachedFile{file: f, err: err}
			}
		})
	}
	wg.Wait()
	for i, p := range missing {
		c.files[p] = results[i]
		c.reads++
	}
}

func (c *ReadCache) readAs(path string, ft *Format, st os.FileInfo) (File, error) {
	if hit, ok := c.files[path]; ok {
		if hit.err != nil || (hit.file.Size == st.Size() && hit.file.ModTime.Equal(st.ModTime())) {
			return hit.file, hit.err
		}
	}
	c.reads++
	f, err := readAs(path, ft, st)
	c.files[path] = cachedFile{file: f, err: err}
	return f, err
}

func (c *ReadCache) FrontCover(path string) ([]byte, error) {
	if hit, ok := c.covers[path]; ok {
		return hit.data, hit.err
	}
	b, err := FrontCover(path)
	c.covers[path] = cachedCover{data: b, err: err}
	return b, err
}

func (c *ReadCache) Reads() int { return c.reads }

func Read(path string) (File, error) {
	ft := FormatOf(path)
	if ft == nil {
		return File{}, fmt.Errorf("%s: %w", path, ErrNotAudio)
	}
	st, err := os.Stat(path)
	if err != nil {
		return File{}, err
	}
	if !st.Mode().IsRegular() {
		return File{}, fmt.Errorf("%s: not a regular file", path)
	}
	return readAs(path, ft, st)
}

func readAs(path string, ft *Format, st os.FileInfo) (File, error) {
	readStart := globalFileCache.clock()
	if f, ok := globalFileCache.get(path, st); ok {
		return f, nil
	}
	var (
		tags   map[string][]string
		tagErr error
		props  taglib.Properties
		prErr  error
		wg     sync.WaitGroup
	)
	wg.Go(func() { props, prErr = readProperties(path) })
	tags, tagErr = readTags(path)
	wg.Wait()
	if err := cmp.Or(tagErr, prErr); err != nil {
		return File{}, err
	}
	f := File{
		Path: path, Format: ft, Size: st.Size(), ModTime: st.ModTime(), Tags: tags,
		Audio: Audio{
			Codec: props.InnerCodec, Length: props.Length, Channels: props.Channels,
			SampleRate: props.SampleRate, BitDepth: props.BitDepth, BitRate: props.BitRate,
		},
	}
	for _, im := range props.Images {
		f.Pictures = append(f.Pictures, Picture{Type: im.Type, Description: im.Description, MIME: im.MIMEType})
	}
	if stAfter, err := os.Stat(path); err == nil {
		globalFileCache.put(path, st, stAfter, readStart, f)
	}
	return f, nil
}

func (f File) Revision() string {
	return strconv.FormatInt(f.Size, 10) + "-" + strconv.FormatInt(f.ModTime.UnixNano(), 10) + "-" + tagHash(f.Tags, f.Pictures)
}

func tagHash(tags map[string][]string, pics []Picture) string {
	h := sha256.New()
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		h.Write([]byte(k))
		for _, v := range tags[k] {
			h.Write([]byte{0})
			h.Write([]byte(v))
		}
		h.Write([]byte{1})
	}
	for _, p := range pics {
		h.Write([]byte(p.Type + "\x00" + p.Description + "\x00" + p.MIME + "\x02"))
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func (f File) Groups() (standard, extended []string) {
	for k := range f.Tags {
		if len(FieldsOf(f.Format, k)) > 0 {
			standard = append(standard, k)
		} else {
			extended = append(extended, k)
		}
	}
	rank := func(k string) int {
		fs := FieldsOf(f.Format, k)
		return slices.IndexFunc(fields, func(x Field) bool { return x.Name == fs[0].Name })
	}
	slices.SortFunc(standard, func(a, b string) int {
		return cmp.Or(rank(a)-rank(b), strings.Compare(a, b))
	})
	slices.Sort(extended)
	return standard, extended
}
