//go:build linux || openbsd

package tagio

import (
	"os"
	"syscall"
)

func fileStampOf(fi os.FileInfo) (fileStamp, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fileStamp{}, false
	}
	return fileStamp{
		dev:     uint64(st.Dev),
		ino:     uint64(st.Ino),
		size:    fi.Size(),
		modNS:   fi.ModTime().UnixNano(),
		ctimeNS: st.Ctim.Nano(),
	}, true
}
