package service

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/fileaccess"
	"github.com/ReCasaOS/CasaOS/pkg/fileroots"
	"github.com/ReCasaOS/CasaOS/pkg/utils/file"
	"github.com/bodgit/sevenzip"
	"github.com/klauspost/compress/zip"
	"github.com/mholt/archives"
	"github.com/nwaples/rardecode/v2"
	"github.com/ulikunitz/xz/lzma"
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

// entryCost is what each folder or file made counts for in the room: it takes some even empty.
var entryCost int64 = 4 << 10

// maxEntries is the most entries one archive may have: more is refused, a var for the tests.
var maxEntries = 1_000_000

// maxDictionary is the most memory a RAR or 7z decoder may take for one dictionary: their
// headers ask for it, up to gigabytes at once, before a byte is read. A var for the tests.
var maxDictionary int64 = 256 << 20

// maxNameBytes and maxNameDepth bound an entry's name: a longer one is left out.
const (
	maxNameBytes = 4096
	maxNameDepth = 256
	maxNamePart  = 255 // bytes of one folder or file name on the disks of a box
)

var (
	errTooManyEntries    = errors.New("the archive has too many entries")
	errDictionaryTooBig  = errors.New("the archive asks for a dictionary larger than the box allows")
	errTooMuchLeftUnread = errors.New("the archive gives far more than it writes")
)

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
	left    []string     // the first names left out, for the log
	entries int          // entries seen
	total   int64        // bytes of data written in all
	// unwritten is the most a compressed stream may give that is not written: refused entries
	// and what follows the tar's end are decompressed too
	unwritten int64
	uid       int // the owner of the folder extracted into, given to all it gets
	gid       int
	chown     *file.Chown // the owner set for Files' new files, given instead when there is one
	newDirs   []string    // with chown: the folders made, given it once all is written, deepest first
	dest      *os.Root    // the new folder
	room      *os.File    // the new folder, opened to look at its disk's room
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
	x.chown = file.NewChown()
	if err := x.checkRoom(parent, rel, uint64(declared)); err != nil { // a tar says nothing: at least the room kept free
		return err
	}
	if info, err := archive.Stat(); err == nil {
		x.unwritten = 4*info.Size() + 16<<20
	}
	name, err := newFolder(parent, rel, fitName(extractedName(filepath.Base(from)), maxNamePart-len(" (1000)")))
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
	if x.chown == nil {
		if err := x.room.Chown(x.uid, x.gid); err != nil {
			return err
		}
	}

	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := extractWhole(ctx, format, &countingReader{f: archive, n: &x.read, cancelled: ctx.Err}, x.entry, x.decompressed); err != nil {
		return extractError(err)
	}
	if err := ctx.Err(); err != nil { // cancelled while its last entry was written
		return err
	}
	if err := roomLeft(x.room); err != nil { // less than a room check's worth written, past the room
		return err
	}
	if x.chown != nil { // deepest first, the new folder last: each stays root's while what it holds is chowned
		for i := len(x.newDirs) - 1; i >= 0; i-- {
			if err := ctx.Err(); err != nil {
				return err
			}
			x.chown.Apply(x.dest, x.newDirs[i])
		}
		x.chown.ApplyFile(x.room)
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if x.skipped > 0 { // one line: an archive may leave out a million entries
		logger.Info("extraction left entries out", zap.String("archive", from), zap.Int("entries", x.skipped), zap.Strings("first", x.left))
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
// the root of its writable folder, checked as it is now; for the owner to itself, opened
// without following a link that is not declared (fileroots.OpenWrite).
func openTarget(access *fileaccess.Scope, to string) (*os.Root, string, error) {
	if access == nil {
		root, err := fileroots.OpenWrite(to)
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
		return rarArchive{}, nil // never by name: Name opens a path outside the folder's root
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
// decompressed is told the bytes the stream gave so far, and stops it with an error.
func extractWhole(ctx context.Context, format archives.Extractor, src io.Reader, handle archives.FileHandler, decompressed func(int64) error) error {
	compressed, ok := format.(archives.CompressedArchive)
	if !ok {
		return format.Extract(ctx, src, handle)
	}
	opened, err := compressed.Compression.OpenReader(src)
	if err != nil {
		return err
	}
	defer opened.Close()
	rc := &budgetReader{r: opened, check: decompressed}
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

// budgetReader counts what a decompressor gives, and stops once check says so.
type budgetReader struct {
	r     io.Reader
	n     int64
	check func(int64) error
}

func (b *budgetReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.n += int64(n)
	if b.check != nil {
		if checkErr := b.check(b.n); checkErr != nil {
			return n, checkErr
		}
	}
	return n, err
}

// decompressed refuses a stream that gives far more than is written: a bomb of entries left out,
// or of bytes after the tar's end, is never written so the room never stops it.
func (x *extraction) decompressed(n int64) error {
	if x.unwritten > 0 && n-x.total > x.unwritten {
		return errTooMuchLeftUnread
	}
	return nil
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
// stream), and ErrEncrypted for one that needs a password, errTooManyEntries for one past
// maxEntries. Only a first look: an entry that gives more than it says is stopped by the room.
func declaredSize(ctx context.Context, format archives.Extractor, archive *os.File) (int64, error) {
	var total uint64
	count := 0
	switch format.(type) {
	case archives.Zip:
		// read here, not through Extract: that one opens a link's target before its handler
		// sees the entry, and an encrypted link would fail as a damaged archive
		info, err := archive.Stat()
		if err != nil {
			return 0, err
		}
		zr, err := zip.NewReader(archive, info.Size())
		if err != nil {
			return 0, err
		}
		if len(zr.File) > maxEntries {
			return 0, errTooManyEntries
		}
		for _, f := range zr.File {
			if f.Flags&0x1 != 0 {
				return 0, ErrEncrypted
			}
			if !f.FileInfo().IsDir() {
				total += min(f.UncompressedSize64, math.MaxInt64-total)
			}
		}
		return int64(total), nil
	case archives.SevenZip:
	default:
		return 0, nil
	}
	err := format.Extract(ctx, archive, func(_ context.Context, f archives.FileInfo) error {
		if encrypted(f) {
			return ErrEncrypted
		}
		if count++; count > maxEntries {
			return errTooManyEntries
		}
		if !f.IsDir() && f.Size() > 0 {
			total += min(uint64(f.Size()), math.MaxInt64-total)
		}
		return nil
	})
	return int64(total), extractError(err)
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

// fitName cuts name to at most n bytes, on a whole character: the final name, with " (2)" or an
// extension, must stay within maxNamePart, or it fails after all is written.
func fitName(name string, n int) string {
	if len(name) <= n {
		return name
	}
	name = name[:n]
	for len(name) > 0 {
		if r, size := utf8.DecodeLastRuneInString(name); r != utf8.RuneError || size > 1 {
			break
		}
		name = name[:len(name)-1]
	}
	return name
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
	if x.entries++; x.entries > maxEntries {
		return errTooManyEntries
	}
	name, ok := entryName(f.NameInArchive)
	if !ok { // leads out, or too long
		x.leaveOut(f.NameInArchive)
		return nil
	}
	if name == "." {
		return nil
	}
	if f.IsDir() {
		if err := x.mkdirs(name); err != nil {
			return x.skip(f, err)
		}
		// never writable by the group or others: a zip made on Windows says 0777
		return x.dest.Chmod(name, (f.Mode().Perm()|0o700)&^0o022)
	}
	if !regular(f) {
		x.leaveOut(f.NameInArchive)
		return nil
	}
	if err := x.mkdirs(path.Dir(name)); err != nil {
		return x.skip(f, err)
	}
	perm := f.Mode().Perm() &^ 0o022
	if perm == 0 {
		perm = 0o644
	}
	if err := x.made(); err != nil { // an empty file takes room too
		return err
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
	_, err = io.Copy(&roomWriter{w: &totalWriter{w: out, n: &x.total}, room: x.room, since: &x.written, onCheck: x.report}, in)
	in.Close()
	if err == nil && x.chown != nil {
		x.chown.ApplyFile(out) // by its descriptor, while its folder is still root's
	}
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return extractError(err)
	}
	if x.chown == nil {
		if err := x.dest.Lchown(name, x.uid, x.gid); err != nil {
			return err
		}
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
		x.leaveOut(f.NameInArchive)
		return nil
	}
	return err
}

// leaveOut counts an entry not written, and keeps the first names for the log.
func (x *extraction) leaveOut(name string) {
	x.skipped++
	if len(x.left) < 5 {
		x.left = append(x.left, fitName(name, 200))
	}
}

// made counts a folder or a file made for the room: one look at it every extractCheckEvery.
func (x *extraction) made() error {
	x.written += entryCost
	if x.written < extractCheckEvery {
		return nil
	}
	x.written = 0
	if err := roomLeft(x.room); err != nil {
		return err
	}
	return x.report()
}

// entryName is the entry's name as a path below the new folder, false for one that is absolute
// or goes up (`..`): those are refused, not moved inside. One too long for a disk, or deeper
// than maxNameDepth, is refused too: it would fail the whole extraction.
func entryName(raw string) (string, bool) {
	name := strings.ReplaceAll(raw, `\`, "/")
	if name == "" || len(name) > maxNameBytes || strings.ContainsRune(name, 0) || path.IsAbs(name) {
		return "", false
	}
	parts := strings.Split(name, "/")
	if len(parts) > maxNameDepth {
		return "", false
	}
	for _, part := range parts {
		if part == ".." || len(part) > maxNamePart {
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
		if x.cancelled != nil { // a deep name makes many folders: a cancel stops it between two
			if err := x.cancelled(); err != nil {
				return err
			}
		}
		if err := x.made(); err != nil {
			return err
		}
		if err := x.dest.Mkdir(p, 0o755); err != nil {
			return err
		}
		if x.chown != nil {
			x.newDirs = append(x.newDirs, p)
		} else if err := x.dest.Lchown(p, x.uid, x.gid); err != nil {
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

// totalWriter counts all that is written through it.
type totalWriter struct {
	w io.Writer
	n *int64
}

func (t *totalWriter) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	*t.n += int64(n)
	return n, err
}

// rarArchive is archives.Rar with a bound on the dictionary: that one lets rardecode take up to
// 4 GiB at once, which a small archive may ask.
type rarArchive struct{}

func (rarArchive) Extract(ctx context.Context, src io.Reader, handle archives.FileHandler) error {
	rr, err := rardecode.NewReader(src, rardecode.MaxDictionarySize(maxDictionary))
	if err != nil {
		return err
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := rr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		info := rarInfo{hdr}
		err = handle(ctx, archives.FileInfo{FileInfo: info, Header: hdr, NameInArchive: hdr.Name,
			Open: func() (fs.File, error) { return rarFile{Reader: rr, info: info}, nil }})
		if err != nil {
			return err
		}
	}
}

// rarInfo is the fs.FileInfo of a RAR entry.
type rarInfo struct{ h *rardecode.FileHeader }

func (i rarInfo) Name() string       { return path.Base(i.h.Name) }
func (i rarInfo) Size() int64        { return i.h.UnPackedSize }
func (i rarInfo) Mode() fs.FileMode  { return i.h.Mode() }
func (i rarInfo) ModTime() time.Time { return i.h.ModificationTime }
func (i rarInfo) IsDir() bool        { return i.h.IsDir }
func (i rarInfo) Sys() any           { return nil }

// rarFile is the content of the RAR entry being read.
type rarFile struct {
	io.Reader
	info rarInfo
}

func (f rarFile) Stat() (fs.FileInfo, error) { return f.info, nil }
func (rarFile) Close() error                 { return nil }

// The 7z LZMA and LZMA2 decoders take the dictionary their header asks for, up to 4 GiB, before
// a byte is read: these are the same with maxDictionary as the bound, for all 7z of the box.
func init() {
	sevenzip.RegisterDecompressor([]byte{0x03, 0x01, 0x01}, boundedLZMA)
	sevenzip.RegisterDecompressor([]byte{0x21}, boundedLZMA2)
}

var errBadCoder = errors.New("7z: bad LZMA properties")

func boundedLZMA(p []byte, size uint64, readers []io.ReadCloser) (io.ReadCloser, error) {
	if len(readers) != 1 || len(p) != 5 {
		return nil, errBadCoder
	}
	dict := int64(binary.LittleEndian.Uint32(p[1:]))
	if dict > maxDictionary {
		return nil, errDictionaryTooBig
	}
	header := binary.LittleEndian.AppendUint64(bytes.Clone(p), size) // the classic .lzma header
	r, err := lzma.ReaderConfig{DictCap: max(int(dict), lzma.MinDictCap)}.NewReader(io.MultiReader(bytes.NewReader(header), readers[0]))
	if err != nil {
		return nil, err
	}
	return decoder{Reader: r, Closer: readers[0]}, nil
}

func boundedLZMA2(p []byte, _ uint64, readers []io.ReadCloser) (io.ReadCloser, error) {
	if len(readers) != 1 || len(p) != 1 || p[0] > 40 {
		return nil, errBadCoder
	}
	dict := int64(2|p[0]&1) << (p[0]/2 + 11)
	if dict > maxDictionary {
		return nil, errDictionaryTooBig
	}
	r, err := lzma.Reader2Config{DictCap: int(dict)}.NewReader2(readers[0])
	if err != nil {
		return nil, err
	}
	return decoder{Reader: r, Closer: readers[0]}, nil
}

// decoder reads the decoded stream and closes the one under it.
type decoder struct {
	io.Reader
	io.Closer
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
