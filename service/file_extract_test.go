//go:build linux

package service

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS/pkg/fileaccess"
	"github.com/klauspost/compress/zip"
	"github.com/nwaples/rardecode/v2"
)

// tarEntry is one entry of a tar made by a test.
type tarEntry struct {
	name     string
	typeflag byte
	mode     int64
	body     string
	link     string
}

func writeTarGz(t *testing.T, file string, entries []tarEntry) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		hdr := &tar.Header{Name: e.name, Typeflag: e.typeflag, Mode: mode, Size: int64(len(e.body)), Linkname: e.link, Devmajor: 1, Devminor: 3}
		if e.typeflag != tar.TypeReg {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if hdr.Size > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// zipEntry is one entry of a zip made by a test.
type zipEntry struct {
	name  string
	body  string
	mode  fs.FileMode
	flags uint16
}

func writeZip(t *testing.T, file string, entries []zipEntry) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		hdr := &zip.FileHeader{Name: e.name, Method: zip.Deflate, Flags: e.flags}
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		hdr.SetMode(mode)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// vint is the variable-length integer of RAR 5.
func vint(n uint64) []byte {
	var b []byte
	for {
		c := byte(n & 0x7f)
		n >>= 7
		if n != 0 {
			b = append(b, c|0x80)
			continue
		}
		return append(b, c)
	}
}

// rarHeader is a RAR 5 block: its CRC32, its size, then fields.
func rarHeader(fields ...[]byte) []byte {
	body := bytes.Join(fields, nil)
	sized := append(vint(uint64(len(body))), body...)
	crc := make([]byte, 4)
	binary.LittleEndian.PutUint32(crc, crc32.ChecksumIEEE(sized))
	return append(crc, sized...)
}

// writeRar makes a RAR 5 archive of files stored without compression (the rar tool is not
// free to run in tests): names to contents.
func writeRar(t *testing.T, file string, names []string, bodies []string) {
	t.Helper()
	out := []byte("Rar!\x1a\x07\x01\x00")
	out = append(out, rarHeader(vint(1), vint(0), vint(0))...) // main header, no flags
	for i, name := range names {
		data := []byte(bodies[i])
		crc := make([]byte, 4)
		binary.LittleEndian.PutUint32(crc, crc32.ChecksumIEEE(data))
		out = append(out, rarHeader(
			vint(2),                 // file header
			vint(0x2),               // a data area follows
			vint(uint64(len(data))), // its size
			vint(0x4),               // a CRC32 of the data
			vint(uint64(len(data))), // unpacked size
			vint(0o100644),          // attributes: a file, rw-r--r--
			crc,                     // CRC32
			vint(0),                 // version 0, stored
			vint(1),                 // made on Unix
			vint(uint64(len(name))), []byte(name),
		)...)
		out = append(out, data...)
	}
	out = append(out, rarHeader(vint(5), vint(0), vint(0))...) // end of archive
	if err := os.WriteFile(file, out, 0o644); err != nil {
		t.Fatal(err)
	}
}

// extractInto runs the extraction of archive into the folder to as the owner, with the room
// of a disk of total bytes of which free are left.
func extractInto(t *testing.T, ctx context.Context, archive, to string) (*extraction, error) {
	t.Helper()
	x := &extraction{task: "test"}
	return x, x.run(ctx, nil, archive, to)
}

func entries(t *testing.T, dir string) []string {
	t.Helper()
	var names []string
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && p != dir {
			rel, _ := filepath.Rel(dir, p)
			names = append(names, rel)
		}
		return nil
	})
	return names
}

// An archive goes into a new folder named after it; a second time into "name (2)".
func TestAnArchiveIsExtractedIntoANewFolder(t *testing.T) {
	dir := t.TempDir()
	writeZip(t, dir+"/Photos.zip", []zipEntry{{name: "a.txt", body: "a"}, {name: "sub/", mode: fs.ModeDir | 0o755}, {name: "sub/b.txt", body: "b"}})
	if err := os.Mkdir(dir+"/out", 0o755); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Photos", "Photos (2)"} {
		if _, err := extractInto(t, context.Background(), dir+"/Photos.zip", dir+"/out"); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(filepath.Join(dir, "out", want, "sub", "b.txt")); err != nil || string(b) != "b" {
			t.Errorf("%s/sub/b.txt: %q, %v", want, b, err)
		}
	}
}

// Names that lead out, links of every kind, devices and pipes are not made; setuid is dropped.
func TestATrappedTarMakesNothingOutsideAndNoLink(t *testing.T) {
	dir := t.TempDir()
	out := dir + "/out"
	if err := os.Mkdir(out, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTarGz(t, dir+"/trap.tar.gz", []tarEntry{
		{name: "ok.txt", typeflag: tar.TypeReg, body: "ok"},
		{name: "../evil.txt", typeflag: tar.TypeReg, body: "evil"},
		{name: "a/../../evil2.txt", typeflag: tar.TypeReg, body: "evil"},
		{name: "/tmp/evil3.txt", typeflag: tar.TypeReg, body: "evil"},
		{name: "etc", typeflag: tar.TypeSymlink, link: "/etc"},
		{name: "hard", typeflag: tar.TypeLink, link: "ok.txt"},
		{name: "passwd", typeflag: tar.TypeLink, link: "/etc/passwd"},
		{name: "null", typeflag: tar.TypeChar},
		{name: "disk", typeflag: tar.TypeBlock},
		{name: "fifo", typeflag: tar.TypeFifo},
		{name: "suid", typeflag: tar.TypeReg, mode: 0o4755, body: "#!/bin/sh"},
		{name: "sgid-dir/", typeflag: tar.TypeDir, mode: 0o2775},
		{name: "etc/passwd", typeflag: tar.TypeReg, body: "through the link"},
	})

	x, err := extractInto(t, context.Background(), dir+"/trap.tar.gz", out)
	if err != nil {
		t.Fatal(err)
	}

	got := strings.Join(entries(t, out), ",")
	if want := "trap,trap/etc,trap/etc/passwd,trap/ok.txt,trap/sgid-dir,trap/suid"; got != want {
		t.Errorf("made %s, want %s", got, want)
	}
	for _, p := range []string{dir + "/evil.txt", dir + "/evil2.txt", "/tmp/evil3.txt"} {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("%s was written outside the new folder", p)
		}
	}
	if info, err := os.Lstat(out + "/trap/etc"); err != nil || !info.IsDir() {
		t.Errorf("etc is not a plain folder: %v %v", info, err)
	}
	if info, _ := os.Stat(out + "/trap/suid"); info.Mode()&(fs.ModeSetuid|fs.ModeSetgid) != 0 || info.Mode().Perm() != 0o755 {
		t.Errorf("suid has mode %v, want 0755 without setuid", info.Mode())
	}
	if info, _ := os.Stat(out + "/trap/sgid-dir"); info.Mode()&fs.ModeSetgid != 0 {
		t.Errorf("sgid-dir has mode %v, want no setgid", info.Mode())
	}
	if x.skipped != 9 {
		t.Errorf("%d entries left out, want 9 (three names out, two symlinks or hard links each, two devices, a pipe)", x.skipped)
	}
}

// A zip's names that lead out and its symlinks are refused as a tar's.
func TestATrappedZipMakesNothingOutside(t *testing.T) {
	dir := t.TempDir()
	writeZip(t, dir+"/z.zip", []zipEntry{
		{name: "../evil.txt", body: "evil"},
		{name: `..\evil-win.txt`, body: "evil"},
		{name: "/abs.txt", body: "evil"},
		{name: "link", body: "/etc", mode: fs.ModeSymlink | 0o777},
		{name: "fine.txt", body: "fine"},
	})
	x, err := extractInto(t, context.Background(), dir+"/z.zip", dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(entries(t, dir+"/z"), ","); got != "fine.txt" {
		t.Errorf("made %s, want fine.txt only", got)
	}
	if _, err := os.Lstat(dir + "/evil.txt"); err == nil {
		t.Error("evil.txt was written outside")
	}
	if x.skipped != 4 {
		t.Errorf("%d entries left out, want 4", x.skipped)
	}
}

// An archive with a password is refused, and nothing is made.
func TestAnEncryptedArchiveIsRefused(t *testing.T) {
	dir := t.TempDir()
	writeZip(t, dir+"/secret.zip", []zipEntry{{name: "a.txt", body: "a", flags: 0x1}})
	data, _ := os.ReadFile("testdata/archives/aes7z.7z")
	if err := os.WriteFile(dir+"/secret.7z", data, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"secret.zip", "secret.7z"} {
		out := filepath.Join(dir, "out-"+name)
		if err := os.Mkdir(out, 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := extractInto(t, context.Background(), filepath.Join(dir, name), out)
		if !errors.Is(err, ErrEncrypted) || failureCode("extract", err) != "encrypted" {
			t.Errorf("%s: %v, want ErrEncrypted", name, err)
		}
		if got := entries(t, out); len(got) != 0 {
			t.Errorf("%s left %v", name, got)
		}
	}
	// a rar's password is said by its decoder
	for _, err := range []error{rardecode.ErrArchiveEncrypted, rardecode.ErrArchivedFileEncrypted} {
		if !errors.Is(extractError(err), ErrEncrypted) {
			t.Errorf("%v is not read as encrypted", err)
		}
	}
}

// 7z and rar are read; rar names that lead out are refused as well.
func TestSevenZipAndRarAreExtracted(t *testing.T) {
	dir := t.TempDir()
	data, _ := os.ReadFile("testdata/archives/lzma.7z")
	if err := os.WriteFile(dir+"/ref.7z", data, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := extractInto(t, context.Background(), dir+"/ref.7z", dir); err != nil {
		t.Fatal(err)
	}
	if got := entries(t, dir+"/ref"); len(got) == 0 {
		t.Error("the 7z gave nothing")
	}

	writeRar(t, dir+"/r.rar", []string{"docs/a.txt", "../evil.txt"}, []string{"from rar", "evil"})
	x, err := extractInto(t, context.Background(), dir+"/r.rar", dir)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(dir + "/r/docs/a.txt"); err != nil || string(b) != "from rar" {
		t.Errorf("r/docs/a.txt: %q %v", b, err)
	}
	if _, err := os.Lstat(dir + "/evil.txt"); err == nil || x.skipped != 1 {
		t.Errorf("the rar's ../evil.txt: written %v, %d left out", err == nil, x.skipped)
	}
}

// useRoom makes the disk of the tests one of total bytes with free left, less what is under used.
func useRoom(t *testing.T, total, free int64, used string) {
	t.Helper()
	wasRoom, wasEvery := extractRoom, extractCheckEvery
	t.Cleanup(func() { extractRoom, extractCheckEvery = wasRoom, wasEvery })
	extractCheckEvery = 1 << 20
	extractRoom = func(*os.File) (uint64, uint64, error) {
		var size int64
		filepath.WalkDir(used, func(_ string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				info, _ := d.Info()
				size += info.Size()
			}
			return nil
		})
		return uint64(max(free-size, 0)), uint64(total), nil
	}
}

// A bomb (a small archive that gives far more) stops at the room kept free, and its folder goes.
func TestABombStopsAtTheRoomKeptFree(t *testing.T) {
	dir := t.TempDir()
	out := dir + "/out"
	if err := os.Mkdir(out, 0o755); err != nil {
		t.Fatal(err)
	}
	zeros := strings.Repeat("\x00", 64<<20)
	writeTarGz(t, dir+"/bomb.tar.gz", []tarEntry{{name: "zeros", typeflag: tar.TypeReg, body: zeros}})
	writeZip(t, dir+"/bomb.zip", []zipEntry{{name: "zeros", body: zeros}})
	// a disk of 100 MiB with 40 MiB left: 5 MiB are kept free
	useRoom(t, 100<<20, 40<<20, out)

	for _, name := range []string{"bomb.tar.gz", "bomb.zip"} {
		_, err := extractInto(t, context.Background(), filepath.Join(dir, name), out)
		if !errors.Is(err, syscall.ENOSPC) || failureCode("extract", err) != "no_space" {
			t.Errorf("%s: %v, want no room", name, err)
		}
		if got := entries(t, out); len(got) != 0 {
			t.Errorf("%s left %v", name, got)
		}
	}
}

// A damaged archive, a cancel or a file that is no archive leave no folder behind.
func TestAFailedExtractionLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	out := dir + "/out"
	if err := os.Mkdir(out, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTarGz(t, dir+"/whole.tar.gz", []tarEntry{{name: "a.txt", typeflag: tar.TypeReg, body: strings.Repeat("abc", 100000)}})
	data, _ := os.ReadFile(dir + "/whole.tar.gz")
	if err := os.WriteFile(dir+"/cut.tar.gz", data[:len(data)/2], 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/notes.zip", []byte("just text"), 0o644); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := extractInto(t, context.Background(), dir+"/cut.tar.gz", out); err == nil {
		t.Error("a cut archive was extracted")
	}
	if _, err := extractInto(t, cancelled, dir+"/whole.tar.gz", out); err == nil {
		t.Error("a cancelled extraction went on")
	}
	if _, err := extractInto(t, context.Background(), dir+"/notes.zip", out); failureCode("extract", err) != "not_archive" {
		t.Errorf("a text file: %v, want not_archive", err)
	}
	if got := entries(t, out); len(got) != 0 {
		t.Errorf("left %v", got)
	}
}

// What an extraction makes is the owner's of the folder it goes into, not root's.
func TestAnExtractionGivesAllToTheFoldersOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("giving files to another owner needs root")
	}
	dir := t.TempDir()
	out := dir + "/out"
	if err := os.Mkdir(out, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(out, 1234, 2345); err != nil {
		t.Fatal(err)
	}
	writeTarGz(t, dir+"/a.tar.gz", []tarEntry{{name: "d/e/f.txt", typeflag: tar.TypeReg, body: "f"}, {name: "g/", typeflag: tar.TypeDir}})
	if _, err := extractInto(t, context.Background(), dir+"/a.tar.gz", out); err != nil {
		t.Fatal(err)
	}
	for _, p := range append([]string{"a"}, entries(t, out)...) {
		info, err := os.Lstat(filepath.Join(out, p))
		if err != nil {
			continue
		}
		if st := info.Sys().(*syscall.Stat_t); st.Uid != 1234 || st.Gid != 2345 {
			t.Errorf("%s is %d:%d, want 1234:2345", p, st.Uid, st.Gid)
		}
	}
}

// An account reads the archive in a folder it may read and extracts only into one it may write.
func TestAnAccountExtractsOnlyInItsFolders(t *testing.T) {
	base := accountFolders(t)
	writeZip(t, base+"/r/a.zip", []zipEntry{{name: "x.txt", body: "x"}})
	writeZip(t, base+"/outside/b.zip", []zipEntry{{name: "x.txt", body: "x"}})
	access := accountScope(t)

	if err := (&extraction{task: "t"}).run(context.Background(), access, base+"/r/a.zip", base+"/w"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(base + "/w/a/x.txt"); err != nil {
		t.Errorf("not extracted into w: %v", err)
	}
	for _, c := range [][2]string{{base + "/r/a.zip", base + "/r"}, {base + "/outside/b.zip", base + "/w"}, {base + "/r/a.zip", base + "/outside"}} {
		if err := (&extraction{task: "t"}).run(context.Background(), access, c[0], c[1]); err == nil {
			t.Errorf("%s into %s was allowed", c[0], c[1])
		}
	}
	for _, p := range []string{base + "/r/a", base + "/w/b", base + "/outside/a"} {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("%s was made", p)
		}
	}
}

func TestTheExtractedFolderIsNamedAfterTheArchive(t *testing.T) {
	for in, want := range map[string]string{"Photos.zip": "Photos", "a.b.TAR.GZ": "a.b", "x.tgz": "x", "y.rar": "y", "z.7z": "z", ".zip": ".zip (extracted)", "noext": "noext (extracted)", "data.bin": "data"} {
		if got := extractedName(in); got != want {
			t.Errorf("extractedName(%q) = %q, want %q", in, got, want)
		}
	}
}

// accountScope is the account of accountFolders, as a task of it reads it when it runs.
func accountScope(t *testing.T) *fileaccess.Scope {
	t.Helper()
	access, err := fileaccess.For(t.TempDir(), "4", false)
	if err != nil {
		t.Fatal(err)
	}
	return access
}

// lateCancel is a context cancelled once its Err was asked once: after the first entry has begun.
type lateCancel struct {
	context.Context
	asked atomic.Int32
}

func (c *lateCancel) Err() error {
	if c.asked.Add(1) > 1 {
		return context.Canceled
	}
	return nil
}

// cancelOnceWritten is a context cancelled once file exists.
type cancelOnceWritten struct {
	context.Context
	file string
	seen bool
}

func (c *cancelOnceWritten) Err() error {
	if _, err := os.Stat(c.file); err == nil {
		c.seen = true
		return context.Canceled
	}
	return nil
}

// A cancel that comes while the last entry is written, or a FIFO in place of the archive, leaves
// nothing and does not wait.
func TestALateCancelOrAFifoLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	out := dir + "/out"
	if err := os.Mkdir(out, 0o755); err != nil {
		t.Fatal(err)
	}
	writeZip(t, dir+"/one.zip", []zipEntry{{name: "a.txt", body: "a"}})
	if _, err := extractInto(t, &lateCancel{Context: context.Background()}, dir+"/one.zip", out); !errors.Is(err, context.Canceled) {
		t.Errorf("a late cancel: %v, want context.Canceled", err)
	}
	// cancelled once the entry is written: what it wrote goes too
	written := &cancelOnceWritten{Context: context.Background(), file: out + "/one/a.txt"}
	if _, err := extractInto(t, written, dir+"/one.zip", out); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancel after the last entry was written: %v, want context.Canceled", err)
	}
	if !written.seen {
		t.Error("the entry was never written before the cancel")
	}
	if err := syscall.Mkfifo(dir+"/pipe.zip", 0o644); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { _, err := extractInto(t, context.Background(), dir+"/pipe.zip", out); ended <- err }()
	select {
	case err := <-ended:
		if failureCode("extract", err) != "not_regular" {
			t.Errorf("a FIFO: %v, want not_regular", err)
		}
	case <-time.After(5 * time.Second):
		unblockFifo(dir + "/pipe.zip")
		t.Fatal("a FIFO held the extraction")
	}
	if got := entries(t, out); len(got) != 0 {
		t.Errorf("left %v", got)
	}
}

// A failed extraction empties the folder it made, and removes it only while its name is still it:
// a folder an account renamed in its place is kept.
func TestAFailedExtractionRemovesOnlyItsOwnFolder(t *testing.T) {
	dir := t.TempDir()
	parent, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	if err := os.Mkdir(dir+"/pics", 0o755); err != nil {
		t.Fatal(err)
	}
	x := &extraction{}
	if x.dest, err = parent.OpenRoot("pics"); err != nil {
		t.Fatal(err)
	}
	defer x.dest.Close()
	if x.room, err = x.dest.Open("."); err != nil {
		t.Fatal(err)
	}
	defer x.room.Close()
	if err := x.dest.WriteFile("half.txt", []byte("h"), 0o644); err != nil {
		t.Fatal(err)
	}
	// the account renames the new folder, then gives its name to another of its folders
	if err := os.Rename(dir+"/pics", dir+"/saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir+"/pics", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/pics/important.txt", []byte("i"), 0o644); err != nil {
		t.Fatal(err)
	}

	x.removeNew(parent, "pics")

	if _, err := os.Stat(dir + "/pics/important.txt"); err != nil {
		t.Errorf("the other folder lost important.txt: %v", err)
	}
	if got := entries(t, dir+"/saved"); len(got) != 0 {
		t.Errorf("the extraction's folder still holds %v", got)
	}
}

// A tar.gz whose checksum is wrong, or a small archive that would eat into the room kept free,
// leaves nothing.
func TestABadChecksumOrASmallArchivePastTheRoomLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	out := dir + "/out"
	if err := os.Mkdir(out, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTarGz(t, dir+"/a.tar.gz", []tarEntry{{name: "a.txt", typeflag: tar.TypeReg, body: "a"}})
	data, err := os.ReadFile(dir + "/a.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)-8] ^= 0xff // the gzip CRC-32
	if err := os.WriteFile(dir+"/bad.tar.gz", data, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := extractInto(t, context.Background(), dir+"/bad.tar.gz", out); err == nil {
		t.Error("a tar.gz with a wrong checksum was kept")
	}
	if got := entries(t, out); len(got) != 0 {
		t.Errorf("left %v", got)
	}

	// 100 MiB, 5 MiB + 1 KiB free: a 2 KiB entry would leave less than the 5 MiB kept free
	writeTarGz(t, dir+"/small.tar.gz", []tarEntry{{name: "s.txt", typeflag: tar.TypeReg, body: strings.Repeat("s", 2048)}})
	useRoom(t, 100<<20, 5<<20+1024, out)
	if _, err := extractInto(t, context.Background(), dir+"/small.tar.gz", out); !errors.Is(err, syscall.ENOSPC) {
		t.Errorf("a small archive past the room: %v, want no room", err)
	}
	if got := entries(t, out); len(got) != 0 {
		t.Errorf("left %v", got)
	}
}
