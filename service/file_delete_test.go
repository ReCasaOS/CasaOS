package service

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// A delete for good stops between two entries once cancelled, and never follows a link (CasaOS#335).
func TestRemoveTreeStopsWhenCancelledAndRemovesLinksNotTargets(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(dir, "outside")
	tree := filepath.Join(dir, "tree")
	for _, p := range []string{outside + "/keep.txt", tree + "/a/b/c.txt", tree + "/d.txt"} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(tree, "a", "link")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := removeTree(cancelled, root, "tree"); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled delete: %v, want context.Canceled", err)
	}
	if _, err := os.Stat(tree + "/d.txt"); err != nil {
		t.Errorf("a cancelled delete removed d.txt: %v", err)
	}

	if err := removeTree(context.Background(), root, "tree"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(tree); !os.IsNotExist(err) {
		t.Errorf("tree is still there: %v", err)
	}
	if _, err := os.Stat(outside + "/keep.txt"); err != nil {
		t.Errorf("the link's target lost keep.txt: %v", err)
	}
}

// An empty folder that cannot be read is still removed; a path that is not absolute never is.
func TestAnEmptyFolderIsDeletedAndARelativePathNever(t *testing.T) {
	dir := t.TempDir()
	locked := filepath.Join(dir, "locked")
	if err := os.Mkdir(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := removeTree(context.Background(), root, "locked"); err != nil {
		t.Errorf("an empty folder it cannot read: %v", err)
	}
	if _, err := os.Lstat(locked); !os.IsNotExist(err) {
		t.Errorf("locked is still there: %v", err)
	}
	for _, p := range []string{"", ".", "Kids", "/"} {
		if err := deleteOne(context.Background(), nil, p); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("deleteOne(%q) = %v, want refused", p, err)
		}
	}
}

// A child that vanishes while its folder is deleted is not an error, and its siblings still go.
func TestAVanishedChildDoesNotStopTheDelete(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{"tree/a.txt", "tree/b/c.txt", "tree/d.txt"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, p), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	sub, err := root.OpenRoot("tree")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if err := removeEntry(context.Background(), sub, "gone.txt"); err != nil {
		t.Errorf("a child already gone: %v", err)
	}
	if err := removeTree(context.Background(), root, "tree/b"); err != nil {
		t.Fatal(err)
	}
	if err := removeTree(context.Background(), root, "tree"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "tree")); !os.IsNotExist(err) {
		t.Errorf("tree is still there: %v", err)
	}
}
