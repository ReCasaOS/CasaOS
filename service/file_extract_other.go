//go:build !linux

package service

import (
	"errors"
	"os"
)

var errLinuxOnly = errors.New("archives are extracted on Linux only")

func diskRoom(*os.File) (uint64, uint64, error) { return 0, 0, errLinuxOnly }

func ownerOf(*os.Root, string) (int, int, error) { return 0, 0, errLinuxOnly }
