//go:build linux

package service

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/ReCasaOS/CasaOS/pkg/fileroots"
	"github.com/ReCasaOS/CasaOS/pkg/utils/file"
)

// The owner's v2 upload and its cancel go through the root of the folder: a link in the
// path is refused and nothing is written where it points.
func TestTheOwnersUploadRefusesALinkInThePath(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(dir+"/elsewhere", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir+"/elsewhere", dir+"/link"); err != nil {
		t.Fatal(err)
	}
	uploads := NewFileUploadService()
	for _, folder := range []string{dir + "/link", dir + "/link/new"} {
		if err := uploads.UploadFile(nil, folder, 1, 3, 3, 1, 3, "a-3", "a.txt", "a.txt", uploadChunk(t, "abc")); !errors.Is(err, fileroots.ErrLinkInPath) {
			t.Errorf("upload into %s: %v, want ErrLinkInPath", folder, err)
		}
		if err := uploads.CancelUpload(folder, "a.txt", "a-3"); !errors.Is(err, fileroots.ErrLinkInPath) {
			t.Errorf("cancel in %s: %v, want ErrLinkInPath", folder, err)
		}
	}
	if entries, _ := os.ReadDir(dir + "/elsewhere"); len(entries) != 0 {
		t.Errorf("the link's target holds %d entries", len(entries))
	}
	// a folder of the upload that is not there yet is made
	if err := uploads.UploadFile(nil, dir+"/elsewhere", 1, 3, 3, 1, 3, "n-3", "Album/a.txt", "a.txt", uploadChunk(t, "abc")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dir + "/elsewhere/Album/a.txt"); string(b) != "abc" {
		t.Errorf("a.txt holds %q", b)
	}
}

// removeTree does not go into a folder on another disk than its own, whatever the mount
// checks before it saw: refused as a mount, what that folder holds kept.
func TestRemoveTreeStopsAtAnotherDisk(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, map[string]string{dir + "/Old/disk/keep.txt": "k", dir + "/Old/a.txt": "a"})
	disk, err := os.Stat(dir + "/Old/disk")
	if err != nil {
		t.Fatal(err)
	}
	previous := file.OtherDevice
	file.OtherDevice = func(_, b os.FileInfo) bool { return os.SameFile(b, disk) }
	t.Cleanup(func() { file.OtherDevice = previous })

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := removeTree(context.Background(), root, "Old"); !errors.Is(err, file.ErrHoldsMountPoint) {
		t.Errorf("removeTree: %v, want ErrHoldsMountPoint", err)
	}
	if _, err := os.Stat(dir + "/Old/disk/keep.txt"); err != nil {
		t.Errorf("the other disk lost keep.txt: %v", err)
	}
	if code := failureCode("delete", file.ErrHoldsMountPoint); code != "mount_point" {
		t.Errorf("failure code %q", code)
	}
}
