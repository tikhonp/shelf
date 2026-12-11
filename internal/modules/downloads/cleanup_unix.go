//go:build unix

package downloads

import (
	"os"
	"syscall"
)

func ownedBy(fi os.FileInfo, uid int) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == uid
}

func writableDir(dir string) bool { return syscall.Access(dir, 0x2) == nil }
