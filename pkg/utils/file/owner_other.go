//go:build !linux

package file

import "os"

// lchown and fchown do nothing off Linux: the core runs as root on Linux only.
func lchown(Lchowner, string, int, int) error { return nil }

func fchown(*os.File, int, int) error { return nil }
