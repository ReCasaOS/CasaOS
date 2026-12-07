package telemetry

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"regexp"
	"strings"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"go.uber.org/zap"
)

// updateFailedFile is left by the installer when a run fails: the release it was installing, the
// one before, the step it stopped at and what was put back. The last failure wins.
const updateFailedFile = "/var/lib/casaos/update-failed"

// markerMax is the most of a marker that is read: a few short lines.
const markerMax = 4096

var (
	releaseTag = regexp.MustCompile(`^v\d+\.\d+\.\d+$`)
	stageWord  = regexp.MustCompile(`^[a-z0-9_]{1,24}$`)
	// causeWord is a cause the installer names (README, "The two events of a failure"):
	// its shape only, like a stage, so that a newer installer's word passes
	causeWord = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)
)

// readMarker reads a marker's key=value lines, the first of a key winning; ok is false when name
// is not a regular file. A marker that cannot be read is an empty one.
func readMarker(name string) (values map[string]string, ok bool) {
	info, err := os.Lstat(name)
	if err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	values = map[string]string{}
	file, err := os.Open(name)
	if err != nil {
		return values, true
	}
	defer file.Close()
	data, _ := io.ReadAll(io.LimitReader(file, markerMax))
	for _, line := range strings.Split(string(data), "\n") {
		key, value, found := strings.Cut(strings.TrimRight(line, "\r"), "=")
		if _, seen := values[key]; found && !seen {
			values[key] = strings.TrimSpace(value)
		}
	}
	return values, true
}

// oneOf is value when it is one of words, else "unknown".
func oneOf(value string, words ...string) string {
	for _, word := range words {
		if value == word {
			return value
		}
	}
	return unknown
}

// matching is value when rule matches it, else "unknown".
func matching(rule *regexp.Regexp, value string) string {
	if rule.MatchString(value) {
		return value
	}
	return unknown
}

// updateFailedProperties is what update_failed adds to the common properties, each value checked;
// cause only when the marker has one (the installer names a cause where it can tell).
func updateFailedProperties(marker map[string]string) map[string]any {
	previous := marker["previous"]
	if previous != "new" && previous != "upstream" {
		previous = matching(releaseTag, previous)
	}
	properties := map[string]any{
		"target_distribution":   matching(releaseTag, marker["target"]),
		"previous_distribution": previous,
		"stage":                 matching(stageWord, marker["stage"]),
		"undo":                  oneOf(marker["undo"], "none", "put_back", "partly", "nothing_back"),
	}
	if cause, ok := marker["cause"]; ok {
		properties["cause"] = matching(causeWord, cause)
	}
	return properties
}

// sendUpdateFailed sends update-failed, and deletes it once sent. Something there that is not a
// file is deleted unsent.
func (t *Telemetry) sendUpdateFailed(ctx context.Context, id string, properties map[string]any) {
	name := t.path(updateFailedFile)
	marker, ok := readMarker(name)
	if !ok {
		removeMarker(name)
		return
	}
	event := maps.Clone(properties)
	maps.Copy(event, updateFailedProperties(marker))
	if err := t.send(ctx, "update_failed", id, event); err != nil {
		logger.Info("telemetry: send failed", zap.String("event", "update_failed"), zap.Error(err))
		return
	}
	removeMarker(name)
}

// removeMarker deletes a marker; one that is not there is no error.
func removeMarker(name string) {
	if err := os.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		logger.Info("telemetry: cannot delete a marker", zap.String("path", name), zap.Error(err))
	}
}

// failuresPending reports whether a failure marker is waiting.
func (t *Telemetry) failuresPending() bool {
	_, err := os.Lstat(t.path(updateFailedFile))
	return err == nil || t.moduleFailuresPending()
}

// dropFailures deletes the failure markers unsent: the statistics are off.
func (t *Telemetry) dropFailures() {
	removeMarker(t.path(updateFailedFile))
	t.dropModuleFailures()
}
