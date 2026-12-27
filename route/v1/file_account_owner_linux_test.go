//go:build linux

package v1

import (
	"bytes"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/ReCasaOS/CasaOS/pkg/fileroots"
	"github.com/ReCasaOS/CasaOS/pkg/utils/common_err"
	"github.com/ReCasaOS/CasaOS/pkg/utils/file"
)

func chosenOwner(t *testing.T) {
	t.Helper()
	logger.LogInitConsoleOnly()
	previous := file.OwnerFile
	file.OwnerFile = filepath.Join(t.TempDir(), "files-owner.json")
	t.Cleanup(func() { _ = file.SaveOwner(nil); file.OwnerFile = previous }) // the fixture's file, never the box's
	if err := file.SaveOwner(&file.Owner{UID: 4321, GID: 8765}); err != nil {
		t.Fatal(err)
	}
}

func uidOf(t *testing.T, name string) uint32 {
	t.Helper()
	info, err := os.Lstat(name)
	if err != nil {
		t.Fatal(err)
	}
	return info.Sys().(*syscall.Stat_t).Uid
}

// An account's new folders and files, and the owner's v1 upload over a file, get the owner
// chosen for Files' new files; a folder that was there keeps its owner. Not root, the chown is
// refused (as on a disk that keeps no owners) and the write is done all the same.
func TestAccountsWritesGetTheChosenOwner(t *testing.T) {
	chosenOwner(t)
	want := uint32(4321)
	if os.Geteuid() != 0 {
		want = uint32(os.Getuid())
	}
	dir := t.TempDir()
	root, err := fileroots.OpenFolder(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if code := accountMkdir(root, "a/b"); code != common_err.SUCCESS {
		t.Fatalf("mkdir: %d", code)
	}
	if code := accountCreate(root, "a/new.txt"); code != common_err.SUCCESS {
		t.Fatalf("create: %d", code)
	}
	if err := os.WriteFile(dir+"/old.txt", []byte("old"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := writeUploaded(root, "old.txt", bytes.NewReader([]byte("new"))); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dir + "/old.txt"); string(b) != "new" {
		t.Errorf("old.txt holds %q", b)
	}
	if info, _ := os.Stat(dir + "/old.txt"); info.Mode().Perm() != 0o640 {
		t.Errorf("old.txt is %v, want its mode kept", info.Mode())
	}
	if uid := uidOf(t, dir); uid != uint32(os.Getuid()) {
		t.Errorf("the folder written into is %d", uid)
	}
	for _, p := range []string{"a", "a/b", "a/new.txt", "old.txt"} {
		if uid := uidOf(t, filepath.Join(dir, p)); uid != want {
			t.Errorf("%s is owned by %d, want %d", p, uid, want)
		}
	}
}
