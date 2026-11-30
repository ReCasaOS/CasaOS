// Package powertune lets a person turn on, one by one, the power savings the kernel leaves off, and take them back (CasaOS#221).
//
// These are the settings PowerTOP calls "tunables": a file of sysfs to write. Nothing here runs PowerTOP: the versions the
// distributions package cannot list a tunable without applying all of them, nor leave a device out. And nothing is turned on
// by itself: `powertop --auto-tune` suspends every USB device and network card, which loses keystrokes, drops links and
// disconnects dongles on many machines.
//
// What is offered is a short list of what is safe to try and easy to take back:
//   - runtime power management (power/control = auto) of a PCI device of a few classes: USB controllers, audio, SMBus,
//     communication and signal processing controllers. Never one that carries a disk or a network interface. A USB controller
//     only sleeps once every device plugged into it does, so a keyboard or a Zigbee dongle left as it is keeps it awake;
//   - the same for a SATA port nothing is plugged into;
//   - the processor's energy/performance preference, on machines that have one.
//
// A choice is kept in a file and written again at each start, for the same device only (its vendor and device ids are kept
// with it). Taking a choice back writes what the file held before.
//
// A setting that freezes a machine must not come back at every boot. While settings are being tried (two minutes after
// one is turned on, or after the start wrote them again) a marker file exists; a start that finds it writes nothing and
// says so, until the person turns something on again or takes everything back.
package powertune

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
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

// Trial is how long a setting is watched after it is written: a box that stops within it does not get it back by itself.
const Trial = 2 * time.Minute

// Tuner reads and writes the settings under Sys (the root of sysfs) and keeps the choices in State.
type Tuner struct {
	Sys   string
	State string
	// Sleep waits between the two readings of the energy counter; After runs f once d has passed. Tests replace both.
	Sleep func(time.Duration)
	After func(d time.Duration, f func())

	mu   sync.Mutex
	held bool
	// trial counts the settings written: only the end of the last trial removes the marker
	trial int
}

// New is the tuner of this machine.
func New(state string) *Tuner {
	return &Tuner{Sys: "/sys", State: state, Sleep: time.Sleep, After: func(d time.Duration, f func()) { time.AfterFunc(d, f) }}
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
	// Held: the choices were not written again at this start, because the box stopped while they were being tried.
	Held bool `json:"held"`
}

type kept struct {
	Vendor   string `json:"vendor,omitempty"`
	Device   string `json:"device,omitempty"`
	Previous string `json:"previous"`
}

type keptCPU struct {
	Preference string `json:"preference"`
	Previous   string `json:"previous"`
}

type stateFile struct {
	Items map[string]kept `json:"items"`
	CPU   *keptCPU        `json:"cpu,omitempty"`
}

var (
	pciAddress = regexp.MustCompile(`^[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]$`)
	ataPort    = regexp.MustCompile(`^ata[0-9]{1,3}$`)
	prefName   = regexp.MustCompile(`^[a-z_]{1,40}$`)
	// what a preference read from the kernel may be when it is put back: a name, or a raw number on some kernels
	prefValue = regexp.MustCompile(`^[a-z_0-9]{1,40}$`)
)

// pciOffered are the classes whose devices may be offered, with their name. A list of what is allowed, not of what is
// refused: a class nobody thought of stays out.
var pciOffered = map[string]string{
	"0c03": "USB controller", "0403": "Audio device", "0401": "Audio device", "0c05": "SMBus",
	"0780": "Communication controller", "1180": "Signal processing controller",
}

func (t *Tuner) read(parts ...string) string {
	b, err := os.ReadFile(filepath.Join(append([]string{t.Sys}, parts...)...))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (t *Tuner) marker() string { return t.State + ".trying" }

func (t *Tuner) load() stateFile {
	var f stateFile
	if data, err := os.ReadFile(t.State); err == nil {
		if json.Unmarshal(data, &f) != nil {
			// kept beside rather than written over: it held what each device was before
			_ = os.Rename(t.State, t.State+".bad")
			f = stateFile{}
		}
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

// startTrial puts the marker down and takes it away once the trial has passed without the box stopping. The caller holds mu.
func (t *Tuner) startTrial() {
	_ = os.MkdirAll(filepath.Dir(t.State), 0o755)
	_ = os.WriteFile(t.marker(), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600)
	t.trial++
	mine := t.trial
	t.After(Trial, func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.trial == mine && !t.held {
			_ = os.Remove(t.marker())
		}
	})
}

// carries says a PCI device has a disk or a network interface somewhere under it: such a device is never offered.
func (t *Tuner) carries(address string) bool {
	root, err := filepath.EvalSymlinks(filepath.Join(t.Sys, "bus", "pci", "devices", address))
	if err != nil {
		return true
	}
	found := false
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if strings.Count(strings.TrimPrefix(path, root), string(filepath.Separator)) > 12 {
			return fs.SkipDir
		}
		if name := d.Name(); name == "block" || name == "net" {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
}

// pciItem is the PCI device at address as it may be offered; ok is false when it may not.
func (t *Tuner) pciItem(address string) (item Item, vendor, device string, ok bool) {
	base := []string{"bus", "pci", "devices", address}
	class := strings.TrimPrefix(t.read(append(base, "class")...), "0x")
	if len(class) < 6 {
		return Item{}, "", "", false
	}
	name, offered := pciOffered[class[:4]]
	// 0c0340 is USB4/Thunderbolt: docks and their network cards hang from it
	if !offered || class == "0c0340" {
		return Item{}, "", "", false
	}
	control := t.read(append(base, "power", "control")...)
	status := t.read(append(base, "power", "runtime_status")...)
	if (control != "on" && control != "auto") || status == "unsupported" || t.carries(address) {
		return Item{}, "", "", false
	}
	vendor, device = t.read(append(base, "vendor")...), t.read(append(base, "device")...)
	kind := "pci"
	if class[:4] == "0c03" {
		kind = "usb-controller"
	}
	ids := strings.TrimPrefix(vendor, "0x") + ":" + strings.TrimPrefix(device, "0x")
	return Item{ID: "pci:" + address, Kind: kind, Name: fmt.Sprintf("%s %s (%s)", name, address, ids), Saving: control == "auto", Status: status}, vendor, device, true
}

// portItem is the SATA port of the AHCI controller at address, when nothing is plugged into it.
func (t *Tuner) portItem(address, port string) (item Item, vendor, device string, ok bool) {
	base := []string{"bus", "pci", "devices", address}
	if class := strings.TrimPrefix(t.read(append(base, "class")...), "0x"); len(class) < 4 || class[:4] != "0106" {
		return Item{}, "", "", false
	}
	control := t.read(append(base, port, "power", "control")...)
	if control != "on" && control != "auto" {
		return Item{}, "", "", false
	}
	// nothing plugged in: its host has no target under it
	dir := filepath.Join(t.Sys, "bus", "pci", "devices", address, port)
	hosts, _ := filepath.Glob(filepath.Join(dir, "host*"))
	if len(hosts) == 0 {
		return Item{}, "", "", false
	}
	for _, host := range hosts {
		if targets, _ := filepath.Glob(filepath.Join(host, "target*")); len(targets) > 0 {
			return Item{}, "", "", false
		}
	}
	return Item{
		ID: "ata:" + address + "/" + port, Kind: "sata-port", Name: fmt.Sprintf("SATA port %s, unused (%s)", port, address),
		Saving: control == "auto", Status: t.read(append(base, port, "power", "runtime_status")...),
	}, t.read(append(base, "vendor")...), t.read(append(base, "device")...), true
}

// find is the item an id names, with where its power/control file is; ok is false for anything not offered.
func (t *Tuner) find(id string) (item Item, control []string, vendor, device string, ok bool) {
	kind, rest, found := strings.Cut(id, ":")
	if !found {
		return Item{}, nil, "", "", false
	}
	switch kind {
	case "pci":
		if !pciAddress.MatchString(rest) {
			return Item{}, nil, "", "", false
		}
		item, vendor, device, ok = t.pciItem(rest)
		return item, []string{"bus", "pci", "devices", rest, "power", "control"}, vendor, device, ok
	case "ata":
		address, port, found := strings.Cut(rest, "/")
		if !found || !pciAddress.MatchString(address) || !ataPort.MatchString(port) {
			return Item{}, nil, "", "", false
		}
		item, vendor, device, ok = t.portItem(address, port)
		return item, []string{"bus", "pci", "devices", address, port, "power", "control"}, vendor, device, ok
	}
	return Item{}, nil, "", "", false
}

func (t *Tuner) items(f stateFile) []Item {
	entries, _ := os.ReadDir(filepath.Join(t.Sys, "bus", "pci", "devices"))
	items := []Item{}
	for _, e := range entries {
		address := e.Name()
		if !pciAddress.MatchString(address) {
			continue
		}
		ports, _ := os.ReadDir(filepath.Join(t.Sys, "bus", "pci", "devices", address))
		for _, p := range ports {
			if !ataPort.MatchString(p.Name()) {
				continue
			}
			if item, _, _, ok := t.portItem(address, p.Name()); ok {
				items = append(items, item)
			}
		}
		if item, _, _, ok := t.pciItem(address); ok {
			items = append(items, item)
		}
	}
	for i := range items {
		_, items[i].Chosen = f.Items[items[i].ID]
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

// policies are the cpufreq policies whose preference can be read now: one of a processor taken offline cannot.
func (t *Tuner) policies() []string {
	found, _ := filepath.Glob(filepath.Join(t.Sys, "devices", "system", "cpu", "cpufreq", "policy*", "energy_performance_preference"))
	sort.Strings(found)
	var readable []string
	for _, policy := range found {
		if b, err := os.ReadFile(policy); err == nil && strings.TrimSpace(string(b)) != "" {
			readable = append(readable, policy)
		}
	}
	return readable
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

// writePreference writes value on every policy, or on none: one that refuses has the others put back as they were.
func (t *Tuner) writePreference(value string) error {
	type done struct{ path, was string }
	var written []done
	for _, policy := range t.policies() {
		was, _ := os.ReadFile(policy)
		if err := os.WriteFile(policy, []byte(value), 0o644); err != nil {
			for _, d := range written {
				if prefValue.MatchString(d.was) {
					_ = os.WriteFile(d.path, []byte(d.was), 0o644)
				}
			}
			return err
		}
		written = append(written, done{policy, strings.TrimSpace(string(was))})
	}
	return nil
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
	s := Status{Items: t.items(f), CPU: t.cpu(f), Held: t.held}
	t.mu.Unlock()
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
	_, control, vendor, device, ok := t.find(id)
	if !ok {
		// a device that left (a card taken out, a port now in use) is only forgotten
		if chosen && !on {
			delete(f.Items, id)
			return t.save(f)
		}
		return ErrUnknown
	}
	if on {
		// what it was before is only known the first time, and only for this same device
		if !chosen || was.Vendor != vendor || was.Device != device {
			previous := t.read(control...)
			if previous != "auto" {
				previous = "on"
			}
			was = kept{Vendor: vendor, Device: device, Previous: previous}
		}
		// the person is back at it: what was held is theirs to try again, one by one
		t.held = false
		t.startTrial()
		f.Items[id] = was
		if err := t.save(f); err != nil {
			return err
		}
		return t.write("auto", control...)
	}
	// nothing was chosen here: what the kernel or another tool set is not ours to undo
	if !chosen {
		return nil
	}
	previous := "on"
	if was.Previous == "auto" {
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
	if preference == "" {
		if f.CPU == nil {
			return nil
		}
		// the machine no longer has a preference (another driver): the choice is only forgotten
		if c != nil && prefValue.MatchString(f.CPU.Previous) {
			if err := t.writePreference(f.CPU.Previous); err != nil {
				return err
			}
		}
		f.CPU = nil
		return t.save(f)
	}
	if c == nil {
		return ErrPreference
	}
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
	if err := t.writePreference(preference); err != nil {
		return err
	}
	f.CPU = &keptCPU{Preference: preference, Previous: previous}
	return t.save(f)
}

// Restore takes every choice back, and what was held with them.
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
	if first == nil {
		t.mu.Lock()
		t.held = false
		_ = os.Remove(t.marker())
		t.mu.Unlock()
	}
	return first
}

// Apply writes the choices again, at the start of the box: the kernel forgets them at each boot. A choice whose device is
// no longer the same one (another card at that address) is left alone, and kept in case the device comes back. Nothing is
// written when the last trial did not end: the box stopped while settings were being tried, and one of them may be why.
func (t *Tuner) Apply() []error {
	t.mu.Lock()
	defer t.mu.Unlock()
	f := t.load()
	if len(f.Items) == 0 && f.CPU == nil {
		_ = os.Remove(t.marker())
		return nil
	}
	if _, err := os.Stat(t.marker()); err == nil {
		t.held = true
		return []error{errors.New("the power settings were not written again: the box stopped while they were being tried")}
	}
	t.startTrial()
	var errs []error
	for id, was := range f.Items {
		_, control, vendor, device, ok := t.find(id)
		if !ok || vendor != was.Vendor || device != was.Device {
			continue
		}
		if err := t.write("auto", control...); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", id, err))
		}
	}
	if f.CPU != nil && prefName.MatchString(f.CPU.Preference) && t.cpu(f) != nil {
		if err := t.writePreference(f.CPU.Preference); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}
