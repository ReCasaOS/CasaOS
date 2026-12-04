package telemetry

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"regexp"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"go.uber.org/zap"
)

// moduleFailedDir holds a file per module whose last job failed (modulecmd.FailedMarkerDir).
const moduleFailedDir = "/var/lib/casaos/module-failed"

// moduleFailedPerPass is the most module_failed events one check sends.
const moduleFailedPerPass = 20

// moduleStep is the shape of a module job's step (modulecmd's stepWordRe).
var moduleStep = regexp.MustCompile(`^[a-z][a-z_]{0,31}$`)

// moduleFailedProperties is what module_failed adds to the common properties, each value checked.
func moduleFailedProperties(name string, marker map[string]string) map[string]any {
	version := func(value string) string {
		if value == "none" {
			return value
		}
		return matching(moduleVersion, value)
	}
	undo := marker["undo"]
	if undo == "" {
		undo = "none"
	}
	return map[string]any{
		"module":       name,
		"kind":         oneOf(marker["kind"], "install", "update", "remove"),
		"from_version": version(marker["from"]),
		"to_version":   version(marker["to"]),
		"step":         matching(moduleStep, marker["step"]),
		"undo":         oneOf(undo, "none", "rolled_back", "rollback_incomplete", "rolled_back_with_left"),
	}
}

// sendModulesFailed sends the module-failed markers, by name, at most moduleFailedPerPass of them,
// and deletes each once sent. A name out of rule, something that is not a file, or a module no
// catalogue lists is deleted unsent; while the list or every catalogue cannot be read, the others wait.
func (t *Telemetry) sendModulesFailed(ctx context.Context, id string, properties map[string]any) {
	dir := t.path(moduleFailedDir)
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return
	}
	var list *Modules
	if t.ListModules != nil {
		if modules, err := t.ListModules(); err == nil && modules.Known != nil {
			list = &modules
		}
	}
	sent := 0
	for _, entry := range entries {
		name := entry.Name()
		path := filepath.Join(dir, name)
		if !moduleName.MatchString(name) {
			removeMarker(path)
			continue
		}
		marker, ok := readMarker(path)
		switch {
		case !ok:
			removeMarker(path)
			continue
		case list == nil || sent >= moduleFailedPerPass:
			continue
		case !list.Known[name]:
			removeMarker(path)
			continue
		}
		event := maps.Clone(properties)
		maps.Copy(event, moduleFailedProperties(name, marker))
		sent++
		if err := t.send(ctx, "module_failed", id, event); err != nil {
			logger.Info("telemetry: send failed", zap.String("event", "module_failed"), zap.Error(err))
			return
		}
		removeMarker(path)
	}
}

// moduleFailuresPending reports whether module-failed holds anything.
func (t *Telemetry) moduleFailuresPending() bool {
	entries, err := os.ReadDir(t.path(moduleFailedDir))
	return err == nil && len(entries) > 0
}

// dropModuleFailures deletes what module-failed holds, unsent.
func (t *Telemetry) dropModuleFailures() {
	dir := t.path(moduleFailedDir)
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		removeMarker(filepath.Join(dir, entry.Name()))
	}
}
