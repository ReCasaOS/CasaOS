package service

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/fileaccess"
	"github.com/ReCasaOS/CasaOS/pkg/utils/file"
	"github.com/bodgit/sevenzip"
	"github.com/klauspost/compress/zip"
	"github.com/mholt/archives"
	"github.com/nwaples/rardecode/v2"
	"go.uber.org/zap"
)

// Extraction of an archive into a new folder, as a task of the copy queue (CasaOS#335).

var (
	// ErrEncrypted is an archive, or an entry of it, that needs a password: not extracted.
	ErrEncrypted = errors.New("the archive is encrypted")
	// ErrNotArchive is a file that is none of the formats ExtractFormats names.
	ErrNotArchive = errors.New("not an archive this box extracts")
	// errNoRoom is the room the disk must keep free about to be used: wrapped in ENOSPC.
	errNoRoom = fmt.Errorf("the disk would be too full: %w", syscall.ENOSPC)
)

// ExtractFormats are the formats an archive is extracted from, as the dashboard names them.
var ExtractFormats = []string{"zip", "tar", "tar.gz", "tgz", "tar.bz2", "tar.xz", "7z", "rar"}

// extractRoom is the room left and the size of the disk that holds folder, a var for the tests.
var extractRoom = diskRoom

// extractCheckEvery is how many bytes are written between two looks at the room left.
var extractCheckEvery int64 = 4 << 20

// roomToKeep is what an extraction leaves free on its disk: 5 % of it, at most 5 GiB, the
// rule of the copy made before an app update.
func roomToKeep(total uint64) uint64 {
	return min(total/20, 5<<30)
}

// extractItems extracts the task's archive (its one item) into a new folder of task.To.
func extractItems(ctx context.Context, k string, task *model.FileOperate, access *fileaccess.Scope, fail func(string, error)) {
	for i := 0; i < len(task.Item) && ctx.Err() == nil; i++ {
		x := &extraction{task: k}
		if err := x.run(ctx, access, task.Item[i].From, task.To); err != nil {
			fail(task.Item[i].From, err)
			continue
		}
		task.Item[i].Finished = true
		task.Item[i].ProcessedSize = task.Item[i].Size
		task.ProcessedSize = task.TotalSize
		task.Skipped += x.skipped
	}
}

// extraction is one archive being extracted.
type extraction struct {
	task    string       // the queue's id, to report the progress
	read    atomic.Int64 // bytes of the archive read so far
	written int64        // bytes written since the room was last looked at
	skipped int          // entries not written: links, devices, pipes, names leading out
	uid     int          // the owner of the folder extracted into, given to all it gets
	gid     int
	dest    *os.Root // the new folder
	room    *os.File // the new folder, opened to look at its disk's room
	// cancelled is the task's ctx.Err: a cancel stops the extraction inside an entry too
	cancelled func() error
}

// run extracts the archive from into a new folder of to, named after it. Whatever goes wrong
// or a cancel removes that folder: it is new, nothing else is in it.
func (x *extraction) run(ctx context.Context, access *fileaccess.Scope, from, to string) (err error) {
	archive, err := openArchive(access, from)
	if err != nil {
		return err
	}
	defer archive.Close()
	format, err := identify(ctx, archive)
	if err != nil {
		return err
	}
	// what the archive says of itself, before anything is made: a password, or more than the room
	declared, err := declaredSize(ctx, format, archive)
	if err != nil {
		return err
	}

	parent, rel, err := openTarget(access, to)
	if err != nil {
		return err
	}
	defer parent.Close()
	if x.uid, x.gid, err = ownerOf(parent, rel); err != nil {
		return err
	}
	if err := x.checkRoom(parent, rel, uint64(declared)); err != nil { // a tar says nothing: at least the room kept free
		return err
	}
	name, err := newFolder(parent, rel, extractedName(filepath.Base(from)))
	if err != nil {
		return err
	}
	if x.dest, err = parent.OpenRoot(name); err != nil {
		parent.Remove(name) // new and empty
		return err
	}
	if x.room, err = x.dest.Open("."); err != nil {
		x.dest.Close()
		parent.Remove(name)
		return err
	}
	// still the folder it made, empty: one put under that name meanwhile is not touched
	if names, _ := x.room.Readdirnames(1); len(names) > 0 {
		x.room.Close()
		x.dest.Close()
		return errChangedWhileExtracted
	}
	done := false
	defer func() {
		if !done { // also on a panic of a decoder: never half an extraction
			x.removeNew(parent, name)
		}
		x.room.Close()
		x.dest.Close()
	}()
	x.cancelled = ctx.Err
	if err := x.room.Chown(x.uid, x.gid); err != nil {
		return err
	}

	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := extractWhole(ctx, format, &countingReader{f: archive, n: &x.read, cancelled: ctx.Err}, x.entry); err != nil {
		return extractError(err)
	}
	if err := ctx.Err(); err != nil { // cancelled while its last entry was written
		return err
	}
	if err := roomLeft(x.room); err != nil { // less than a room check's worth written, past the room
		return err
	}
	if x.skipped > 0 {
		logger.Info("extraction left entries out", zap.String("archive", from), zap.Int("entries", x.skipped))
	}
	done = true
	return nil
}

// openArchive opens from for reading: for an account through the root of its folder.
// Opened without waiting, and only a regular file: a FIFO with no writer would hold the queue.
func openArchive(access *fileaccess.Scope, from string) (f *os.File, err error) {
	if access == nil {
		f, err = os.OpenFile(from, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	} else {
		root, _, rel, rootErr := access.Root(fileaccess.Read, from, false)
		if rootErr != nil {
			return nil, rootErr
		}
		defer root.Close()
		f, err = root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	}
	if err != nil {
		return nil, err
	}
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		f.Close()
		if err == nil {
			err = file.ErrNotRegular
		}
		return nil, err
	}
	return f, nil
}

// openTarget is the root the new folder is made in, and to relative to it: for an account
// the root of its writable folder, checked as it is now.
func openTarget(access *fileaccess.Scope, to string) (*os.Root, string, error) {
	if access == nil {
		root, err := os.OpenRoot(to)
		return root, ".", err
	}
	root, _, rel, err := access.Root(fileaccess.Write, to, false)
	return root, rel, err
}

// identify is the archive's format, read from its bytes only (a name proves nothing), among
// those ExtractFormats names.
func identify(ctx context.Context, archive *os.File) (archives.Extractor, error) {
	format, _, err := archives.Identify(ctx, "", archive)
	if err != nil {
		return nil, ErrNotArchive
	}
	switch f := format.(type) {
	case archives.Zip, archives.Tar, archives.SevenZip:
		return f.(archives.Extractor), nil
	case archives.Rar:
		return archives.Rar{}, nil // never by name: Name opens a path outside the folder's root
	case archives.CompressedArchive:
		if _, ok := f.Extraction.(archives.Tar); ok {
			switch f.Compression.(type) {
			case archives.Gz, archives.Bz2, archives.Xz:
				return f, nil
			}
		}
	}
	return nil, ErrNotArchive
}

// extractWhole is format.Extract, and for a compressed tar the stream read to its end after the
// tar's last entry, so that a gzip, bzip2 or xz checksum is checked before the folder is kept.
func extractWhole(ctx context.Context, format archives.Extractor, src io.Reader, handle archives.FileHandler) error {
	compressed, ok := format.(archives.CompressedArchive)
	if !ok {
		return format.Extract(ctx, src, handle)
	}
	rc, err := compressed.Compression.OpenReader(src)
	if err != nil {
		return err
	}
	defer rc.Close()
	if err := compressed.Extraction.Extract(ctx, rc, handle); err != nil {
		return err
	}
	buf := make([]byte, 32<<10)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := rc.Read(buf); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
	}
}

var errChangedWhileExtracted = errors.New("the new folder was replaced before the extraction began")

// roomLeft is errNoRoom once the disk of f has less than the room kept free.
func roomLeft(f *os.File) error {
	free, total, err := extractRoom(f)
	if err != nil {
		return err
	}
	if free < roomToKeep(total) {
		return errNoRoom
	}
	return nil
}

// declaredSize is the size a zip or a 7z says its entries have (0 for the others, read as a
// stream), and ErrEncrypted for one that needs a password. Only a first look: an entry that
// gives more than it says is stopped by the room kept free.
func declaredSize(ctx context.Context, format archives.Extractor, archive *os.File) (int64, error) {
	switch format.(type) {
	case archives.Zip, archives.SevenZip:
	default:
		return 0, nil
	}
	var total int64
	err := format.Extract(ctx, archive, func(_ context.Context, f archives.FileInfo) error {
		if encrypted(f) {
			return ErrEncrypted
		}
		if !f.IsDir() {
			total += f.Size()
		}
		return nil
	})
	return total, extractError(err)
}

// encrypted says whether the entry needs a password, as its header says it.
func encrypted(f archives.FileInfo) bool {
	switch h := f.Header.(type) {
	case zip.FileHeader:
		return h.Flags&0x1 != 0
	case *rardecode.FileHeader:
		return h.Encrypted || h.HeaderEncrypted
	}
	return false
}

// extractError turns what a decoder says of a password into ErrEncrypted.
func extractError(err error) error {
	var sevenzipErr *sevenzip.ReadError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &sevenzipErr) && sevenzipErr.Encrypted,
		errors.Is(err, rardecode.ErrArchiveEncrypted), errors.Is(err, rardecode.ErrArchivedFileEncrypted):
		return fmt.Errorf("%w: %w", ErrEncrypted, err)
	}
	return err
}

// extractedName is the folder an archive is extracted into: its name without its extension.
func extractedName(archive string) string {
	lower := strings.ToLower(archive)
	for _, ext := range []string{".tar.gz", ".tar.bz2", ".tar.xz", ".tgz", ".tbz2", ".txz", ".tar", ".zip", ".7z", ".rar"} {
		if strings.HasSuffix(lower, ext) && len(archive) > len(ext) {
			return archive[:len(archive)-len(ext)]
		}
	}
	if ext := filepath.Ext(archive); ext != "" && len(archive) > len(ext) {
		return archive[:len(archive)-len(ext)]
	}
	return archive + " (extracted)"
}

// newFolder makes the folder name, or "name (2)" and so on when it is taken, in rel below
// parent, and gives it relative to parent. Never one that is there: nothing is mixed.
func newFolder(parent *os.Root, rel, name string) (string, error) {
	for n := 1; n <= 1000; n++ {
		candidate := name
		if n > 1 {
			candidate = fmt.Sprintf("%s (%d)", name, n)
		}
		p := path.Join(rel, candidate)
		err := parent.Mkdir(p, 0o755)
		if err == nil {
			return p, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", err
		}
	}
	return "", fs.ErrExist
}

// checkRoom refuses to write need more bytes on the disk of rel below root when that would
// leave less than roomToKeep.
func (x *extraction) checkRoom(root *os.Root, rel string, need uint64) error {
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0) // a FIFO there would wait
	if err != nil {
		return err
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.IsDir() {
		return errors.Join(err, syscall.ENOTDIR)
	}
	free, total, err := extractRoom(f)
	if err != nil {
		return err
	}
	if free < need || free-need < roomToKeep(total) {
		return errNoRoom
	}
	return nil
}

// entry writes one entry of the archive under the new folder. A name that leads out of it is
// refused, and only folders and regular files are made: never a link (symbolic or hard), a
// device, a pipe or a socket. setuid, setgid and sticky bits are dropped; all it makes is the
// owner's of the folder extracted into, not root's.
func (x *extraction) entry(ctx context.Context, f archives.FileInfo) error {
	if encrypted(f) {
		return ErrEncrypted
	}
	name, ok := entryName(f.NameInArchive)
	if !ok {
		x.skipped++
		logger.Info("extraction refused an entry that leads out", zap.String("entry", f.NameInArchive))
		return nil
	}
	if name == "." {
		return nil
	}
	if f.IsDir() {
		if err := x.mkdirs(name); err != nil {
			return x.skip(f, err)
		}
		return x.dest.Chmod(name, f.Mode().Perm()|0o700)
	}
	if !regular(f) {
		x.skipped++
		return nil
	}
	if err := x.mkdirs(path.Dir(name)); err != nil {
		return x.skip(f, err)
	}
	perm := f.Mode().Perm()
	if perm == 0 {
		perm = 0o644
	}
	out, err := x.dest.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) { // the same name twice in the archive: the first one stays
		return x.skip(f, err)
	}
	if err != nil {
		return err
	}
	in, err := f.Open()
	if err != nil {
		out.Close()
		return extractError(err)
	}
	_, err = io.Copy(&roomWriter{w: out, room: x.room, since: &x.written, onCheck: x.report}, in)
	in.Close()
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return extractError(err)
	}
	if err := x.dest.Lchown(name, x.uid, x.gid); err != nil {
		return err
	}
	if err := x.dest.Chmod(name, perm); err != nil {
		return err
	}
	return x.report()
}

// skip leaves the entry out when the way to it is not a folder (a file of the same name came
// first); any other error stops the extraction.
func (x *extraction) skip(f archives.FileInfo, err error) error {
	if errors.Is(err, fs.ErrExist) || errors.Is(err, syscall.ENOTDIR) {
		x.skipped++
		logger.Info("extraction left out an entry whose name is taken", zap.String("entry", f.NameInArchive))
		return nil
	}
	return err
}

// entryName is the entry's name as a path below the new folder, false for one that is absolute
// or goes up (`..`): those are refused, not moved inside.
func entryName(raw string) (string, bool) {
	name := strings.ReplaceAll(raw, `\`, "/")
	if name == "" || strings.ContainsRune(name, 0) || path.IsAbs(name) {
		return "", false
	}
	for _, part := range strings.Split(name, "/") {
		if part == ".." {
			return "", false
		}
	}
	return path.Clean(name), true
}

// regular says whether the entry is a plain file: a tar hard link or a link of any format
// reads as a file of no size, so the header has the last word.
func regular(f archives.FileInfo) bool {
	if !f.Mode().IsRegular() || f.LinkTarget != "" {
		return false
	}
	if h, ok := f.Header.(*tar.Header); ok {
		return h.Typeflag == tar.TypeReg || h.Typeflag == '\x00'
	}
	return true
}

// mkdirs makes dir and what leads to it below the new folder, each one the owner's.
func (x *extraction) mkdirs(dir string) error {
	if dir == "." {
		return nil
	}
	p := ""
	for _, part := range strings.Split(dir, "/") {
		p = path.Join(p, part)
		info, err := x.dest.Lstat(p)
		if err == nil {
			if !info.IsDir() {
				return syscall.ENOTDIR
			}
			continue
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := x.dest.Mkdir(p, 0o755); err != nil {
			return err
		}
		if err := x.dest.Lchown(p, x.uid, x.gid); err != nil {
			return err
		}
	}
	return nil
}

// report tells the queue how much of the archive is read, for the dashboard's bar.
// It stops the extraction once cancelled, between two entries and inside a big one.
func (x *extraction) report() error {
	FileQueueLock.Lock()
	if current, ok := FileQueue.Load(x.task); ok {
		task := current.(model.FileOperate)
		task.ProcessedSize = min(x.read.Load(), task.TotalSize)
		FileQueue.Store(x.task, task)
	}
	FileQueueLock.Unlock()
	if x.cancelled != nil {
		return x.cancelled()
	}
	return nil
}

// removeNew removes the folder an extraction made, through its own handle: what it holds, then
// the folder by name only while that name is still this folder (an account may rename both).
func (x *extraction) removeNew(parent *os.Root, name string) {
	if d, err := x.dest.Open("."); err == nil {
		names, _ := d.Readdirnames(-1)
		d.Close()
		for _, n := range names {
			if err := x.dest.RemoveAll(n); err != nil {
				logger.Error("could not remove a failed extraction", zap.String("folder", name), zap.Error(err))
			}
		}
	}
	made, err := x.room.Stat()
	if err != nil {
		return
	}
	if now, err := parent.Lstat(name); err == nil && os.SameFile(made, now) {
		if err := parent.Remove(name); err != nil {
			logger.Error("could not remove a failed extraction", zap.String("folder", name), zap.Error(err))
		}
	}
}

// roomWriter writes and, every extractCheckEvery bytes, looks at the room left on the disk of
// room: an archive that gives far more than it weighs (a bomb), or one being made that grows
// past the room, stops at the room kept free.
type roomWriter struct {
	w       io.Writer
	room    *os.File
	since   *int64 // bytes written since the room was last looked at, kept across writers
	onCheck func() error
}

func (r *roomWriter) Write(p []byte) (int, error) {
	n, err := r.w.Write(p)
	*r.since += int64(n)
	if err == nil && *r.since >= extractCheckEvery {
		*r.since = 0
		free, total, roomErr := extractRoom(r.room)
		if roomErr != nil {
			return n, roomErr
		}
		if free < roomToKeep(total) {
			return n, errNoRoom
		}
		if r.onCheck != nil {
			if err := r.onCheck(); err != nil {
				return n, err
			}
		}
	}
	return n, err
}

// countingReader counts what is read of the archive, read as a stream or at offsets (zip, 7z).
type countingReader struct {
	f         *os.File
	n         *atomic.Int64
	cancelled func() error // a cancel stops the read too: a skipped entry is still decompressed
}

func (c *countingReader) Read(p []byte) (int, error) {
	if err := c.stopped(); err != nil {
		return 0, err
	}
	n, err := c.f.Read(p)
	c.n.Add(int64(n))
	return n, err
}

func (c *countingReader) stopped() error {
	if c.cancelled == nil {
		return nil
	}
	return c.cancelled()
}

func (c *countingReader) ReadAt(p []byte, off int64) (int, error) {
	if err := c.stopped(); err != nil {
		return 0, err
	}
	n, err := c.f.ReadAt(p, off)
	c.n.Add(int64(n))
	return n, err
}

func (c *countingReader) Seek(offset int64, whence int) (int64, error) {
	return c.f.Seek(offset, whence)
}
