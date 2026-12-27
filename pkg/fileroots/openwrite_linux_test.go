//go:build linux

package fileroots

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// a box for OpenWrite in a temporary folder: base stands for /, base/DATA for /DATA, the
// current user for root; other is a folder beside the box, standing for anywhere else.
func writeBox(t *testing.T) (base, data, other string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data, other = filepath.Join(base, "DATA"), filepath.Join(base, "other")
	for _, dir := range []string{data + "/Media/Films", other + "/disk"} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	parents, owned, trusted := linkParents, rootOwned, TrustedLinks
	t.Cleanup(func() { linkParents, rootOwned, TrustedLinks = parents, owned, trusted })
	linkParents = []string{base, data}
	uid := uint32(os.Getuid())
	rootOwned = func(owner uint32) bool { return owner == uid }
	TrustedLinks = nil
	return base, data, other
}

func link(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

// writeThrough opens dir with OpenWrite and makes a file in it: the file's path on success.
func writeThrough(dir string) error {
	root, err := OpenWrite(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return root.WriteFile("new.txt", []byte("x"), 0o644)
}

func untouched(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() == "new.txt" {
			t.Errorf("a file was made in %s, the link's target", dir)
		}
	}
}

func TestOpenWriteRealPath(t *testing.T) {
	_, data, _ := writeBox(t)
	for _, dir := range []string{data, data + "/Media/Films", data + "/Media/./Films/", data + "/Media/../Media"} {
		if err := writeThrough(dir); err != nil {
			t.Errorf("OpenWrite(%q): %v", dir, err)
		}
	}
	if _, err := os.Stat(data + "/Media/Films/new.txt"); err != nil {
		t.Errorf("the file is not in the folder itself: %v", err)
	}
}

// An undeclared link anywhere in the path, relative or absolute, is refused, and nothing is
// made where it points.
func TestOpenWriteRefusesAnUndeclaredLink(t *testing.T) {
	base, data, other := writeBox(t)
	disk := other + "/disk"
	link(t, disk, base+"/abs")            // directly in "/"
	link(t, "other/disk", base+"/rel")    // relative, directly in "/"
	link(t, disk, data+"/abs")            // directly in /DATA
	link(t, "../other/disk", data+"/rel") // relative, directly in /DATA
	link(t, disk, data+"/Media/abs")      // deeper
	link(t, "../../other/disk", data+"/Media/rel")
	link(t, disk, data+"/Media/Films/last") // the folder itself
	for _, dir := range []string{
		base + "/abs", base + "/rel", base + "/abs/sub/..",
		data + "/abs", data + "/rel",
		data + "/Media/abs", data + "/Media/rel",
		data + "/Media/Films/last",
	} {
		if err := writeThrough(dir); !errors.Is(err, ErrLinkInPath) {
			t.Errorf("OpenWrite(%q) = %v, want ErrLinkInPath", dir, err)
		}
	}
	untouched(t, disk)
}

// A declared link is followed only directly in "/" or /DATA and when root owns it; its target
// is held to the same rule.
func TestOpenWriteDeclaredLinks(t *testing.T) {
	base, data, other := writeBox(t)
	disk := other + "/disk"
	if err := os.MkdirAll(disk+"/AppData/app", 0o755); err != nil {
		t.Fatal(err)
	}
	link(t, disk+"/AppData", data+"/AppData") // absolute, in /DATA
	link(t, "other/disk", base+"/Big")        // relative, in "/"
	link(t, disk, data+"/Media/Deep")         // declared but deeper
	link(t, data+"/Media", disk+"/Back")      // the target holds an undeclared link
	link(t, "../../Back", disk+"/AppData/up") // undeclared, past a declared one
	link(t, "../other/disk", data+"/Up")      // relative, climbing, in /DATA
	link(t, disk+"/Back", data+"/Hop")        // declared, but its target is a link
	TrustedLinks = []string{data + "/AppData", base + "/Big", data + "/Media/Deep", data + "/Hop", data + "/Up"}

	for _, ok := range []string{data + "/AppData", data + "/AppData/app", base + "/Big/AppData", data + "/Up/AppData"} {
		if err := writeThrough(ok); err != nil {
			t.Errorf("OpenWrite(%q): %v, want the declared link followed", ok, err)
		}
	}
	if _, err := os.Stat(disk + "/AppData/app/new.txt"); err != nil {
		t.Errorf("not written at the declared link's target: %v", err)
	}
	for _, refused := range []string{data + "/Media/Deep", data + "/Hop", data + "/AppData/up", base + "/Big/Back"} {
		if err := writeThrough(refused); !errors.Is(err, ErrLinkInPath) {
			t.Errorf("OpenWrite(%q) = %v, want ErrLinkInPath", refused, err)
		}
	}
	untouched(t, disk)
	untouched(t, data+"/Media")

	rootOwned = func(uint32) bool { return false } // the same links, not owned by root
	if err := writeThrough(data + "/AppData/app"); !errors.Is(err, ErrLinkInPath) {
		t.Errorf("a declared link root does not own: %v, want ErrLinkInPath", err)
	}
}

// /DATA itself a declared link: a link in the folder it leads to is not directly in /DATA,
// and is refused even when declared under /DATA.
func TestOpenWriteLinkedData(t *testing.T) {
	base, data, other := writeBox(t)
	disk := other + "/disk"
	if err := os.MkdirAll(disk+"/real", 0o755); err != nil {
		t.Fatal(err)
	}
	moved := base + "/Moved"
	link(t, disk, moved)
	link(t, disk+"/real", disk+"/AppData")
	linkParents = []string{base, moved}
	TrustedLinks = []string{moved, moved + "/AppData"}
	if err := writeThrough(moved); err != nil {
		t.Errorf("a declared /DATA: %v", err)
	}
	if err := writeThrough(moved + "/AppData"); !errors.Is(err, ErrLinkInPath) {
		t.Errorf("a link inside a linked /DATA: %v, want ErrLinkInPath", err)
	}
	untouched(t, disk+"/real")
	_ = data
}

func TestOpenWriteLoopAndMissing(t *testing.T) {
	_, data, _ := writeBox(t)
	link(t, data+"/B", data+"/A")
	link(t, data+"/A", data+"/B")
	link(t, ".", data+"/Self")
	TrustedLinks = []string{data + "/A", data + "/B", data + "/Self"}
	for _, dir := range []string{data + "/A", data + "/A/x"} {
		if err := writeThrough(dir); !errors.Is(err, ErrLinkInPath) {
			t.Errorf("a loop %q: %v, want ErrLinkInPath", dir, err)
		}
	}
	if err := writeThrough(data + "/Self/Self/Media"); err != nil {
		t.Errorf("a declared link to its own folder: %v", err)
	}
	if err := writeThrough(data + "/missing/x"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing folder: %v, want not found", err)
	}
	if _, err := OpenWrite("DATA/Media"); err == nil {
		t.Error("a relative path is opened")
	}
}

func TestRootLinks(t *testing.T) {
	base, data, other := writeBox(t)
	link(t, other, data+"/AppData")
	link(t, other, data+"/Media/Deep") // not directly in /DATA
	link(t, other, data+"/a,b")        // a name the setting cannot hold
	link(t, other, data+"/a\nb")
	link(t, other, data+"/a\rb")
	if got := RootLinks(data); len(got) != 1 || got[0] != data+"/AppData" {
		t.Errorf("RootLinks = %v, want only %s", got, data+"/AppData")
	}
	rootOwned = func(uint32) bool { return false }
	if got := RootLinks(data); len(got) != 0 {
		t.Errorf("links root does not own: %v", got)
	}

	rootOwned = func(uint32) bool { return true }
	moved := base + "/Moved"
	link(t, data, moved) // /DATA itself a link: it alone
	if got := RootLinks(moved); len(got) != 1 || got[0] != moved {
		t.Errorf("RootLinks of a linked /DATA = %v, want %s", got, moved)
	}
	if got := RootLinks(base + "/none"); len(got) != 0 {
		t.Errorf("RootLinks of a missing folder = %v", got)
	}
}
