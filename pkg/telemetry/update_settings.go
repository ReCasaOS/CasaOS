package telemetry

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"strings"
)

const (
	// updateChannelFile is service.UpdateChannelPath: "prerelease", or the release channel.
	updateChannelFile = "/var/lib/casaos/update-channel"
	// autoUpdateFile is autoupdate.StateFile, read here for its switch alone.
	autoUpdateFile = "/var/lib/casaos/autoupdate.json"
)

// updateChannel is the channel the update button follows, read as service.UpdateChannel reads it.
func (t *Telemetry) updateChannel() string {
	data, err := os.ReadFile(t.path(updateChannelFile))
	if err == nil && strings.TrimSpace(string(data)) == "prerelease" {
		return "prerelease"
	}
	return "release"
}

// autoUpdate is the night update's switch: false when the file is absent (its default), "unknown"
// when it cannot be read.
func (t *Telemetry) autoUpdate() any {
	data, err := os.ReadFile(t.path(autoUpdateFile))
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	var state struct {
		Enabled bool `json:"enabled"`
	}
	if err != nil || json.Unmarshal(data, &state) != nil {
		return unknown
	}
	return state.Enabled
}
