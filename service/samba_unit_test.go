package service

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSambaUnitName(t *testing.T) {
	saved := sambaUnitDirs
	defer func() { sambaUnitDirs = saved }()

	for _, c := range []struct {
		files []string
		want  string
	}{
		{[]string{"smbd.service"}, "smbd"},
		{[]string{"smb.service"}, "smb"},
		{[]string{"smbd.service", "smb.service"}, "smbd"},
		{nil, "smbd"},
	} {
		dir := t.TempDir()
		for _, f := range c.files {
			if err := os.WriteFile(filepath.Join(dir, f), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		sambaUnitDirs = []string{filepath.Join(dir, "missing"), dir}
		if got := SambaUnitName(); got != c.want {
			t.Errorf("files %v: got %q, want %q", c.files, got, c.want)
		}
	}
}
