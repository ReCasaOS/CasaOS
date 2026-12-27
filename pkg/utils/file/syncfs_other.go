//go:build !linux

package file

import "os"

// SyncFolder is a no-op here (development only).
var SyncFolder = func(*os.Root) error { return nil }
