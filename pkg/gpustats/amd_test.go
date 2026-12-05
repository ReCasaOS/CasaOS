//go:build linux

package gpustats

import (
	"os"
	"path/filepath"
	"testing"
)

func put(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// amdTree builds <root>/0000:03:00.0 with the full set of files.
func amdTree(t *testing.T, driver, status string) (string, *Card) {
	root := t.TempDir()
	d := filepath.Join(root, "0000:03:00.0")
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	if driver != "" {
		if err := os.Symlink("../../../bus/pci/drivers/"+driver, filepath.Join(d, "driver")); err != nil {
			t.Fatal(err)
		}
	}
	if status != "" {
		put(t, d, "power/runtime_status", status+"\n")
	}
	put(t, d, "gpu_busy_percent", "37\n")
	put(t, d, "mem_info_vram_used", "1073741824\n")
	put(t, d, "mem_info_vram_total", "8589934592\n")
	put(t, d, "hwmon/hwmon3/temp1_input", "54000\n")
	return root, &Card{Address: "0000:03:00.0", Vendor: "amd"}
}

func TestReadAMDFull(t *testing.T) {
	root, c := amdTree(t, "amdgpu", "active")
	readAMD(root, c)
	if c.State != "ok" || !eq(c.Load, f(37)) || !eq(c.MemoryUsed, f(1073741824)) ||
		!eq(c.MemoryTotal, f(8589934592)) || !eq(c.Temperature, f(54)) || c.Power != nil {
		t.Fatalf("got %+v", c)
	}
}

func TestReadAMDAsleepOpensNothing(t *testing.T) {
	root, c := amdTree(t, "amdgpu", "suspended")
	d := filepath.Join(root, c.Address)
	// a directory: any read of it fails, so a state of asleep with no figures proves nothing else was needed
	os.Remove(filepath.Join(d, "gpu_busy_percent"))
	if err := os.Mkdir(filepath.Join(d, "gpu_busy_percent"), 0o755); err != nil {
		t.Fatal(err)
	}
	readAMD(root, c)
	if c.State != "asleep" || c.Load != nil || c.MemoryUsed != nil || c.MemoryTotal != nil || c.Temperature != nil {
		t.Fatalf("got %+v", c)
	}
}

func TestReadAMDStatusReadAsActive(t *testing.T) {
	for _, st := range []string{"unsupported", ""} {
		root, c := amdTree(t, "amdgpu", st)
		readAMD(root, c)
		if c.State != "ok" || !eq(c.Load, f(37)) {
			t.Errorf("status %q: got %+v", st, c)
		}
	}
}

func TestReadAMDWrongDriver(t *testing.T) {
	for _, drv := range []string{"radeon", ""} {
		root, c := amdTree(t, drv, "active")
		readAMD(root, c)
		if c.State != "unreadable" || c.Load != nil {
			t.Errorf("driver %q: got %+v", drv, c)
		}
	}
}

func TestReadAMDMissingAndGarbage(t *testing.T) {
	root, c := amdTree(t, "amdgpu", "active")
	os.Remove(filepath.Join(root, c.Address, "gpu_busy_percent"))
	readAMD(root, c)
	if c.State != "unreadable" {
		t.Errorf("no load: got %+v", c)
	}

	root, c = amdTree(t, "amdgpu", "active")
	d := filepath.Join(root, c.Address)
	os.RemoveAll(filepath.Join(d, "hwmon"))
	os.Remove(filepath.Join(d, "mem_info_vram_total"))
	put(t, d, "mem_info_vram_used", "garbage\n")
	put(t, d, "hwmon/hwmon0/temp1_input", "31123\n")
	readAMD(root, c)
	if c.State != "ok" || !eq(c.Temperature, f(31.123)) || c.MemoryTotal != nil || c.MemoryUsed != nil || !eq(c.Load, f(37)) {
		t.Errorf("optional files: got %+v", c)
	}
}
