package service

import (
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
)

// An entry the disk cannot read (CasaOS#364) is told by its name and hides nothing else.
func TestAFolderWithAnUnreadableEntryIsStillListed(t *testing.T) {
	logger.LogInitConsoleOnly()
	dir := t.TempDir()
	bad := filepath.Join(dir, ".casaos-2105906293")
	for _, p := range []string{bad, filepath.Join(dir, "song.mp3")} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { dirLstat = os.Lstat })
	dirLstat = func(p string) (os.FileInfo, error) {
		if p == bad {
			return nil, &os.PathError{Op: "lstat", Path: p, Err: syscall.EIO}
		}
		return os.Lstat(p)
	}

	entries, unreadable, err := (&systemService{}).GetDirPath(dir)

	if err != nil {
		t.Fatalf("the folder is not listed: %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "song.mp3" || entries[0].Size != 1 {
		t.Errorf("listed %+v, want song.mp3", entries)
	}
	if !slices.Equal(unreadable, []string{".casaos-2105906293"}) {
		t.Errorf("unreadable %v, want the entry that failed", unreadable)
	}
}
