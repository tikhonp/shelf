//go:build unix

package library

import (
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// openNoFollowUnder opens rel beneath rootDir without following symlinks in any
// path component, returning the open descriptor and its FileInfo only when it
// is a regular file.
func openNoFollowUnder(rootDir, rel string) (*os.File, fs.FileInfo, error) {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, "\\") {
		return nil, nil, fs.ErrInvalid
	}
	parts := strings.Split(rel, "/")
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return nil, nil, fs.ErrInvalid
		}
	}

	dirFD, err := unix.Open(rootDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, &os.PathError{Op: "open", Path: rootDir, Err: err}
	}
	for _, seg := range parts[:len(parts)-1] {
		next, err := unix.Openat(dirFD, seg, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		_ = unix.Close(dirFD)
		if err != nil {
			return nil, nil, &os.PathError{Op: "open", Path: filepath.Join(rootDir, filepath.FromSlash(rel)), Err: err}
		}
		dirFD = next
	}
	leaf := parts[len(parts)-1]
	fd, err := unix.Openat(dirFD, leaf, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	_ = unix.Close(dirFD)
	if err != nil {
		return nil, nil, &os.PathError{Op: "open", Path: filepath.Join(rootDir, filepath.FromSlash(rel)), Err: err}
	}

	f := os.NewFile(uintptr(fd), filepath.Join(rootDir, filepath.FromSlash(rel)))
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fs.ErrInvalid
	}
	return f, st, nil
}

// dupFile duplicates f with CLOEXEC set so a background worker owns an
// independent descriptor for the same open file.
func dupFile(f *os.File) (*os.File, error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return nil, err
	}
	var dupFD int
	var dupErr error
	if err := rc.Control(func(fd uintptr) {
		dupFD, dupErr = unix.FcntlInt(fd, unix.F_DUPFD_CLOEXEC, 0)
	}); err != nil {
		return nil, err
	}
	if dupErr != nil {
		return nil, dupErr
	}
	return os.NewFile(uintptr(dupFD), f.Name()), nil
}

// ownedByUID reports whether info belongs to uid.
func ownedByUID(info fs.FileInfo, uid int) bool {
	if info == nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == uid
}

// ownedBySelf reports whether info belongs to shelf's runtime UID.
func ownedBySelf(info fs.FileInfo) bool {
	return ownedByUID(info, os.Getuid())
}

// singleLink reports whether info has exactly one hard link.
func singleLink(info fs.FileInfo) bool {
	if info == nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Nlink == 1
}

// removeEmptyDirAt removes an empty directory name beneath parent without
// following symlinks or unlinking regular files.
func removeEmptyDirAt(parent *os.File, name string) error {
	if parent == nil || !isSingleSegment(name) {
		return fs.ErrInvalid
	}
	rc, err := parent.SyscallConn()
	if err != nil {
		return err
	}
	var rmErr error
	if err := rc.Control(func(fd uintptr) {
		rmErr = unix.Unlinkat(int(fd), name, unix.AT_REMOVEDIR)
	}); err != nil {
		return err
	}
	if rmErr != nil {
		return &os.PathError{Op: "remove", Path: filepath.Join(parent.Name(), name), Err: rmErr}
	}
	return nil
}

// touchFile updates atime and mtime through f's open descriptor rather than by path.
func touchFile(f *os.File, t time.Time) error {
	rc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	tv := unix.NsecToTimeval(t.UnixNano())
	times := []unix.Timeval{tv, tv}
	var touchErr error
	if err := rc.Control(func(fd uintptr) {
		touchErr = unix.Futimes(int(fd), times)
	}); err != nil {
		return err
	}
	return touchErr
}

// isSymlinkLoop reports whether err came from refusing a symlink with O_NOFOLLOW.
func isSymlinkLoop(err error) bool {
	return errors.Is(err, syscall.ELOOP)
}

// availableDiskBytes returns the unprivileged free space on dir's filesystem.
func availableDiskBytes(dir string) (uint64, bool) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil || st.Bsize <= 0 {
		return 0, false
	}
	bsize := uint64(st.Bsize)
	bavail := uint64(st.Bavail)
	if bavail > math.MaxUint64/bsize {
		return math.MaxUint64, true
	}
	return bavail * bsize, true
}
