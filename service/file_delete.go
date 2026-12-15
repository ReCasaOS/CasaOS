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
	"github.com/ReCasaOS/CasaOS/pkg/utils/file"
)

// deleteItems deletes for good each item of the task k, as the queue's "delete" task (CasaOS#335):
// one item after the other, each marked done once it is gone. A cancel stops between two
// entries; what is already deleted stays deleted.
func deleteItems(ctx context.Context, k string, task *model.FileOperate, access *fileaccess.Scope, fail func(string, error)) {
	for i := 0; i < len(task.Item) && ctx.Err() == nil; i++ {
		if err := deleteOne(ctx, access, task.Item[i].From); err != nil && !errors.Is(err, fs.ErrNotExist) { // already gone is deleted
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
	if IsMounted(from) {
		return file.ErrHoldsMountPoint
	}
	if err := file.CheckNoMountPoint(from); err != nil {
		return err
	}
	root, err := os.OpenRoot(filepath.Dir(from))
	if err != nil {
		return err
	}
	defer root.Close()
	return removeTree(ctx, root, filepath.Base(from))
}

// removeTree removes rel below root, what it holds first, and stops between two entries once
// ctx is done. A link is removed, never followed.
func removeTree(ctx context.Context, root *os.Root, rel string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := root.Lstat(rel)
	if err != nil {
		return err
	}
	if info.IsDir() {
		if root.Remove(rel) == nil { // empty: gone, even when it cannot be read
			return nil
		}
		for {
			// read again from the start each time: entries are removed while it is read
			dir, err := root.Open(rel)
			if err != nil {
				return err
			}
			names, err := dir.Readdirnames(1024)
			dir.Close()
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			if len(names) == 0 {
				break
			}
			for _, name := range names {
				if err := removeTree(ctx, root, path.Join(rel, name)); err != nil {
					return err
				}
			}
		}
	}
	return root.Remove(rel)
}
