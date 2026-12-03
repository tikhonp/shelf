package tagio

import (
	"container/list"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"
)

const (
	// fileCacheEntries bounds the process-wide stat-validated TagLib read cache.
	fileCacheEntries = 4096
	// racilyCleanWindow mirrors git's racily-clean rule: a file whose ctime is
	// within this window is read fresh and never cached so same-tick in-place
	// retags that restore mtime, such as tools or tests calling os.Chtimes,
	// never hit stale tags even after the window expires.
	racilyCleanWindow = 2 * time.Second
)

type fileStamp struct {
	dev     uint64
	ino     uint64
	size    int64
	modNS   int64
	ctimeNS int64
}

// FileIdentity returns a stat string identifying a file's current on-disk
// contents, including device, inode, size, mtime, and ctime where available.
func FileIdentity(fi os.FileInfo) string {
	if st, ok := fileStampOf(fi); ok {
		return fmt.Sprintf("%d:%d:%d:%d:%d", st.dev, st.ino, st.size, st.modNS, st.ctimeNS)
	}
	return fmt.Sprintf("%d:%d", fi.Size(), fi.ModTime().UnixNano())
}

// FileStamp returns a cache key for fi and whether fi is outside the
// racily-clean ctime window and safe to memoize.
func FileStamp(fi os.FileInfo) (string, bool) {
	return FileStampAt(fi, time.Now())
}

// FileStampAt is FileStamp evaluated at at.
func FileStampAt(fi os.FileInfo, at time.Time) (string, bool) {
	st, ok := fileStampOf(fi)
	if !ok {
		return "", false
	}
	if at.Sub(time.Unix(0, st.ctimeNS)) <= racilyCleanWindow {
		return "", false
	}
	return fmt.Sprintf("%d:%d:%d:%d:%d", st.dev, st.ino, st.size, st.modNS, st.ctimeNS), true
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
	if !ok {
		return fileStamp{}, false
	}
	if at.Sub(time.Unix(0, stamp.ctimeNS)) <= racilyCleanWindow {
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

// put stores f only when before was stable at readStart and after matches before.
func (c *fileCache) put(path string, before, after os.FileInfo, readStart time.Time, f File) {
	stampBefore, ok := c.stableStamp(before, readStart)
	if !ok {
		return
	}
	stampAfter, ok := fileStampOf(after)
	if !ok || stampAfter != stampBefore {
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
	el := c.order.PushFront(&fileCacheEntry{path: path, stamp: stampBefore, file: saved})
	c.items[path] = el
	for len(c.items) > c.limit {
		back := c.order.Back()
		if back == nil {
			break
		}
		ent := back.Value.(*fileCacheEntry)
		delete(c.items, ent.path)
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
