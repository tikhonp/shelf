//go:build !linux && !darwin && !freebsd && !netbsd && !openbsd

package tagio

import "os"

func fileStampOf(os.FileInfo) (fileStamp, bool) {
	return fileStamp{}, false
}
