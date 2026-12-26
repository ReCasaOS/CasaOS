package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	cfile "github.com/ReCasaOS/CasaOS-Common/utils/file"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/fileaccess"
	"github.com/ReCasaOS/CasaOS/pkg/utils/file"
	"github.com/mholt/archives"
	"go.uber.org/zap"
)

// Making an archive of a selection in a folder of the box, as a task of the copy queue
// (CasaOS#335). 7z and rar are never made: the library reads them only, and rar is not free.

// CompressFormats are the formats an archive is made in, as the dashboard names them.
var CompressFormats = []string{"zip", "tar", "tar.gz"}

// compressAlgorithms are their names for CasaOS-Common's GetCompressionAlgorithm.
var compressAlgorithms = map[string]string{"zip": "zip", "tar": "tar", "tar.gz": "targz"}

// checkNoMountPoint refuses an item that holds a mounted disk or share, a var for the tests.
var checkNoMountPoint = file.CheckNoMountPoint

// ErrNotCompressFormat is a format CompressFormats does not name.
var ErrNotCompressFormat = errors.New("not a format the box makes archives in")

// compressItems makes the task's archive of its items in task.To.
func compressItems(ctx context.Context, k string, task *model.FileOperate, access *fileaccess.Scope, fail func(string, error)) {
	c := &compression{task: k}
	if err := c.run(ctx, access, task); err != nil {
		fail(task.To, err)
		return
	}
	for i := range task.Item {
		task.Item[i].Finished = true
	}
	task.ProcessedSize = c.written
}

// compression is one archive being made.
type compression struct {
	task    string
	written int64 // bytes of the archive written so far
	since   int64 // since the room was last looked at
	// cancelled is the task's ctx.Err: a cancel stops the archive inside a big file too
	cancelled func() error
}

// run writes the archive under a hidden temporary name in task.To, then gives it its name,
// never one that is taken. Whatever goes wrong or a cancel removes the temporary file.
func (c *compression) run(ctx context.Context, access *fileaccess.Scope, task *model.FileOperate) error {
	algorithm, ok := compressAlgorithms[task.Format]
	if !ok {
		return ErrNotCompressFormat
	}
	ext, format, err := cfile.GetCompressionAlgorithm(algorithm)
	if err != nil {
		return err
	}
	items := make([]string, len(task.Item))
	for i, item := range task.Item {
		items[i] = item.From
	}
	if ArchiveInside(task.To, items) { // checked again: links may have changed since it was asked
		return errSamePath
	}
	for _, item := range items {
		// as copy and move: a mount inside could show the archive being made, or another disk
		if err := checkNoMountPoint(item); err != nil {
			return err
		}
	}

	parent, rel, err := openTarget(access, task.To)
	if err != nil {
		return err
	}
	defer parent.Close()
	uid, gid, err := ownerOf(parent, rel)
	if err != nil {
		return err
	}
	dir, err := parent.Open(rel)
	if err != nil {
		return err
	}
	defer dir.Close()

	base := task.Name
	if base == "" {
		base = "Archive"
	}
	base = fitName(base, maxNamePart-len(" (1000)")-len(ext)) // cut now: a rename past it fails once all is written
	if err := roomLeft(dir); err != nil {
		return err
	}
	tmp := fmt.Sprintf(".archive-%.8s.partial", c.task) // short: the final name may be near the limit
	out, err := parent.OpenFile(path.Join(rel, tmp), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	done := false
	defer func() {
		out.Close()
		if !done {
			if rmErr := parent.Remove(path.Join(rel, tmp)); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
				logger.Error("could not remove an archive left half made", zap.String("file", tmp), zap.Error(rmErr))
			}
		}
	}()
	if c := file.NewChown(); c != nil { // the owner set for Files' new files; none: the folder's, as before
		c.ApplyFile(out)
	} else if err := out.Chown(uid, gid); err != nil {
		return err
	}
	c.cancelled = ctx.Err

	w := &roomWriter{w: &countingWriter{w: out, n: &c.written}, room: dir, since: &c.since, onCheck: c.report}
	if access == nil {
		err = cfile.WriteArchive(ctx, w, format, file.CommonPrefix(filepath.Separator, items...), items)
	} else {
		err = writeAccountArchive(ctx, access, w, format, items)
	}
	if err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil { // cancelled while its last file was written
		return err
	}
	if err := roomLeft(dir); err != nil { // less than a room check's worth written, past the room
		return err
	}
	for n := 1; n <= 1000; n++ {
		name := base + ext
		if n > 1 {
			name = fmt.Sprintf("%s (%d)%s", base, n, ext)
		}
		err := renameNoReplace(dir, tmp, name)
		if err == nil {
			done = true
			return nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	return fs.ErrExist
}

// writeAccountArchive is WriteArchive for an account: its items, all in one of the folders
// it may read, are read through that folder's root.
func writeAccountArchive(ctx context.Context, access *fileaccess.Scope, w io.Writer, format archives.ArchiverAsync, items []string) error {
	root, folder, _, err := access.Root(fileaccess.Read, items[0], false)
	if err != nil {
		return err
	}
	defer root.Close()
	rels := make([]string, len(items))
	for i, p := range items {
		if err := access.Check(fileaccess.Read, &p); err != nil {
			return err
		}
		f, rel := access.FolderOf(p)
		if f != folder { // one archive, one folder: what the screen selects is in one
			return fileaccess.ErrPathNotRooted
		}
		rels[i], items[i] = rel, p
	}
	commonRel, err := filepath.Rel(folder, file.CommonPrefix(filepath.Separator, items...))
	if err != nil || !filepath.IsLocal(commonRel) && commonRel != "." {
		return fileaccess.ErrPathNotRooted
	}
	return cfile.WriteArchiveIn(ctx, w, format, root, folder, filepath.ToSlash(commonRel), rels)
}

// ArchiveInside says whether the folder to is one of items or inside one, links resolved: an
// archive written there would be read while it is made.
func ArchiveInside(to string, items []string) bool {
	if real, err := filepath.EvalSymlinks(to); err == nil {
		to = real
	}
	for _, item := range items {
		if real, err := filepath.EvalSymlinks(item); err == nil {
			item = real
		}
		item = filepath.Clean(item)
		if to == item || strings.HasPrefix(to, item+string(filepath.Separator)) || item == "/" {
			return true
		}
	}
	return false
}

// ArchiveName is the name of an archive of one item: its own name, without the extension of
// a file; of several, "Archive".
func ArchiveName(items []string, firstIsDir bool) string {
	if len(items) != 1 {
		return "Archive"
	}
	name := filepath.Base(items[0])
	if ext := filepath.Ext(name); !firstIsDir && ext != "" && len(ext) < len(name) {
		name = strings.TrimSuffix(name, ext)
	}
	return name
}

// countingWriter counts what is written.
type countingWriter struct {
	w io.Writer
	n *int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	*c.n += int64(n)
	return n, err
}

// report tells the queue how much of the archive is written.
func (c *compression) report() error {
	FileQueueLock.Lock()
	if current, ok := FileQueue.Load(c.task); ok {
		task := current.(model.FileOperate)
		task.ProcessedSize = c.written
		FileQueue.Store(c.task, task)
	}
	FileQueueLock.Unlock()
	if c.cancelled != nil {
		return c.cancelled()
	}
	return nil
}
