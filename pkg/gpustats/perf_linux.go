//go:build linux

package gpustats

import (
	"encoding/binary"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

type perfCounter struct{ f *os.File }

// openPerf opens a system-wide counter (pid -1) on one cpu.
func openPerf(typ uint32, config uint64, cpu int) (Counter, error) {
	attr := &unix.PerfEventAttr{Type: typ, Size: uint32(unsafe.Sizeof(unix.PerfEventAttr{})), Config: config}
	fd, err := unix.PerfEventOpen(attr, -1, cpu, -1, unix.PERF_FLAG_FD_CLOEXEC)
	if err != nil {
		return nil, err
	}
	return &perfCounter{os.NewFile(uintptr(fd), "perf")}, nil
}

func (c *perfCounter) Read() (uint64, error) {
	var b [8]byte
	if n, err := c.f.Read(b[:]); err != nil || n != len(b) {
		return 0, fmt.Errorf("perf counter read: %d bytes, %v", n, err)
	}
	return binary.NativeEndian.Uint64(b[:]), nil
}

func (c *perfCounter) Close() error { return c.f.Close() }
