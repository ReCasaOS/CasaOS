//go:build !linux

package apiwidgets

import "os"

func historyOwned(info os.FileInfo) bool { return true }
