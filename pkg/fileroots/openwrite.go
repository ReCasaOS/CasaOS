package fileroots

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// OpenWriteBelow is OpenWrite on the deepest folder of p's path that exists, p itself
// included, and that folder's path: what is missing below it is made through the root.
func OpenWriteBelow(p string) (*os.Root, string, error) {
	dir := filepath.Clean(p)
	for dir != filepath.Dir(dir) {
		if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
			break
		}
		dir = filepath.Dir(dir)
	}
	root, err := OpenWrite(dir)
	if err != nil {
		return nil, "", err
	}
	return root, dir, nil
}

// Rel is p relative to dir, in the form an os.Root takes.
func Rel(dir, p string) string {
	rel, err := filepath.Rel(dir, filepath.Clean(p))
	if err != nil {
		return p // not below dir: the root refuses it
	}
	return filepath.ToSlash(rel)
}
