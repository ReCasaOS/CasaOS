//go:build linux

package service

import (
	"os"
	"syscall"
)

// diskRoom is the room left for a program that is not root, and the size, of the disk of the
// open folder f.
func diskRoom(f *os.File) (free, total uint64, err error) {
	var stat syscall.Statfs_t
	if err := syscall.Fstatfs(int(f.Fd()), &stat); err != nil {
		return 0, 0, err
	}
	return stat.Bavail * uint64(stat.Bsize), stat.Blocks * uint64(stat.Bsize), nil
}

// ownerOf is the owner and the group of rel below root: what an extraction makes there is theirs.
func ownerOf(root *os.Root, rel string) (uid, gid int, err error) {
	info, err := root.Stat(rel)
	if err != nil {
		return 0, 0, err
	}
	stat := info.Sys().(*syscall.Stat_t)
	return int(stat.Uid), int(stat.Gid), nil
}
