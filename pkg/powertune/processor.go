package powertune

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The second part of CasaOS#221: the processor's governor and turbo, and what the machine really does with all of it --
// how long the processor spends in each idle state, and what its package drew over the last day.

// ErrGovernor is a governor the machine does not list; ErrTurbo a machine whose turbo cannot be set.
var (
	ErrGovernor = errors.New("this machine does not offer that processor governor")
	ErrTurbo    = errors.New("the turbo of this machine cannot be set from here")
)

// governors are the cpufreq policies whose governor can be read now, as policies() for the preference.
func (t *Tuner) governors() []string {
	found, _ := filepath.Glob(filepath.Join(t.Sys, "devices", "system", "cpu", "cpufreq", "policy*", "scaling_governor"))
	sort.Strings(found)
	var readable []string
	for _, policy := range found {
		if b, err := os.ReadFile(policy); err == nil && strings.TrimSpace(string(b)) != "" {
			readable = append(readable, policy)
		}
	}
	return readable
}

// writeAll writes value on every file, or on none: one that refuses has the others put back as they were.
func writeAll(files []string, value string) error {
	type done struct{ path, was string }
	var written []done
	for _, file := range files {
		was, _ := os.ReadFile(file)
		if err := os.WriteFile(file, []byte(value), 0o644); err != nil {
			for _, d := range written {
				if prefValue.MatchString(d.was) {
					_ = os.WriteFile(d.path, []byte(d.was), 0o644)
				}
			}
			return err
		}
		written = append(written, done{file, strings.TrimSpace(string(was))})
	}
	return nil
}

// turboFile is where the turbo of this machine is set, and what is written to turn it off and on: intel_pstate counts
// "no turbo", the other drivers "boost".
func (t *Tuner) turboFile() (file, off, on string, ok bool) {
	cpu := filepath.Join(t.Sys, "devices", "system", "cpu")
	for _, c := range []struct{ file, off, on string }{
		{filepath.Join(cpu, "intel_pstate", "no_turbo"), "1", "0"},
		{filepath.Join(cpu, "cpufreq", "boost"), "0", "1"},
	} {
		if b, err := os.ReadFile(c.file); err == nil {
			if v := strings.TrimSpace(string(b)); v == "0" || v == "1" {
				return c.file, c.off, c.on, true
			}
		}
	}
	return "", "", "", false
}

// processor is the whole of what the dashboard shows of the processor: the preference, the governor and the turbo, each
// only where the machine has it. Nil when it has none of them.
func (t *Tuner) processor(f stateFile) *CPU {
	c := t.cpu(f)
	if c == nil {
		c = &CPU{}
	}
	if policies := t.governors(); len(policies) > 0 {
		current, _ := os.ReadFile(policies[0])
		available, _ := os.ReadFile(filepath.Join(filepath.Dir(policies[0]), "scaling_available_governors"))
		for _, name := range strings.Fields(string(available)) {
			if prefName.MatchString(name) {
				c.Governors = append(c.Governors, name)
			}
		}
		// one governor is no choice
		if len(c.Governors) > 1 {
			c.Governor, c.GovernorChosen = strings.TrimSpace(string(current)), f.Governor != nil
		} else {
			c.Governors = nil
		}
	}
	if file, off, _, ok := t.turboFile(); ok {
		b, _ := os.ReadFile(file)
		turbo := strings.TrimSpace(string(b)) != off
		c.Turbo, c.TurboChosen = &turbo, f.Turbo != nil
	}
	if len(c.Available) == 0 && len(c.Governors) == 0 && c.Turbo == nil {
		return nil
	}
	return c
}

// SetGovernor sets the governor on every core; an empty one takes it back to what it was.
func (t *Tuner) SetGovernor(governor string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	f := t.load()
	c := t.processor(f)
	files := t.governors()
	if governor == "" {
		if f.Governor == nil {
			return nil
		}
		// a governor the machine no longer offers (another driver) is only forgotten
		if len(files) > 0 && t.offers(files[0], f.Governor.Previous) {
			if err := writeAll(files, f.Governor.Previous); err != nil {
				return err
			}
		}
		f.Governor = nil
		t.preferenceAgain(f)
		return t.save(f)
	}
	known := false
	if c != nil {
		for _, name := range c.Governors {
			known = known || name == governor
		}
	}
	if !known {
		return ErrGovernor
	}
	previous := c.Governor
	if f.Governor != nil {
		previous = f.Governor.Previous
	}
	if err := writeAll(files, governor); err != nil {
		return err
	}
	f.Governor = &keptCPU{Preference: governor, Previous: previous}
	t.preferenceAgain(f)
	return t.save(f)
}

// offers says whether the policy of that governor file lists the governor.
func (t *Tuner) offers(policy, governor string) bool {
	available, _ := os.ReadFile(filepath.Join(filepath.Dir(policy), "scaling_available_governors"))
	for _, name := range strings.Fields(string(available)) {
		if name == governor && prefName.MatchString(name) {
			return true
		}
	}
	return false
}

// performing says whether the processor runs under the performance governor, which holds the preference at
// "performance" and refuses any other.
func (t *Tuner) performing() bool {
	files := t.governors()
	if len(files) == 0 {
		return false
	}
	b, _ := os.ReadFile(files[0])
	return strings.TrimSpace(string(b)) == "performance"
}

// preferenceAgain writes the chosen preference again once the governor changed: the performance governor had replaced
// it. Best effort: the choice stays kept either way.
func (t *Tuner) preferenceAgain(f stateFile) {
	if f.CPU != nil && prefName.MatchString(f.CPU.Preference) && !t.performing() && t.cpu(f) != nil {
		_ = t.writePreference(f.CPU.Preference)
	}
}

// SetTurbo turns the turbo "off" or "on"; an empty word takes it back to what it was.
func (t *Tuner) SetTurbo(turbo string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	f := t.load()
	file, off, on, ok := t.turboFile()
	if turbo == "" {
		if f.Turbo == nil {
			return nil
		}
		if value, known := map[string]string{"off": off, "on": on}[f.Turbo.Previous]; ok && known {
			if err := os.WriteFile(file, []byte(value), 0o644); err != nil {
				return err
			}
		}
		f.Turbo = nil
		return t.save(f)
	}
	if !ok || (turbo != "off" && turbo != "on") {
		return ErrTurbo
	}
	value := on
	if turbo == "off" {
		value = off
	}
	// kept as words: the two drivers count the same turbo in opposite ways
	b, _ := os.ReadFile(file)
	previous := "on"
	if strings.TrimSpace(string(b)) == off {
		previous = "off"
	}
	if f.Turbo != nil {
		previous = f.Turbo.Previous
	}
	if err := os.WriteFile(file, []byte(value), 0o644); err != nil {
		return err
	}
	f.Turbo = &keptCPU{Preference: turbo, Previous: previous}
	return t.save(f)
}

// applyProcessor writes the governor and the turbo chosen again, at the start of the box. The caller holds mu.
func (t *Tuner) applyProcessor(f stateFile) []error {
	var errs []error
	if f.Governor != nil && prefName.MatchString(f.Governor.Preference) {
		if files := t.governors(); len(files) > 0 {
			if err := writeAll(files, f.Governor.Preference); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if f.Turbo != nil {
		if file, off, on, ok := t.turboFile(); ok {
			value := on
			if f.Turbo.Preference == "off" {
				value = off
			}
			if err := os.WriteFile(file, []byte(value), 0o644); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errs
}

// What the machine does: a reading a minute, kept for a day.

// Share is how much of a moment was spent in one idle state, from 0 to 1.
type Share struct {
	Name  string  `json:"name"`
	Share float64 `json:"share"`
}

// Reading is what the machine did over about a minute.
type Reading struct {
	At time.Time `json:"at"`
	// Watts is what the processor package drew, when the machine counts it.
	Watts *float64 `json:"watts,omitempty"`
}

// Monitor is the last readings, and for the last one where the time went.
type Monitor struct {
	History []Reading `json:"history"`
	// Cores is how long the cores spent in each of their idle states, a mean over the cores; the rest is time at work.
	Cores []Share `json:"cores,omitempty"`
	// Package is how long the whole package spent in each of its states; only where the kernel's msr device is there.
	Package []Share `json:"package,omitempty"`
	// Asleep and Allowed count the parts of the list: allowed to sleep, and asleep right now.
	Asleep  int `json:"asleep"`
	Allowed int `json:"allowed"`
}

// packageStates are the counters of the package's idle states on Intel processors, in ticks of the time stamp counter.
var packageStates = []struct {
	name string
	msr  int64
}{{"C2", 0x60D}, {"C3", 0x3F8}, {"C6", 0x3F9}, {"C7", 0x3FA}, {"C8", 0x630}, {"C9", 0x631}, {"C10", 0x632}}

const msrTSC = 0x10

// openMSR opens the kernel's msr device of a core and answers a function that reads the register at a number (and closes
// the device when asked for -1); nil when the device is not there. A var for the tests: a file cannot stand for a device
// whose every number answers eight bytes of its own.
var openMSR = func(path string) func(register int64) (uint64, bool) {
	msr, err := os.Open(path)
	if err != nil {
		return nil
	}
	return func(register int64) (uint64, bool) {
		if register < 0 {
			_ = msr.Close()
			return 0, false
		}
		var b [8]byte
		if n, err := msr.ReadAt(b[:], register); err != nil || n != 8 {
			return 0, false
		}
		return binary.LittleEndian.Uint64(b[:]), true
	}
}

// history is a day of minutes.
const history = 24 * 60

type sample struct {
	at       time.Time
	energy   float64
	hasPower bool
	// where the energy counter starts again from zero
	span float64
	// idle time of each state, summed over the cores, in microseconds, by the state's name; cores is how many were read
	idle  map[string]float64
	order []string
	cores int
	// the package counters and the time stamp counter, when the msr device answers
	pkg map[string]uint64
	tsc uint64
}

func (t *Tuner) takeSample(now time.Time) sample {
	s := sample{at: now, idle: map[string]float64{}}
	if uj, err := strconv.ParseFloat(t.read("class", "powercap", "intel-rapl", "intel-rapl:0", "energy_uj"), 64); err == nil {
		s.energy, s.hasPower = uj, true
		s.span, _ = strconv.ParseFloat(t.read("class", "powercap", "intel-rapl", "intel-rapl:0", "max_energy_range_uj"), 64)
	}
	cpus, _ := filepath.Glob(filepath.Join(t.Sys, "devices", "system", "cpu", "cpu[0-9]*", "cpuidle"))
	for _, cpu := range cpus {
		// a core taken offline keeps its counters, stopped
		if online, err := os.ReadFile(filepath.Join(filepath.Dir(cpu), "online")); err == nil && strings.TrimSpace(string(online)) == "0" {
			continue
		}
		states, _ := filepath.Glob(filepath.Join(cpu, "state[0-9]*"))
		sort.Slice(states, func(i, j int) bool {
			return len(states[i]) < len(states[j]) || len(states[i]) == len(states[j]) && states[i] < states[j]
		})
		read := false
		for _, state := range states {
			name, _ := os.ReadFile(filepath.Join(state, "name"))
			spent, err := os.ReadFile(filepath.Join(state, "time"))
			us, bad := strconv.ParseFloat(strings.TrimSpace(string(spent)), 64)
			n := strings.TrimSpace(string(name))
			// POLL is the core spinning while it waits: not rest
			if err != nil || bad != nil || n == "" || n == "POLL" {
				continue
			}
			if _, seen := s.idle[n]; !seen {
				s.order = append(s.order, n)
			}
			s.idle[n] += us
			read = true
		}
		if read {
			s.cores++
		}
	}
	if at := openMSR(filepath.Join(t.Dev, "cpu", "0", "msr")); at != nil {
		if tsc, ok := at(msrTSC); ok {
			s.tsc, s.pkg = tsc, map[string]uint64{}
			for _, state := range packageStates {
				if v, ok := at(state.msr); ok {
					s.pkg[state.name] = v
				}
			}
		}
		at(-1)
	}
	return s
}

// Sample takes a reading: called once a minute. What happened since the last one becomes a line of the history.
func (t *Tuner) Sample(now time.Time) {
	s := t.takeSample(now)
	t.mu.Lock()
	defer t.mu.Unlock()
	last := t.last
	t.last = &s
	if last == nil {
		return
	}
	elapsed := s.at.Sub(last.at).Seconds()
	// a clock set back, or a box that slept: no line for that moment
	// the wall clock too: the other one stops while the box sleeps, and the energy counter may not
	if wall := s.at.Round(0).Sub(last.at.Round(0)).Seconds(); elapsed < 1 || elapsed > 600 || wall < 1 || wall > 600 {
		return
	}
	reading := Reading{At: s.at}
	energy := s.energy
	if energy < last.energy {
		energy += s.span
	}
	if s.hasPower && last.hasPower && energy >= last.energy {
		w := (energy - last.energy) / 1e6 / elapsed
		reading.Watts = &w
	}
	t.readings = append(t.readings, reading)
	if len(t.readings) > history {
		t.readings = t.readings[len(t.readings)-history:]
	}
	t.cores, t.pkg = nil, nil
	if s.cores > 0 && s.cores == last.cores {
		for _, name := range s.order {
			share := (s.idle[name] - last.idle[name]) / 1e6 / elapsed / float64(s.cores)
			if share >= 0 && share <= 1.05 {
				t.cores = append(t.cores, Share{Name: name, Share: min(share, 1)})
			}
		}
	}
	if s.pkg != nil && last.pkg != nil && s.tsc > last.tsc {
		ticks := float64(s.tsc - last.tsc)
		for _, state := range packageStates {
			now, ok := s.pkg[state.name]
			before, was := last.pkg[state.name]
			if !ok || !was || now < before {
				continue
			}
			// a state the processor does not have never counts: it is left out rather than shown at zero for ever
			if share := float64(now-before) / ticks; share > 0 && share <= 1.05 {
				t.pkg = append(t.pkg, Share{Name: state.name, Share: min(share, 1)})
			} else if now > 0 {
				t.pkg = append(t.pkg, Share{Name: state.name, Share: 0})
			}
		}
	}
}

// monitor is what the readings say, with the parts of the list counted now. The caller holds mu.
func (t *Tuner) monitor(items []Item) *Monitor {
	m := &Monitor{History: append([]Reading{}, t.readings...), Cores: t.cores, Package: t.pkg}
	for _, item := range items {
		if item.Kind == "system" || !item.Saving {
			continue
		}
		m.Allowed++
		if item.Status == "suspended" {
			m.Asleep++
		}
	}
	return m
}
