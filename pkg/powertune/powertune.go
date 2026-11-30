// Package powertune lets a person turn on, one by one, the power savings the kernel leaves off, and take them back (CasaOS#221).
//
// These are the settings PowerTOP calls "tunables": a file of sysfs to write. Nothing here runs PowerTOP: the versions the
// distributions package cannot list a tunable without applying all of them, nor leave a device out. And nothing is turned on
// by itself: `powertop --auto-tune` suspends every USB device and network card, which loses keystrokes, drops links and
// disconnects dongles on many machines.
//
// What is offered is what is safe to try and easy to take back:
//   - runtime power management of a PCI device (power/control = auto), except network cards, storage controllers, display
//     adapters and bridges. A USB controller only sleeps once every device plugged into it does, so a keyboard or a Zigbee
//     dongle left as it is keeps it awake;
//   - the same for a SATA port nothing is plugged into;
//   - the processor's energy/performance preference, on machines that have one.
//
// A choice is kept in a file and written again at each start, for the same device only (its vendor and device ids are kept
// with it). Taking a choice back writes what the file held before.
package powertune

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

var (
	// ErrUnknown is an id that names nothing offered on this machine.
	ErrUnknown = errors.New("no such power setting on this machine")
	// ErrPreference is a processor preference the machine does not list.
	ErrPreference = errors.New("this machine does not offer that processor preference")
)

// Tuner reads and writes the settings under Sys (the root of sysfs) and keeps the choices in State.
type Tuner struct {
	Sys   string
	State string
	// Sleep waits between the two readings of the energy counter; a test makes it instant.
	Sleep func(time.Duration)

	mu sync.Mutex
}

// New is the tuner of this machine.
func New(state string) *Tuner {
	return &Tuner{Sys: "/sys", State: state, Sleep: time.Sleep}
}

// Item is one device whose runtime power management can be turned on.
type Item struct {
	ID string `json:"id"`
	// Kind is usb-controller, sata-port or pci.
	Kind string `json:"kind"`
	// Name says what it is, in the kernel's words: a class, an address, vendor:device.
	Name string `json:"name"`
	// Saving: the device may sleep when idle (power/control is auto).
	Saving bool `json:"saving"`
	// Chosen: turned on here, and written again at each start.
	Chosen bool `json:"chosen"`
	// Status is what the kernel says of it now: active, suspended, or nothing when it does not say.
	Status string `json:"status,omitempty"`
}

// CPU is the processor's energy/performance preference, absent on machines without one.
type CPU struct {
	Preference string   `json:"preference"`
	Available  []string `json:"available"`
	Chosen     bool     `json:"chosen"`
}

// Status is what the dashboard shows.
type Status struct {
	Items []Item `json:"items"`
	CPU   *CPU   `json:"cpu,omitempty"`
	// PackageWatts is what the processor package drew over a short moment, when the machine counts it.
	PackageWatts *float64 `json:"package_watts,omitempty"`
}

type kept struct {
	Vendor   string `json:"vendor,omitempty"`
	Device   string `json:"device,omitempty"`
	Previous string `json:"previous"`
}

type stateFile struct {
	Items map[string]kept `json:"items"`
	CPU   *struct {
		Preference string `json:"preference"`
		Previous   string `json:"previous"`
	} `json:"cpu,omitempty"`
}

var (
	pciAddress = regexp.MustCompile(`^[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]$`)
	ataPort    = regexp.MustCompile(`^ata[0-9]{1,3}$`)
	prefName   = regexp.MustCompile(`^[a-z_]{1,40}$`)
)

func (t *Tuner) read(parts ...string) string {
	b, err := os.ReadFile(filepath.Join(append([]string{t.Sys}, parts...)...))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (t *Tuner) load() stateFile {
	var f stateFile
	if data, err := os.ReadFile(t.State); err == nil {
		_ = json.Unmarshal(data, &f)
	}
	if f.Items == nil {
		f.Items = map[string]kept{}
	}
	return f
}

func (t *Tuner) save(f stateFile) error {
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(t.State), 0o755); err != nil {
		return err
	}
	tmp := t.State + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, t.State)
}

// pciClasses are the classes left alone: a sleeping network card drops its link, a storage controller holds the disks,
// a display adapter and a bridge are not worth the risk.
var pciSkipped = map[string]bool{"01": true, "02": true, "03": true, "06": true}

var pciNames = map[string]string{
	"0c03": "USB controller", "0403": "Audio device", "0401": "Audio device", "0c05": "SMBus", "0780": "Communication controller",
	"0700": "Serial controller", "0880": "System peripheral", "0d11": "Bluetooth", "0280": "Network controller", "1180": "Signal processing controller",
	"0c80": "Serial bus controller", "0500": "Memory controller", "0805": "SD host controller", "ff00": "Device",
}

// where an item's power/control file is, with what identifies its device; ok is false for an id that is not offered
func (t *Tuner) locate(id string) (control []string, vendor, device string, ok bool) {
	kind, rest, found := strings.Cut(id, ":")
	if !found {
		return nil, "", "", false
	}
	switch kind {
	case "pci":
		if !pciAddress.MatchString(rest) {
			return nil, "", "", false
		}
		base := []string{"bus", "pci", "devices", rest}
		class := strings.TrimPrefix(t.read(append(base, "class")...), "0x")
		if len(class) < 4 || pciSkipped[class[:2]] {
			return nil, "", "", false
		}
		return append(base, "power", "control"), t.read(append(base, "vendor")...), t.read(append(base, "device")...), true
	case "ata":
		address, port, found := strings.Cut(rest, "/")
		if !found || !pciAddress.MatchString(address) || !ataPort.MatchString(port) {
			return nil, "", "", false
		}
		base := []string{"bus", "pci", "devices", address}
		if !t.portUnused(address, port) {
			return nil, "", "", false
		}
		return append(base, port, "power", "control"), t.read(append(base, "vendor")...), t.read(append(base, "device")...), true
	}
	return nil, "", "", false
}

// portUnused says nothing is plugged into a SATA port: its host has no target under it.
func (t *Tuner) portUnused(address, port string) bool {
	dir := filepath.Join(t.Sys, "bus", "pci", "devices", address, port)
	if _, err := os.Stat(filepath.Join(dir, "power", "control")); err != nil {
		return false
	}
	hosts, _ := filepath.Glob(filepath.Join(dir, "host*"))
	for _, host := range hosts {
		if targets, _ := filepath.Glob(filepath.Join(host, "target*")); len(targets) > 0 {
			return false
		}
	}
	return len(hosts) > 0
}

func (t *Tuner) items(f stateFile) []Item {
	entries, _ := os.ReadDir(filepath.Join(t.Sys, "bus", "pci", "devices"))
	var items []Item
	for _, e := range entries {
		address := e.Name()
		if !pciAddress.MatchString(address) {
			continue
		}
		base := []string{"bus", "pci", "devices", address}
		class := strings.TrimPrefix(t.read(append(base, "class")...), "0x")
		if len(class) < 4 {
			continue
		}
		ids := strings.TrimPrefix(t.read(append(base, "vendor")...), "0x") + ":" + strings.TrimPrefix(t.read(append(base, "device")...), "0x")
		// the unused ports of a SATA controller, whatever is done with the controller itself
		if class[:4] == "0106" {
			ports, _ := os.ReadDir(filepath.Join(append([]string{t.Sys}, base...)...))
			for _, p := range ports {
				if ataPort.MatchString(p.Name()) && t.portUnused(address, p.Name()) {
					id := "ata:" + address + "/" + p.Name()
					_, chosen := f.Items[id]
					items = append(items, Item{
						ID: id, Kind: "sata-port", Name: fmt.Sprintf("SATA port %s, unused (%s)", p.Name(), address), Chosen: chosen,
						Saving: t.read(append(base, p.Name(), "power", "control")...) == "auto", Status: t.read(append(base, p.Name(), "power", "runtime_status")...),
					})
				}
			}
		}
		control := t.read(append(base, "power", "control")...)
		if pciSkipped[class[:2]] || control == "" {
			continue
		}
		kind, name := "pci", pciNames[class[:4]]
		if class[:4] == "0c03" {
			kind = "usb-controller"
		}
		if name == "" {
			name = "PCI device, class " + class[:4]
		}
		id := "pci:" + address
		_, chosen := f.Items[id]
		status := t.read(append(base, "power", "runtime_status")...)
		if status == "unsupported" {
			continue
		}
		items = append(items, Item{ID: id, Kind: kind, Name: fmt.Sprintf("%s %s (%s)", name, address, ids), Saving: control == "auto", Chosen: chosen, Status: status})
	}
	order := map[string]int{"usb-controller": 0, "sata-port": 1, "pci": 2}
	sort.SliceStable(items, func(i, j int) bool {
		if order[items[i].Kind] != order[items[j].Kind] {
			return order[items[i].Kind] < order[items[j].Kind]
		}
		return items[i].ID < items[j].ID
	})
	return items
}

func (t *Tuner) policies() []string {
	found, _ := filepath.Glob(filepath.Join(t.Sys, "devices", "system", "cpu", "cpufreq", "policy*", "energy_performance_preference"))
	sort.Strings(found)
	return found
}

func (t *Tuner) cpu(f stateFile) *CPU {
	policies := t.policies()
	if len(policies) == 0 {
		return nil
	}
	available, _ := os.ReadFile(filepath.Join(filepath.Dir(policies[0]), "energy_performance_available_preferences"))
	current, _ := os.ReadFile(policies[0])
	c := &CPU{Preference: strings.TrimSpace(string(current)), Chosen: f.CPU != nil}
	for _, name := range strings.Fields(string(available)) {
		if prefName.MatchString(name) && name != "default" {
			c.Available = append(c.Available, name)
		}
	}
	if len(c.Available) == 0 {
		return nil
	}
	return c
}

// watts reads the energy counter of the processor package twice. Nothing when the machine has none or the counter wrapped.
func (t *Tuner) watts() *float64 {
	read := func() (float64, bool) {
		var uj float64
		if _, err := fmt.Sscanf(t.read("class", "powercap", "intel-rapl", "intel-rapl:0", "energy_uj"), "%f", &uj); err != nil {
			return 0, false
		}
		return uj, true
	}
	first, ok := read()
	if !ok {
		return nil
	}
	const moment = 500 * time.Millisecond
	t.Sleep(moment)
	second, ok := read()
	if !ok || second < first {
		return nil
	}
	w := (second - first) / 1e6 / moment.Seconds()
	return &w
}

// Status lists what can be turned on and how each stands.
func (t *Tuner) Status() Status {
	t.mu.Lock()
	f := t.load()
	s := Status{Items: t.items(f), CPU: t.cpu(f)}
	t.mu.Unlock()
	if s.Items == nil {
		s.Items = []Item{}
	}
	s.PackageWatts = t.watts()
	return s
}

func (t *Tuner) write(value string, parts ...string) error {
	return os.WriteFile(filepath.Join(append([]string{t.Sys}, parts...)...), []byte(value), 0o644)
}

// Set turns the saving of one device on, or takes it back to what it was before.
func (t *Tuner) Set(id string, on bool) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	f := t.load()
	was, chosen := f.Items[id]
	control, vendor, device, ok := t.locate(id)
	if !ok {
		// a device that left (a card taken out, a port now in use) is only forgotten
		if chosen && !on {
			delete(f.Items, id)
			return t.save(f)
		}
		return ErrUnknown
	}
	if on {
		if !chosen {
			previous := t.read(control...)
			if previous != "on" && previous != "auto" {
				previous = "on"
			}
			was = kept{Vendor: vendor, Device: device, Previous: previous}
		}
		if err := t.write("auto", control...); err != nil {
			return err
		}
		f.Items[id] = was
		return t.save(f)
	}
	previous := "on"
	if chosen && was.Previous == "auto" {
		previous = "auto"
	}
	if err := t.write(previous, control...); err != nil {
		return err
	}
	delete(f.Items, id)
	return t.save(f)
}

// SetPreference sets the processor's preference on every core; an empty one takes it back to what it was.
func (t *Tuner) SetPreference(preference string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	f := t.load()
	c := t.cpu(f)
	if c == nil {
		return ErrPreference
	}
	if preference == "" {
		if f.CPU == nil {
			return nil
		}
		preference = f.CPU.Previous
		f.CPU = nil
	} else {
		known := false
		for _, name := range c.Available {
			known = known || name == preference
		}
		if !known {
			return ErrPreference
		}
		previous := c.Preference
		if f.CPU != nil {
			previous = f.CPU.Previous
		}
		f.CPU = &struct {
			Preference string `json:"preference"`
			Previous   string `json:"previous"`
		}{preference, previous}
	}
	if prefName.MatchString(preference) {
		for _, policy := range t.policies() {
			if err := os.WriteFile(policy, []byte(preference), 0o644); err != nil {
				return err
			}
		}
	}
	return t.save(f)
}

// Restore takes every choice back.
func (t *Tuner) Restore() error {
	t.mu.Lock()
	ids := []string{}
	f := t.load()
	for id := range f.Items {
		ids = append(ids, id)
	}
	hasCPU := f.CPU != nil
	t.mu.Unlock()
	var first error
	for _, id := range ids {
		if err := t.Set(id, false); err != nil && first == nil {
			first = err
		}
	}
	if hasCPU {
		if err := t.SetPreference(""); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// Apply writes the choices again, at the start of the box: the kernel forgets them at each boot. A choice whose device is
// no longer the same one (another card at that address) is left alone, and kept in case the device comes back.
func (t *Tuner) Apply() []error {
	t.mu.Lock()
	defer t.mu.Unlock()
	f := t.load()
	var errs []error
	for id, was := range f.Items {
		control, vendor, device, ok := t.locate(id)
		if !ok || vendor != was.Vendor || device != was.Device {
			continue
		}
		if err := t.write("auto", control...); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", id, err))
		}
	}
	if f.CPU != nil && prefName.MatchString(f.CPU.Preference) {
		if c := t.cpu(f); c != nil {
			for _, policy := range t.policies() {
				if err := os.WriteFile(policy, []byte(f.CPU.Preference), 0o644); err != nil {
					errs = append(errs, err)
					break
				}
			}
		}
	}
	return errs
}
