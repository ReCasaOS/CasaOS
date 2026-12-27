//go:build linux

package file

import (
	"context"
	"os"
	"path/filepath"
	"strings"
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
	root, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	made := FirstMissing(root.Lstat, "old/new/deeper")
	if err := root.MkdirAll("old/new/deeper", 0o755); err != nil {
		t.Fatal(err)
	}
	leaf := filepath.Join(old, "new", "deeper")
	NewChown().ApplyDown(root, made, "old/new/deeper")
	wantOwner(t, old, 0, 0)
	wantOwner(t, filepath.Join(old, "new"), testUID, testGID)
	wantOwner(t, leaf, testUID, testGID)

	target := filepath.Join(base, "target")
	writeTestFile(t, target, "x")
	link := filepath.Join(base, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	NewChown().Apply(root, "link")
	wantOwner(t, target, 0, 0)
	wantOwner(t, link, testUID, testGID)
}

func TestNoSettingChownsNothing(t *testing.T) {
	needRoot(t)
	useOwner(t, nil)
	dir := t.TempDir()
	name := filepath.Join(dir, "f")
	writeTestFile(t, name, "x")
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	NewChown().Apply(root, "f")
	NewChown().ApplyDown(root, "f", "f")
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
	// already there: the folder keeps its owner; a file copied over gets the owner, and so does an
	// empty folder, which the copy removes and makes again
	if err := os.MkdirAll(filepath.Join(dst, "Album", "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(src, "suid"), "s")
	if err := os.Chmod(filepath.Join(src, "suid"), 0o755|os.ModeSetuid|os.ModeSetgid); err != nil {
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
	if err := copyPath(ctx, src, dst, "overwrite"); err != nil {
		t.Fatal(err)
	}
	wantOwner(t, dst, 0, 0)
	wantOwner(t, filepath.Join(dst, "Album"), 0, 0)
	wantOwner(t, filepath.Join(dst, "Album", "a.jpg"), testUID, testGID)
	wantOwner(t, filepath.Join(dst, "Album", "empty"), testUID, testGID)
	wantOwner(t, filepath.Join(dst, "Album", "suid"), testUID, testGID)
	if info, _ := os.Stat(filepath.Join(dst, "Album", "suid")); info.Mode() != 0o755 {
		t.Errorf("the copy of a setuid file is %v, want its permission bits only", info.Mode())
	}
	wantOwner(t, filepath.Join(dst, "Album", "sub"), testUID, testGID)
	wantOwner(t, filepath.Join(dst, "Album", "sub", "b.jpg"), testUID, testGID)
	wantOwner(t, filepath.Join(dst, "Album", "sub", "c.jpg"), testUID, testGID)
	wantOwner(t, filepath.Join(dst, "Album", "d.jpg"), testUID, testGID)

	// a copy without the operation's Chown chowns nothing
	other := filepath.Join(base, "other")
	if err := os.Mkdir(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := copyPath(context.Background(), src, other, "overwrite"); err != nil {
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
	wantOwner(t, filepath.Join(dstDir, "Album", "b.jpg"), testUID, testGID) // the link gives way to the file, as it did by path
	if _, err := os.Lstat(filepath.Join(dstDir, "Album", "gone.jpg")); err == nil {
		t.Error("the copy wrote through the link")
	}
}

// A file replaced in place (it has other names) gets the chosen owner and keeps its mode,
// setuid and setgid included; with none chosen, a replaced file keeps its owner and mode.
func TestAReplacedFileGetsTheChosenOwnerAndKeepsItsMode(t *testing.T) {
	needRoot(t)
	dir := t.TempDir()
	name, other := filepath.Join(dir, "f"), filepath.Join(dir, "f2")
	writeTestFile(t, name, "old")
	if err := os.Chmod(name, 0o750|os.ModeSetuid|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(name, other); err != nil {
		t.Fatal(err)
	}
	useOwner(t, &Owner{UID: testUID, GID: testGID})
	if err := ReplaceFileFromAs(name, strings.NewReader("new"), NewChown()); err != nil {
		t.Fatal(err)
	}
	wantOwner(t, name, testUID, testGID)
	if info, _ := os.Stat(name); info.Mode() != 0o750|os.ModeSetuid|os.ModeSetgid {
		t.Errorf("mode %v, want it kept", info.Mode())
	}
	if b, _ := os.ReadFile(other); string(b) != "new" {
		t.Errorf("the other name holds %q", b)
	}

	single := filepath.Join(dir, "g")
	writeTestFile(t, single, "old")
	if err := os.Chown(single, 1000, 1000); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(single, 0o640); err != nil {
		t.Fatal(err)
	}
	useOwner(t, nil)
	if err := ReplaceFileFromAs(single, strings.NewReader("new"), NewChown()); err != nil {
		t.Fatal(err)
	}
	wantOwner(t, single, 1000, 1000)
	if info, _ := os.Stat(single); info.Mode().Perm() != 0o640 {
		t.Errorf("mode %v, want 0640", info.Mode())
	}
}

// Not root, over a file of another owner: the old owner cannot be given back, and with an owner
// chosen it is not tried. The chosen one is refused too, and the file is replaced all the same.
// CASAOS_TEST_FOREIGN_FILE is such a file, in a folder this user may write.
func TestAReplaceWithAChosenOwnerIsDoneWhereTheOldOwnerCannotBeGivenBack(t *testing.T) {
	name := os.Getenv("CASAOS_TEST_FOREIGN_FILE")
	if os.Geteuid() == 0 || name == "" {
		t.Skip("needs a non-root user and CASAOS_TEST_FOREIGN_FILE")
	}
	if err := ReplaceFileFromAs(name, strings.NewReader("newer"), nil); err == nil {
		t.Fatal("with no owner chosen, a file whose owner cannot be kept was replaced")
	}
	useOwner(t, &Owner{UID: testUID, GID: testGID})
	if err := ReplaceFileFromAs(name, strings.NewReader("new"), NewChown()); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(name); string(b) != "new" {
		t.Errorf("holds %q", b)
	}
}

// Not root, over a file of another owner that has two names: the chosen owner is refused, the
// mode is left alone, and the new content is there through both names.
// CASAOS_TEST_FOREIGN_LINKED is such a file, CASAOS_TEST_FOREIGN_LINKED2 its other name.
func TestARefusedChownLeavesAnInPlaceReplaceDone(t *testing.T) {
	name, other := os.Getenv("CASAOS_TEST_FOREIGN_LINKED"), os.Getenv("CASAOS_TEST_FOREIGN_LINKED2")
	if os.Geteuid() == 0 || name == "" || other == "" {
		t.Skip("needs a non-root user and CASAOS_TEST_FOREIGN_LINKED(2)")
	}
	useOwner(t, &Owner{UID: testUID, GID: testGID})
	if err := ReplaceFileFromAs(name, strings.NewReader("new"), NewChown()); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(other); string(b) != "new" {
		t.Errorf("the other name holds %q", b)
	}
}

// A file copied to a folder that is not there yet: the folders made on the way get the owner,
// the folder already there keeps its own.
func TestACopiedFileGivesTheOwnerToTheFoldersItMakes(t *testing.T) {
	needRoot(t)
	useOwner(t, &Owner{UID: testUID, GID: testGID})
	base := t.TempDir()
	writeTestFile(t, filepath.Join(base, "a.txt"), "a")
	if err := os.Mkdir(filepath.Join(base, "dst"), 0o755); err != nil {
		t.Fatal(err)
	}
	src, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := os.OpenRoot(filepath.Join(base, "dst"))
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	ctx := WithChown(context.Background(), NewChown())
	if err := CopyInRootsAs(ctx, src, "a.txt", dst, "new/deeper/a.txt", "overwrite"); err != nil {
		t.Fatal(err)
	}
	wantOwner(t, filepath.Join(base, "dst"), 0, 0)
	for _, p := range []string{"new", "new/deeper", "new/deeper/a.txt"} {
		wantOwner(t, filepath.Join(base, "dst", p), testUID, testGID)
	}
}
