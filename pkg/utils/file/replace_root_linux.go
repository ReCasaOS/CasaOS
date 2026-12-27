package file

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// ErrLinkOutOfFolder: a file to replace is a link to a file in another folder.
var ErrLinkOutOfFolder = errors.New("the file is a link to another folder")

// ReplaceFileIn is ReplaceFileFromAs for name below root: a link is followed only to a file
// of its own folder, the new file keeps the old one's mode and owner, and a file with hard
// links is written in place.
func ReplaceFileIn(root *os.Root, name string, r io.Reader, c *Chown) error {
	name, err := SameFolderTarget(root, name)
	if err != nil {
		return err
	}
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return &fs.PathError{Op: "replace", Path: name, Err: ErrNotRegular}
	}
	st := info.Sys().(*syscall.Stat_t)
	if st.Nlink > 1 { // a rename would leave the file's other names on the old content: in place, at the cost of the old-or-new guarantee
		f, err := root.OpenFile(name, os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		if now, err := f.Stat(); err != nil || !os.SameFile(now, info) { // swapped since it was looked at
			f.Close()
			return &fs.PathError{Op: "replace", Path: name, Err: ErrLinkOutOfFolder}
		}
		c.ApplyFile(f)
		n, err := io.Copy(f, r) // the new content first, then the old tail cut: never an empty file on the way
		if err == nil {
			err = f.Truncate(n)
		}
		if err == nil && c != nil { // a chown clears setuid and setgid: put them back; a refused one changed nothing
			var now os.FileInfo
			if now, err = f.Stat(); err == nil && now.Mode() != info.Mode() {
				err = f.Chmod(info.Mode())
			}
		}
		if err == nil {
			err = f.Sync()
		}
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		return err
	}
	return writeAtomicIn(root, name, func(tmp *os.File) error {
		if c != nil {
			c.ApplyFile(tmp) // the chosen owner; a disk that keeps none refuses it, and the write goes on
		} else if err := tmp.Chown(int(st.Uid), int(st.Gid)); err != nil {
			return err
		}
		if err := tmp.Chmod(info.Mode()); err != nil { // after Chown, which clears setuid and setgid
			return err
		}
		_, err := io.Copy(tmp, r)
		return err
	})
}

// SameFolderTarget is name, or, when it is a link, the file of the same folder it leads to:
// a link anywhere else is ErrLinkOutOfFolder. What it leads to may not exist.
func SameFolderTarget(root *os.Root, name string) (string, error) {
	for hops := 0; ; hops++ {
		info, err := root.Lstat(name)
		if err != nil || info.Mode()&fs.ModeSymlink == 0 {
			return name, err
		}
		target, err := root.Readlink(name)
		if err != nil {
			return "", err
		}
		if filepath.IsAbs(target) && sameFolder(root, path.Dir(name), filepath.Dir(target)) {
			target = filepath.Base(target)
		} else if !filepath.IsAbs(target) && !slices.Contains(strings.Split(target, "/"), "..") {
			target = path.Clean(target) // ./a.txt is a.txt; a .. on the way is never taken away
		}
		if hops == 40 || target == "." || target == ".." || path.Base(target) != target {
			return "", &fs.PathError{Op: "replace", Path: name, Err: ErrLinkOutOfFolder}
		}
		name = path.Join(path.Dir(name), target)
	}
}

// sameFolder says whether dir below root and the folder at the path abs are one folder.
func sameFolder(root *os.Root, dir, abs string) bool {
	here, err := root.Stat(dir)
	if err != nil {
		return false
	}
	there, err := os.Stat(abs)
	return err == nil && os.SameFile(here, there)
}

// WriteFileAtomicIn is WriteFileAtomicFrom for name below root, the folders on its way made.
func WriteFileAtomicIn(root *os.Root, name string, r io.Reader, perm os.FileMode) error {
	return writeAtomicIn(root, name, func(tmp *os.File) error {
		if err := tmp.Chmod(perm); err != nil {
			return err
		}
		_, err := io.Copy(tmp, r)
		return err
	})
}

// writeAtomicIn is writeFileAtomic below root: a new file beside name, synced, renamed over it.
func writeAtomicIn(root *os.Root, name string, prepare func(*os.File) error) error {
	if err := root.MkdirAll(path.Dir(name), 0o755); err != nil {
		return err
	}
	random := make([]byte, 6)
	if _, err := rand.Read(random); err != nil {
		return err
	}
	tmpName := path.Join(path.Dir(name), ".casaos-"+hex.EncodeToString(random))
	tmp, err := root.OpenFile(tmpName, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer root.Remove(tmpName) // nothing left to remove once renamed
	err = prepare(tmp)
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return root.Rename(tmpName, name)
}

// ChunksReaderIn is ChunksReader for the chunks dir/1..dir/length below root.
func ChunksReaderIn(root *os.Root, dir string, length int) io.ReadCloser {
	r, w := io.Pipe()
	go func() {
		var err error
		for i := 1; i <= length && err == nil; i++ {
			err = appendChunkIn(w, root, path.Join(dir, strconv.Itoa(i)))
		}
		w.CloseWithError(err)
	}()
	return r
}

// appendChunkIn copies the chunk name, a regular file and never a link planted at its name
// (os.Root follows a link inside it, so the entry is looked at first, then matched).
// chunkSwap runs between the look at a chunk and its open, a var for the tests.
var chunkSwap = func(string) {}

func appendChunkIn(w io.Writer, root *os.Root, name string) error {
	entry, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !entry.Mode().IsRegular() {
		return &fs.PathError{Op: "read", Path: name, Err: ErrNotRegular}
	}
	chunkSwap(name)
	// nonblocking: something other than a file swapped in meanwhile is opened at once, then refused
	chunk, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer chunk.Close()
	if info, err := chunk.Stat(); err != nil {
		return err
	} else if !os.SameFile(info, entry) {
		return &fs.PathError{Op: "read", Path: name, Err: ErrNotRegular}
	}
	_, err = io.Copy(w, chunk)
	return err
}
