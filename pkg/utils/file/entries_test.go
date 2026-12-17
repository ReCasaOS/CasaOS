package file

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
)

// One entry the disk cannot read (EIO on a damaged NTFS stick, CasaOS#364) takes nothing else
// out of the listing, and is told by its name; one that is gone is not.
func TestEntriesListsWhatItCanReadAndNamesTheRest(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"b.mp3", "a.mp3", "bad.mkv"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	lstat := func(name string) (fs.FileInfo, error) {
		if name == "bad.mkv" {
			return nil, &fs.PathError{Op: "lstat", Path: name, Err: syscall.EIO}
		}
		return os.Lstat(filepath.Join(dir, name))
	}

	found, unreadable, err := Entries([]string{"gone", "bad.mkv", "b.mp3", "a.mp3"}, lstat)

	names := []string{}
	for _, info := range found {
		names = append(names, info.Name())
	}
	if !slices.Equal(names, []string{"a.mp3", "b.mp3"}) {
		t.Errorf("listed %v, want a.mp3 and b.mp3", names)
	}
	if !slices.Equal(unreadable, []string{"bad.mkv"}) {
		t.Errorf("unreadable %v, want bad.mkv", unreadable)
	}
	if !errors.Is(err, syscall.EIO) {
		t.Errorf("the reason is %v, want EIO", err)
	}
}
