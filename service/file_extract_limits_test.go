//go:build linux

package service

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/nwaples/rardecode/v2"
)

// mkOut makes the folder dir/out an archive is extracted into.
func mkOut(t *testing.T, dir string) string {
	t.Helper()
	out := filepath.Join(dir, "out")
	if err := os.Mkdir(out, 0o755); err != nil {
		t.Fatal(err)
	}
	return out
}

// A zip made on Windows says 0777 and 0666: what is made is never writable by the group or others.
func TestWhatIsMadeIsNeverWritableByOthers(t *testing.T) {
	dir := t.TempDir()
	writeZip(t, dir+"/win.zip", []zipEntry{{name: "d/", mode: fs.ModeDir | 0o777}, {name: "d/a.txt", body: "a", mode: 0o666}})
	if _, err := extractInto(t, context.Background(), dir+"/win.zip", dir); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]fs.FileMode{"win/d": 0o755, "win/d/a.txt": 0o644} {
		info, err := os.Stat(filepath.Join(dir, p))
		if err != nil || info.Mode().Perm() != want {
			t.Errorf("%s: %v %v, want %v", p, info, err, want)
		}
	}
}

// Empty files and folders take room too, and an archive of too many entries is refused.
func TestEmptyEntriesCountForTheRoomAndTheirNumberIsBounded(t *testing.T) {
	wasRoom, wasEvery, wasMax := extractRoom, extractCheckEvery, maxEntries
	t.Cleanup(func() { extractRoom, extractCheckEvery, maxEntries = wasRoom, wasEvery, wasMax })
	dir := t.TempDir()
	var empty []zipEntry
	var emptyTar []tarEntry
	for i := range 20 {
		empty = append(empty, zipEntry{name: fmt.Sprintf("f%d", i)})
		emptyTar = append(emptyTar, tarEntry{name: fmt.Sprintf("f%d", i), typeflag: tar.TypeReg})
	}
	writeZip(t, dir+"/empty.zip", empty)
	writeTarGz(t, dir+"/empty.tar.gz", emptyTar)

	// a look at the room every 4 entries; the room runs out at the third look
	extractCheckEvery = 4 * entryCost
	looks := 0
	extractRoom = func(*os.File) (uint64, uint64, error) {
		if looks++; looks > 2 {
			return 0, 100 << 20, nil
		}
		return 50 << 20, 100 << 20, nil
	}
	out := mkOut(t, dir)
	if _, err := extractInto(t, context.Background(), dir+"/empty.zip", out); !errors.Is(err, syscall.ENOSPC) {
		t.Errorf("20 empty files on a full disk: %v, want no room", err)
	}
	if got := entries(t, out); len(got) != 0 {
		t.Errorf("left %v", got)
	}

	extractRoom = wasRoom
	maxEntries = 5
	for _, name := range []string{"empty.zip", "empty.tar.gz"} {
		if _, err := extractInto(t, context.Background(), filepath.Join(dir, name), out); !errors.Is(err, errTooManyEntries) {
			t.Errorf("%s of 20 entries past 5: %v", name, err)
		}
	}
	if got := entries(t, out); len(got) != 0 {
		t.Errorf("left %v", got)
	}
}

// A name too long or too deep is left out and counted, the log keeps only the first names,
// and a cancel stops the folders a deep name makes.
func TestLongNamesAreLeftOutAndACancelStopsTheirFolders(t *testing.T) {
	for _, name := range []string{strings.Repeat("a", 4097), strings.Repeat("a/", 257) + "b", strings.Repeat("n", 256)} {
		if _, ok := entryName(name); ok {
			t.Errorf("a name of %d bytes is taken", len(name))
		}
	}
	if got, ok := entryName("docs/" + strings.Repeat("n", 255)); !ok || len(got) != 260 {
		t.Errorf("a name of 255 bytes is refused: %q %v", got, ok)
	}

	dir := t.TempDir()
	trapped := []tarEntry{{name: "ok.txt", typeflag: tar.TypeReg, body: "ok"}}
	for i := range 7 {
		trapped = append(trapped, tarEntry{name: fmt.Sprintf("../out%d", i), typeflag: tar.TypeReg, body: "x"})
	}
	trapped = append(trapped, tarEntry{name: strings.Repeat("n", 300), typeflag: tar.TypeReg, body: "x"})
	writeTarGz(t, dir+"/names.tar.gz", trapped)
	x, err := extractInto(t, context.Background(), dir+"/names.tar.gz", dir)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(dir + "/names/ok.txt"); err != nil || string(b) != "ok" {
		t.Errorf("ok.txt: %q %v", b, err)
	}
	if x.skipped != 8 || len(x.left) != 5 {
		t.Errorf("%d left out, %d names kept, want 8 and 5", x.skipped, len(x.left))
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	room, err := root.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	defer room.Close()
	cancelled := &extraction{dest: root, room: room, cancelled: func() error { return context.Canceled }}
	if err := cancelled.mkdirs("deep/er"); !errors.Is(err, context.Canceled) {
		t.Errorf("mkdirs after a cancel: %v", err)
	}
	if _, err := os.Lstat(dir + "/deep"); err == nil {
		t.Error("a folder was made after the cancel")
	}
}

// A RAR or a 7z that asks a dictionary past maxDictionary is refused before it is taken.
func TestABigDictionaryIsRefused(t *testing.T) {
	was := maxDictionary
	t.Cleanup(func() { maxDictionary = was })
	maxDictionary = 1 << 20
	dir := t.TempDir()

	// a RAR 5 file compressed with a 2 MiB dictionary, said to unpack to 4 MiB
	data := bytes.Repeat([]byte{0}, 16)
	crc := make([]byte, 4)
	binary.LittleEndian.PutUint32(crc, crc32.ChecksumIEEE(data))
	rar := []byte("Rar!\x1a\x07\x01\x00")
	rar = append(rar, rarHeader(vint(1), vint(0), vint(0))...)
	rar = append(rar, rarHeader(vint(2), vint(0x2), vint(uint64(len(data))), vint(0x4), vint(4<<20),
		vint(0o100644), crc, vint(0x80|4<<10), vint(1), vint(5), []byte("a.bin"))...)
	rar = append(rar, data...)
	rar = append(rar, rarHeader(vint(5), vint(0), vint(0))...)
	if err := os.WriteFile(dir+"/big.rar", rar, 0o644); err != nil {
		t.Fatal(err)
	}
	out := mkOut(t, dir)
	if _, err := extractInto(t, context.Background(), dir+"/big.rar", out); !errors.Is(err, rardecode.ErrDictionaryTooLarge) {
		t.Errorf("a RAR asking 2 MiB past 1 MiB: %v", err)
	}

	// any 7z asks more than 1 byte
	maxDictionary = 1
	seven, _ := os.ReadFile("testdata/archives/lzma.7z")
	if err := os.WriteFile(dir+"/ref.7z", seven, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := extractInto(t, context.Background(), dir+"/ref.7z", out); err == nil || !strings.Contains(err.Error(), "dictionary") {
		t.Errorf("a 7z asking past 1 byte: %v", err)
	}
	if got := entries(t, out); len(got) != 0 {
		t.Errorf("left %v", got)
	}
}

// A compressed stream that gives far more than is written stops: entries left out, or bytes
// after the tar's end.
func TestAStreamThatGivesFarMoreThanWrittenStops(t *testing.T) {
	dir := t.TempDir()
	zeros := strings.Repeat("\x00", 40<<20)
	writeTarGz(t, dir+"/refused.tar.gz", []tarEntry{{name: "../zeros", typeflag: tar.TypeReg, body: zeros}})

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "a.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1}); err != nil {
		t.Fatal(err)
	}
	tw.Write([]byte("a"))
	tw.Close()
	gz.Write([]byte(zeros)) // after the tar's end
	gz.Close()
	if err := os.WriteFile(dir+"/trailing.tar.gz", buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	out := mkOut(t, dir)
	for _, name := range []string{"refused.tar.gz", "trailing.tar.gz"} {
		if _, err := extractInto(t, context.Background(), filepath.Join(dir, name), out); !errors.Is(err, errTooMuchLeftUnread) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if got := entries(t, out); len(got) != 0 {
		t.Errorf("left %v", got)
	}
}

// The new folder's name is cut so that "name (2)" still fits on the disk.
func TestALongArchiveNameStillGivesAFolder(t *testing.T) {
	if got := fitName("ééé", 5); got != "éé" {
		t.Errorf("fitName cut a character: %q", got)
	}
	dir := t.TempDir()
	archive := filepath.Join(dir, strings.Repeat("a", 250)+".zip")
	writeZip(t, archive, []zipEntry{{name: "a.txt", body: "a"}})
	out := mkOut(t, dir)
	for range 2 {
		if _, err := extractInto(t, context.Background(), archive, out); err != nil {
			t.Fatal(err)
		}
	}
	base := strings.Repeat("a", maxNamePart-len(" (1000)"))
	for _, name := range []string{base, base + " (2)"} {
		if _, err := os.Stat(filepath.Join(out, name, "a.txt")); err != nil {
			t.Error(err)
		}
	}
}

// A 7z in LZMA2, the default of 7-Zip, is extracted through the bounded decoder.
func TestALZMA2SevenZipIsExtracted(t *testing.T) {
	dir := t.TempDir()
	data := []byte(strings.Repeat("seven zip, lzma2. ", 5))
	if err := os.WriteFile(dir+"/l2.7z", sevenZipOf(t, "docs/a.txt", data, lzma2Of(t, data)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := extractInto(t, context.Background(), dir+"/l2.7z", dir); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(dir + "/l2/docs/a.txt"); err != nil || !bytes.Equal(b, data) {
		t.Errorf("l2/docs/a.txt: %q %v", b, err)
	}
}
