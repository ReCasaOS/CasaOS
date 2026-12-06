//go:build linux

package gpustats

import (
	"errors"
	"testing"

	"golang.org/x/sys/unix"
)

func TestOpenPerfRejectsUnknownType(t *testing.T) {
	c, err := openPerf(0xFFFFFFF0, 0, 0)
	if err == nil || c != nil {
		t.Fatalf("got %v, %v", c, err)
	}
}

func TestOpenPerfReadsASoftwareCounter(t *testing.T) {
	c, err := openPerf(unix.PERF_TYPE_SOFTWARE, unix.PERF_COUNT_SW_CPU_CLOCK, 0)
	if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
		t.Skipf("perf refused here: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	first, err := c.Read()
	if err != nil {
		t.Fatal(err)
	}
	x := 0
	for i := 0; i < 50_000_000; i++ {
		x += i
	}
	_ = x
	second, err := c.Read()
	if err != nil || second <= first {
		t.Fatalf("first %d second %d err %v", first, second, err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Read(); err == nil {
		t.Fatal("a closed counter must not read")
	}
}
