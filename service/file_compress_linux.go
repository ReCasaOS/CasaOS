//go:build linux

package service

import (
	"errors"
	"io/fs"
	"os"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"
)

// renameNoReplace gives the file tmp of the folder dir the name name, and
// fs.ErrExist when that name is taken: never over a file that is there.
func renameNoReplace(dir *os.File, tmp, name string) error {
	err := unix.Renameat2(int(dir.Fd()), tmp, int(dir.Fd()), name, unix.RENAME_NOREPLACE)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, unix.EEXIST):
		return fs.ErrExist
	case errors.Is(err, unix.EINVAL), errors.Is(err, unix.ENOSYS):
		// a filesystem without RENAME_NOREPLACE: a hard link never replaces either, then the
		// temporary name goes; one without hard links too gets an error, never an overwrite
		if err := unix.Linkat(int(dir.Fd()), tmp, int(dir.Fd()), name, 0); err != nil {
			if errors.Is(err, unix.EEXIST) {
				return fs.ErrExist
			}
			return err
		}
		if err := unix.Unlinkat(int(dir.Fd()), tmp, 0); err != nil {
			// the archive has its name: only the hidden temporary link stays behind
			logger.Error("could not remove the temporary name of an archive", zap.String("file", tmp), zap.Error(err))
		}
		return nil
	}
	return err
}
