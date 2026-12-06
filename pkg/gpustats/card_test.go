//go:build linux

package gpustats

import (
	"os"
	"path/filepath"
	"testing"
)

func mkPCIDev(t *testing.T, dir, addr, class, vendor, device, driver string) {
	t.Helper()
	d := filepath.Join(dir, addr)
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	for n, v := range map[string]string{"class": class, "vendor": vendor, "device": device} {
		if err := os.WriteFile(filepath.Join(d, n), []byte(v+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if driver != "" {
		if err := os.Symlink("../../../bus/pci/drivers/"+driver, filepath.Join(d, "driver")); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPciCards(t *testing.T) {
	dir := t.TempDir()
	mkPCIDev(t, dir, "0000:09:00.0", "0x038000", "0x1002", "0x73bf", "amdgpu")
	mkPCIDev(t, dir, "0000:08:00.0", "0x030000", "0x10de", "0x2206", "nvidia")
	mkPCIDev(t, dir, "0000:00:02.0", "0x030000", "0x8086", "0x9a49", "i915")
	mkPCIDev(t, dir, "0000:03:00.0", "0x020000", "0x10de", "0x1234", "")
	mkPCIDev(t, dir, "0000:0a:00.0", "0x030000", "0x10de", "0x2207", "vfio-pci")
	mkPCIDev(t, dir, "0000:0b:00.0", "0x030000", "0x1002", "0x1111", "amdgpu")
	reserved := filepath.Join(dir, "reserved.txt")
	if err := os.WriteFile(reserved, []byte("\n  0000:0b:00.0  \n\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	nameOf := func(v, d string) string {
		if d == "0x2206" {
			return "RTX 3080"
		}
		return ""
	}
	got := pciCards(dir, reserved, nameOf)
	want := []Card{
		{Address: "0000:00:02.0", Vendor: "intel", Name: "Intel GPU"},
		{Address: "0000:08:00.0", Vendor: "nvidia", Name: "RTX 3080"},
		{Address: "0000:09:00.0", Vendor: "amd", Name: "AMD GPU"},
		{Address: "0000:0a:00.0", Vendor: "nvidia", Name: "NVIDIA GPU", State: "reserved"},
		{Address: "0000:0b:00.0", Vendor: "amd", Name: "AMD GPU", State: "reserved"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("card %d: got %+v want %+v", i, got[i], want[i])
		}
	}
}

func TestPciCardsNoReservedFile(t *testing.T) {
	dir := t.TempDir()
	mkPCIDev(t, dir, "0000:08:00.0", "0x030000", "0x10de", "0x2206", "nvidia")
	got := pciCards(dir, filepath.Join(dir, "absent"), func(string, string) string { return "" })
	if len(got) != 1 || got[0].State != "" {
		t.Fatalf("got %+v", got)
	}
}

func TestPciCardsSkipsVirtualFunctions(t *testing.T) {
	dir := t.TempDir()
	mkPCIDev(t, dir, "0000:00:02.0", "0x030000", "0x8086", "0x9a49", "i915")
	mkPCIDev(t, dir, "0000:00:02.1", "0x030000", "0x8086", "0x9a49", "i915")
	mkPCIDev(t, dir, "0000:08:00.0", "0x030000", "0x10de", "0x2206", "nvidia")
	mkPCIDev(t, dir, "0000:08:00.1", "0x030000", "0x10de", "0x2206", "nvidia")
	for _, a := range []string{"0000:00:02.1", "0000:08:00.1"} {
		if err := os.Symlink("../"+a[:len(a)-1]+"0", filepath.Join(dir, a, "physfn")); err != nil {
			t.Fatal(err)
		}
	}
	got := pciCards(dir, filepath.Join(dir, "absent"), func(string, string) string { return "" })
	if len(got) != 2 || got[0].Address != "0000:00:02.0" || got[1].Address != "0000:08:00.0" {
		t.Fatalf("got %+v", got)
	}
}
