//go:build !linux

package file

// lchown does nothing off Linux: the core runs as root on Linux only.
func lchown(Lchowner, string, int, int) error { return nil }
