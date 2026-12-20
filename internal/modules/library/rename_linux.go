//go:build linux

package library

import (
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// renameNoReplaceDirAt atomically renames oldName to newName in parent using RENAME_NOREPLACE.
func renameNoReplaceDirAt(parent *os.File, oldName, newName string) error {
	if parent == nil || !isSingleSegment(oldName) || !isSingleSegment(newName) {
		return fs.ErrInvalid
	}
	rc, err := parent.SyscallConn()
	if err != nil {
		return err
	}
	var renameErr error
	if err := rc.Control(func(fd uintptr) {
		renameErr = unix.Renameat2(int(fd), oldName, int(fd), newName, unix.RENAME_NOREPLACE)
		if renameErr == nil {
			_ = unix.Fsync(int(fd))
		}
	}); err != nil {
		return err
	}
	if renameErr != nil {
		return &os.PathError{Op: "rename", Path: filepath.Join(parent.Name(), newName), Err: renameErr}
	}
	return nil
}

// renameNoReplaceDir atomically renames oldName to newName in parentDir using RENAME_NOREPLACE.
func renameNoReplaceDir(parentDir, oldName, newName string) error {
	if parentDir == "" || !isSingleSegment(oldName) || !isSingleSegment(newName) {
		return fs.ErrInvalid
	}
	parentDir = filepath.Clean(parentDir)
	fd, err := unix.Open(parentDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return &os.PathError{Op: "open", Path: parentDir, Err: err}
	}
	parent := os.NewFile(uintptr(fd), parentDir)
	defer func() { _ = parent.Close() }()
	return renameNoReplaceDirAt(parent, oldName, newName)
}
