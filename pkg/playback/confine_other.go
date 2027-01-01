//go:build !linux

package playback

import "os/exec"

// The core runs on Linux; elsewhere the package only has to compile, for its tests.
func confine(*exec.Cmd, bool) error { return nil }

func limit(int) error { return nil }
