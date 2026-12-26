//go:build !linux

package widgethistory

import "os"

// CasaOS runs on Linux. Other platforms support isolated store tests.
func ownedFile(info os.FileInfo) bool     { return info != nil }
func safeDirectory(info os.FileInfo) bool { return info != nil }
func storageAvailable(string) bool        { return true }
