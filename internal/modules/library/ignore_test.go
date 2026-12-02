package library

import (
	"bytes"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tikhonp/shelf/internal/source"
)

type warnRecorder struct {
	messages []string
}

func (w *warnRecorder) Warn(msg string, _ ...any) {
	w.messages = append(w.messages, msg)
}

func TestPatternedNdignoreWalk(t *testing.T) {
	r := newRig(t)

	// Root .ndignore: comments, whitespace, CRLF, extension glob, directory rules
	// (with and without trailing slash), negation, escaped # and !, mid-line #,
	// and an invalid regex pattern that must not panic.
	r.write(".ndignore", []byte(
		"# root rules\r\n"+
			"   \r\n"+
			"  *.mp3  \r\n"+
			"/unsorted/\r\n"+
			"!/unsorted/keep.flac\r\n"+
			"/blocked\r\n"+
			"!/blocked/cannot-keep.flac\r\n"+
			"bonus/\r\n"+
			"track#1.flac\r\n"+
			`\#leading.flac`+"\r\n"+
			`\!bang.flac`+"\r\n"+
			"[unclosed\r\n",
	))

	// Kept tracks and tracks matched by root rules.
	r.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
	r.add("folk/Blue/02.mp3", "track.mp3", blue("2", nil))
	r.add("folk/Blue/track#1.flac", "track.flac", blue("3", nil))
	r.add("folk/Blue/#leading.flac", "track.flac", blue("4", nil))
	r.add("folk/Blue/!bang.flac", "track.flac", blue("5", nil))

	// /unsorted/ ignores contents of unsorted, but trailing slash lets the walk
	// descend so !/unsorted/keep.flac re-includes keep.flac.
	r.add("unsorted/drop.flac", "track.flac", blue("1", map[string][]string{"ALBUM": {"Unsorted"}}))
	r.add("unsorted/keep.flac", "track.flac", blue("2", map[string][]string{"ALBUM": {"Unsorted"}}))

	// /blocked without a trailing slash skips the folder before descending, so a
	// negation underneath cannot re-include files inside it.
	r.add("blocked/cannot-keep.flac", "track.flac", blue("1", map[string][]string{"ALBUM": {"Blocked"}}))

	// Unanchored directory rule bonus/ matches nested bonus/, not bonus-tracks/.
	r.add("folk/Blue/bonus/03.flac", "track.flac", blue("6", nil))
	r.add("folk/bonus-tracks/01.flac", "track.flac", blue("1", map[string][]string{"ALBUM": {"Bonus Tracks"}}))

	// Cascading and scoping: artist1/.ndignore applies under artist1 only and
	// does not leak into sibling artist2.
	r.write("artist1/.ndignore", []byte("*.ogg\n"))
	r.add("artist1/album/01.ogg", "track.ogg", blue("1", map[string][]string{"ALBUM": {"Artist1"}}))
	r.add("artist1/album/02.flac", "track.flac", blue("2", map[string][]string{"ALBUM": {"Artist1"}}))
	r.add("artist2/album/01.ogg", "track.ogg", blue("1", map[string][]string{"ALBUM": {"Artist2"}}))

	// Child .ndignore can negate a parent's rule.
	r.write("jazz/Album/.ndignore", []byte("!01.mp3\n"))
	r.add("jazz/Album/01.mp3", "track.mp3", blue("1", map[string][]string{"ALBUM": {"Jazz"}}))
	r.add("jazz/Album/02.mp3", "track.mp3", blue("2", map[string][]string{"ALBUM": {"Jazz"}}))

	// Empty .ndignore in a subfolder ignores everything beneath it, even if a
	// parent negated a file inside it.
	r.write("nested/.ndignore", []byte("!empty/01.flac\n"))
	r.write("nested/empty/.ndignore", []byte(""))
	r.add("nested/empty/01.flac", "track.flac", blue("1", map[string][]string{"ALBUM": {"Empty"}}))
	r.add("nested/empty/sub/02.flac", "track.flac", blue("2", map[string][]string{"ALBUM": {"Empty Sub"}}))

	st := r.walk()
	if st.Albums != 6 || st.Tracks != 6 {
		t.Fatalf("status %+v, want 6 albums and 6 tracks", st)
	}
	l := r.albums("?sort=album")
	var titles []string
	for _, a := range l.Albums {
		titles = append(titles, a.Title)
	}
	want := []string{"Artist1", "Artist2", "Blue", "Bonus Tracks", "Jazz", "Unsorted"}
	if !slices.Equal(titles, want) {
		t.Fatalf("albums %q, want %q", titles, want)
	}

	// Changing .ndignore drops newly ignored files on the next walk, and
	// lifting the rule indexes them again.
	r.write("artist2/.ndignore", []byte("*.ogg\n"))
	if st := r.walk(); st.Albums != 5 || st.Tracks != 5 {
		t.Fatalf("after adding artist2/.ndignore: %+v, want 5 albums and 5 tracks", st)
	}
	if err := os.Remove(filepath.Join(r.root, "artist2", ".ndignore")); err != nil {
		t.Fatal(err)
	}
	if st := r.walk(); st.Albums != 6 || st.Tracks != 6 || st.Read != 1 {
		t.Fatalf("after removing artist2/.ndignore: %+v, want 6 albums, 6 tracks, 1 read", st)
	}
}

func TestNdignoreEmptyAtRoot(t *testing.T) {
	r := newRig(t)
	r.write(".ndignore", []byte("# ignore everything\n"))
	r.add("folk/Blue/01.flac", "track.flac", blue("1", nil))

	st := r.walk()
	if st.Albums != 0 || st.Tracks != 0 {
		t.Fatalf("status %+v, want empty library", st)
	}
}

func TestNdignoreCoversAndProvenance(t *testing.T) {
	r := newRig(t)
	reg := source.NewRegistry()
	if err := reg.Add(folderSource{id: "applemusic", name: "Apple Music", folder: "apple"}); err != nil {
		t.Fatal(err)
	}
	r.m.sources, r.m.ix.sources = reg, reg

	// Root .ndignore ignores *.jpg and *.txt. Cover images must be skipped by
	// the walk, album detail recheck, bad_cover/repair, and cover endpoint,
	// while shelf.txt still attributes the album's source.
	r.write(".ndignore", []byte("*.jpg\n*.txt\n"))
	r.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
	good := jpegOf(t, 40, 40)
	broken := good[:len(good)/2]
	r.write("folk/Blue/cover.jpg", broken)
	r.write("folk/Blue/shelf.txt", []byte(blockText))

	r.walk()
	l := r.albums("")
	if l.Total != 1 {
		t.Fatalf("albums %+v, want 1", l)
	}
	a := l.Albums[0]
	if !slices.ContainsFunc(a.Issues, func(i Issue) bool { return i.Kind == NoCover }) {
		t.Errorf("walk issues %+v, want no_cover when cover.jpg is ignored", a.Issues)
	}
	if a.Source.ID != "applemusic" || a.Source.By != byFile {
		t.Errorf("source %+v, want applemusic by file despite *.txt in .ndignore", a.Source)
	}

	// albumCovers must exclude ignored cover files so bad_cover and repair
	// agree with folderImages and shownCover.
	if from, _ := r.m.albumCovers("folk/Blue", []string{"folk/Blue/01.flac"}); len(from) != 0 {
		t.Errorf("albumCovers %q, want empty when cover.jpg is ignored", from)
	}

	// Opening the album rechecks folderImages and badCovers with .ndignore too.
	var detail detailJSON
	r.getJSON("/api/library/albums/"+itoa(a.ID), &detail)
	if !slices.ContainsFunc(detail.Issues, func(i Issue) bool { return i.Kind == NoCover }) {
		t.Errorf("opened album issues %+v, want no_cover", detail.Issues)
	}
	if slices.ContainsFunc(detail.Issues, func(i Issue) bool { return i.Kind == BadCover }) {
		t.Errorf("opened album issues %+v, want no bad_cover for ignored cover.jpg", detail.Issues)
	}
	if _, err := exec.LookPath("ffmpeg"); err == nil {
		if rec := r.do(http.MethodPost, "/api/library/albums/"+itoa(a.ID)+"/cover/repair"); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("POST repair: %d %s, want 422 when broken cover.jpg is ignored", rec.Code, rec.Body)
		}
	}

	// The cover endpoint skips ignored cover.jpg too.
	if rec := r.do(http.MethodGet, "/api/library/albums/"+itoa(a.ID)+"/cover"); rec.Code != http.StatusNotFound {
		t.Errorf("GET cover: %d, want 404 when cover.jpg is ignored", rec.Code)
	}

	// A child .ndignore negation restores cover.jpg everywhere.
	r.write("folk/Blue/cover.jpg", good)
	r.write("folk/Blue/.ndignore", []byte("!cover.jpg\n"))
	r.walk()
	a = r.albums("").Albums[0]
	if slices.ContainsFunc(a.Issues, func(i Issue) bool { return i.Kind == NoCover }) {
		t.Errorf("walk issues after negation %+v, want no no_cover", a.Issues)
	}
	r.getJSON("/api/library/albums/"+itoa(a.ID), &detail)
	if slices.ContainsFunc(detail.Issues, func(i Issue) bool { return i.Kind == NoCover }) {
		t.Errorf("opened album issues after negation %+v, want no no_cover", detail.Issues)
	}
	if rec := r.do(http.MethodGet, "/api/library/albums/"+itoa(a.ID)+"/cover"); rec.Code != http.StatusOK {
		t.Errorf("GET cover after negation: %d, want 200", rec.Code)
	}

	// Multi-disc album: ignoring CD1/cover.jpg falls back to CD2/cover.jpg.
	r.write("folk/Discs/CD1/.ndignore", []byte("cover.jpg\n"))
	r.write("folk/Discs/CD2/.ndignore", []byte("!cover.jpg\n"))
	r.add("folk/Discs/CD1/01.flac", "track.flac", blue("1", map[string][]string{"ALBUM": {"Discs"}, "DISCNUMBER": {"1"}}))
	r.add("folk/Discs/CD2/01.flac", "track.flac", blue("1", map[string][]string{"ALBUM": {"Discs"}, "DISCNUMBER": {"2"}}))
	cd1Cover := jpegOf(t, 20, 20)
	cd2Cover := jpegOf(t, 30, 30)
	r.write("folk/Discs/CD1/cover.jpg", cd1Cover)
	r.write("folk/Discs/CD2/cover.jpg", cd2Cover)
	r.walk()
	var discs albumJSON
	for _, al := range r.albums("").Albums {
		if al.Title == "Discs" {
			discs = al
		}
	}
	if discs.ID == 0 {
		t.Fatal("Discs album missing")
	}
	rec := r.do(http.MethodGet, "/api/library/albums/"+itoa(discs.ID)+"/cover")
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), cd2Cover) {
		t.Errorf("Discs cover: %d len=%d, want CD2 cover len=%d", rec.Code, rec.Body.Len(), len(cd2Cover))
	}
}

func TestNdignoreSymlinksAndCase(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("tagio", "testdata", "track.flac"))
	if err != nil {
		t.Fatal(err)
	}
	var log warnRecorder

	// A symlink used as the music root is skipped, matching filepath.WalkDir.
	realRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(realRoot, "album"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realRoot, "album", "01.flac"), src, 0o644); err != nil {
		t.Fatal(err)
	}
	linkRoot := filepath.Join(t.TempDir(), "music-link")
	if err := os.Symlink(realRoot, linkRoot); err != nil {
		t.Fatal(err)
	}
	entries, images, notes, err := scan(linkRoot, &log)
	if err != nil {
		t.Fatalf("scan symlink root: %v", err)
	}
	if len(entries) != 0 || len(images) != 0 || len(notes) != 0 {
		t.Fatalf("scan symlink root returned entries=%d images=%d notes=%d, want all 0", len(entries), len(images), len(notes))
	}

	// A dangling symlink at the music root returns an error and preserves an
	// already-populated index instead of clearing it.
	r := newRig(t)
	r.add("folk/Blue/01.flac", "track.flac", blue("1", nil))
	if st := r.walk(); st.Albums != 1 || st.Tracks != 1 {
		t.Fatalf("populated walk %+v, want 1 album and 1 track", st)
	}
	danglingRoot := filepath.Join(t.TempDir(), "dangling-music")
	if err := os.Symlink(filepath.Join(t.TempDir(), "gone"), danglingRoot); err != nil {
		t.Fatal(err)
	}
	r.m.ix.root = danglingRoot
	if err := r.m.ix.walk(bg); err == nil {
		t.Fatal("walk on dangling symlink root succeeded, want error")
	}
	if st := r.m.ix.status(); st.Albums != 1 || st.Tracks != 1 || st.Error == "" {
		t.Errorf("after dangling root walk: %+v, want index preserved with error", st)
	}
	if l := r.albums(""); l.Total != 1 {
		t.Errorf("albums after dangling root walk: %+v, want 1 preserved", l)
	}

	// Symlinked directories, audio files, covers, and shelf.txt inside root are skipped.
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "ext.flac"), src, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "cover.jpg"), jpegOf(t, 10, 10), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "shelf.txt"), []byte(blockText), 0o644); err != nil {
		t.Fatal(err)
	}
	albumDir := filepath.Join(root, "album")
	if err := os.MkdirAll(albumDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(albumDir, "01.flac"), src, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "linked-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "ext.flac"), filepath.Join(albumDir, "02.flac")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "cover.jpg"), filepath.Join(albumDir, "cover.jpg")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "shelf.txt"), filepath.Join(albumDir, "shelf.txt")); err != nil {
		t.Fatal(err)
	}
	entries, images, notes, err = scan(root, &log)
	if err != nil {
		t.Fatalf("scan with symlinks: %v", err)
	}
	if len(entries) != 1 || entries[0].rel != "album/01.flac" {
		t.Errorf("entries %+v, want only album/01.flac", entries)
	}
	if len(images) != 0 || len(notes) != 0 {
		t.Errorf("images=%v notes=%v, want both empty", images, notes)
	}

	// Case-insensitive volume consistency: scan and ignoreForDir must agree on
	// an uppercase .NDIGNORE file.
	caseRoot := t.TempDir()
	skipDir := filepath.Join(caseRoot, "skip")
	if err := os.MkdirAll(skipDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skipDir, ".NDIGNORE"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skipDir, "01.flac"), src, 0o644); err != nil {
		t.Fatal(err)
	}
	_, statErr := os.Stat(filepath.Join(skipDir, ".ndignore"))
	caseInsensitive := statErr == nil

	entries, _, _, err = scan(caseRoot, &log)
	if err != nil {
		t.Fatalf("scan caseRoot: %v", err)
	}
	_, dirSkipped := ignoreForDir(caseRoot, "skip")
	scanSkipped := len(entries) == 0
	if scanSkipped != caseInsensitive || dirSkipped != caseInsensitive {
		t.Errorf("caseInsensitive=%v: scanSkipped=%v dirSkipped=%v, want both %v",
			caseInsensitive, scanSkipped, dirSkipped, caseInsensitive)
	}
}

func TestNdignoreLongLinesMatchNavidrome(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("tagio", "testdata", "track.flac"))
	if err != nil {
		t.Fatal(err)
	}
	longLine := "#" + strings.Repeat("a", 70*1024) + "\n"

	// An oversized comment before *.flac stops scanning before *.flac and does
	// not treat the file as empty.
	root1 := t.TempDir()
	if err := os.WriteFile(filepath.Join(root1, ".ndignore"), []byte(longLine+"*.flac\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root1, "01.flac"), src, 0o644); err != nil {
		t.Fatal(err)
	}
	var log1 warnRecorder
	entries, _, _, err := scan(root1, &log1)
	if err != nil {
		t.Fatalf("scan root1: %v", err)
	}
	if len(entries) != 1 || entries[0].rel != "01.flac" {
		t.Errorf("oversized comment: entries %+v, want 01.flac kept", entries)
	}
	if !slices.Contains(log1.messages, "library: skip an unreadable .ndignore") {
		t.Errorf("warnings %q, want unreadable .ndignore warning", log1.messages)
	}

	// Rules before an oversized line survive; rules after it do not.
	root2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(root2, ".ndignore"), []byte("*.mp3\n"+longLine+"*.flac\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mp3Src, err := os.ReadFile(filepath.Join("tagio", "testdata", "track.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root2, "01.mp3"), mp3Src, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root2, "02.flac"), src, 0o644); err != nil {
		t.Fatal(err)
	}
	var log2 warnRecorder
	entries, _, _, err = scan(root2, &log2)
	if err != nil {
		t.Fatalf("scan root2: %v", err)
	}
	if len(entries) != 1 || entries[0].rel != "02.flac" {
		t.Errorf("rule before oversized line: entries %+v, want only 02.flac", entries)
	}
}

func TestNdignoreErrorsAndUnreadable(t *testing.T) {
	// Nonexistent root fails scan.
	var log warnRecorder
	if _, _, _, err := scan(filepath.Join(t.TempDir(), "missing"), &log); err == nil {
		t.Fatal("scan on missing root succeeded, want error")
	}

	// A directory named .ndignore logs a warning and still indexes the folder.
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "album", ".ndignore"), 0o755); err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(filepath.Join("tagio", "testdata", "track.flac"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "album", "01.flac"), src, 0o644); err != nil {
		t.Fatal(err)
	}
	entries, _, _, err := scan(root, &log)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(entries) != 1 || entries[0].rel != "album/01.flac" {
		t.Fatalf("entries %+v, want album/01.flac", entries)
	}
	if !slices.Contains(log.messages, "library: skip an unreadable .ndignore") {
		t.Errorf("warnings %q, want unreadable .ndignore warning", log.messages)
	}

	// Unreadable .ndignore file and unreadable subfolder (skipped when running as root).
	if os.Geteuid() == 0 {
		return
	}
	log.messages = nil
	permRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(permRoot, "ok"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(permRoot, "ok", "01.flac"), src, 0o644); err != nil {
		t.Fatal(err)
	}
	unreadableIgnore := filepath.Join(permRoot, "ok", ".ndignore")
	if err := os.WriteFile(unreadableIgnore, []byte("*.flac\n"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadableIgnore, 0o644) })

	unreadableDir := filepath.Join(permRoot, "locked")
	if err := os.MkdirAll(unreadableDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unreadableDir, "01.flac"), src, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(unreadableDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadableDir, 0o755) })

	entries, _, _, err = scan(permRoot, &log)
	if err != nil {
		t.Fatalf("scan permRoot: %v", err)
	}
	if len(entries) != 1 || entries[0].rel != "ok/01.flac" {
		t.Fatalf("entries %+v, want ok/01.flac", entries)
	}
	if !slices.Contains(log.messages, "library: skip an unreadable .ndignore") {
		t.Errorf("warnings %q, want unreadable .ndignore warning", log.messages)
	}
	if !slices.Contains(log.messages, "library: skip an unreadable folder") {
		t.Errorf("warnings %q, want unreadable folder warning", log.messages)
	}
}

func TestIgnoreForDir(t *testing.T) {
	root := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write(".ndignore", "*.jpg\n/skipped/\n!/skipped/cover.jpg\n/blocked\n!/blocked/cover.jpg\n")
	write("a/b/.ndignore", "!cover.jpg\n")
	write("empty/.ndignore", "")

	// Root directory itself.
	c, skip := ignoreForDir(root, ".")
	if skip || !c.ignored("cover.jpg") || c.ignored("cover.png") {
		t.Errorf("root: skip=%v, jpg=%v, png=%v", skip, c.ignored("cover.jpg"), c.ignored("cover.png"))
	}

	// Nested directory inherits parent rules and applies its own negation.
	c, skip = ignoreForDir(root, "a/b")
	if skip || c.ignored("a/b/cover.jpg") || !c.ignored("a/b/back.jpg") {
		t.Errorf("a/b: skip=%v, cover=%v, back=%v", skip, c.ignored("a/b/cover.jpg"), c.ignored("a/b/back.jpg"))
	}

	// Trailing-slash /skipped/ lets ignoreForDir enter skipped so negation works,
	// while a subfolder beneath it is skipped completely.
	c, skip = ignoreForDir(root, "skipped")
	if skip || c.ignored("skipped/cover.jpg") || !c.ignored("skipped/other.jpg") {
		t.Errorf("skipped: skip=%v, cover=%v, other=%v", skip, c.ignored("skipped/cover.jpg"), c.ignored("skipped/other.jpg"))
	}
	if _, skip := ignoreForDir(root, "skipped/album"); !skip {
		t.Error("skipped/album: got skip=false, want true")
	}

	// Bare /blocked skips the directory itself despite a negation underneath.
	if _, skip := ignoreForDir(root, "blocked"); !skip {
		t.Error("blocked: got skip=false, want true")
	}

	// Folder with an empty .ndignore skips everything.
	if _, skip := ignoreForDir(root, "empty"); !skip {
		t.Error("empty: got skip=false, want true")
	}
	if _, skip := ignoreForDir(root, "empty/sub"); !skip {
		t.Error("empty/sub: got skip=false, want true")
	}

	// Escaping or absolute paths are rejected.
	for _, bad := range []string{"..", "../outside", "/abs"} {
		if _, skip := ignoreForDir(root, bad); !skip {
			t.Errorf("%q: got skip=false, want true", bad)
		}
	}
}
