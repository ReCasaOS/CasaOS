//go:build !linux

package service

import "os"

func renameNoReplace(*os.Root, *os.File, string, string, string) error { return errLinuxOnly }
