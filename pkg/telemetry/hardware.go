package telemetry

import (
	"bufio"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// pciIDsFiles are where pciutils and hwdata keep the names of PCI devices; the first found is read.
var pciIDsFiles = []string{"/usr/share/misc/pci.ids", "/usr/share/hwdata/pci.ids", "/usr/share/pci.ids"}

var (
	hex4    = regexp.MustCompile(`^[0-9a-f]{4}$`)
	drmCard = regexp.MustCompile(`^card[0-9]+$`)
)

// hardwareWord is value with its runs of spaces made one, when it is printable ASCII; cut to 64
// characters. Anything else is "unknown".
func hardwareWord(value string) string {
	value = strings.Join(strings.Fields(value), " ")
	if value == "" {
		return unknown
	}
	for _, r := range value {
		if r < 0x20 || r > 0x7e {
			return unknown
		}
	}
	if len(value) > 64 {
		value = strings.TrimSpace(value[:64])
	}
	return value
}

// cpuModel is the processor's exact reference: the SoC an ARM board's device tree names last, else
// the first model name of /proc/cpuinfo (x86).
func (t *Telemetry) cpuModel() string {
	if data, err := os.ReadFile(t.path("/proc/device-tree/compatible")); err == nil {
		var last string
		for _, entry := range strings.Split(string(data), "\x00") {
			if entry = strings.TrimSpace(entry); entry != "" {
				last = entry
			}
		}
		return hardwareWord(last)
	}
	data, _ := os.ReadFile(t.path("/proc/cpuinfo"))
	for _, line := range strings.Split(string(data), "\n") {
		if key, value, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(key) == "model name" {
			return hardwareWord(value)
		}
	}
	return unknown
}

// gpus is the box's graphics devices, sorted: PCI ones of class 0x03 as vendor:device, whatever
// driver they have, and a board's own ones (no vendor file) by the first entry of their device
// tree node. names are the PCI ones' names from pci.ids, in the same order, a device pci.ids does
// not name keeping its id; none when no pci.ids is there or no PCI device is.
func (t *Telemetry) gpus() (ids []string, names []string) {
	var pci []string
	devices, _ := filepath.Glob(t.path("/sys/bus/pci/devices/*"))
	for _, dir := range devices {
		class, _ := os.ReadFile(filepath.Join(dir, "class"))
		if !strings.HasPrefix(strings.TrimSpace(string(class)), "0x03") {
			continue
		}
		vendor, device := pciField(dir, "vendor"), pciField(dir, "device")
		if hex4.MatchString(vendor) && hex4.MatchString(device) {
			pci = append(pci, vendor+":"+device)
		}
	}
	ids = append(ids, pci...)
	cards, _ := filepath.Glob(t.path("/sys/class/drm/card*"))
	for _, card := range cards {
		if !drmCard.MatchString(filepath.Base(card)) {
			continue
		}
		if _, err := os.Stat(filepath.Join(card, "device", "vendor")); err == nil {
			continue // a PCI device, counted above
		}
		data, err := os.ReadFile(filepath.Join(card, "device", "of_node", "compatible"))
		if first, _, _ := strings.Cut(string(data), "\x00"); err == nil && hardwareWord(first) != unknown {
			ids = append(ids, hardwareWord(first))
		}
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	slices.Sort(pci)
	pci = slices.Compact(pci)
	if len(pci) == 0 {
		return ids, nil
	}
	known := t.pciNames(pci)
	if len(known) == 0 {
		return ids, nil
	}
	for _, id := range pci {
		if name, ok := known[id]; ok {
			names = append(names, name)
		} else {
			names = append(names, id)
		}
	}
	return ids, names
}

// PCIName is the pci.ids name of a device given as sysfs ids ("0x1002", "0x73bf"); "" when unnamed.
func (t *Telemetry) PCIName(vendor, device string) string {
	id := strings.TrimPrefix(strings.ToLower(vendor), "0x") + ":" + strings.TrimPrefix(strings.ToLower(device), "0x")
	return t.pciNames([]string{id})[id]
}

// pciField is a PCI device's vendor or device id: lower case, without 0x.
func pciField(dir, name string) string {
	data, _ := os.ReadFile(filepath.Join(dir, name))
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(string(data))), "0x")
}

// pciNames reads the names of ids (vendor:device) in the first pci.ids found, stopping once each is
// named or the device classes begin. A vendor line has no tab; a device line has one.
func (t *Telemetry) pciNames(ids []string) map[string]string {
	for _, name := range pciIDsFiles {
		file, err := os.Open(t.path(name))
		if err != nil {
			continue
		}
		defer file.Close()
		names := map[string]string{}
		vendor := ""
		scanner := bufio.NewScanner(file)
		for scanner.Scan() && len(names) < len(ids) {
			line := strings.TrimRight(scanner.Text(), "\r")
			switch {
			case strings.HasPrefix(line, "C "):
				return names
			case line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "\t\t"):
			case strings.HasPrefix(line, "\t"):
				device, name, ok := strings.Cut(strings.TrimPrefix(line, "\t"), "  ")
				if id := vendor + ":" + device; ok && slices.Contains(ids, id) {
					if word := hardwareWord(name); word != unknown {
						names[id] = word
					}
				}
			default:
				vendor, _, _ = strings.Cut(line, "  ")
			}
		}
		return names
	}
	return nil
}
