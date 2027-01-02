//go:build linux

package widgethistory

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func ownedFile(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid()
}
func safeDirectory(info os.FileInfo) bool { return info.Mode().Perm()&0022 == 0 }

func storageAvailable(dir string) bool {
	var fs unix.Statfs_t
	return unix.Statfs(dir, &fs) == nil && uint64(fs.Bavail)*uint64(fs.Bsize) >= 128<<20
}
