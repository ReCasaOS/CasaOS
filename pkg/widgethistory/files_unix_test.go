//go:build linux

package widgethistory

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStoreRefusesWritableParentAndSymlink(t *testing.T) {
	root := t.TempDir()
	stats := filepath.Join(root, "stats")
	if err := os.Mkdir(stats, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stats, 0777); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(filepath.Join(stats, "widget-history")); err == nil {
		t.Fatal("opened below writable parent")
	}
	if err := os.Chmod(stats, 0755); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(stats, "widget-history")
	if err := os.Symlink(root, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir); err == nil {
		t.Fatal("opened symlink directory")
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(root, "victim")
	if err := os.WriteFile(victim, []byte("unchanged"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(dir, "history.sqlite")); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir); err == nil {
		t.Fatal("opened symlink database")
	}
	got, err := os.ReadFile(victim)
	if err != nil || string(got) != "unchanged" {
		t.Fatalf("victim changed: %q, %v", got, err)
	}
}
