//go:build !linux

package gpustats

import "errors"

func openPerf(uint32, uint64, int) (Counter, error) { return nil, errors.ErrUnsupported }
