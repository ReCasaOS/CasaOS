package file

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// copyPath copies src into the folder dst under its own name, through the two folders, as the
// owner's task does.
func copyPath(ctx context.Context, src, dst, style string) error {
	from, err := os.OpenRoot(filepath.Dir(src))
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer to.Close()
	return CopyInRoots(ctx, from, filepath.Base(src), to, ".", style)
}

// backupsWithABrokenLink makes backups/01..12, each with a file; 02 also holds a link to
// nothing, as a backup tool leaves (a "latest" link to a path that is gone).
func backupsWithABrokenLink(t *testing.T) (root string, sets []string) {
	t.Helper()
	root = filepath.ToSlash(t.TempDir()) // the copy joins names with "/"
	for i := 1; i <= 12; i++ {
		set := fmt.Sprintf("%s/backups/%02d", root, i)
		if err := os.MkdirAll(set, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(set+"/data.bin", []byte(fmt.Sprint(i)), 0o644); err != nil {
			t.Fatal(err)
		}
		sets = append(sets, set)
	}
	if err := os.Symlink("gone", sets[1]+"/latest"); err != nil {
		t.Skipf("no symlink here: %v", err)
	}
	if err := os.Mkdir(root+"/to", 0o755); err != nil {
		t.Fatal(err)
	}
	return root, sets
}

func checkCopiedSets(t *testing.T, dir string) {
	t.Helper()
	for i := 1; i <= 12; i++ {
		got, err := os.ReadFile(fmt.Sprintf("%s/%02d/data.bin", dir, i))
		if err != nil || string(got) != fmt.Sprint(i) {
			t.Errorf("set %02d not copied: %q, %v", i, got, err)
		}
	}
}

// CasaOS#353: a link to nothing in one sub-folder stopped the copy there, and was told as
// "not found". It is left out and said at the end, naming it; the rest is copied.
func TestACopyGoesPastALinkToNothing(t *testing.T) {
	root, _ := backupsWithABrokenLink(t)

	err := copyPath(context.Background(), root+"/backups", root+"/to", "overwrite")

	if !errors.Is(err, ErrLinkBroken) || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("copy = %v, want ErrLinkBroken and not a missing file", err)
	}
	if want := "backups/02/latest"; err.Error() != want+": "+ErrLinkBroken.Error() {
		t.Errorf("the error %q does not name %s", err, want)
	}
	checkCopiedSets(t, root+"/to/backups")
}

// The same 12 sub-folders selected one by one, as the task copies them: each one its own copy.
func TestACopyOfEachSetGoesPastALinkToNothing(t *testing.T) {
	root, sets := backupsWithABrokenLink(t)

	for i, set := range sets {
		err := copyPath(context.Background(), set, root+"/to", "overwrite")
		if i == 1 && !errors.Is(err, ErrLinkBroken) {
			t.Errorf("set 02: %v, want ErrLinkBroken", err)
		} else if i != 1 && err != nil {
			t.Errorf("set %02d: %v", i+1, err)
		}
	}
	checkCopiedSets(t, root+"/to")
}

// "skip" leaves what is already at the destination: a link to nothing there was never to be
// copied, and is not an error.
func TestCopyFileSkipsALinkToNothingAlreadyAtTheDestination(t *testing.T) {
	root, sets := backupsWithABrokenLink(t)
	if err := os.WriteFile(root+"/to/latest", []byte("kept"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := copyPath(context.Background(), sets[1]+"/latest", root+"/to", "skip"); err != nil {
		t.Errorf("copy = %v, want nil", err)
	}
	if err := copyPath(context.Background(), sets[1]+"/latest", root+"/to", "overwrite"); !errors.Is(err, ErrLinkBroken) {
		t.Errorf("copy overwrite = %v, want ErrLinkBroken", err)
	}
}
