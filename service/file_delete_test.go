package service

import (
	"context"
	"errors"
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
