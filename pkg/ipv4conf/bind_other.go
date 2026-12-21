//go:build !linux

package ipv4conf

import (
	"errors"
	"syscall"
)

// bindToDevice is Linux only: elsewhere the probe does not run.
func bindToDevice(string) func(network, address string, c syscall.RawConn) error {
	return func(string, string, syscall.RawConn) error { return errors.New("not on Linux") }
}
