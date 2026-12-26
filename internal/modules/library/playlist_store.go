package library

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/tikhonp/shelf/internal/modules/library/nsp"
	"github.com/tikhonp/shelf/internal/modules/library/tagio"
	"golang.org/x/sys/unix"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

const (
	playlistMissing  = "missing"
	playlistExists   = "exists"
	playlistLocked   = "locked"
	playlistConflict = "conflict"
	playlistRefused  = "refused"
	playlistDirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
)

var (
	errPlaylistLocked   = &playlistError{playlistLocked, "Check playlist folder permissions and ownership."}
	errPlaylistMissing  = &playlistError{playlistMissing, "File no longer exists."}
	errPlaylistConflict = &playlistError{playlistConflict, "File changed on disk."}
	errPlaylistExists   = &playlistError{playlistExists, "A file with this name already exists."}
)

type playlistStore struct {
	root, folder  string
	mu            sync.Mutex
	beforePublish func(string)
	syncDir       func(*os.File) error
}
type playlistFile struct {
	ID       string     `json:"id"`
	Filename string     `json:"filename"`
	Name     string     `json:"name"`
	Status   string     `json:"status,omitempty"`
	Message  string     `json:"message,omitempty"`
	Revision string     `json:"revision,omitempty"`
	Original *[]byte    `json:"original_base64,omitempty"`
	Draft    *nsp.Draft `json:"draft,omitempty"`
	Warning  string     `json:"warning,omitempty"`
	Scan     string     `json:"scan,omitempty"`
	stat     unix.Stat_t
}
type playlistError struct{ reason, message string }
type playlistDir struct {
	created, writable, ignoreAll bool
	ignoreState                  uint8 // 0=none, 1=root, 2=root+dir
	root, dir                    *os.File
	rootStat, dirStat            unix.Stat_t
	names                        []string
	counts                       map[string]int
	ignore                       ignoreChecker
	ignoreErr                    error
}

func (e *playlistError) Error() string   { return e.message }
func ptrEq[T comparable](a, b *T) bool   { return a == b || (a != nil && b != nil && *a == *b) }
func sameStat(a, b unix.Stat_t) bool     { return a.Dev == b.Dev && a.Ino == b.Ino }
func isRegular(st unix.Stat_t) bool      { return st.Mode&unix.S_IFMT == unix.S_IFREG && st.Nlink == 1 }
func playlistID(name string) string      { return base64.RawURLEncoding.EncodeToString([]byte(name)) }
func foldedName(s string) string         { return cases.Fold().String(norm.NFC.String(s)) }
func (d *playlistDir) has(n string) bool { _, ok := slices.BinarySearch(d.names, n); return ok }
func writableStat(st unix.Stat_t) bool {
	return int(st.Uid) == os.Getuid() && tagio.CanKeepGroup(int(st.Gid)) && st.Mode&0200 != 0 && st.Mode&(unix.S_ISUID|unix.S_ISGID|unix.S_ISVTX) == 0
}
func validPlaylistName(name string) bool {
	return len(name) > 4 && len(name) <= 255 && utf8.ValidString(name) && isSingleSegment(name) &&
		!strings.HasPrefix(name, ".") && !strings.ContainsFunc(name, unicode.IsControl) &&
		strings.EqualFold(name[len(name)-4:], ".nsp") && strings.TrimSpace(name[:len(name)-4]) != ""
}
func playlistName(id string) (string, bool) {
	b, err := base64.RawURLEncoding.DecodeString(id)
	return string(b), err == nil && id == playlistID(string(b)) && validPlaylistName(string(b))
}
func playlistStat(dir *os.File, name string) (st unix.Stat_t, err error) {
	err = unix.Fstatat(int(dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW)
	return st, err
}
func pick[T any](cond bool, a, b T) T {
	if cond {
		return a
	}
	return b
}
func (d *playlistDir) close() {
	if d.dir != nil {
		_ = d.dir.Close()
	}
	_ = d.root.Close()
}
func verifyPlaylistRead(dir *os.File, name string, opened unix.Stat_t) error {
	if after, err := playlistStat(dir, name); err != nil || !sameStat(after, opened) || !isRegular(after) || after.Ctim != opened.Ctim {
		return pick(errors.Is(err, os.ErrNotExist), errPlaylistMissing, errPlaylistConflict)
	}
	return nil
}
func playlistRevision(parent, st unix.Stat_t, data []byte) string {
	h, sum := sha256.New(), [sha256.Size]byte{}
	_, _ = fmt.Fprintf(h, "%d/%d/%d/%d/%d/%d/", parent.Dev, parent.Ino, st.Dev, st.Ino, st.Ctim.Sec, st.Ctim.Nsec)
	_, _ = h.Write(data)
	return hex.EncodeToString(h.Sum(sum[:0]))
}
func describePlaylist(name string, b []byte) playlistFile {
	p := playlistFile{ID: playlistID(name), Filename: name, Name: strings.TrimSuffix(name, filepath.Ext(name)), Original: pick(len(b) <= nsp.MaxBytes, &b, nil)}
	if draft, prob := nsp.Parse(b); prob != nil {
		p.Status, p.Message = prob.Status, prob.Message
	} else if p.Draft = draft; draft.Name != nil && *draft.Name != "" {
		p.Name = *draft.Name
	}
	return p
}
func readRegularAt[T any](dir *os.File, name string, st *unix.Stat_t, read func(io.Reader) (T, error)) (value T, opened unix.Stat_t, err error) {
	init, fd := unix.Stat_t{}, -1
	if st == nil {
		init, err = playlistStat(dir, name)
		st = &init
	}
	if err == nil && isRegular(*st) {
		fd, err = unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	}
	if err != nil || fd < 0 {
		return value, *st, pick(errors.Is(err, os.ErrNotExist), errPlaylistMissing, errPlaylistLocked)
	} else if unix.Fstat(fd, &opened) != nil || !sameStat(opened, *st) || !isRegular(opened) {
		_ = unix.Close(fd)
		_, err = playlistStat(dir, name)
		return value, opened, pick(errors.Is(err, os.ErrNotExist), errPlaylistMissing, errPlaylistConflict)
	}
	f := os.NewFile(uintptr(fd), name)
	value, err = read(f)
	_ = f.Close()
	if err != nil {
		return value, opened, errPlaylistLocked
	}
	return value, opened, verifyPlaylistRead(dir, name, opened)
}

func readPlaylist(r io.Reader) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, nsp.MaxBytes+1))
}

func (s *playlistStore) open(createName string) (*playlistDir, error) {
	abs, err := filepath.Abs(s.root)
	if !isSingleSegment(s.folder) {
		return nil, &playlistError{playlistLocked, "Set SHELF_PLAYLIST_DIR to a separate folder."}
	} else if s.root == "" || err != nil {
		return nil, errPlaylistLocked
	}
	fd, err := unix.Open("/", playlistDirFlags, 0)
	for part := range strings.SplitSeq(abs, "/") {
		if prev := fd; err == nil && part != "" {
			fd, err = unix.Openat(prev, part, playlistDirFlags, 0)
			_ = unix.Close(prev)
		}
	}
	if err != nil {
		return nil, errPlaylistLocked
	}
	d, dirFD := &playlistDir{root: os.NewFile(uintptr(fd), abs), counts: map[string]int{}}, -1
	if err = unix.Fstat(fd, &d.rootStat); err == nil {
		if dirFD, err = unix.Openat(fd, s.folder, playlistDirFlags, 0); errors.Is(err, os.ErrNotExist) {
			if d.writable = d.rootStat.Mode&0222 != 0 && unix.Faccessat(fd, ".", unix.W_OK|unix.X_OK, 0) == nil; createName == "" {
				return d, nil
			} else if aerr := s.allowed(d, createName, nil); aerr != nil {
				d.close()
				return nil, aerr
			} else if d.writable {
				if err = unix.Mkdirat(fd, s.folder, 0755); err == nil || errors.Is(err, os.ErrExist) {
					d.created = err == nil
					dirFD, err = unix.Openat(fd, s.folder, playlistDirFlags, 0)
				}
			}
		}
	}
	if err == nil {
		d.dir = os.NewFile(uintptr(dirFD), s.root+"/"+s.folder)
		if names, rerr := d.dir.Readdirnames(-1); rerr == nil && unix.Fstat(dirFD, &d.dirStat) == nil {
			for _, name := range names {
				if validPlaylistName(name) {
					d.names = append(d.names, name)
					d.counts[foldedName(name)]++
				}
			}
			slices.Sort(d.names)
			d.writable = d.dirStat.Mode&0222 != 0 && unix.Faccessat(dirFD, ".", unix.W_OK|unix.X_OK, 0) == nil
			return d, nil
		}
	}
	d.close()
	return nil, errPlaylistLocked
}

// Cache rules only for these open directories. An unreadable .ndignore must block writes.
func (s *playlistStore) allowed(d *playlistDir, name string, st *unix.Stat_t) error {
	if st != nil && d.counts[foldedName(name)] > 1 {
		return &playlistError{playlistLocked, "Another filename differs only in case or Unicode spelling."}
	} else if st != nil && (!d.writable || !writableStat(*st)) {
		return errPlaylistLocked
	}
	for step, dir := range [2]*os.File{d.root, d.dir} {
		if dir != nil && int(d.ignoreState) <= step && d.ignoreErr == nil && !d.ignoreAll {
			d.ignoreState = uint8(step + 1)
			if patterns, _, err := readRegularAt(dir, ".ndignore", nil, scanIgnoreLines); errors.Is(err, errPlaylistMissing) {
				continue
			} else if err != nil {
				d.ignoreErr = &playlistError{playlistLocked, "Could not read .ndignore. Check the file and its permissions."}
			} else {
				d.ignore.pushPatterns(patterns)
				d.ignoreAll = len(patterns) == 0 || (step == 0 && d.ignore.ignored(s.folder))
			}
		}
	}
	if target := s.folder + pick(name == "", "", "/"+name); d.ignoreErr != nil {
		return d.ignoreErr
	} else if d.ignoreAll || (name != "" && d.ignore.ignored(target)) {
		return &playlistError{playlistLocked, target + " is excluded by .ndignore."}
	}
	return nil
}
func (s *playlistStore) read(d *playlistDir, name string) (playlistFile, error) {
	return s.readAt(d, name, nil)
}
func (s *playlistStore) readAt(d *playlistDir, name string, st *unix.Stat_t) (p playlistFile, err error) {
	if d.dir == nil || (st == nil && !d.has(name)) {
		return p, errPlaylistMissing
	} else if b, opened, err := readRegularAt(d.dir, name, st, readPlaylist); err != nil {
		return p, err
	} else {
		if p = describePlaylist(name, b); st == nil {
			p.Revision = playlistRevision(d.dirStat, opened, b)
		}
		if p.Status == "" {
			if aerr := s.allowed(d, name, &opened); aerr != nil {
				p.Status, p.Message = playlistLocked, aerr.Error()
			}
		}
		return p, nil
	}
}
func (s *playlistStore) get(name string) (playlistFile, error) {
	d, err := s.open("")
	if err != nil {
		return playlistFile{}, err
	}
	defer d.close()
	return s.read(d, name)
}
func (s *playlistStore) list(ctx context.Context, q string, offset, limit int) (writable bool, files []playlistFile, total int, err error) {
	d, err := s.open("")
	if err != nil {
		return false, nil, 0, err
	}
	defer d.close()
	offset, limit, q = max(offset, 0), max(limit, 0), foldedName(strings.TrimSpace(q))
	files = make([]playlistFile, 0, min(limit, max(len(d.names)-offset, 0)))
	for _, name := range d.names {
		if err = ctx.Err(); err != nil {
			return false, nil, 0, err
		} else if st, serr := playlistStat(d.dir, name); errors.Is(serr, os.ErrNotExist) || (serr == nil && st.Mode&unix.S_IFMT != unix.S_IFREG) {
			continue
		} else if serr != nil {
			return false, nil, 0, &playlistError{playlistLocked, "Could not read the playlist folder."}
		} else if nameMatch, inPage := q == "" || strings.Contains(foldedName(name), q), total >= offset && len(files) < limit; inPage || !nameMatch {
			p, rerr := s.readAt(d, name, &st)
			if errors.Is(rerr, errPlaylistMissing) {
				continue
			}
			if rerr != nil {
				p = playlistFile{ID: playlistID(name), Filename: name, Name: name[:len(name)-4], Status: playlistLocked, Message: rerr.Error()}
			}
			if !nameMatch && !strings.Contains(foldedName(p.Name), q) {
				continue
			} else if inPage {
				files = append(files, playlistFile{ID: p.ID, Filename: p.Filename, Name: p.Name, Status: p.Status, Message: p.Message})
			}
		}
		total++
	}
	return d.writable, files, total, nil
}
func (s *playlistStore) target(d *playlistDir, name, revision string, parse bool) (p playlistFile, err error) {
	if revision != "" && d.dir == nil {
		return p, errPlaylistMissing
	} else if !d.writable {
		return p, errPlaylistLocked
	} else if err = s.allowed(d, name, nil); err != nil {
		return p, err
	} else if revision == "" {
		return p, pick[error](d.counts[foldedName(name)] > 0, errPlaylistExists, nil)
	} else if !d.has(name) {
		return p, errPlaylistMissing
	} else if b, opened, err := readRegularAt(d.dir, name, nil, readPlaylist); err != nil {
		return p, err
	} else if playlistRevision(d.dirStat, opened, b) != revision {
		return p, errPlaylistConflict
	} else if !parse {
		return p, s.allowed(d, name, &opened)
	} else if p = describePlaylist(name, b); p.Status != "" {
		return playlistFile{}, &playlistError{playlistRefused, p.Message}
	} else {
		p.Revision, p.stat = revision, opened
		return p, s.allowed(d, name, &opened)
	}
}
func (s *playlistStore) save(name, revision string, draft nsp.Draft) (out playlistFile, err error) {
	data, problem := nsp.Encode(draft)
	if problem != nil && (problem.Status != "oversize" || revision == "") {
		return out, problem
	}
	if !validPlaylistName(name) {
		return out, &playlistError{playlistRefused, "Enter a single .nsp filename."}
	}
	// Serialize Shelf's revision check and rename. Other writers can still change the file.
	s.mu.Lock()
	out, err = s.publish(name, revision, draft, data, problem)
	s.mu.Unlock()
	if err == nil && out.Scan != "unchanged" {
		p := describePlaylist(name, data)
		p.Revision, p.Warning = out.Revision, out.Warning
		return p, nil
	}
	return out, err
}
func (s *playlistStore) publish(name, revision string, draft nsp.Draft, data []byte, problem *nsp.Problem) (out playlistFile, err error) {
	updating, suffix := revision != "", [8]byte{}
	d, err := s.open(pick(updating, "", name))
	if err != nil {
		return out, err
	}
	defer d.close()
	prev, err := s.target(d, name, revision, true)
	if err != nil {
		return out, err
	} else if updating && (!ptrEq(prev.Draft.Name, draft.Name) || !ptrEq(prev.Draft.Comment, draft.Comment) || !ptrEq(prev.Draft.Public, draft.Public)) {
		return out, &playlistError{playlistRefused, "Change the name, comment or visibility in Navidrome."}
	} else if updating && nsp.Equivalent(*prev.Draft, draft) {
		return playlistFile{ID: prev.ID, Filename: prev.Filename, Name: prev.Name, Revision: prev.Revision, Original: prev.Original, Draft: prev.Draft, Scan: "unchanged"}, nil
	} else if problem != nil {
		return out, problem
	}
	_, _ = rand.Read(suffix[:])
	tmp, dirFD := ".shelf-tmp-"+hex.EncodeToString(suffix[:]), int(d.dir.Fd())
	fd, err := unix.Openat(dirFD, tmp, unix.O_RDWR|unix.O_CLOEXEC|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW, pick(updating, uint32(0600), 0644))
	if err != nil {
		return out, errPlaylistLocked
	}
	f, published, st := os.NewFile(uintptr(fd), tmp), false, unix.Stat_t{}
	defer func() {
		if !published && unix.Fstat(fd, &st) == nil && verifyPlaylistRead(d.dir, tmp, st) == nil {
			_ = unix.Unlinkat(dirFD, tmp, 0)
		}
		_ = f.Close()
	}()
	if unix.Fstat(fd, &st) != nil || (updating && st.Gid != prev.stat.Gid && f.Chown(-1, int(prev.stat.Gid)) != nil) {
		return out, errPlaylistLocked
	}
	mode := uint32(pick(updating, prev.stat.Mode, st.Mode)) & 0777
	if _, err = f.Write(data); err == nil && updating {
		err = f.Chmod(os.FileMode(mode))
	}
	if err == nil {
		if err = f.Sync(); err == nil && s.beforePublish != nil {
			s.beforePublish(tmp)
		}
	}
	if err != nil {
		return out, err
	}
	// Reopen both directories to catch replacements and changes to .ndignore before the rename.
	cur, err := s.open("")
	if err != nil {
		return out, err
	}
	if cur.dir == nil || !sameStat(cur.rootStat, d.rootStat) || !sameStat(cur.dirStat, d.dirStat) {
		cur.close()
		return out, errPlaylistConflict
	}
	_, err = s.target(cur, name, revision, false)
	cur.close()
	if err != nil {
		return out, err
	} else if unix.Fstat(fd, &st) != nil || int(st.Uid) != os.Getuid() || st.Size != int64(len(data)) || uint32(st.Mode)&07777 != mode || verifyPlaylistRead(d.dir, tmp, st) != nil || (updating && st.Gid != prev.stat.Gid) {
		return out, errPlaylistConflict
	} else if !writableStat(st) {
		return out, errPlaylistLocked
	} else if b, rerr := io.ReadAll(io.NewSectionReader(f, 0, int64(len(data))+1)); rerr != nil || !slices.Equal(b, data) {
		return out, errPlaylistConflict
	}
	if updating {
		err = unix.Renameat(dirFD, tmp, dirFD, name)
	} else {
		err = renameNoReplaceDirAt(d.dir, tmp, name)
	}
	if errors.Is(err, os.ErrExist) {
		return out, errPlaylistExists
	} else if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EINVAL) {
		return out, &playlistError{playlistRefused, "This filesystem cannot publish playlists atomically."}
	} else if err != nil {
		return out, errPlaylistLocked
	}
	published = true
	if (s.syncDir != nil && s.syncDir(d.dir) != nil) || (s.syncDir == nil && d.dir.Sync() != nil) || (d.created && d.root.Sync() != nil) {
		out.Warning = "Could not sync the playlist folder."
	}
	if unix.Fstat(fd, &st) != nil || verifyPlaylistRead(d.dir, name, st) != nil {
		out.Warning = strings.TrimSpace(out.Warning + " Reload before editing again.")
	} else {
		out.Revision = playlistRevision(d.dirStat, st, data)
	}
	return out, nil
}
