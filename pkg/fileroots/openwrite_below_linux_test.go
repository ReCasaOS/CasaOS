//go:build linux

package fileroots

import (
	"errors"
	"os"
	"testing"
)

func TestOpenWriteBelow(t *testing.T) {
	_, data, other := writeBox(t)
	root, dir, err := OpenWriteBelow(data + "/Media/New/Deeper")
	if err != nil || dir != data+"/Media" {
		t.Fatalf("OpenWriteBelow = %q, %v, want %s", dir, err, data+"/Media")
	}
	if got := Rel(dir, data+"/Media/New/Deeper"); got != "New/Deeper" {
		t.Errorf("Rel = %q", got)
	}
	root.Close()
	link(t, other+"/disk", data+"/Media/Up")
	for _, p := range []string{data + "/Media/Up", data + "/Media/Up/New"} {
		if _, _, err := OpenWriteBelow(p); !errors.Is(err, ErrLinkInPath) {
			t.Errorf("OpenWriteBelow(%s) = %v, want ErrLinkInPath", p, err)
		}
	}
	link(t, data+"/missing", data+"/Media/Dangling") // a link to nothing is not a folder that is missing
	if _, _, err := OpenWriteBelow(data + "/Media/Dangling/New"); !errors.Is(err, ErrLinkInPath) {
		t.Errorf("through a link to nothing: %v, want ErrLinkInPath", err)
	}
}

func TestRenameBetween(t *testing.T) {
	_, data, _ := writeBox(t)
	if err := os.WriteFile(data+"/a.txt", []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	from, err := OpenWrite(data)
	if err != nil {
		t.Fatal(err)
	}
	defer from.Close()
	to, err := OpenWrite(data + "/Media/Films")
	if err != nil {
		t.Fatal(err)
	}
	defer to.Close()
	if err := RenameBetween(from, "a.txt", to, "b.txt"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(data + "/Media/Films/b.txt"); string(b) != "a" {
		t.Errorf("b.txt holds %q", b)
	}
	if err := RenameBetween(to, "b.txt", from, "Media/c.txt"); err == nil {
		t.Error("a name with a folder in it was taken")
	}
}
