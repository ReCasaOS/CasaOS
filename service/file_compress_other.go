//go:build !linux

package service

import "os"

func renameNoReplace(*os.File, string, string) error { return errLinuxOnly }
