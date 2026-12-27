package file

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"syscall"
)

// Copying in Files (an account's, CasaOS#168, and the owner's), inside os.Root: the source is read below the folder
// it is in, the destination written below its own, by the kernel's resolution relative to
// each root. Whatever is renamed while the copy runs (a folder swapped for a link to /etc),
// nothing is read or written outside the two folders.

// CopyInRoots copies srcRel of src into the folder dstDir of dst, under its own name.
// A link is copied as what it points to when that stays inside the
// folder that holds srcRel and is not spelled from /; skipped otherwise (ErrLinkOutside), as
// a link to nothing is (ErrLinkBroken) and a device or a pipe (ErrNotRegular), each said at
// the end. style "skip" leaves what is already there; anything else copies over it.
func CopyInRoots(ctx context.Context, src *os.Root, srcRel string, dst *os.Root, dstDir, style string) error {
	return CopyInRootsAs(ctx, src, srcRel, dst, path.Join(dstDir, path.Base(srcRel)), style)
}

// CopyInRootsAs is CopyInRoots to the name dstRel itself.
func CopyInRootsAs(ctx context.Context, src *os.Root, srcRel string, dst *os.Root, dstRel, style string) error {
	if parent := path.Dir(srcRel); parent != "." { // links are followed inside the item's folder only
		sub, err := src.OpenRoot(parent)
		if err != nil {
			return err
		}
		defer sub.Close()
		src, srcRel = sub, path.Base(srcRel)
	}
	err := copyRootEntry(ctx, src, srcRel, dst, dstRel, style, map[[2]uint64]bool{}, false)
	if err == nil || isSkipped(err) { // what is copied is on the disk before the copy is done
		if syncErr := SyncFolder(dst); syncErr != nil {
			return syncErr
		}
	}
	return err
}

// copyRootEntry copies s to d; made holds the folders this copy made, which it never copies:
// the destination may have been moved inside the source while it runs. A link to a folder
// inside a copied folder (nested) is skipped.
func copyRootEntry(ctx context.Context, src *os.Root, s string, dst *os.Root, d, style string, made map[[2]uint64]bool, nested bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if style == "skip" { // what is already there is left, whatever the source is
		if _, err := dst.Lstat(d); err == nil {
			return nil
		}
	}
	info, err := src.Lstat(s)
	if err != nil {
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		if target, err := src.Readlink(s); err != nil {
			return err
		} else if path.IsAbs(target) { // spelled from /: not followed, wherever it leads
			return fmt.Errorf("%s: %w", s, ErrLinkOutside)
		}
		// os.Root follows a link only while it stays below the root
		if info, err = src.Stat(s); errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%s: %w", s, ErrLinkBroken)
		} else if err != nil {
			return fmt.Errorf("%s: %w", s, ErrLinkOutside)
		} else if nested && info.IsDir() {
			return fmt.Errorf("%s: %w", s, ErrNotRegular)
		}
	}
	switch {
	case info.IsDir():
		if key, ok := fileKey(info); ok && made[key] {
			return fmt.Errorf("%s is a folder this copy made: it would copy into itself", s)
		}
		return copyRootDir(ctx, src, s, dst, d, style, info.Mode().Perm(), made)
	case info.Mode().IsRegular():
		return copyRootFile(ctx, src, s, dst, d, info.Mode().Perm())
	default:
		return fmt.Errorf("%s: %w", s, ErrNotRegular)
	}
}

// copyRootDir copies the folder s to d, given the permission bits of s once what it holds is
// copied; what is at d (a file, a link, an empty folder) gives way, a folder that holds
// something is copied into and keeps its mode.
func copyRootDir(ctx context.Context, src *os.Root, s string, dst *os.Root, d, style string, perm fs.FileMode, made map[[2]uint64]bool) (err error) {
	newFrom := FirstMissing(dst.Lstat, d) // read before the Remove: a folder that was there is not made by this copy
	// opened before anything at d gives way; read once d is made, so a copy into itself is seen
	dir, err := src.Open(s)
	if err != nil {
		return err
	}
	if newFrom == "" && dst.Remove(d) == nil {
		newFrom = d // what gave way: the folder made in its place is new
	}
	if err := dst.MkdirAll(d, perm|0o700); err != nil { // its owner fills it whatever its mode
		dir.Close()
		return err
	}
	defer chownOf(ctx).ApplyDown(dst, newFrom, d) // once what it holds is copied
	if newFrom != "" {
		defer func() {
			if err != nil && !isSkipped(err) {
				return // left writable by its owner, for the cleanup of a cancel or an error
			}
			if chmodErr := dst.Chmod(d, perm); chmodErr != nil {
				err = chmodErr
			}
		}()
	}
	if info, err := dst.Stat(d); err == nil {
		if key, ok := fileKey(info); ok {
			made[key] = true
		}
	}
	names, err := dir.Readdirnames(-1)
	dir.Close()
	if err != nil {
		return err
	}
	slices.Sort(names) // in name order
	var skipped error
	for _, name := range names {
		err := copyRootEntry(ctx, src, path.Join(s, name), dst, path.Join(d, name), style, made, true)
		if isSkipped(err) {
			skipped = err // the copy goes on, and says so at its end
			continue
		}
		if err != nil {
			return err
		}
	}
	return skipped
}

// isSkipped: an entry the copy leaves out and says so at its end.
func isSkipped(err error) bool {
	return errors.Is(err, ErrLinkOutside) || errors.Is(err, ErrLinkBroken) || errors.Is(err, ErrNotRegular)
}

// copyRootFile copies the file s to d: into a file of its own beside d, renamed over d once
// whole, so a cancel or an error leaves what d was; the permission bits of s only.
func copyRootFile(ctx context.Context, src *os.Root, s string, dst *os.Root, d string, perm fs.FileMode) error {
	// O_NONBLOCK: a pipe put in the file's place since it was looked at does not hold the copy
	in, err := src.OpenFile(s, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	inInfo, err := in.Stat()
	if err != nil {
		return err
	} else if !inInfo.Mode().IsRegular() {
		return fmt.Errorf("%s: %w", s, ErrNotRegular)
	}
	there, thereErr := dst.Lstat(d)
	if thereErr == nil && os.SameFile(inInfo, there) {
		return fmt.Errorf("%s is %s itself", d, s)
	}
	if dir := path.Dir(d); dir != "." { // folders made on the way get the owner too, deepest first
		if newFrom := FirstMissing(dst.Lstat, dir); newFrom != "" {
			if err := dst.MkdirAll(dir, 0o755); err != nil {
				return err
			}
			defer chownOf(ctx).ApplyDown(dst, newFrom, dir)
		}
	}
	var giveWay func() error
	if thereErr == nil && there.IsDir() {
		giveWay = func() error { return dst.Remove(d) } // an empty folder of the same name gives way
	}
	return writeAtomicIn(dst, d, giveWay, func(tmp *os.File) error {
		// by parts, to see ctx between them; each part is still copied by the kernel
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			if _, err := io.CopyN(tmp, in, 64<<20); err == io.EOF {
				break
			} else if err != nil {
				return err
			}
		}
		// a new file, or one copied over: both are this new file, the owner set for Files' new
		// files; before the mode, as a chown clears setuid and setgid
		chownOf(ctx).ApplyFile(tmp)
		return tmp.Chmod(perm)
	})
}

// writeAtomicIn writes name below root: a new file beside it, prepared (synced there when it
// is to be on the disk at once), then renamed over it, giveWay (when not nil) run just before; the folders on its way made.
func writeAtomicIn(root *os.Root, name string, giveWay func() error, prepare func(*os.File) error) error {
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
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if giveWay != nil {
		if err := giveWay(); err != nil {
			return err
		}
	}
	return root.Rename(tmpName, name)
}

// SizeIn is the size of rel below root, a folder counted with all it holds: entries are
// measured as they are (Lstat), links not followed, and nothing is read outside root.
func SizeIn(root *os.Root, rel string) (int64, error) {
	info, err := root.Lstat(rel)
	if err != nil {
		return 0, err
	}
	if !info.IsDir() {
		return info.Size(), nil
	}
	var size int64
	err = fs.WalkDir(root.FS(), rel, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // gone, or unreadable: not counted
		}
		if !d.IsDir() {
			if info, err := d.Info(); err == nil {
				size += info.Size()
			}
		}
		return nil
	})
	return size, err
}
