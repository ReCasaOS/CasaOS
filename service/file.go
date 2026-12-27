/*
 * @Author: LinkLeong link@icewhale.com
 * @Date: 2021-12-20 14:15:46
 * @LastEditors: LinkLeong
 * @LastEditTime: 2022-07-04 16:18:23
 * @FilePath: /CasaOS/service/file.go
 * @Description:
 * @Website: https://www.casaos.io
 * Copyright (c) 2022 by icewhale, All Rights Reserved.
 */
package service

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/config"
	"github.com/ReCasaOS/CasaOS/pkg/fileaccess"
	"github.com/ReCasaOS/CasaOS/pkg/fileroots"
	"github.com/ReCasaOS/CasaOS/pkg/utils/file"
	"github.com/moby/sys/mountinfo"
	"go.uber.org/zap"
)

var FileQueue sync.Map

var OpStrArr []string

// FileQueueLock guards FileQueue and OpStrArr together (a task is in FileQueue while its id is in OpStrArr), and fileOperateCancels.
var FileQueueLock sync.Mutex

// fileOperateCancels stops the operation of a running task, by its id: the queue runs one at a time, and starts none while one is in it.
var fileOperateCancels = map[string]context.CancelFunc{}

// fileMoveRename is how the owner's move is first tried, between the two folders it holds, a
// var for the tests that make it cross two disks.
var fileMoveRename = fileroots.RenameBetween

// fileCopyIn is how the owner's task copies, a var for the tests that hold a copy while it runs.
var fileCopyIn = file.CopyInRootsAs

var errSamePath = errors.New("the destination is the source or holds it")

type reader struct {
	ctx context.Context
	r   io.Reader
}

// NewReader wraps an io.Reader to handle context cancellation.
//
// Context state is checked BEFORE every Read.
func NewReader(ctx context.Context, r io.Reader) io.Reader {
	if r, ok := r.(*reader); ok && ctx == r.ctx {
		return r
	}
	return &reader{ctx: ctx, r: r}
}

func (r *reader) Read(p []byte) (n int, err error) {
	select {
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	default:
		return r.r.Read(p)
	}
}

type writer struct {
	ctx context.Context
	w   io.Writer
}

type copier struct {
	writer
}

func NewWriter(ctx context.Context, w io.Writer) io.Writer {
	if w, ok := w.(*copier); ok && ctx == w.ctx {
		return w
	}
	return &copier{writer{ctx: ctx, w: w}}
}

// Write implements io.Writer, but with context awareness.
func (w *writer) Write(p []byte) (n int, err error) {
	select {
	case <-w.ctx.Done():
		return 0, w.ctx.Err()
	default:
		return w.w.Write(p)
	}
}

// FileOperate runs the queued task k; the queue runs its tasks through ExecOpFile.
func FileOperate(k string) {
	ctx, cancel := context.WithCancel(context.Background())
	FileQueueLock.Lock()
	fileOperateCancels[k] = cancel
	FileQueueLock.Unlock()
	fileOperate(ctx, k)
}

// fileOperate runs the task k, registered in fileOperateCancels with the cancel of ctx; once it has stopped, the next task starts.
func fileOperate(ctx context.Context, k string) {
	finished := false
	var temp model.FileOperate
	defer func() {
		panicked := recover()
		if panicked != nil {
			logger.Error("file operation panicked", zap.String("id", k), zap.Any("panic", panicked), zap.Stack("stack"))
		}
		FileQueueLock.Lock()
		if cancel := fileOperateCancels[k]; cancel != nil {
			cancel()
		}
		delete(fileOperateCancels, k)
		if task, ok := FileQueue.Load(k); ok && panicked != nil { // what it did is not known: it failed
			failed := task.(model.FileOperate)
			failed.Finished, failed.Error = true, "internal"
			FileQueue.Store(k, failed)
		} else if ok && finished { // a task cancelled meanwhile stays out of the queue
			temp.ProcessedSize = max(temp.ProcessedSize, min(task.(model.FileOperate).ProcessedSize, temp.TotalSize)) // what the poll saw last, never past the total
			FileQueue.Store(k, temp)
		}
		FileQueueLock.Unlock()
		ExecOpFile()
	}()
	list, ok := FileQueue.Load(k)
	if !ok {
		return
	}

	temp = list.(model.FileOperate)
	temp.Item = slices.Clone(temp.Item) // its own: the progress poll writes the queue's copy meanwhile
	for i := range temp.Item {
		temp.Item[i].Finished = false // done is what the worker did, not a size the poll saw
	}
	// fail logs every failure and keeps the first one's code for the notifier
	fail := func(from string, err error) {
		if ctx.Err() != nil {
			logger.Info("file "+temp.Type+" cancelled", zap.String("from", from), zap.String("to", temp.To))
			return
		}
		logger.Error("file "+temp.Type+" failed", zap.String("from", from), zap.String("to", temp.To), zap.Error(err))
		if temp.Error == "" {
			temp.Error = failureCode(temp.Type, err)
		}
	}
	// an account's task: its folders as they are now, and only inside them
	var access *fileaccess.Scope
	if temp.Account != "" {
		var err error
		if access, err = fileaccess.For(config.CommonInfo.RuntimePath, temp.Account, false); err != nil {
			for _, v := range temp.Item {
				fail(v.From, err)
			}
			temp.Selected = len(temp.Item) // the event still counts them
			temp.Item = nil
		}
	}
	if temp.Type == "delete" {
		deleteItems(ctx, k, &temp, access, fail)
	}
	if temp.Type == "extract" {
		extractItems(ctx, k, &temp, access, fail)
	}
	if temp.Type == "compress" {
		compressItems(ctx, k, &temp, access, fail)
	}
	// what a copy, or a move to another disk, makes is given the owner set for Files' new files
	ctx = file.WithChown(ctx, file.NewChown())
	for i := 0; i < len(temp.Item) && ctx.Err() == nil && (temp.Type == "copy" || temp.Type == "move"); i++ {
		v := temp.Item[i]
		if access != nil {
			if err := accountOperate(ctx, access, temp.Type, temp.Style, v.From, temp.To); err != nil {
				fail(v.From, err)
			} else {
				temp.Item[i].Finished, temp.Item[i].ProcessedSize = true, temp.Item[i].Size
			}
			continue
		}
		if err := ownerOperate(ctx, temp.Type, temp.Style, v.From, temp.To); err != nil {
			fail(v.From, err)
		} else {
			temp.Item[i].Finished, temp.Item[i].ProcessedSize = true, temp.Item[i].Size
		}
	}
	var done int64
	for _, item := range temp.Item {
		done += item.ProcessedSize
	}
	temp.ProcessedSize = max(temp.ProcessedSize, done)
	temp.Finished = true
	finished = true
}

// failureCode is what the dashboard is told of a failed task: a short code, never a path or
// the error's own text, which may name folders outside the caller's (CasaOS#335).
func failureCode(kind string, err error) string {
	switch {
	case errors.Is(err, errSamePath):
		return "same_path"
	case errors.Is(err, file.ErrHoldsMountPoint):
		return "mount_point"
	case errors.Is(err, file.ErrNotRegular):
		return "not_regular"
	case errors.Is(err, file.ErrLinkOutside):
		return "outside_roots"
	case errors.Is(err, file.ErrLinkBroken):
		return "broken_link"
	case errors.Is(err, fileroots.ErrLinkInPath):
		return "link_in_path"
	case errors.Is(err, ErrEncrypted):
		return "encrypted"
	case errors.Is(err, ErrNotArchive):
		return "not_archive"
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		return "no_space"
	case errors.Is(err, syscall.EIO): // the disk itself: an entry it cannot read or delete (CasaOS#364)
		return "io_error"
	case errors.Is(err, fs.ErrPermission), errors.Is(err, syscall.EROFS):
		return "permission_denied"
	case errors.Is(err, fs.ErrNotExist):
		return "not_found"
	default:
		return kind + "_failed"
	}
}

// progressOf is the size copied so far of from, at its destination: for an account's
// task, measured through the root of the destination folder, links not followed.
func progressOf(task model.FileOperate, from string) (int64, error) {
	if task.Account == "" {
		root, err := fileroots.OpenWrite(task.To) // the folder the copy writes in
		if err != nil {
			return 0, err
		}
		defer root.Close()
		return file.SizeIn(root, filepath.Base(from))
	}
	access, err := fileaccess.For(config.CommonInfo.RuntimePath, task.Account, false)
	if err != nil {
		return 0, err
	}
	root, _, rel, err := access.Root(fileaccess.Write, task.To, false)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	return file.SizeIn(root, path.Join(rel, path.Base(from)))
}

// ownerOperate copies or moves from into the folder to for the owner, through the folders it
// holds: to, and the folder of a move's source, opened without following a link that is not
// declared ([file] TrustedLinks); the folder of a copy's source opened as it is read today.
func ownerOperate(ctx context.Context, kind, style, from, to string) error {
	if file.Overlap(from, to) { // the route refuses these: never remove or overwrite the source
		return errSamePath
	}
	name := filepath.Base(from)
	var dst, src *os.Root
	var err error
	target := name
	if kind == "move" {
		dst, err = fileroots.OpenWrite(to)
	} else { // a copy makes the folders of to that are missing, as it did
		var dir string
		dst, dir, err = fileroots.OpenWriteBelow(to)
		target = path.Join(fileroots.Rel(dir, to), name)
	}
	if err != nil {
		return err
	}
	defer dst.Close()
	if kind == "move" {
		src, err = fileroots.OpenWrite(filepath.Dir(from))
	} else {
		src, err = os.OpenRoot(filepath.Dir(from))
	}
	if err != nil {
		return err
	}
	defer src.Close()
	// what a move removes is removed whole, a cancel aside, as it was
	whole := context.WithoutCancel(ctx)

	if kind == "move" {
		if _, err := dst.Lstat(name); err == nil {
			if style == "skip" {
				return nil
			}
			if err := removeHeld(whole, dst, name); err != nil {
				return err
			}
		}
		// a rename on the same disk; on another one a copy, and the source is removed only once all of it is copied
		err := fileMoveRename(src, name, dst, name)
		if !errors.Is(err, syscall.EXDEV) {
			return err
		}
		// a disk mounted in the source stops its removal: then it is not copied either, rather than left whole in two places
		if err := checkHeld(src, name); err != nil {
			return err
		}
		// nothing was there: whatever appears meanwhile is copied over, never skipped while the source goes
		if err := copyFrom(ctx, src, filepath.Dir(from), name, dst, name, "overwrite"); err != nil {
			if !coreStopping.Load() {
				removeTree(whole, dst, name)
			}
			return err
		}
		return removeHeld(whole, src, name)
	}

	_, statErr := dst.Lstat(target) // a link to nothing there is there too
	err = copyFrom(ctx, src, filepath.Dir(from), name, dst, target, style)
	if err != nil && ctx.Err() != nil && statErr != nil && !coreStopping.Load() {
		removeTree(whole, dst, target) // the half copy of a cancelled task
	}
	return err
}

// copyFrom copies name of src (the folder srcDir) to target of dst. A link is followed inside
// the folder that holds name; when that folder is outside [file] ManagementRoots (name is one
// of them), inside name only.
func copyFrom(ctx context.Context, src *os.Root, srcDir, name string, dst *os.Root, target, style string) error {
	if fileroots.Default.Confined() {
		if _, err := fileroots.Default.Check(srcDir); err != nil {
			if sub, err := src.OpenRoot(name); err == nil { // a folder; a file holds no link to follow
				defer sub.Close()
				return fileCopyIn(ctx, sub, ".", dst, target, style)
			}
		}
	}
	return fileCopyIn(ctx, src, name, dst, target, style)
}

// accountOperate copies or moves from into the folder to for an account, checked against
// its folders as they are now, and done inside them through os.Root: a folder swapped for
// a link while the task waited or runs leads nowhere outside.
func accountOperate(ctx context.Context, access *fileaccess.Scope, kind, style, from, to string) error {
	fromIntent := fileaccess.Read
	if kind == "move" {
		fromIntent = fileaccess.Write
		entry := from
		if err := access.CheckEntries(&entry); err != nil {
			return err
		}
	}
	if err := access.Check(fromIntent, &from); err != nil {
		return err
	}
	if err := access.Check(fileaccess.Write, &to); err != nil {
		return err
	}
	if file.Overlap(from, to) {
		return errSamePath
	}
	srcFolder, srcRel := access.FolderOf(from)
	dstFolder, dstRel := access.FolderOf(to)
	src, err := fileroots.OpenFolder(srcFolder)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := fileroots.OpenFolder(dstFolder)
	if err != nil {
		return err
	}
	defer dst.Close()
	name := path.Base(srcRel)
	if srcRel == "." { // the folder itself: copied or moved under its own name
		name = path.Base(srcFolder)
	}
	target := path.Join(dstRel, name)

	if kind == "move" {
		if _, err := dst.Lstat(target); err == nil {
			if style == "skip" {
				return nil
			}
			if err := file.CheckNoMountPoint(path.Join(dstFolder, target)); err != nil {
				return err
			}
			if err := dst.RemoveAll(target); err != nil {
				return err
			}
		}
		// a rename inside one folder; across two, or two disks, a copy, then the source goes
		if srcFolder == dstFolder {
			err := src.Rename(srcRel, target)
			if !errors.Is(err, syscall.EXDEV) {
				return err
			}
		}
		if err := file.CheckNoMountPoint(path.Join(srcFolder, srcRel)); err != nil {
			return err
		}
		// nothing was there: whatever appears meanwhile is copied over, never skipped while the source goes
		if err := file.CopyInRootsAs(ctx, src, srcRel, dst, target, "overwrite"); err != nil {
			return err
		}
		return src.RemoveAll(srcRel)
	}

	_, statErr := dst.Lstat(target)
	err = file.CopyInRootsAs(ctx, src, srcRel, dst, target, style)
	if err != nil && ctx.Err() != nil && statErr != nil {
		dst.RemoveAll(target) // the half copy of a cancelled task
	}
	return err
}

// CancelFileOperate takes the task id ("0": every task) out of the queue and stops its operation; the next task starts once that operation has stopped.
func CancelFileOperate(id string) {
	FileQueueLock.Lock()
	defer FileQueueLock.Unlock()
	running := ""
	if len(OpStrArr) > 0 {
		running = OpStrArr[0]
	}
	waiting := []string{}
	for _, v := range OpStrArr {
		if id != "0" && v != id {
			waiting = append(waiting, v)
		}
	}
	OpStrArr = waiting
	FileQueue.Range(func(k, _ interface{}) bool {
		if id == "0" || k == id {
			FileQueue.Delete(k)
			if cancel := fileOperateCancels[k.(string)]; cancel != nil {
				cancel()
			}
		}
		return true
	})
	if len(OpStrArr) > 0 && OpStrArr[0] != running {
		go ExecOpFile()
	}
}

// coreStopping is set once the core is told to stop: no task starts any more, and a copy that is
// stopped keeps the files it has already copied whole, as it did when the core simply died.
var coreStopping atomic.Bool

// FileOperationsStopWait is how long the core's end waits for the running file operation: a copy
// sees its cancel between two parts of 64 MiB, which a slow stick takes several seconds to write.
const FileOperationsStopWait = 20 * time.Second

// StopFileOperations stops the running copy, move, delete, archive or extraction as the core ends
// (an update, a restart, the box shutting down), and waits for it, at most wait: cut by the signal
// instead, a copy leaves its temporary file on the disk (CasaOS#364).
func StopFileOperations(wait time.Duration) {
	coreStopping.Store(true)
	CancelFileOperate("0")
	for end := time.Now().Add(wait); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		FileQueueLock.Lock()
		running := len(fileOperateCancels)
		FileQueueLock.Unlock()
		if running == 0 {
			return
		}
	}
	logger.Error("a file operation was still running when the core stopped")
}

// ExecOpFile starts the task at the head of the queue, unless an operation is still in it (a cancelled one may still be stopping: two at once could write
// into the same folder) or that task has already run.
func ExecOpFile() {
	FileQueueLock.Lock()
	defer FileQueueLock.Unlock()
	if len(OpStrArr) == 0 || len(fileOperateCancels) > 0 || coreStopping.Load() {
		return
	}
	k := OpStrArr[0]
	if task, ok := FileQueue.Load(k); !ok || task.(model.FileOperate).Finished {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	fileOperateCancels[k] = cancel // before the goroutine: no second start in between
	go fileOperate(ctx, k)
}

// file move or copy and send notify
func CheckFileStatus() {
	for {
		FileQueueLock.Lock()
		ids := append([]string(nil), OpStrArr...)
		FileQueueLock.Unlock()
		if len(ids) == 0 {
			return
		}
		for _, v := range ids {
			var total int64 = 0
			item, ok := FileQueue.Load(v)
			if !ok {
				continue
			}
			temp := item.(model.FileOperate)
			if temp.Type != "copy" && temp.Type != "move" { // the others say their own progress
				continue
			}
			for i := 0; i < len(temp.Item); i++ {
				if !temp.Item[i].Finished {
					size, err := progressOf(temp, temp.Item[i].From)
					if err != nil {
						continue
					}
					temp.Item[i].ProcessedSize = size
					if size == temp.Item[i].Size {
						temp.Item[i].Finished = true
					}
					total += size
				} else {
					total += temp.Item[i].ProcessedSize
				}
			}
			temp.ProcessedSize = total
			FileQueueLock.Lock()
			if current, ok := FileQueue.Load(v); ok { // still queued: only the progress, FileOperate's outcome stays
				task := current.(model.FileOperate)
				task.Item, task.ProcessedSize = temp.Item, temp.ProcessedSize
				FileQueue.Store(v, task)
			}
			FileQueueLock.Unlock()
		}
		time.Sleep(time.Second * 3)
	}
}
func IsMounted(path string) bool {
	mounted, _ := mountinfo.Mounted(path)
	if mounted {
		return true
	}
	connections := MyService.Connections().GetConnectionsList()
	for _, v := range connections {
		if v.MountPoint == path {
			return true
		}
	}
	return false
}
