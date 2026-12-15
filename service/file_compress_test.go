//go:build linux

package service

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS/model"
	ufile "github.com/ReCasaOS/CasaOS/pkg/utils/file"
	"github.com/klauspost/compress/zip"
)

func compressTask(format, name, to string, items ...string) *model.FileOperate {
	task := &model.FileOperate{Type: "compress", To: to, Format: format, Name: name}
	for _, item := range items {
		task.Item = append(task.Item, model.FileItem{From: item})
	}
	return task
}

func zipNames(t *testing.T, file string) []string {
	t.Helper()
	r, err := zip.OpenReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var names []string
	for _, f := range r.File {
		names = append(names, f.Name)
	}
	sort.Strings(names)
	return names
}

func writeFiles(t *testing.T, files map[string]string) {
	t.Helper()
	for p, body := range files {
		if err := os.MkdirAll(p[:strings.LastIndex(p, "/")], 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// An archive is written in the folder under its name, then "name (2)", never over a file.
func TestAnArchiveIsMadeInTheFolderNeverOverAFile(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, map[string]string{dir + "/Photos/a.jpg": "a", dir + "/Photos/sub/b.jpg": "b", dir + "/Photos.zip": "already here"})

	for _, want := range []string{"Photos (2).zip", "Photos (3).zip"} {
		if err := (&compression{task: "t"}).run(context.Background(), nil, compressTask("zip", "Photos", dir, dir+"/Photos")); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(zipNames(t, dir+"/"+want), ","); got != "Photos/a.jpg,Photos/sub/,Photos/sub/b.jpg" {
			t.Errorf("%s holds %s", want, got)
		}
	}
	if b, _ := os.ReadFile(dir + "/Photos.zip"); string(b) != "already here" {
		t.Errorf("Photos.zip was replaced: %q", b)
	}
	if left := leftovers(t, dir); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

// Several items make "Archive", in tar.gz as well.
func TestSeveralItemsMakeATarGz(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, map[string]string{dir + "/a.txt": "a", dir + "/b.txt": "b"})
	if err := (&compression{task: "t"}).run(context.Background(), nil, compressTask("tar.gz", "Archive", dir, dir+"/a.txt", dir+"/b.txt")); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(dir + "/Archive.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	var names []string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, hdr.Name)
	}
	// as the download of a selection: the items keep their folder as the top entry
	sort.Strings(names)
	top := filepath.Base(dir)
	if got := strings.Join(names, ","); got != top+"/a.txt,"+top+"/b.txt" {
		t.Errorf("Archive.tar.gz holds %s", got)
	}
}

// leftovers are the hidden temporary files an archive left in dir.
func leftovers(t *testing.T, dir string) []string {
	t.Helper()
	entries, _ := os.ReadDir(dir)
	var left []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".partial") {
			left = append(left, e.Name())
		}
	}
	return left
}

// No room, a cancel or a format the box does not make leave nothing behind; 7z and rar are refused.
func TestAFailedArchiveLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	out := dir + "/out"
	writeFiles(t, map[string]string{dir + "/big/zeros": strings.Repeat("\x00", 8<<20), out + "/keep": "k"})
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	if err := (&compression{task: "t"}).run(cancelled, nil, compressTask("zip", "big", out, dir+"/big")); err == nil {
		t.Error("a cancelled archive was made")
	}
	for _, format := range []string{"7z", "rar", "tar.lz4", ""} {
		if err := (&compression{task: "t"}).run(context.Background(), nil, compressTask(format, "big", out, dir+"/big")); !errors.Is(err, ErrNotCompressFormat) {
			t.Errorf("format %q: %v, want refused", format, err)
		}
	}
	// a disk of 100 MiB with 6 MiB left: 5 MiB are kept free; tar does not compress the zeros
	useRoom(t, 100<<20, 6<<20, out)
	err := (&compression{task: "t"}).run(context.Background(), nil, compressTask("tar", "big", out, dir+"/big"))
	if !errors.Is(err, syscall.ENOSPC) || failureCode("compress", err) != "no_space" {
		t.Errorf("no room: %v", err)
	}
	if got := entries(t, out); strings.Join(got, ",") != "keep" {
		t.Errorf("left %v", got)
	}
}

// An account archives what it may read, only in a folder it may write.
func TestAnAccountMakesArchivesOnlyInItsFolders(t *testing.T) {
	base := accountFolders(t)
	writeFiles(t, map[string]string{base + "/r/doc.txt": "d", base + "/outside/o.txt": "o"})
	access := accountScope(t)

	if err := (&compression{task: "t"}).run(context.Background(), access, compressTask("zip", "doc", base+"/w", base+"/r/doc.txt")); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(zipNames(t, base+"/w/doc.zip"), ","); got != "doc.txt" {
		t.Errorf("w/doc.zip holds %s", got)
	}
	// several items at the top of its folder
	writeFiles(t, map[string]string{base + "/r/sub/x.txt": "x"})
	if err := (&compression{task: "t"}).run(context.Background(), access, compressTask("zip", "Archive", base+"/w", base+"/r/doc.txt", base+"/r/sub")); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(zipNames(t, base+"/w/Archive.zip"), ","); got != "r/doc.txt,r/sub/,r/sub/x.txt" {
		t.Errorf("w/Archive.zip holds %s", got)
	}
	for _, c := range []*model.FileOperate{
		compressTask("zip", "doc", base+"/r", base+"/r/doc.txt"),
		compressTask("zip", "o", base+"/w", base+"/outside/o.txt"),
		compressTask("zip", "Archive", base+"/w", base+"/r/doc.txt", base+"/outside/o.txt"),
	} {
		if err := (&compression{task: "t"}).run(context.Background(), access, c); err == nil {
			t.Errorf("%v into %s was allowed", c.Item, c.To)
		}
	}
	for _, d := range []string{base + "/r", base + "/w"} {
		if left := leftovers(t, d); len(left) != 0 {
			t.Errorf("%s: left %v", d, left)
		}
	}
	if _, err := os.Lstat(base + "/r/doc.zip"); err == nil {
		t.Error("an archive was made in r")
	}
}

func TestAnArchiveIsNamedAfterItsItem(t *testing.T) {
	for _, c := range []struct {
		items []string
		dir   bool
		want  string
	}{
		{[]string{"/DATA/Photos"}, true, "Photos"},
		{[]string{"/DATA/my.folder"}, true, "my.folder"},
		{[]string{"/DATA/notes.txt"}, false, "notes"},
		{[]string{"/DATA/.bashrc"}, false, ".bashrc"},
		{[]string{"/DATA/a", "/DATA/b"}, false, "Archive"},
	} {
		if got := ArchiveName(c.items, c.dir); got != c.want {
			t.Errorf("ArchiveName(%v) = %q, want %q", c.items, got, c.want)
		}
	}
}

// A cancel that comes while the last file is written leaves no archive; a FIFO in a folder is left
// out, and does not hold the task.
func TestALateCancelLeavesNoArchiveAndAFifoIsLeftOut(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, map[string]string{dir + "/Docs/a.txt": "a"})
	if err := syscall.Mkfifo(dir+"/Docs/pipe", 0o644); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() {
		ended <- (&compression{task: "t"}).run(context.Background(), nil, compressTask("zip", "Docs", dir, dir+"/Docs"))
	}()
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		unblockFifo(dir + "/Docs/pipe")
		t.Fatal("a FIFO held the archive")
	}
	if got := strings.Join(zipNames(t, dir+"/Docs.zip"), ","); got != "Docs/a.txt" {
		t.Errorf("Docs.zip holds %s", got)
	}

	err := (&compression{task: "t"}).run(&lateCancel{Context: context.Background()}, nil, compressTask("tar", "Docs", dir, dir+"/Docs"))
	if !errors.Is(err, context.Canceled) {
		t.Errorf("a late cancel: %v, want context.Canceled", err)
	}
	if _, err := os.Lstat(dir + "/Docs.tar"); err == nil {
		t.Error("a cancelled archive was named")
	}
	if left := leftovers(t, dir); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

// The archive is never written inside what it is made of, a link to it included; a long name
// still fits; a small archive that would eat into the room kept free is not kept.
func TestAnArchiveStaysOutOfItsItemsAndInTheRoom(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, map[string]string{dir + "/Photos/output/x.txt": "x", dir + "/Kids/k.txt": "k"})
	if err := os.Symlink(dir+"/Photos/output", dir+"/Kids/alias"); err != nil {
		t.Fatal(err)
	}
	if !ArchiveInside(dir+"/Kids/alias", []string{dir + "/Photos"}) || !ArchiveInside(dir+"/Photos", []string{dir + "/Photos"}) {
		t.Error("a folder inside an item was taken")
	}
	if ArchiveInside(dir+"/Kids", []string{dir + "/Photos", dir + "/Kids/k.txt"}) {
		t.Error("a folder beside the items was refused")
	}
	if err := (&compression{task: "t"}).run(context.Background(), nil, compressTask("zip", "Photos", dir+"/Kids/alias", dir+"/Photos")); !errors.Is(err, errSamePath) {
		t.Errorf("into a link inside the item: %v, want refused", err)
	}

	long := strings.Repeat("a", 236)
	writeFiles(t, map[string]string{dir + "/" + long + ".txt": "l"})
	if err := (&compression{task: "0123456789abcdef-0123"}).run(context.Background(), nil, compressTask("zip", long, dir, dir+"/"+long+".txt")); err != nil {
		t.Errorf("a 240-byte name: %v", err)
	}

	// 100 MiB, 5 MiB + 1 KiB free: even a small archive would leave less than the 5 MiB kept free
	useRoom(t, 100<<20, 5<<20+1024, dir+"/Kids")
	err := (&compression{task: "t"}).run(context.Background(), nil, compressTask("tar", "Photos", dir+"/Kids", dir+"/Photos/output/x.txt"))
	if !errors.Is(err, syscall.ENOSPC) {
		t.Errorf("a small archive past the room: %v, want no room", err)
	}
	if left := leftovers(t, dir+"/Kids"); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

// A long name is cut before the archive is written, so "name (2).tar.gz" still fits; a selection
// that holds a mounted disk is refused, as for a copy.
func TestALongNameIsCutAndAMountIsRefused(t *testing.T) {
	dir := t.TempDir()
	long := strings.Repeat("a", 250)
	writeFiles(t, map[string]string{dir + "/src/" + long: "l"})
	for range 2 {
		if err := (&compression{task: "t"}).run(context.Background(), nil, compressTask("tar.gz", long, dir, dir+"/src/"+long)); err != nil {
			t.Fatal(err)
		}
	}
	base := strings.Repeat("a", maxNamePart-len(" (1000)")-len(".tar.gz"))
	for _, name := range []string{base + ".tar.gz", base + " (2).tar.gz"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Error(err)
		}
	}

	was := checkNoMountPoint
	t.Cleanup(func() { checkNoMountPoint = was })
	checkNoMountPoint = func(p string) error {
		if p == dir+"/src" {
			return ufile.ErrHoldsMountPoint
		}
		return nil
	}
	out := dir + "/out"
	writeFiles(t, map[string]string{out + "/keep": "k"})
	err := (&compression{task: "t"}).run(context.Background(), nil, compressTask("zip", "src", out, dir+"/src"))
	if failureCode("compress", err) != "mount_point" {
		t.Errorf("a selection holding a mount: %v, want mount_point", err)
	}
	if left := leftovers(t, out); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}
