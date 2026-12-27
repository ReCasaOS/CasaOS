package service

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"

	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/fileaccess"
	"github.com/ReCasaOS/CasaOS/pkg/fileroots"
	"github.com/ReCasaOS/CasaOS/pkg/utils/file"
)

// deleteItems deletes for good each item of the task k, as the queue's "delete" task (CasaOS#335):
// one item after the other, each marked done once it is gone. A cancel stops between two
// entries; what is already deleted stays deleted.
func deleteItems(ctx context.Context, k string, task *model.FileOperate, access *fileaccess.Scope, fail func(string, error)) {
	for i := 0; i < len(task.Item) && ctx.Err() == nil; i++ {
		if err := deleteOne(ctx, access, task.Item[i].From); goneIsRemoved(err) != nil { // already gone is deleted
			fail(task.Item[i].From, err)
			continue
		}
		task.Item[i].Finished = true
		FileQueueLock.Lock()
		if current, ok := FileQueue.Load(k); ok { // for the notifier's count; a cancelled task stays out
			queued := current.(model.FileOperate)
			if i < len(queued.Item) {
				queued.Item[i].Finished = true
				FileQueue.Store(k, queued)
			}
		}
		FileQueueLock.Unlock()
	}
}

// deleteOne deletes from: for an account through the root of its folder, checked against its
// folders as they are now; never a folder that holds a mounted disk.
func deleteOne(ctx context.Context, access *fileaccess.Scope, from string) error {
	if !filepath.IsAbs(from) || filepath.Clean(from) == "/" {
		return fs.ErrInvalid
	}
	if access != nil {
		root, folder, rel, err := access.Root(fileaccess.Write, from, true)
		if err != nil {
			return err
		}
		defer root.Close()
		if err := file.CheckNoMountPoint(path.Join(folder, rel)); err != nil {
			return err
		}
		return removeTree(ctx, root, rel)
	}
	// the folder it is in, without following a link that is not declared; from itself may be
	// a link, removed as one
	root, err := fileroots.OpenWrite(filepath.Dir(from))
	if err != nil {
		return err
	}
	defer root.Close()
	// the mounts are looked for where the held folder is now, not where from leads
	held, err := heldPath(root, filepath.Base(from))
	if err != nil {
		return err
	}
	if IsMounted(from) || IsMounted(held) {
		return file.ErrHoldsMountPoint
	}
	return removeHeld(ctx, root, filepath.Base(from))
}

// heldPath is the path of name below root where the held folder is now.
func heldPath(root *os.Root, name string) (string, error) {
	held, err := fileroots.Held(root)
	if err != nil {
		return "", err
	}
	return filepath.Join(held, name), nil
}

// checkHeld is ErrHoldsMountPoint when a disk or a share is mounted at name below root or under
// it, looked for where the held folder is now, not where a path to it leads.
func checkHeld(root *os.Root, name string) error {
	held, err := heldPath(root, name)
	if err != nil {
		return err
	}
	return file.CheckNoMountPoint(held)
}

// removeHeld removes name below root as the owner's delete does: never a tree that holds a mount.
func removeHeld(ctx context.Context, root *os.Root, name string) error {
	if err := checkHeld(root, name); err != nil {
		return err
	}
	return removeTree(ctx, root, name)
}

// DeleteForOwner deletes from for good for the owner, as the queue's delete task does.
func DeleteForOwner(ctx context.Context, from string) error {
	return goneIsRemoved(deleteOne(ctx, nil, from))
}

// removeTree removes rel below root, what it holds first, and stops between two entries once
// ctx is done. A link is removed, never followed, and each folder is walked through its own
// handle, checked to be the folder that was listed: one swapped for a link meanwhile is refused,
// and one on another disk than the folder it is in (a mount) is not gone into.
// What is already gone counts as removed.
func removeTree(ctx context.Context, root *os.Root, rel string) error {
	dir, name := root, path.Base(rel)
	if parent := path.Dir(rel); parent != "." {
		sub, err := root.OpenRoot(parent)
		if err != nil {
			return goneIsRemoved(err)
		}
		defer sub.Close()
		dir = sub
	}
	return removeEntry(ctx, dir, name)
}

// removeEntry removes name, one element, from the folder dir.
func removeEntry(ctx context.Context, dir *os.Root, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := dir.Lstat(name)
	if err != nil {
		return goneIsRemoved(err)
	}
	if !info.IsDir() { // a file or a link
		return goneIsRemoved(dir.Remove(name))
	}
	if dir.Remove(name) == nil { // empty, even one it cannot read
		return nil
	}
	if parent, err := dir.Stat("."); err != nil {
		return err
	} else if file.OtherDevice(parent, info) {
		return file.ErrHoldsMountPoint
	}
	sub, err := dir.OpenRoot(name)
	if err != nil {
		return goneIsRemoved(err)
	}
	defer sub.Close()
	if now, err := sub.Stat("."); err != nil || !os.SameFile(now, info) {
		return errChangedWhileDeleted
	}
	for {
		// read again from the start each time: entries are removed while it is read
		d, err := sub.Open(".")
		if err != nil {
			return err
		}
		names, err := d.Readdirnames(1024)
		d.Close()
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if len(names) == 0 {
			break
		}
		for _, n := range names {
			if err := removeEntry(ctx, sub, n); err != nil {
				return err
			}
		}
	}
	return goneIsRemoved(dir.Remove(name))
}

var errChangedWhileDeleted = errors.New("a folder was replaced while it was deleted")

// goneIsRemoved takes an entry that is not there any more as removed.
func goneIsRemoved(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
