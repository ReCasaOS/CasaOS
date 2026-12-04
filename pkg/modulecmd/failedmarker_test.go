package modulecmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteFailedMarker(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "var", "lib", "casaos", "module-failed")
	if err := WriteFailedMarker(dir, "mcp", "install", "none", "v0.4.0", "verify", "rolled_back"); err != nil {
		t.Fatal(err)
	}
	if err := WriteFailedMarker(dir, "mcp", "update", "v0.4.0", "v0.5.0", "rollback_units", "rolled_back"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "mcp")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := "kind=update\nfrom=v0.4.0\nto=v0.5.0\nstep=rollback_units\nundo=rolled_back\n"; string(data) != want {
		t.Fatalf("the marker is %q, want %q", data, want)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("the marker's mode is %v, want 0600", info.Mode().Perm())
	}
	if err := WriteFailedMarker(dir, "../x", "update", "", "", "", ""); err == nil {
		t.Error("a name out of rule was written")
	}
	if err := WriteFailedMarker(dir, "mcp", "update\nundo=none", "", "", "", ""); err == nil {
		t.Error("a value with a new line was written")
	}
}

// failedMarker is the marker of the test module, nil when there is none.
func (f *fixture) failedMarker() map[string]string {
	data, err := os.ReadFile(f.path(FailedMarkerDir + "/" + testName))
	if err != nil {
		return nil
	}
	values := map[string]string{}
	for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
		key, value, _ := strings.Cut(line, "=")
		values[key] = value
	}
	return values
}

// checkFailedMarker: a run that failed leaves the marker the statistics send, with its kind, its
// step and its undo; any other run leaves none.
func checkFailedMarker(t *testing.T, f *fixture, kind, step, undo string, remove bool) {
	t.Helper()
	marker := f.failedMarker()
	if kind != "failed" {
		if marker != nil {
			t.Errorf("a run that did not fail left the marker %v", marker)
		}
		return
	}
	if marker == nil {
		t.Fatal("a run that failed left no marker")
	}
	if step == "-" {
		step = ""
	}
	if undo == "-" {
		undo = "none"
	}
	if marker["step"] != step || marker["undo"] != undo {
		t.Errorf("the marker says step %q undo %q, the result %q %q", marker["step"], marker["undo"], step, undo)
	}
	switch {
	case remove && (marker["kind"] != "remove" || marker["to"] != "none"):
		t.Errorf("a remove left %v", marker)
	case !remove && marker["kind"] == "install" && (marker["from"] != "none" || marker["to"] != testTag):
		t.Errorf("an install left %v", marker)
	case !remove && marker["kind"] == "update" && !strings.HasPrefix(step, "recover_") && (marker["from"] != testTag || marker["to"] != newTag):
		t.Errorf("an update left %v", marker)
	case !remove && marker["kind"] != "install" && marker["kind"] != "update":
		t.Errorf("the marker's kind is %q", marker["kind"])
	}
}
