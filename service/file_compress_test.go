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

	"github.com/ReCasaOS/CasaOS/model"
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
