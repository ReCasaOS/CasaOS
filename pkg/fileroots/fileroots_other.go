//go:build !linux

// SPDX-License-Identifier: Apache-2.0
//
// Derived from EdmundFu-233/ReCasaOS pkg/filesecurity (managed roots),
// Copyright 2026 EdmundFu-233, Apache License 2.0. Changed: reduced to the
// path check (no descriptor-relative operations), roots opened per check.

package fileroots

import (
	"os"
	"path/filepath"
)

// Open: confinement needs openat2; no roots stays unconfined.
func Open(paths []string) (*Roots, error) {
	if len(paths) > 0 {
		return nil, ErrUnsupported
	}
	return &Roots{}, nil
}

// Unavailable: every root (none can be checked here).
func (r *Roots) Unavailable() map[string]error {
	problems := map[string]error{}
	for _, root := range r.Paths() {
		problems[root] = ErrUnsupported
	}
	return problems
}

func (r *Roots) Check(path string) (string, error) {
	if !r.Confined() {
		return path, nil
	}
	if r.refused != nil {
		return "", r.refused
	}
	return "", ErrUnsupported
}

// OpenFolder: confinement needs openat2.
func OpenFolder(string) (*os.Root, error) { return nil, ErrUnsupported }

// OpenWrite: os.OpenRoot, links followed (development only).
func OpenWrite(dir string) (*os.Root, error) { return os.OpenRoot(dir) }

// RootLinks: none here.
func RootLinks(string) []string { return nil }

// RenameBetween: os.Rename by the roots' names (development only).
func RenameBetween(from *os.Root, fromName string, to *os.Root, toName string) error {
	return os.Rename(filepath.Join(from.Name(), fromName), filepath.Join(to.Name(), toName))
}

// Held: the root's name (development only).
func Held(root *os.Root) (string, error) { return root.Name(), nil }
