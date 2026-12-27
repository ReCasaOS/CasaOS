package file

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeIn writes the file at p, the folders on its way made.
func writeIn(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, p, content)
}

// openRoots opens base/src and base/dst for a copy between them.
func openRoots(t *testing.T, base string) (src, dst *os.Root) {
	t.Helper()
	var err error
	if src, err = os.OpenRoot(filepath.Join(base, "src")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { src.Close() })
	if dst, err = os.OpenRoot(filepath.Join(base, "dst")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dst.Close() })
	return src, dst
}

func noTempLeft(t *testing.T, dir string) {
	t.Helper()
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && strings.HasPrefix(d.Name(), ".casaos-") {
			t.Errorf("a temporary file is left: %s", p)
		}
		return nil
	})
}

// A copy cancelled while a file is written leaves the file it was copying over as it was.
func TestACancelledCopyInRootsKeepsTheOldFile(t *testing.T) {
	base := t.TempDir()
	writeIn(t, base+"/src/a.txt", "new content")
	writeIn(t, base+"/dst/a.txt", "old")
	src, dst := openRoots(t, base)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := copyRootFile(ctx, src, "a.txt", dst, "a.txt", 0o644); !errors.Is(err, context.Canceled) {
		t.Errorf("copy = %v, want cancelled", err)
	}
	if b, _ := os.ReadFile(base + "/dst/a.txt"); string(b) != "old" {
		t.Errorf("a.txt holds %q, want old", b)
	}
	noTempLeft(t, base+"/dst")
	if err := CopyInRootsAs(context.Background(), src, "a.txt", dst, "a.txt", "overwrite"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(base + "/dst/a.txt"); string(b) != "new content" {
		t.Errorf("a.txt holds %q", b)
	}
	noTempLeft(t, base+"/dst")
}

// The permission bits only, files and folders: no setuid, setgid or sticky bit.
func TestACopyInRootsKeepsThePermissionBitsOnly(t *testing.T) {
	base := t.TempDir()
	writeIn(t, base+"/src/Album/run", "x")
	if err := os.MkdirAll(base+"/dst", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(base+"/src/Album/run", 0o755|os.ModeSetuid|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(base+"/src/Album", 0o750|os.ModeSetgid|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	src, dst := openRoots(t, base)
	if err := CopyInRoots(context.Background(), src, "Album", dst, ".", "overwrite"); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]os.FileMode{base + "/dst/Album/run": 0o755, base + "/dst/Album": os.ModeDir | 0o750} {
		if info, err := os.Lstat(p); err != nil || info.Mode() != want {
			t.Errorf("%s: %v (%v), want %v", p, info.Mode(), err, want)
		}
	}
}

// A folder made by the copy gets the source's permission bits once filled, whatever the umask,
// even bits that leave its owner no write; a folder already there keeps its mode.
func TestACopyInRootsSetsAFoldersModeOnceFilled(t *testing.T) {
	base := t.TempDir()
	writeIn(t, base+"/src/Locked/a.txt", "a")
	writeIn(t, base+"/src/Open/b.txt", "b")
	writeIn(t, base+"/dst/Open/kept.txt", "kept")
	os.Chmod(base+"/src/Locked", 0o555)
	t.Cleanup(func() { os.Chmod(base+"/src/Locked", 0o755); os.Chmod(base+"/dst/Locked", 0o755) })
	os.Chmod(base+"/src/Open", 0o777)
	os.Chmod(base+"/dst/Open", 0o750)
	src, dst := openRoots(t, base)
	for _, name := range []string{"Locked", "Open"} {
		if err := CopyInRoots(context.Background(), src, name, dst, ".", "overwrite"); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if b, err := os.ReadFile(base + "/dst/Locked/a.txt"); err != nil || string(b) != "a" {
		t.Errorf("a.txt: %q %v", b, err)
	}
	for p, want := range map[string]os.FileMode{"Locked": 0o555, "Open": 0o750} {
		if info, err := os.Stat(base + "/dst/" + p); err != nil || info.Mode().Perm() != want {
			t.Errorf("%s: %v %v, want %v", p, info.Mode(), err, want)
		}
	}
	os.Chmod(base+"/src/Open", 0o777)
	if err := CopyInRootsAs(context.Background(), src, "Open", dst, "New", "overwrite"); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(base + "/dst/New"); info.Mode().Perm() != 0o777 {
		t.Errorf("New: %v, want 0777 past the umask", info.Mode())
	}
}

// A folder that cannot be read is not copied over the file of its name: the file stays.
func TestAFolderThatCannotBeReadLeavesTheFileThere(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any folder")
	}
	base := t.TempDir()
	writeIn(t, base+"/src/Album/a.txt", "a")
	writeIn(t, base+"/dst/Album", "a file")
	os.Chmod(base+"/src/Album", 0o000)
	t.Cleanup(func() { os.Chmod(base+"/src/Album", 0o755) })
	src, dst := openRoots(t, base)
	if err := CopyInRoots(context.Background(), src, "Album", dst, ".", "overwrite"); err == nil {
		t.Error("an unreadable folder was copied")
	}
	if b, err := os.ReadFile(base + "/dst/Album"); err != nil || string(b) != "a file" {
		t.Errorf("the file there: %q %v", b, err)
	}
}

// With "skip", a folder already there is left before the source is read; a copy that stops
// on an error leaves the folder it made writable by its owner, for its cleanup.
func TestACopyInRootsSkipsFirstAndLeavesAStoppedFolderWritable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	base := t.TempDir()
	writeIn(t, base+"/src/Album/a.txt", "a")
	writeIn(t, base+"/dst/Album/kept.txt", "kept")
	writeIn(t, base+"/src/Locked/bad.txt", "x")
	os.Chmod(base+"/src/Album", 0o000)
	os.Chmod(base+"/src/Locked/bad.txt", 0o000)
	os.Chmod(base+"/src/Locked", 0o555)
	t.Cleanup(func() { os.Chmod(base+"/src/Album", 0o755); os.Chmod(base+"/src/Locked", 0o755) })
	src, dst := openRoots(t, base)
	if err := CopyInRoots(context.Background(), src, "Album", dst, ".", "skip"); err != nil {
		t.Errorf("skip: %v", err)
	}
	if err := CopyInRoots(context.Background(), src, "Locked", dst, ".", "overwrite"); err == nil {
		t.Error("an unreadable file was copied")
	}
	if info, err := os.Stat(base + "/dst/Locked"); err != nil || info.Mode().Perm()&0o200 == 0 {
		t.Errorf("the stopped folder: %v %v, want writable by its owner", info.Mode(), err)
	}
}

// What is at the destination gives way as it did by path: an empty folder to a file,
// a file or a link to a folder; a folder that holds something is copied into; "skip" leaves
// a folder already there whole.
func TestACopyInRootsGivesWay(t *testing.T) {
	base := t.TempDir()
	writeIn(t, base+"/src/a.txt", "a")
	writeIn(t, base+"/src/Album/b.txt", "b")
	writeIn(t, base+"/src/Full/c.txt", "c")
	writeIn(t, base+"/dst/Album", "a file named like the folder")
	writeIn(t, base+"/dst/Full/kept.txt", "kept")
	if err := os.MkdirAll(base+"/dst/a.txt", 0o755); err != nil { // an empty folder named like the file
		t.Fatal(err)
	}
	src, dst := openRoots(t, base)
	for _, name := range []string{"a.txt", "Album", "Full"} {
		if err := CopyInRoots(context.Background(), src, name, dst, ".", "overwrite"); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	for p, want := range map[string]string{"a.txt": "a", "Album/b.txt": "b", "Full/c.txt": "c", "Full/kept.txt": "kept"} {
		if b, err := os.ReadFile(base + "/dst/" + p); err != nil || string(b) != want {
			t.Errorf("%s holds %q (%v), want %q", p, b, err, want)
		}
	}
	writeIn(t, base+"/src/Full/d.txt", "d")
	if err := CopyInRoots(context.Background(), src, "Full", dst, ".", "skip"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(base + "/dst/Full/d.txt"); err == nil {
		t.Error("skip copied into a folder already there")
	}
}

// A link is followed inside the folder that holds the copied item only, never when it
// is spelled from /; a link to nothing is ErrLinkBroken. The rest is copied.
func TestACopyInRootsFollowsLinksInTheItemsFolderOnly(t *testing.T) {
	base := t.TempDir()
	writeIn(t, base+"/src/top.txt", "top")
	writeIn(t, base+"/src/Folder/beside.txt", "beside")
	writeIn(t, base+"/src/Folder/Album/a.txt", "a")
	if err := os.MkdirAll(base+"/dst", 0o755); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{
		"beside": "../beside.txt", "up": "../../top.txt", "abs": base + "/src/Folder/Album/a.txt", "none": "missing",
	} {
		if err := os.Symlink(target, base+"/src/Folder/Album/"+link); err != nil {
			t.Fatal(err)
		}
	}
	src, dst := openRoots(t, base)
	err := CopyInRoots(context.Background(), src, "Folder/Album", dst, ".", "overwrite")
	if !errors.Is(err, ErrLinkOutside) && !errors.Is(err, ErrLinkBroken) {
		t.Errorf("copy = %v, want a skipped link said", err)
	}
	if b, err := os.ReadFile(base + "/dst/Album/beside"); err != nil || string(b) != "beside" {
		t.Errorf("the link in the item's folder: %q %v", b, err)
	}
	for _, name := range []string{"up", "abs", "none"} {
		if _, err := os.Lstat(base + "/dst/Album/" + name); err == nil {
			t.Errorf("%s was copied", name)
		}
	}
	if err := CopyInRootsAs(context.Background(), src, "Folder/Album/none", dst, "none", "overwrite"); !errors.Is(err, ErrLinkBroken) {
		t.Errorf("a link to nothing: %v, want ErrLinkBroken", err)
	}
	if err := CopyInRootsAs(context.Background(), src, "Folder/Album/abs", dst, "abs", "overwrite"); !errors.Is(err, ErrLinkOutside) {
		t.Errorf("a link from /: %v, want ErrLinkOutside", err)
	}
}

// A link to a folder inside a copied folder is skipped: a link to the
// folder itself does not copy it again and again; a link to a file in it is copied.
func TestACopyInRootsSkipsALinkToAFolder(t *testing.T) {
	base := t.TempDir()
	writeIn(t, base+"/src/Album/a.txt", "a")
	writeIn(t, base+"/src/Album/Sub/b.txt", "b")
	if err := os.MkdirAll(base+"/dst", 0o755); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{"loop": ".", "sub": "Sub", "file": "Sub/b.txt"} {
		if err := os.Symlink(target, base+"/src/Album/"+link); err != nil {
			t.Fatal(err)
		}
	}
	src, dst := openRoots(t, base)
	if err := CopyInRoots(context.Background(), src, "Album", dst, ".", "overwrite"); !errors.Is(err, ErrNotRegular) {
		t.Errorf("copy = %v, want the links to folders said", err)
	}
	for _, name := range []string{"loop", "sub"} {
		if _, err := os.Lstat(base + "/dst/Album/" + name); err == nil {
			t.Errorf("%s was copied", name)
		}
	}
	for p, want := range map[string]string{"a.txt": "a", "Sub/b.txt": "b", "file": "b"} {
		if b, err := os.ReadFile(base + "/dst/Album/" + p); err != nil || string(b) != want {
			t.Errorf("%s holds %q (%v)", p, b, err)
		}
	}
	if err := os.Symlink("Album", base+"/src/Link"); err != nil {
		t.Fatal(err)
	}
	if err := CopyInRootsAs(context.Background(), src, "Link", dst, "Link", "overwrite"); !errors.Is(err, ErrNotRegular) {
		t.Errorf("the copied item a link to a folder: %v", err) // followed: its own loop and sub are said
	}
	if b, err := os.ReadFile(base + "/dst/Link/a.txt"); err != nil || string(b) != "a" {
		t.Errorf("the copied item a link to a folder: %q %v", b, err)
	}
}

// A file larger than one 64 MB step, ending on a step, is copied whole.
func TestACopyInRootsCopiesAFileOfSeveralSteps(t *testing.T) {
	base := t.TempDir()
	writeIn(t, base+"/src/big", "")
	if err := os.Truncate(base+"/src/big", 128<<20-1); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(base+"/src/big", os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.Write([]byte("z")) // the last byte of the second step
	f.Close()
	if err := os.MkdirAll(base+"/dst", 0o755); err != nil {
		t.Fatal(err)
	}
	src, dst := openRoots(t, base)
	if err := CopyInRootsAs(context.Background(), src, "big", dst, "big", "overwrite"); err != nil {
		t.Fatal(err)
	}
	g, err := os.Open(base + "/dst/big")
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	last := make([]byte, 1)
	if info, _ := g.Stat(); info.Size() != 128<<20 {
		t.Errorf("size %d, want %d", info.Size(), 128<<20)
	} else if _, err := g.ReadAt(last, 128<<20-1); err != nil || last[0] != 'z' {
		t.Errorf("last byte %q %v", last, err)
	}
}

// A copy never copies what it made: a file onto itself, a folder into itself. A tree deeper
// than any fixed limit is copied whole.
func TestACopyInRootsIntoItselfIsRefused(t *testing.T) {
	base := t.TempDir()
	writeIn(t, base+"/src/a.txt", "a")
	writeIn(t, base+"/src/A/b.txt", "b")
	deep := base + "/src/Deep"
	for i := 0; i < 70; i++ {
		deep += "/d"
	}
	writeIn(t, deep+"/leaf.txt", "leaf")
	src, err := os.OpenRoot(base + "/src")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if err := CopyInRootsAs(context.Background(), src, "a.txt", src, "a.txt", "overwrite"); err == nil || !strings.Contains(err.Error(), "itself") {
		t.Errorf("a file onto itself: %v", err)
	}
	if b, _ := os.ReadFile(base + "/src/a.txt"); string(b) != "a" {
		t.Errorf("a.txt holds %q", b)
	}
	if err := CopyInRootsAs(context.Background(), src, "A", src, "A/B", "overwrite"); err == nil || !strings.Contains(err.Error(), "itself") {
		t.Errorf("a folder into itself: %v", err)
	}
	if err := CopyInRootsAs(context.Background(), src, "Deep", src, "Copy", "overwrite"); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(strings.Replace(deep, "/Deep/", "/Copy/", 1) + "/leaf.txt"); err != nil || string(b) != "leaf" {
		t.Errorf("the deep leaf: %q %v", b, err)
	}
}

// The filesystem of the destination is synced once per copied item, once it is copied
// (skipped entries aside); not after a copy that failed.
func TestACopyInRootsSyncsOncePerItem(t *testing.T) {
	base := t.TempDir()
	writeIn(t, base+"/src/Album/a.txt", "a")
	writeIn(t, base+"/src/Album/sub/b.txt", "b")
	writeIn(t, base+"/src/c.txt", "c")
	if err := os.Symlink("missing", base+"/src/Album/none"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(base+"/dst", 0o755); err != nil {
		t.Fatal(err)
	}
	syncs := 0
	previous := SyncFolder
	SyncFolder = func(*os.Root) error { syncs++; return nil }
	t.Cleanup(func() { SyncFolder = previous })
	src, dst := openRoots(t, base)
	if err := CopyInRoots(context.Background(), src, "Album", dst, ".", "overwrite"); !errors.Is(err, ErrLinkBroken) {
		t.Fatalf("copy: %v", err)
	}
	if err := CopyInRoots(context.Background(), src, "c.txt", dst, ".", "overwrite"); err != nil {
		t.Fatal(err)
	}
	if syncs != 2 {
		t.Errorf("%d syncs for two items, want 2", syncs)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := CopyInRoots(ctx, src, "Album", dst, ".", "overwrite"); err == nil {
		t.Fatal("a cancelled copy went through")
	}
	if syncs != 2 {
		t.Errorf("a failed copy synced (%d)", syncs)
	}
	SyncFolder = func(*os.Root) error { return errors.New("the disk failed") }
	if err := CopyInRoots(context.Background(), src, "c.txt", dst, ".", "overwrite"); err == nil {
		t.Error("the sync's error was not the copy's")
	}
}
