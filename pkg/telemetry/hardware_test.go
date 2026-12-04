package telemetry

import (
	"os"
	"strings"
	"testing"
)

func TestCpuModel(t *testing.T) {
	cases := []struct {
		name, cpuinfo, compatible, want string
	}{
		{"x86", "processor\t: 0\nvendor_id\t: GenuineIntel\nmodel name\t: Intel(R)  Core(TM)   i5-8500T CPU @ 2.10GHz\n", "", "Intel(R) Core(TM) i5-8500T CPU @ 2.10GHz"},
		{"arm takes the SoC", "processor\t: 0\nmodel name\t: ARMv7 Processor rev 3 (v7l)\n", "raspberrypi,5-model-b\x00brcm,bcm2712\x00", "brcm,bcm2712"},
		{"neither", "processor\t: 0\nBogoMIPS\t: 108.00\n", "", "unknown"},
		{"cut at 64", "model name\t: " + strings.Repeat("x", 100) + "\n", "", strings.Repeat("x", 64)},
		{"not printable", "model name\t: Intel\x01N100\n", "", "unknown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, "/proc/cpuinfo", tc.cpuinfo)
			if tc.compatible != "" {
				write(t, root, "/proc/device-tree/compatible", tc.compatible)
			}
			if got := New(root).cpuModel(); got != tc.want {
				t.Fatalf("cpuModel() = %q, want %q", got, tc.want)
			}
		})
	}
}

// pciDevice writes a PCI device's class, vendor and device under root.
func pciDevice(t *testing.T, root, address, class, vendor, device string) {
	t.Helper()
	dir := "/sys/bus/pci/devices/" + address
	write(t, root, dir+"/class", class+"\n")
	write(t, root, dir+"/vendor", vendor+"\n")
	write(t, root, dir+"/device", device+"\n")
}

// pciIDs puts the test excerpt of pci.ids where Debian keeps it.
func pciIDs(t *testing.T, root string) {
	t.Helper()
	data, err := os.ReadFile("testdata/pci.ids")
	if err != nil {
		t.Fatal(err)
	}
	write(t, root, "/usr/share/misc/pci.ids", string(data))
}

func twoPciGpus(t *testing.T, root string) {
	pciDevice(t, root, "0000:00:02.0", "0x030000", "0x8086", "0x46d1")
	pciDevice(t, root, "0000:01:00.0", "0x030200", "0x10DE", "0x2504")
	pciDevice(t, root, "0000:02:00.0", "0x020000", "0x10ec", "0x8125") // a network card
}

func TestGpuPci(t *testing.T) {
	root := t.TempDir()
	twoPciGpus(t, root)
	pciIDs(t, root)
	got := New(root).Properties()
	if got["gpu"] != "10de:2504+8086:46d1" {
		t.Errorf("gpu = %v, want 10de:2504+8086:46d1", got["gpu"])
	}
	if got["gpu_name"] != "GA106 [GeForce RTX 3060 Lite Hash Rate]+Alder Lake-N [UHD Graphics]" {
		t.Errorf("gpu_name = %v", got["gpu_name"])
	}
}

func TestGpuNameAbsentWithoutPciIds(t *testing.T) {
	root := t.TempDir()
	twoPciGpus(t, root)
	got := New(root).Properties()
	if got["gpu"] != "10de:2504+8086:46d1" {
		t.Errorf("gpu = %v, want 10de:2504+8086:46d1", got["gpu"])
	}
	if name, ok := got["gpu_name"]; ok {
		t.Errorf("gpu_name = %v, want no key", name)
	}
}

func TestGpuNameOfAnUnnamedDeviceIsItsID(t *testing.T) {
	root := t.TempDir()
	pciDevice(t, root, "0000:00:02.0", "0x030000", "0x8086", "0x46d1")
	pciDevice(t, root, "0000:03:00.0", "0x030000", "0x1a03", "0x2000") // not in the excerpt
	pciIDs(t, root)
	if got := New(root).Properties()["gpu_name"]; got != "1a03:2000+Alder Lake-N [UHD Graphics]" {
		t.Fatalf("gpu_name = %v", got)
	}
}

func TestGpuPlatform(t *testing.T) {
	root := t.TempDir()
	write(t, root, "/sys/class/drm/card0/device/of_node/compatible", "brcm,2712-v3d\x00brcm,v3d\x00")
	write(t, root, "/sys/class/drm/card0-HDMI-A-1/status", "connected\n")
	ids, names := New(root).gpus()
	if strings.Join(ids, "+") != "brcm,2712-v3d" || len(names) != 0 {
		t.Fatalf("gpus() = %v, %v; want [brcm,2712-v3d], []", ids, names)
	}
}

func TestADrmCardOfAPciDeviceCountsOnce(t *testing.T) {
	root := t.TempDir()
	pciDevice(t, root, "0000:00:02.0", "0x030000", "0x8086", "0x46d1")
	write(t, root, "/sys/class/drm/card0/device/vendor", "0x8086\n")
	if ids, _ := New(root).gpus(); strings.Join(ids, "+") != "8086:46d1" {
		t.Fatalf("gpus() ids = %v, want [8086:46d1]", ids)
	}
}

func TestNoGpu(t *testing.T) {
	if got := New(t.TempDir()).Properties()["gpu"]; got != "none" {
		t.Fatalf("gpu = %v, want none", got)
	}
}

func TestNoGpuNameWithoutAPciGpu(t *testing.T) {
	root := t.TempDir()
	pciIDs(t, root)
	write(t, root, "/sys/class/drm/card0/device/of_node/compatible", "brcm,2712-v3d\x00")
	if name, ok := New(root).Properties()["gpu_name"]; ok {
		t.Fatalf("gpu_name = %v, want no key", name)
	}
}
