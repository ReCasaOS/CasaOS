//go:build linux

package gpustats

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestIntelSource(t *testing.T) {
	dir := t.TempDir()
	if got := intelSource(dir, "0000:01:00.0", true); got != "" {
		t.Fatalf("nothing: %q", got)
	}
	bare := filepath.Join(dir, "i915")
	if err := os.Mkdir(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := intelSource(dir, "0000:01:00.0", true); got != bare {
		t.Fatalf("bare ok: %q", got)
	}
	if got := intelSource(dir, "0000:01:00.0", false); got != "" {
		t.Fatalf("bare not ok: %q", got)
	}
	named := filepath.Join(dir, "i915_0000_01_00.0")
	if err := os.Mkdir(named, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, ok := range []bool{true, false} {
		if got := intelSource(dir, "0000:01:00.0", ok); got != named {
			t.Fatalf("named, bareOK=%v: %q", ok, got)
		}
	}
}

func fakeSource(t *testing.T, withType, withMask bool, events map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "events"), 0o755); err != nil {
		t.Fatal(err)
	}
	if withType {
		putFile(t, dir, "type", "10\n")
	}
	if withMask {
		putFile(t, dir, "cpumask", "2-3\n")
	}
	for n, v := range events {
		putFile(t, dir, "events/"+n, v+"\n")
	}
	return dir
}

func TestIntelEvents(t *testing.T) {
	all := map[string]string{
		"rcs0-busy": "config=0x0", "ccs0-busy": "config=0x4000",
		"vcs0-busy": "config=0x2000", "vcs1-busy": "config=0x2001", "vecs0-busy": "config=0x3000",
		"vcs0-busy-gt1": "config=0x1002000", "bcs0-busy": "config=0x1000",
		"rcs0-busy.unit": "ns", "rcs0-sema": "config=0x1", "actual-frequency": "config=0x100000",
		"zz0-busy": "event=0x02", "rcs1-busy": "event=0x02",
	}
	typ, cpu, ev, err := intelEvents(fakeSource(t, true, true, all))
	if err != nil || typ != 10 || cpu != 2 {
		t.Fatalf("typ %d cpu %d err %v", typ, cpu, err)
	}
	want := map[intelEvent]bool{
		{"3d", 0x0}: true, {"3d", 0x4000}: true,
		{"video", 0x2000}: true, {"video", 0x2001}: true, {"video", 0x3000}: true, {"video", 0x1002000}: true,
	}
	if len(ev) != len(want) {
		t.Fatalf("got %v", ev)
	}
	for _, e := range ev {
		if !want[e] {
			t.Errorf("unexpected %v", e)
		}
	}

	if _, cpu, _, err := intelEvents(fakeSource(t, true, false, all)); err != nil || cpu != 0 {
		t.Errorf("no cpumask: cpu %d err %v", cpu, err)
	}
	if _, _, _, err := intelEvents(fakeSource(t, false, true, all)); err == nil {
		t.Error("no type: want an error")
	}
	if _, _, _, err := intelEvents(fakeSource(t, true, true, map[string]string{"bcs0-busy": "config=0x1000"})); err == nil {
		t.Error("only bcs: want an error")
	}
}

func TestBusyPercent(t *testing.T) {
	cases := []struct {
		prev, cur uint64
		el        time.Duration
		want      *float64
	}{
		{0, 2_500_000_000, 5 * time.Second, ptrTo(50)},
		{10, 5, 5 * time.Second, nil},
		{0, 1, 500 * time.Millisecond, nil},
		{0, 6_000_000_000, 5 * time.Second, ptrTo(100)},
	}
	for i, c := range cases {
		if got := busyPercent(c.prev, c.cur, c.el); !samePtr(got, c.want) {
			t.Errorf("case %d: got %v want %v", i, got, c.want)
		}
	}
}
