package tagio

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFileCacheRacilyCleanAndInvalidation(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "01.flac")
	if err := os.WriteFile(p, []byte("initial"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	stamp, ok := fileStampOf(st)
	if !ok {
		t.Skip("platform does not expose ctime stat")
	}

	ctime := time.Unix(0, stamp.ctimeNS)
	now := ctime.Add(500 * time.Millisecond)
	fc := newFileCache(8)
	fc.now = func() time.Time { return now }

	orig := File{Path: p, Tags: map[string][]string{"TITLE": {"Old"}}}
	// Read started inside racilyCleanWindow must not cache even if lookup happens later.
	fc.put(p, st, st, now, orig)
	now = ctime.Add(racilyCleanWindow + time.Second)
	if _, hit := fc.get(p, st); hit {
		t.Fatal("cached entry from racily-clean read was returned after window expired")
	}

	// Read started outside racilyCleanWindow caches cleanly and returns clones.
	fresh := File{Path: p, Tags: map[string][]string{"TITLE": {"New"}}}
	fc.put(p, st, st, now, fresh)
	got, hit := fc.get(p, st)
	if !hit || len(got.Tags["TITLE"]) != 1 || got.Tags["TITLE"][0] != "New" {
		t.Fatalf("expected cache hit with New, got hit=%v tags=%v", hit, got.Tags)
	}
	got.Tags["TITLE"][0] = "Mutated"
	again, hit := fc.get(p, st)
	if !hit || again.Tags["TITLE"][0] != "New" {
		t.Fatalf("cache entry was mutated by caller: %v", again.Tags)
	}

	// Invalidate drops the entry.
	fc.invalidate(p)
	if _, hit := fc.get(p, st); hit {
		t.Fatal("entry remained after invalidate")
	}

	// Changing the file between before and after stats skips caching.
	p2 := filepath.Join(dir, "02.flac")
	if err := os.WriteFile(p2, []byte("different-size"), 0o644); err != nil {
		t.Fatal(err)
	}
	stAfter, err := os.Stat(p2)
	if err != nil {
		t.Fatal(err)
	}
	fc.put(p, st, stAfter, now, fresh)
	if _, hit := fc.get(p, st); hit {
		t.Fatal("entry was cached despite stat changing during read")
	}
}
