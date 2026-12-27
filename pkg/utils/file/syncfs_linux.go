package file

import (
	"os"

	"golang.org/x/sys/unix"
)

// SyncFolder writes to the disk what is pending on the filesystem of the folder root holds, a
// var for the tests.
var SyncFolder = func(root *os.Root) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	return unix.Syncfs(int(dir.Fd()))
}
