//go:build linux

package service

import (
	"errors"
	"io/fs"
	"os"
	"path"

	"golang.org/x/sys/unix"
)

// renameNoReplace gives the file tmp of the folder dir (rel below root) the name name, and
// fs.ErrExist when that name is taken: never over a file that is there.
func renameNoReplace(root *os.Root, dir *os.File, rel, tmp, name string) error {
	err := unix.Renameat2(int(dir.Fd()), tmp, int(dir.Fd()), name, unix.RENAME_NOREPLACE)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, unix.EEXIST):
		return fs.ErrExist
	case errors.Is(err, unix.EINVAL), errors.Is(err, unix.ENOSYS):
		// shortcut: a filesystem without RENAME_NOREPLACE (some FUSE ones) gets a look first, so a file
		// made in between could be replaced; upgrade if such a filesystem matters here.
		if _, err := root.Lstat(path.Join(rel, name)); err == nil {
			return fs.ErrExist
		}
		return root.Rename(path.Join(rel, tmp), path.Join(rel, name))
	}
	return err
}
