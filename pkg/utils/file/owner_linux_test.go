//go:build linux

package file

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
)

const testUID, testGID = 4321, 8765

// useOwner sets files-owner.json in a temporary folder to owner (nil: none).
func useOwner(t *testing.T, owner *Owner) {
	t.Helper()
	logger.LogInitConsoleOnly() // the core's main does it; a refusal is logged
	previous := OwnerFile
	OwnerFile = filepath.Join(t.TempDir(), "files-owner.json")
	ownerMu.Lock()
	ownerLoaded = false
	ownerMu.Unlock()
	t.Cleanup(func() {
		OwnerFile = previous
		ownerMu.Lock()
		ownerLoaded = false
		ownerMu.Unlock()
	})
	if err := SaveOwner(owner); err != nil {
		t.Fatal(err)
	}
}

// needRoot skips a test whose chown only root may make.
func needRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("chown needs root: run in a throwaway root container")
	}
}

func ownerOf(t *testing.T, name string) (int, int) {
	t.Helper()
	info, err := os.Lstat(name)
	if err != nil {
		t.Fatal(err)
	}
	st := info.Sys().(*syscall.Stat_t)
	return int(st.Uid), int(st.Gid)
}

func wantOwner(t *testing.T, name string, uid, gid int) {
	t.Helper()
	if u, g := ownerOf(t, name); u != uid || g != gid {
		t.Errorf("%s is %d:%d, want %d:%d", name, u, g, uid, gid)
	}
}

func TestFirstMissingIsTheHighestFolderAMkdirAllMakes(t *testing.T) {
	base := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := FirstMissing(os.Lstat, filepath.Join(base, "a", "b", "c")); got != filepath.Join(base, "a", "b") {
		t.Errorf("FirstMissing = %q, want %q", got, filepath.Join(base, "a", "b"))
	}
	if got := FirstMissing(os.Lstat, filepath.Join(base, "a")); got != "" {
		t.Errorf("FirstMissing of a folder there = %q, want empty", got)
	}
}

func TestTheOwnerSettingIsKeptAndRemoved(t *testing.T) {
	useOwner(t, &Owner{UID: testUID, GID: testGID})
	if o := LoadOwner(); o == nil || o.UID != testUID || o.GID != testGID {
		t.Fatalf("LoadOwner = %+v", o)
	}
	ownerMu.Lock()
	ownerLoaded = false // read again from the file
	ownerMu.Unlock()
	if o := LoadOwner(); o == nil || o.UID != testUID {
		t.Fatalf("LoadOwner from the file = %+v", o)
	}
	if err := SaveOwner(nil); err != nil {
		t.Fatal(err)
	}
	if o := LoadOwner(); o != nil {
		t.Errorf("LoadOwner after removal = %+v", o)
	}
	if NewChown() != nil {
		t.Error("NewChown with no setting is not nil")
	}
	if err := SaveOwner(&Owner{UID: -1, GID: 0}); err == nil {
		t.Error("SaveOwner took uid -1")
	}
}

func TestAMalformedOwnerFileIsNoSetting(t *testing.T) {
	useOwner(t, nil)
	for _, content := range []string{`{"uid":-5,"gid":1}`, `{"uid":4321}`, `{"uid":4321,"gid":null}`, `{}`, `null`, `{"uid":2147483648,"gid":1}`} {
		if err := os.WriteFile(OwnerFile, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		ownerMu.Lock()
		ownerLoaded = false
		ownerMu.Unlock()
		if o := LoadOwner(); o != nil {
			t.Errorf("LoadOwner of %s = %+v, want nil", content, o)
		}
	}
}

func TestApplyDownChownsTheNewFoldersOnlyAndNoLink(t *testing.T) {
	needRoot(t)
	useOwner(t, &Owner{UID: testUID, GID: testGID})
	base := t.TempDir()
	old := filepath.Join(base, "old")
	if err := os.Mkdir(old, 0o755); err != nil {
		t.Fatal(err)
	}
	leaf := filepath.Join(old, "new", "deeper")
	made := FirstMissing(os.Lstat, leaf)
	if err := os.MkdirAll(leaf, 0o755); err != nil {
		t.Fatal(err)
	}
	NewChown().ApplyDown(Host, made, leaf)
	wantOwner(t, old, 0, 0)
	wantOwner(t, filepath.Join(old, "new"), testUID, testGID)
	wantOwner(t, leaf, testUID, testGID)

	target := filepath.Join(base, "target")
	writeTestFile(t, target, "x")
	link := filepath.Join(base, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	NewChown().Apply(Host, link)
	wantOwner(t, target, 0, 0)
	wantOwner(t, link, testUID, testGID)
}

func TestNoSettingChownsNothing(t *testing.T) {
	needRoot(t)
	useOwner(t, nil)
	name := filepath.Join(t.TempDir(), "f")
	writeTestFile(t, name, "x")
	NewChown().Apply(Host, name)
	NewChown().ApplyDown(Host, name, name)
	wantOwner(t, name, 0, 0)
}

func TestACopyGivesTheOwnerToWhatItMakesOnly(t *testing.T) {
	needRoot(t)
	useOwner(t, &Owner{UID: testUID, GID: testGID})
	base := t.TempDir()
	src := filepath.Join(base, "src", "Album")
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(src, "a.jpg"), "a")
	writeTestFile(t, filepath.Join(src, "sub", "b.jpg"), "b")
	dst := filepath.Join(base, "dst")
	// already there: the folders keep their owner (an empty one its mode too); a file copied over gets the owner
	if err := os.MkdirAll(filepath.Join(dst, "Album", "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(filepath.Join(dst, "Album", "empty"), 1000, 1000); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(src, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dst, "Album", "a.jpg"), "old")
	writeTestFile(t, filepath.Join(dst, "Album", "sub"), "a file in the way of the folder sub: the new folder gets the owner")
	writeTestFile(t, filepath.Join(src, "sub", "c.jpg"), "c")
	writeTestFile(t, filepath.Join(src, "d.jpg"), "d")
	if err := os.Mkdir(filepath.Join(dst, "Album", "d.jpg"), 0o755); err != nil { // an empty folder gives way
		t.Fatal(err)
	}

	ctx := WithChown(context.Background(), NewChown())
	if err := CopyDirContext(ctx, src, dst, "overwrite"); err != nil {
		t.Fatal(err)
	}
	wantOwner(t, dst, 0, 0)
	wantOwner(t, filepath.Join(dst, "Album"), 0, 0)
	wantOwner(t, filepath.Join(dst, "Album", "a.jpg"), testUID, testGID)
	wantOwner(t, filepath.Join(dst, "Album", "empty"), 1000, 1000)
	if info, err := os.Stat(filepath.Join(dst, "Album", "empty")); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("the empty folder that was there: %v %v, want it kept 0700", info.Mode(), err)
	}
	wantOwner(t, filepath.Join(dst, "Album", "sub"), testUID, testGID)
	wantOwner(t, filepath.Join(dst, "Album", "sub", "b.jpg"), testUID, testGID)
	wantOwner(t, filepath.Join(dst, "Album", "sub", "c.jpg"), testUID, testGID)
	wantOwner(t, filepath.Join(dst, "Album", "d.jpg"), testUID, testGID)

	// a copy without the operation's Chown (another caller of CopyDir) chowns nothing
	other := filepath.Join(base, "other")
	if err := os.Mkdir(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := CopyDir(src, other, "overwrite"); err != nil {
		t.Fatal(err)
	}
	wantOwner(t, filepath.Join(other, "Album", "sub", "b.jpg"), 0, 0)
}

func TestACopyInRootsGivesTheOwnerToWhatItMakesOnly(t *testing.T) {
	needRoot(t)
	useOwner(t, &Owner{UID: testUID, GID: testGID})
	base := t.TempDir()
	srcDir, dstDir := filepath.Join(base, "src"), filepath.Join(base, "dst")
	if err := os.MkdirAll(filepath.Join(srcDir, "Album"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(srcDir, "Album", "a.jpg"), "a")
	writeTestFile(t, filepath.Join(srcDir, "Album", "b.jpg"), "b")
	if err := os.MkdirAll(filepath.Join(dstDir, "Album"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dstDir, "Album", "a.jpg"), "old")
	if err := os.Symlink("gone.jpg", filepath.Join(dstDir, "Album", "b.jpg")); err != nil { // a link to nothing, inside the folder
		t.Fatal(err)
	}
	src, err := os.OpenRoot(srcDir)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := os.OpenRoot(dstDir)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	ctx := WithChown(context.Background(), NewChown())
	if err := CopyInRoots(ctx, src, "Album", dst, ".", "overwrite"); err != nil {
		t.Fatal(err)
	}
	wantOwner(t, filepath.Join(dstDir, "Album"), 0, 0)
	wantOwner(t, filepath.Join(dstDir, "Album", "a.jpg"), testUID, testGID) // copied over: the owner too
	wantOwner(t, filepath.Join(dstDir, "Album", "gone.jpg"), testUID, testGID)
}
