//go:build !unix

package downloads

import "os"

func ownedBy(os.FileInfo, int) bool { return true }
func writableDir(string) bool       { return true }
