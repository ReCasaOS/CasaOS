package file

import (
	"errors"
	"io/fs"
	"slices"
)

// Entries looks at each of names, what a folder holds, with lstat: what it finds, in the order
// of the names, and the names of those that are there but cannot be read (a damaged disk answers
// EIO for one entry and serves the others, CasaOS#364), with the first reason. One that is gone
// since the folder was read is neither. The names and not the folder: os.ReadDir gives up at the
// first entry it cannot look at when the file system does not tell its type.
func Entries(names []string, lstat func(name string) (fs.FileInfo, error)) (found []fs.FileInfo, unreadable []string, reason error) {
	names = slices.Sorted(slices.Values(names))
	for _, name := range names {
		info, err := lstat(name)
		switch {
		case err == nil:
			found = append(found, info)
		case !errors.Is(err, fs.ErrNotExist):
			unreadable = append(unreadable, name)
			if reason == nil {
				reason = err
			}
		}
	}
	return found, unreadable, reason
}
