//go:build linux

package service

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	ufile "github.com/ReCasaOS/CasaOS/pkg/utils/file"
)

// An upload into folders that are not there yet: the folders it makes and the file get the
// owner set for Files' new files, and so does a file it replaced; the folder it went into keeps its owner.
func TestAnUploadGivesTheOwnerToWhatItMakesOnly(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("chown needs root: run in a throwaway root container")
	}
	logger.LogInitConsoleOnly()
	previous := ufile.OwnerFile
	ufile.OwnerFile = filepath.Join(t.TempDir(), "files-owner.json")
	t.Cleanup(func() { _ = ufile.SaveOwner(nil); ufile.OwnerFile = previous }) // the fixture's file, never the box's
	if err := ufile.SaveOwner(&ufile.Owner{UID: 4321, GID: 8765}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "old.txt"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	uploads := NewFileUploadService()
	if err := uploads.UploadFile(nil, dir, 1, 3, 3, 1, 3, "a-3", "Album/2026/a.txt", "a.txt", uploadChunk(t, "new")); err != nil {
		t.Fatal(err)
	}
	if err := uploads.UploadFile(nil, dir, 1, 3, 3, 1, 3, "o-3", "old.txt", "old.txt", uploadChunk(t, "new")); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]uint32{"": 0, "Album": 4321, "Album/2026": 4321, "Album/2026/a.txt": 4321, "old.txt": 4321} {
		info, err := os.Lstat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if uid := info.Sys().(*syscall.Stat_t).Uid; uid != want {
			t.Errorf("%q is owned by %d, want %d", name, uid, want)
		}
	}
}
