//go:build linux

package gpustats

import "testing"

func TestOpenPerfRejectsUnknownType(t *testing.T) {
	c, err := openPerf(0xFFFFFFF0, 0, 0)
	if err == nil || c != nil {
		t.Fatalf("got %v, %v", c, err)
	}
}
