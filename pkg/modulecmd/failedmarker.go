package modulecmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// FailedMarkerDir holds one file per module whose last job failed, for the anonymous statistics:
// the core sends it as module_failed and deletes it (pkg/telemetry).
const FailedMarkerDir = "/var/lib/casaos/module-failed"

// WriteFailedMarker writes dir/<name> (0600, dir 0700): kind, from, to, step and undo as key=value
// lines, replacing the marker of an earlier failure of that module.
func WriteFailedMarker(dir, name, kind, from, to, step, undo string) error {
	if !nameRe.MatchString(name) {
		return fmt.Errorf("%q is not the name of a module", name)
	}
	values := []string{kind, from, to, step, undo}
	for _, v := range values {
		if strings.ContainsAny(v, "\r\n") {
			return fmt.Errorf("%q is not one line", v)
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(dir, name)
	content := fmt.Sprintf("kind=%s\nfrom=%s\nto=%s\nstep=%s\nundo=%s\n", kind, from, to, step, undo)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}
