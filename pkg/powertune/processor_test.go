package powertune

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func putFile(t *testing.T, text string, parts ...string) {
	t.Helper()
	path := filepath.Join(parts...)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// processorBox is box with governors on its two policies and intel_pstate's turbo.
func processorBox(t *testing.T) (*Tuner, string) {
	t.Helper()
	tuner, sys := box(t)
	for _, policy := range []string{"policy0", "policy1"} {
		putFile(t, "powersave", sys, "devices", "system", "cpu", "cpufreq", policy, "scaling_governor")
		putFile(t, "performance powersave", sys, "devices", "system", "cpu", "cpufreq", policy, "scaling_available_governors")
	}
	putFile(t, "0", sys, "devices", "system", "cpu", "intel_pstate", "no_turbo")
	tuner.Dev = filepath.Join(sys, "dev")
	return tuner, sys
}

func TestTheGovernorAndTheTurboAreSetOnTheWholeProcessorAndTakenBack(t *testing.T) {
	tuner, sys := processorBox(t)
	cpu := tuner.Status().CPU
	if cpu == nil || cpu.Governor != "powersave" || strings.Join(cpu.Governors, " ") != "performance powersave" || cpu.Turbo == nil || !*cpu.Turbo || cpu.GovernorChosen || cpu.TurboChosen {
		t.Fatalf("%+v", cpu)
	}
	for _, bad := range []string{"ondemand", "../x", "Performance"} {
		if err := tuner.SetGovernor(bad); !errors.Is(err, ErrGovernor) {
			t.Errorf("governor %q: %v", bad, err)
		}
	}
	if err := tuner.SetTurbo("maybe"); !errors.Is(err, ErrTurbo) {
		t.Errorf("turbo: %v", err)
	}

	if err := tuner.SetGovernor("performance"); err != nil {
		t.Fatal(err)
	}
	if err := tuner.SetTurbo("off"); err != nil {
		t.Fatal(err)
	}
	governor := filepath.Join(sys, "devices", "system", "cpu", "cpufreq", "policy1", "scaling_governor")
	turbo := filepath.Join(sys, "devices", "system", "cpu", "intel_pstate", "no_turbo")
	if content(t, governor) != "performance" || content(t, turbo) != "1" {
		t.Fatalf("%s %s", content(t, governor), content(t, turbo))
	}
	if cpu := tuner.Status().CPU; *cpu.Turbo || !cpu.TurboChosen || !cpu.GovernorChosen {
		t.Fatalf("%+v", cpu)
	}

	// a boot forgets both; the start of the box writes them again
	_ = os.WriteFile(governor, []byte("powersave\n"), 0o644)
	_ = os.WriteFile(turbo, []byte("0\n"), 0o644)
	_ = os.Remove(tuner.marker())
	if errs := tuner.Apply(); len(errs) != 0 || content(t, governor) != "performance" || content(t, turbo) != "1" {
		t.Fatalf("%v %s %s", errs, content(t, governor), content(t, turbo))
	}

	if err := tuner.Restore(); err != nil {
		t.Fatal(err)
	}
	if content(t, governor) != "powersave" || content(t, turbo) != "0" {
		t.Fatalf("not as they were: %s %s", content(t, governor), content(t, turbo))
	}
	if cpu := tuner.Status().CPU; cpu.GovernorChosen || cpu.TurboChosen {
		t.Fatalf("%+v", cpu)
	}
}

// The other drivers count "boost" where intel_pstate counts "no turbo"; a machine with one governor offers no choice of it.
func TestTheTurboOfTheOtherDriversAndAMachineWithOneGovernor(t *testing.T) {
	tuner, sys := box(t)
	putFile(t, "1", sys, "devices", "system", "cpu", "cpufreq", "boost")
	putFile(t, "schedutil", sys, "devices", "system", "cpu", "cpufreq", "policy0", "scaling_governor")
	putFile(t, "schedutil", sys, "devices", "system", "cpu", "cpufreq", "policy0", "scaling_available_governors")
	cpu := tuner.Status().CPU
	if cpu.Turbo == nil || !*cpu.Turbo || cpu.Governor != "" || len(cpu.Governors) != 0 {
		t.Fatalf("%+v", cpu)
	}
	if err := tuner.SetTurbo("off"); err != nil || content(t, sys, "devices", "system", "cpu", "cpufreq", "boost") != "0" {
		t.Fatalf("%v", err)
	}
	if err := tuner.SetTurbo(""); err != nil || content(t, sys, "devices", "system", "cpu", "cpufreq", "boost") != "1" {
		t.Fatalf("%v", err)
	}
	if err := tuner.SetGovernor("schedutil"); !errors.Is(err, ErrGovernor) {
		t.Fatalf("%v", err)
	}
}

// fakeMSR stands for the msr device: each register answers its own value, the others refuse.
func fakeMSR(t *testing.T, values *map[int64]uint64) {
	t.Helper()
	previous := openMSR
	openMSR = func(string) func(int64) (uint64, bool) {
		return func(register int64) (uint64, bool) {
			v, ok := (*values)[register]
			return v, ok
		}
	}
	t.Cleanup(func() { openMSR = previous })
}

// A reading a minute: the power of the package, where the cores' time went, and the package's own states.
func TestAMinuteOfTheMachineIsReadFromItsCounters(t *testing.T) {
	tuner, sys := processorBox(t)
	energy := filepath.Join(sys, "class", "powercap", "intel-rapl", "intel-rapl:0", "energy_uj")
	idle := func(cpu, state, name string, us int) {
		putFile(t, name, sys, "devices", "system", "cpu", cpu, "cpuidle", state, "name")
		putFile(t, fmt.Sprint(us), sys, "devices", "system", "cpu", cpu, "cpuidle", state, "time")
	}
	registers := map[int64]uint64{}
	fakeMSR(t, &registers)
	set := func(uj, poll, c1, c10 int, tsc, pc2, pc9 uint64) {
		putFile(t, fmt.Sprint(uj), energy)
		for _, cpu := range []string{"cpu0", "cpu1"} {
			idle(cpu, "state0", "POLL", poll)
			idle(cpu, "state1", "C1", c1)
			idle(cpu, "state2", "C10", c10)
		}
		registers = map[int64]uint64{msrTSC: tsc, 0x60D: pc2, 0x631: pc9, 0x632: 0}
	}
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	set(1_000_000, 0, 0, 0, 1000, 0, 0)
	tuner.Sample(start)
	if m := tuner.Status().Monitor; len(m.History) != 0 {
		t.Fatalf("a line before two readings: %+v", m)
	}
	// a minute later: 30 J more, each core 6 s in C1 and 48 s in C10, the package a tenth in C2 and seven tenths in C9
	set(31_000_000, 5_000_000, 6_000_000, 48_000_000, 601_000, 60_000, 420_000)
	tuner.Sample(start.Add(time.Minute))
	m := tuner.Status().Monitor
	if len(m.History) != 1 || m.History[0].Watts == nil || *m.History[0].Watts < 0.49 || *m.History[0].Watts > 0.51 {
		t.Fatalf("%+v", m.History)
	}
	shares := func(list []Share) string {
		var out []string
		for _, s := range list {
			out = append(out, fmt.Sprintf("%s=%.2f", s.Name, s.Share))
		}
		return strings.Join(out, " ")
	}
	if got := shares(m.Cores); got != "C1=0.10 C10=0.80" {
		t.Fatalf("cores: %s", got)
	}
	if got := shares(m.Package); got != "C2=0.10 C9=0.70" {
		t.Fatalf("package: %s", got)
	}

	// a clock set back gives no line, and a day keeps no more than its minutes
	tuner.Sample(start)
	if got := len(tuner.Status().Monitor.History); got != 1 {
		t.Fatalf("%d lines", got)
	}
	for i := 1; i <= history+10; i++ {
		tuner.Sample(start.Add(time.Duration(i) * time.Minute))
	}
	if got := len(tuner.Status().Monitor.History); got != history {
		t.Fatalf("%d lines kept", got)
	}
}

func TestThePartsAllowedToSleepAndAsleepAreCounted(t *testing.T) {
	tuner, sys := processorBox(t)
	for _, id := range []string{"pci:0000:00:14.0", "pci:0000:00:1f.3", "sys:nmi_watchdog"} {
		if err := tuner.Set(id, true); err != nil {
			t.Fatal(err)
		}
	}
	putFile(t, "suspended", sys, "bus", "pci", "devices", "0000:00:14.0", "power", "runtime_status")
	if m := tuner.Status().Monitor; m.Allowed != 2 || m.Asleep != 1 {
		t.Fatalf("%+v", m)
	}
}

func TestAMachineThatCountsNothingStillAnswers(t *testing.T) {
	tuner := &Tuner{Sys: t.TempDir(), Proc: t.TempDir(), Etc: t.TempDir(), Dev: t.TempDir(), State: filepath.Join(t.TempDir(), "s.json"), Sleep: func(time.Duration) {}, After: func(time.Duration, func()) {}}
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	tuner.Sample(start)
	tuner.Sample(start.Add(time.Minute))
	s := tuner.Status()
	if s.CPU != nil || len(s.Monitor.History) != 1 || s.Monitor.History[0].Watts != nil || len(s.Monitor.Cores) != 0 || len(s.Monitor.Package) != 0 {
		t.Fatalf("%+v %+v", s.CPU, s.Monitor)
	}
}

// The performance governor holds the preference; it is written again once another governor is back, and a governor the
// machine stopped offering is forgotten rather than refused for ever.
func TestThePreferenceComesBackAfterThePerformanceGovernorAndAGoneGovernorIsForgotten(t *testing.T) {
	tuner, sys := processorBox(t)
	cpufreq := filepath.Join(sys, "devices", "system", "cpu", "cpufreq")
	for _, policy := range []string{"policy0", "policy1"} {
		putFile(t, "balance_performance", cpufreq, policy, "energy_performance_preference")
		putFile(t, "default performance balance_performance balance_power power", cpufreq, policy, "energy_performance_available_preferences")
	}
	epp := filepath.Join(cpufreq, "policy1", "energy_performance_preference")
	if err := tuner.SetPreference("power"); err != nil {
		t.Fatal(err)
	}
	if err := tuner.SetGovernor("performance"); err != nil {
		t.Fatal(err)
	}
	// what the kernel does under that governor, and a boot: nothing is written against it
	_ = os.WriteFile(epp, []byte("performance\n"), 0o644)
	_ = os.Remove(tuner.marker())
	if errs := tuner.Apply(); len(errs) != 0 || content(t, epp) != "performance" {
		t.Fatalf("%v %s", errs, content(t, epp))
	}
	if err := tuner.SetGovernor(""); err != nil || content(t, epp) != "power" {
		t.Fatalf("%v %s", err, content(t, epp))
	}

	if err := tuner.SetGovernor("performance"); err != nil {
		t.Fatal(err)
	}
	for _, policy := range []string{"policy0", "policy1"} {
		putFile(t, "performance schedutil", cpufreq, policy, "scaling_available_governors")
	}
	if err := tuner.Restore(); err != nil {
		t.Fatal(err)
	}
	if cpu := tuner.Status().CPU; cpu.GovernorChosen || cpu.Chosen || content(t, cpufreq, "policy1", "scaling_governor") != "performance" {
		t.Fatalf("%+v", cpu)
	}
}

// The turbo is kept as a word: the same choice is written the right way round after a change of driver.
func TestTheTurboChosenSurvivesAChangeOfDriver(t *testing.T) {
	tuner, sys := processorBox(t)
	if err := tuner.SetTurbo("off"); err != nil {
		t.Fatal(err)
	}
	cpu := filepath.Join(sys, "devices", "system", "cpu")
	_ = os.RemoveAll(filepath.Join(cpu, "intel_pstate"))
	putFile(t, "1", cpu, "cpufreq", "boost")
	_ = os.Remove(tuner.marker())
	if errs := tuner.Apply(); len(errs) != 0 || content(t, cpu, "cpufreq", "boost") != "0" {
		t.Fatalf("%v %s", errs, content(t, cpu, "cpufreq", "boost"))
	}
	if err := tuner.SetTurbo(""); err != nil || content(t, cpu, "cpufreq", "boost") != "1" {
		t.Fatalf("%v %s", err, content(t, cpu, "cpufreq", "boost"))
	}
}

// The energy counter starts again at its range, and a core taken offline keeps counters that no longer move.
func TestACounterThatStartsAgainAndACoreTakenOffline(t *testing.T) {
	tuner, sys := processorBox(t)
	rapl := filepath.Join(sys, "class", "powercap", "intel-rapl", "intel-rapl:0")
	cpus := filepath.Join(sys, "devices", "system", "cpu")
	putFile(t, "1000000000", rapl, "max_energy_range_uj")
	set := func(uj, c1 int) {
		putFile(t, fmt.Sprint(uj), rapl, "energy_uj")
		putFile(t, "C1", cpus, "cpu0", "cpuidle", "state1", "name")
		putFile(t, fmt.Sprint(c1), cpus, "cpu0", "cpuidle", "state1", "time")
	}
	putFile(t, "C1", cpus, "cpu1", "cpuidle", "state1", "name")
	putFile(t, "5", cpus, "cpu1", "cpuidle", "state1", "time")
	putFile(t, "0", cpus, "cpu1", "online")
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	set(999_000_000, 0)
	tuner.Sample(start)
	set(29_000_000, 30_000_000)
	tuner.Sample(start.Add(time.Minute))
	m := tuner.Status().Monitor
	if len(m.History) != 1 || m.History[0].Watts == nil || *m.History[0].Watts < 0.49 || *m.History[0].Watts > 0.51 {
		t.Fatalf("%+v", m.History)
	}
	if len(m.Cores) != 1 || m.Cores[0].Share < 0.49 || m.Cores[0].Share > 0.51 {
		t.Fatalf("%+v", m.Cores)
	}
}
