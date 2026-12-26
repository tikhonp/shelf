package library

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/tikhonp/shelf/internal/modules/library/nsp"
	"golang.org/x/sys/unix"
)

const samplePlaylist = `{"public":false,"all":[{"is":{"genre":"Folk"}}]}`

func mustVal[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T { t.Helper(); mustOK(t, err); return v }
}
func errOf[T any](_ T, err error) error { return err }
func mustTrue(t *testing.T, ok bool, args ...any) {
	t.Helper()
	if !ok {
		t.Fatal(args...)
	}
}
func expectReason(t *testing.T, err error, reason string, substr ...string) {
	t.Helper()
	pe, ok := errors.AsType[*playlistError](err)
	if !ok || pe.reason != reason || (len(substr) > 0 && !strings.Contains(pe.message, substr[0])) {
		t.Fatalf("err=%v, want %q %v", err, reason, substr)
	}
}
func playlistFixture(t *testing.T) (*playlistStore, nsp.Draft, string) {
	t.Helper()
	root := mustVal(filepath.EvalSymlinks(t.TempDir()))(t)
	d, p := nsp.Parse([]byte(samplePlaylist))
	mustTrue(t, p == nil, p)
	return &playlistStore{root: root, folder: "playlists"}, *d, filepath.Join(root, "playlists")
}

func TestPlaylistStore(t *testing.T) {
	s, d, dir := playlistFixture(t)
	opened := mustVal(s.open(""))(t)
	mustTrue(t, opened.dir == nil, opened)
	opened.close()
	expectReason(t, errOf(s.get("missing.nsp")), playlistMissing)
	name, path := "Café.nsp", filepath.Join(dir, "Café.nsp")
	got, ok := playlistName(playlistID(name))
	mustTrue(t, ok && got == name, got)
	for _, id := range []string{playlistID(name) + "=", playlistID(""), playlistID("../x.nsp"), playlistID("x.nsp/"), playlistID("a\\b.nsp"), playlistID("x.nsp\x00"), playlistID(".x.nsp"), playlistID(" .nsp"), playlistID(".nsp"), playlistID("x.txt"), playlistID("\xff.nsp")} {
		_, ok := playlistName(id)
		mustTrue(t, !ok, id)
	}
	created := mustVal(s.save(name, "", d))(t)
	expectReason(t, errOf(s.save("CAFE\u0301.nsp", "", d)), playlistExists)
	mustTrue(t, mustVal(s.save(name, created.Revision, d))(t).Scan == "unchanged", "unchanged")
	mustOK(t, os.Chmod(path, 0640))
	cur := mustVal(s.get(name))(t)
	d.Sort = "year"
	updated := mustVal(s.save(name, cur.Revision, d))(t)
	mustTrue(t, mustVal(os.Stat(path))(t).Mode().Perm() == 0640, "perm")
	expectReason(t, errOf(s.save(name, cur.Revision, d)), playlistConflict)
	mustOK(t, os.WriteFile(path+".tmp", *updated.Original, 0640))
	mustOK(t, os.Rename(path+".tmp", path))
	expectReason(t, errOf(s.save(name, updated.Revision, d)), playlistConflict)
	mustOK(t, os.Remove(path))
	expectReason(t, errOf(s.save(name, updated.Revision, d)), playlistMissing)
}

func TestPlaylistPublication(t *testing.T) {
	for _, tc := range []struct{ what, reason string }{
		{"temp", playlistConflict}, {"parent", playlistConflict}, {"truncate", playlistConflict},
		{"ignore", playlistLocked}, {"sync", ""}, {"collision", playlistExists}, {"changed", playlistConflict},
	} {
		t.Run(tc.what, func(t *testing.T) {
			s, d, dir := playlistFixture(t)
			dest, rev := filepath.Join(dir, "x.nsp"), ""
			if tc.what == "changed" {
				rev, d.Sort = mustVal(s.save("x.nsp", "", d))(t).Revision, "year"
			}
			s.beforePublish = func(tmp string) {
				tp := filepath.Join(dir, tmp)
				switch tc.what {
				case "temp":
					mustOK(t, os.Remove(tp))
					mustOK(t, os.WriteFile(tp, []byte("external"), 0600))
				case "parent":
					mustOK(t, os.Rename(dir, dir+"-old"))
					mustOK(t, os.Mkdir(dir, 0755))
				case "truncate":
					mustOK(t, os.Truncate(tp, 1))
				case "ignore":
					mustWriteFile(t, filepath.Join(dir, ".ndignore"), []byte("*.nsp"))
				case "sync":
					s.syncDir = func(*os.File) error { return errors.New("sync failed") }
				default:
					mustOK(t, os.WriteFile(dest, []byte("external"), 0600))
				}
			}
			p, err := s.save("x.nsp", rev, d)
			if tc.reason == "" {
				mustTrue(t, err == nil && p.Warning != "" && p.Revision != "", p, err)
			} else if expectReason(t, err, tc.reason); tc.what == "collision" || tc.what == "changed" {
				mustTrue(t, string(mustVal(os.ReadFile(dest))(t)) == "external", "overwrote")
			} else {
				mustTrue(t, os.IsNotExist(errOf(os.Stat(dest))), "dest created")
				mustTrue(t, tc.what != "temp" || (len(mustReadDir(t, dir)) == 1 && strings.HasPrefix(mustReadDir(t, dir)[0].Name(), ".shelf-tmp-")), dir)
			}
		})
	}
}

func TestPlaylistUnsafeAndIgnore(t *testing.T) {
	s, d, dir := playlistFixture(t)
	ignore := filepath.Join(s.root, ".ndignore")
	for _, tc := range []struct {
		path, substr string
		setup        func()
	}{
		{ignore, "excluded", func() { mustWriteFile(t, ignore, []byte("*.nsp\n")) }},
		{dir, errPlaylistLocked.message, func() { mustWriteFile(t, dir, nil) }},
		{ignore, "Could not read", func() { mustOK(t, unix.Mkfifo(ignore, 0600)) }},
	} {
		tc.setup()
		expectReason(t, errOf(s.save("one.nsp", "", d)), playlistLocked, tc.substr)
		mustTrue(t, tc.path != ignore || os.IsNotExist(errOf(os.Stat(dir))), "created ignored folder")
		mustOK(t, os.Remove(tc.path))
	}
	mustSymlink(t, t.TempDir(), dir)
	expectReason(t, errOf(s.open("")), playlistLocked)
	mustOK(t, os.Remove(dir))
	p := func(n string) string { return filepath.Join(dir, n+".nsp") }
	mustWriteFile(t, p("one"), []byte(samplePlaylist))
	mustOK(t, os.Link(p("one"), p("two")))
	mustSymlink(t, p("one"), p("link"))
	mustOK(t, unix.Mkfifo(p("pipe"), 0600))
	mustWriteFile(t, p("large"), []byte(strings.Repeat(" ", nsp.MaxBytes+1)))
	opened := mustVal(s.open(""))(t)
	defer opened.close()
	for _, n := range []string{"one", "two", "link", "pipe"} {
		expectReason(t, errOf(s.read(opened, n+".nsp")), playlistLocked)
	}
	big := mustVal(s.read(opened, "large.nsp"))(t)
	mustTrue(t, big.Status == "oversize" && big.Original == nil, big)
	mustWriteFile(t, ignore, []byte("/playlists/\n"))
	expectReason(t, errOf(s.save("x.nsp", "", d)), playlistLocked)
}

func TestConcurrentPlaylistWrites(t *testing.T) {
	s, d, _ := playlistFixture(t)
	for _, rev := range []string{"", "update"} {
		if rev != "" {
			rev, d.Sort = mustVal(s.get("x.nsp"))(t).Revision, "rating"
		}
		var wg sync.WaitGroup
		results := make(chan error, 2)
		for range 2 {
			wg.Go(func() { results <- errOf(s.save("x.nsp", rev, d)) })
		}
		wg.Wait()
		a, b := <-results, <-results
		mustTrue(t, (a == nil) != (b == nil), "expected one winner")
	}
}

func TestPlaylistLocks(t *testing.T) {
	s, d, dir := playlistFixture(t)
	const name = "one.nsp"
	p, file := mustVal(s.save(name, "", d))(t), filepath.Join(dir, name)
	opened := mustVal(s.open(""))(t)
	defer opened.close()
	st := mustVal(playlistStat(opened.dir, name))(t)
	mustTrue(t, writableStat(st), "new playlist is locked")
	badStat := func(fn func(*unix.Stat_t)) { cur := st; fn(&cur); mustTrue(t, !writableStat(cur), cur) }
	badStat(func(s *unix.Stat_t) { s.Mode |= unix.S_ISUID })
	badStat(func(s *unix.Stat_t) { s.Mode |= unix.S_ISGID })
	badStat(func(s *unix.Stat_t) { s.Mode |= unix.S_ISVTX })
	badStat(func(s *unix.Stat_t) { s.Mode &^= 0200 })
	badStat(func(s *unix.Stat_t) { s.Uid++ })
	if os.Geteuid() != 0 {
		badStat(func(s *unix.Stat_t) { s.Gid = 2147483647 })
	}
	mustOK(t, os.Chmod(dir, 0555))
	expectReason(t, errOf(s.save("new.nsp", "", d)), playlistLocked)
	mustOK(t, os.Chmod(dir, 0755))
	mustOK(t, os.Chmod(file, 0444))
	locked := mustVal(s.read(opened, name))(t)
	mustTrue(t, locked.Status == playlistLocked && locked.Draft != nil && locked.Original != nil, locked)
	expectReason(t, errOf(s.save(name, locked.Revision, d)), playlistLocked)
	mustOK(t, os.Chmod(file, 0644))
	opened.counts[foldedName(name)] = 2
	mustTrue(t, mustVal(s.read(opened, name))(t).Status == playlistLocked, "dup")
	mustOK(t, os.Remove(file))
	mustTrue(t, errors.Is(verifyPlaylistRead(opened.dir, name, st), errPlaylistMissing), "vanish")
	mustOK(t, os.Rename(dir, dir+"-old"))
	expectReason(t, errOf(s.save(name, p.Revision, d)), playlistMissing)
	mustSymlink(t, s.root, filepath.Join(s.root, "linked"))
	s.root = filepath.Join(s.root, "linked")
	expectReason(t, errOf(s.open("")), playlistLocked)
}

func TestPlaylistCompactAndFirstImport(t *testing.T) {
	s, _, dir := playlistFixture(t)
	mustWriteFile(t, filepath.Join(dir, "full.nsp"), []byte(strings.Replace(samplePlaylist, "Folk", strings.Repeat("x", nsp.MaxBytes-len(samplePlaylist)+4), 1)))
	p := mustVal(s.get("full.nsp"))(t)
	p.Draft.Root.ID = "ui"
	out := mustVal(s.save("full.nsp", p.Revision, *p.Draft))(t)
	mustTrue(t, out.Scan == "unchanged" && out.Revision == p.Revision, out)
	p.Draft.Sort = "rating"
	mustTrue(t, errOf(s.save("full.nsp", p.Revision, *p.Draft)) != nil, "oversize output accepted")
	name, raw := "one.nsp", `{"all":[{"is":{"playcount":1}}],"public":true}`
	path := filepath.Join(dir, name)
	mustWriteFile(t, path, []byte(raw))
	p = mustVal(s.get(name))(t)
	mustTrue(t, mustVal(s.save(name, p.Revision, *p.Draft))(t).Scan == "unchanged", "unchanged")
	for _, draft := range []nsp.Draft{{Root: p.Draft.Root, Public: p.Draft.Public, Name: &name}, {Root: p.Draft.Root, Public: p.Draft.Public, Comment: new(string)}, {Root: p.Draft.Root, Public: new(bool)}, {Root: p.Draft.Root}} {
		expectReason(t, errOf(s.save(name, p.Revision, draft)), playlistRefused)
	}
	mustTrue(t, string(mustVal(os.ReadFile(path))(t)) == raw, "modified on refusal")
}

func TestPlaylistList(t *testing.T) {
	s, _, dir := playlistFixture(t)
	w, f, n, err := s.list(bg, "", 0, 10)
	mustTrue(t, err == nil && w && f != nil && len(f) == 0 && n == 0, w, f, n, err)
	for name, raw := range map[string]string{"a.nsp": `{"name":"Sunset","all":[{"is":{"year":2024}}]}`, "b.nsp": samplePlaylist, "c.nsp": samplePlaylist} {
		mustWriteFile(t, filepath.Join(dir, name), []byte(raw))
	}
	mustOK(t, os.Link(filepath.Join(dir, "c.nsp"), filepath.Join(dir, "c-link")))
	w, f, n, err = s.list(bg, "", 1, 1)
	mustTrue(t, err == nil && w && n == 3 && len(f) == 1 && f[0].Filename == "b.nsp" && f[0].Draft == nil && f[0].Original == nil && f[0].Revision == "", w, f, n, err)
	_, f, n, err = s.list(bg, "SUN", 0, 10)
	mustTrue(t, err == nil && n == 1 && len(f) == 1 && f[0].Name == "Sunset", f, n, err)
	_, f, n, err = s.list(bg, "", 0, 10)
	mustTrue(t, err == nil && n == 3 && len(f) == 3 && f[2].Status == playlistLocked, f, n, err)
	canceled, cancel := context.WithCancel(bg)
	cancel()
	_, _, _, err = s.list(canceled, "", 0, 10)
	mustTrue(t, errors.Is(err, context.Canceled), err)
}

func TestPlaylistLargeIgnoreFile(t *testing.T) {
	s, d, dir := playlistFixture(t)
	mustWriteFile(t, filepath.Join(dir, ".ndignore"), []byte(strings.Repeat("# notes\n", 1<<17)+"Skip*.nsp\n"))
	mustVal(s.save("Keep.nsp", "", d))(t)
	expectReason(t, errOf(s.save("Skip.nsp", "", d)), playlistLocked, "excluded")
}

func TestPlaylistSaveWarnings(t *testing.T) {
	s, d, dir := playlistFixture(t)
	s.syncDir = func(*os.File) error {
		mustOK(t, os.Rename(filepath.Join(dir, "File.nsp"), filepath.Join(dir, "Moved.nsp")))
		return os.ErrPermission
	}
	p := mustVal(s.save("File.nsp", "", d))(t)
	mustTrue(t, p.Revision == "" && strings.Contains(p.Warning, "sync") && strings.Contains(p.Warning, "Reload"), p.Warning)
}
