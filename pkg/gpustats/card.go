// Package gpustats reads the usage of graphics cards. A figure the box does not
// measure is absent (nil), never 0.
package gpustats

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	VendorNVIDIA = "nvidia"
	VendorAMD    = "amd"
	VendorIntel  = "intel"

	StateOK         = "ok"
	StateReserved   = "reserved"
	StateAsleep     = "asleep"
	StateUnreadable = "unreadable"
)

type Card struct {
	Index       int      `json:"index"`
	Address     string   `json:"address"` // 0000:08:00.0
	Vendor      string   `json:"vendor"`  // nvidia | amd | intel
	Name        string   `json:"name"`
	State       string   `json:"state"`                  // ok | reserved | asleep | unreadable
	Load        *float64 `json:"load,omitempty"`         // percent
	Load3D      *float64 `json:"load_3d,omitempty"`      // percent, 3D/compute engines
	LoadVideo   *float64 `json:"load_video,omitempty"`   // percent, video engines
	MemoryUsed  *float64 `json:"memory_used,omitempty"`  // bytes
	MemoryTotal *float64 `json:"memory_total,omitempty"` // bytes
	Temperature *float64 `json:"temperature,omitempty"`  // °C
	Power       *float64 `json:"power,omitempty"`        // watts
}

// maxOf is the largest value given, or nil when every one is nil.
func maxOf(vals ...*float64) *float64 {
	var m *float64
	for _, v := range vals {
		if v != nil && (m == nil || *v > *m) {
			m = v
		}
	}
	return m
}

func readTrim(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// pciCards lists the display devices (class 0x03…) of vendor 0x10de, 0x1002 or 0x8086 under pciDir (SR-IOV virtual functions left out),
// sorted by address, with Vendor, Address, Name and State (reserved or "") set; no figures.
// nameOf receives the vendor and device ids as read from sysfs (e.g. "0x10de", "0x2206").
func pciCards(pciDir, reservedFile string, nameOf func(vendor, device string) string) []Card {
	entries, err := os.ReadDir(pciDir)
	if err != nil {
		return nil
	}
	reserved := map[string]bool{}
	if b, err := os.ReadFile(reservedFile); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if l = strings.TrimSpace(l); l != "" {
				reserved[l] = true
			}
		}
	}
	var cards []Card
	for _, e := range entries {
		dir := filepath.Join(pciDir, e.Name())
		if !strings.HasPrefix(readTrim(filepath.Join(dir, "class")), "0x03") {
			continue
		}
		if _, err := os.Lstat(filepath.Join(dir, "physfn")); err == nil {
			continue
		}
		vendor, device := readTrim(filepath.Join(dir, "vendor")), readTrim(filepath.Join(dir, "device"))
		c := Card{Address: e.Name()}
		switch vendor {
		case "0x10de":
			c.Vendor, c.Name = VendorNVIDIA, "NVIDIA GPU"
		case "0x1002":
			c.Vendor, c.Name = VendorAMD, "AMD GPU"
		case "0x8086":
			c.Vendor, c.Name = VendorIntel, "Intel GPU"
		default:
			continue
		}
		if n := nameOf(vendor, device); n != "" {
			c.Name = n
		}
		if link, err := os.Readlink(filepath.Join(dir, "driver")); (err == nil && filepath.Base(link) == "vfio-pci") || reserved[c.Address] {
			c.State = StateReserved
		}
		cards = append(cards, c)
	}
	sort.Slice(cards, func(i, j int) bool { return cards[i].Address < cards[j].Address })
	return cards
}
