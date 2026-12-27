package file

import (
	"errors"
	"io"
	"os"
	"strings"
	"testing"
)

// A link is followed to a file of its own folder only, relative or absolute; the file keeps
// its mode, and one with hard links is written in place.
func TestReplaceFileIn(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{"a.txt": "old", "sub/b.txt": "old"} {
		if err := os.MkdirAll(dir+"/sub", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir+"/"+name, []byte(content), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{"rel": "a.txt", "abs": dir + "/a.txt", "chain": "rel", "down": "sub/b.txt", "up": "../a.txt", "far": dir + "/sub/b.txt"} {
		if err := os.Symlink(target, dir+"/"+link); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(dir+"/sub/b.txt", dir+"/sub/hard"); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	for _, name := range []string{"rel", "abs", "chain"} {
		if err := ReplaceFileIn(root, name, strings.NewReader(name), nil); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if b, _ := os.ReadFile(dir + "/a.txt"); string(b) != name {
			t.Errorf("through %s a.txt holds %q", name, b)
		}
		if info, err := os.Lstat(dir + "/" + name); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Errorf("%s is no longer a link (%v)", name, err)
		}
	}
	if info, _ := os.Stat(dir + "/a.txt"); info.Mode().Perm() != 0o640 {
		t.Errorf("a.txt is %v, want its mode kept", info.Mode())
	}
	for _, name := range []string{"down", "up", "far"} {
		if err := ReplaceFileIn(root, name, strings.NewReader("x"), nil); !errors.Is(err, ErrLinkOutOfFolder) {
			t.Errorf("%s: %v, want ErrLinkOutOfFolder", name, err)
		}
	}
	if err := ReplaceFileIn(root, "sub/hard", strings.NewReader("in place"), nil); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dir + "/sub/b.txt"); string(b) != "in place" {
		t.Errorf("the other name holds %q", b)
	}
	if err := ReplaceFileIn(root, "missing", strings.NewReader("x"), nil); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing: %v", err)
	}
}

func TestWriteFileAtomicInAndChunksReaderIn(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := WriteFileAtomicIn(root, "new/a.txt", strings.NewReader("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/new/1", []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/new/elsewhere", []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("elsewhere", dir+"/new/2"); err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(ChunksReaderIn(root, "new", 2))
	if err == nil || strings.Contains(string(b), "secret") {
		t.Errorf("a chunk that is a link was read: %q, %v", b, err)
	}
	entries, _ := os.ReadDir(dir + "/new")
	if len(entries) != 4 {
		t.Errorf("new holds %d entries, want no temporary file left", len(entries))
	}
}
