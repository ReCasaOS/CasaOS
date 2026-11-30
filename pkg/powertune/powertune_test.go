package powertune

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// box is a machine with a USB controller, a network card, an audio device, a host bridge and a SATA controller whose
// port ata1 holds a disk and ata2 nothing.
func box(t *testing.T) (*Tuner, string) {
	t.Helper()
	sys := t.TempDir()
	put := func(text string, parts ...string) {
		t.Helper()
		path := filepath.Join(append([]string{sys}, parts...)...)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pci := func(address, class, device string) {
		put("0x"+class, "bus", "pci", "devices", address, "class")
		put("0x8086", "bus", "pci", "devices", address, "vendor")
		put("0x"+device, "bus", "pci", "devices", address, "device")
		put("on", "bus", "pci", "devices", address, "power", "control")
		put("active", "bus", "pci", "devices", address, "power", "runtime_status")
	}
	pci("0000:00:14.0", "0c0330", "a36d") // USB
	pci("0000:00:1f.6", "020000", "15bb") // network: never offered
	pci("0000:00:1f.3", "040300", "a348") // audio
	pci("0000:00:00.0", "060000", "3ec2") // host bridge: never offered
	pci("0000:00:17.0", "010601", "a352") // SATA: the controller is not offered, its unused ports are
	for _, port := range []string{"ata1", "ata2"} {
		put("on", "bus", "pci", "devices", "0000:00:17.0", port, "power", "control")
		put("active", "bus", "pci", "devices", "0000:00:17.0", port, "power", "runtime_status")
	}
	put("", "bus", "pci", "devices", "0000:00:17.0", "ata1", "host0", "target0:0:0", "x")
	put("", "bus", "pci", "devices", "0000:00:17.0", "ata2", "host1", "x")
	for _, policy := range []string{"policy0", "policy1"} {
		put("balance_performance", "devices", "system", "cpu", "cpufreq", policy, "energy_performance_preference")
		put("default performance balance_performance balance_power power", "devices", "system", "cpu", "cpufreq", policy, "energy_performance_available_preferences")
	}
	// a USB controller with a network adapter plugged into it, and a USB4 one: never offered
	pci("0000:00:0d.0", "0c0330", "9a13")
	put("", "bus", "pci", "devices", "0000:00:0d.0", "usb3", "3-1", "3-1:1.0", "net", "eth1", "x")
	pci("0000:00:0d.2", "0c0340", "9a1b")
	// the chipset parts PowerTOP also puts to sleep, and a PCI bridge, which is never offered
	pci("0000:00:14.2", "050000", "a36f")
	pci("0000:00:1f.0", "060100", "a306")
	pci("0000:00:1c.0", "060400", "a338")
	proc := filepath.Join(sys, "proc")
	put("1", "proc", "sys", "kernel", "nmi_watchdog")
	put("500", "proc", "sys", "vm", "dirty_writeback_centisecs")
	return &Tuner{
		Sys: sys, Proc: proc, Etc: filepath.Join(sys, "etc"), State: filepath.Join(t.TempDir(), "db", "power-tuning.json"),
		Sleep: func(time.Duration) {}, After: func(time.Duration, func()) {},
	}, sys
}

func content(t *testing.T, parts ...string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(parts...))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func TestOnlyWhatIsSafeToTryIsOffered(t *testing.T) {
	tuner, _ := box(t)
	var got []string
	for _, item := range tuner.Status().Items {
		got = append(got, item.Kind+" "+item.ID)
		if item.Saving || item.Chosen {
			t.Errorf("%s: on before anything was chosen", item.ID)
		}
	}
	want := "usb-controller pci:0000:00:14.0|sata-port ata:0000:00:17.0/ata2|pci pci:0000:00:14.2|pci pci:0000:00:1f.0|pci pci:0000:00:1f.3|system sys:nmi_watchdog|system sys:writeback"
	if strings.Join(got, "|") != want {
		t.Fatalf("offered %v", got)
	}
	// what is not listed cannot be set by naming it
	for _, id := range []string{"pci:0000:00:1f.6", "pci:0000:00:17.0", "pci:0000:00:00.0", "ata:0000:00:17.0/ata1", "pci:0000:00:0d.0", "pci:0000:00:0d.2", "ata:0000:00:14.0/ata2", "pci:0000:00:1c.0", "sys:panic", "sys:../x", "pci:../../x", "ata:0000:00:17.0/../ata2", "usb:1-1", "nothing"} {
		if err := tuner.Set(id, true); !errors.Is(err, ErrUnknown) {
			t.Errorf("%s: %v", id, err)
		}
	}
}

func TestAChoiceIsWrittenKeptAndTakenBack(t *testing.T) {
	tuner, sys := box(t)
	control := []string{sys, "bus", "pci", "devices", "0000:00:14.0", "power", "control"}
	if err := tuner.Set("pci:0000:00:14.0", true); err != nil {
		t.Fatal(err)
	}
	if content(t, control...) != "auto" {
		t.Fatal("not written")
	}
	if item := tuner.Status().Items[0]; !item.Saving || !item.Chosen {
		t.Fatalf("%+v", item)
	}

	// a boot forgets it; the start of the box writes it again
	if err := os.WriteFile(filepath.Join(control...), []byte("on\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(tuner.marker()) // the trial ended: two minutes passed
	if errs := tuner.Apply(); len(errs) != 0 || content(t, control...) != "auto" {
		t.Fatalf("%v %s", errs, content(t, control...))
	}

	if err := tuner.Set("pci:0000:00:14.0", false); err != nil {
		t.Fatal(err)
	}
	if content(t, control...) != "on" || tuner.Status().Items[0].Chosen {
		t.Fatal("not taken back")
	}
	// and the start of the box no longer touches it
	_ = os.Remove(tuner.marker()) // the trial ended: two minutes passed
	if errs := tuner.Apply(); len(errs) != 0 || content(t, control...) != "on" {
		t.Fatal("written again after it was taken back")
	}
}

func TestAnotherDeviceAtTheSameAddressIsLeftAlone(t *testing.T) {
	tuner, sys := box(t)
	if err := tuner.Set("pci:0000:00:1f.3", true); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(sys, "bus", "pci", "devices", "0000:00:1f.3")
	_ = os.WriteFile(filepath.Join(base, "device"), []byte("0xffff\n"), 0o644)
	_ = os.WriteFile(filepath.Join(base, "power", "control"), []byte("on\n"), 0o644)
	_ = os.Remove(tuner.marker()) // the trial ended: two minutes passed
	if errs := tuner.Apply(); len(errs) != 0 || content(t, base, "power", "control") != "on" {
		t.Fatalf("a different device was set: %v", errs)
	}
}

func TestAnUnusedSATAPortSleepsAndOneThatGetsADiskIsForgotten(t *testing.T) {
	tuner, sys := box(t)
	id := "ata:0000:00:17.0/ata2"
	if err := tuner.Set(id, true); err != nil {
		t.Fatal(err)
	}
	port := filepath.Join(sys, "bus", "pci", "devices", "0000:00:17.0", "ata2")
	if content(t, port, "power", "control") != "auto" {
		t.Fatal("not written")
	}
	// a disk is plugged into it: it is no longer offered, nor written at the start
	if err := os.MkdirAll(filepath.Join(port, "host1", "target1:0:0"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(port, "power", "control"), []byte("on\n"), 0o644)
	_ = os.Remove(tuner.marker()) // the trial ended: two minutes passed
	if errs := tuner.Apply(); len(errs) != 0 || content(t, port, "power", "control") != "on" {
		t.Fatal("a port in use was set")
	}
	if err := tuner.Set(id, false); err != nil {
		t.Fatalf("a choice whose device left cannot be forgotten: %v", err)
	}
}

func TestTheProcessorPreferenceIsSetOnEveryCoreAndTakenBack(t *testing.T) {
	tuner, sys := box(t)
	cpu := tuner.Status().CPU
	if cpu == nil || cpu.Preference != "balance_performance" || strings.Join(cpu.Available, " ") != "performance balance_performance balance_power power" {
		t.Fatalf("%+v", cpu)
	}
	for _, bad := range []string{"turbo", "default", "../x"} {
		if err := tuner.SetPreference(bad); !errors.Is(err, ErrPreference) {
			t.Errorf("%s: %v", bad, err)
		}
	}
	if err := tuner.SetPreference("balance_power"); err != nil {
		t.Fatal(err)
	}
	if err := tuner.SetPreference("power"); err != nil {
		t.Fatal(err)
	}
	for _, policy := range []string{"policy0", "policy1"} {
		if got := content(t, sys, "devices", "system", "cpu", "cpufreq", policy, "energy_performance_preference"); got != "power" {
			t.Fatalf("%s: %s", policy, got)
		}
	}
	// taken back to what the machine had before the first change, not the one in between
	if err := tuner.Restore(); err != nil {
		t.Fatal(err)
	}
	if got := content(t, sys, "devices", "system", "cpu", "cpufreq", "policy1", "energy_performance_preference"); got != "balance_performance" {
		t.Fatalf("%s", got)
	}
}

func TestRestoreTakesEveryChoiceBack(t *testing.T) {
	tuner, sys := box(t)
	for _, id := range []string{"pci:0000:00:14.0", "ata:0000:00:17.0/ata2", "pci:0000:00:1f.3"} {
		if err := tuner.Set(id, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := tuner.Restore(); err != nil {
		t.Fatal(err)
	}
	for _, item := range tuner.Status().Items {
		if item.Saving || item.Chosen {
			t.Errorf("%s still on", item.ID)
		}
	}
	if content(t, sys, "bus", "pci", "devices", "0000:00:17.0", "ata2", "power", "control") != "on" {
		t.Fatal("the port was not taken back")
	}
}

func TestAMachineWithoutAnyOfItShowsNothing(t *testing.T) {
	tuner := &Tuner{Sys: t.TempDir(), Proc: t.TempDir(), Etc: t.TempDir(), State: filepath.Join(t.TempDir(), "s.json"), Sleep: func(time.Duration) {}, After: func(time.Duration, func()) {}}
	s := tuner.Status()
	if len(s.Items) != 0 || s.CPU != nil || s.PackageWatts != nil {
		t.Fatalf("%+v", s)
	}
	if err := tuner.SetPreference("power"); !errors.Is(err, ErrPreference) {
		t.Fatal(err)
	}
}

func TestThePackagePowerIsReadFromTheEnergyCounter(t *testing.T) {
	tuner, sys := box(t)
	counter := filepath.Join(sys, "class", "powercap", "intel-rapl", "intel-rapl:0", "energy_uj")
	if err := os.MkdirAll(filepath.Dir(counter), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(counter, []byte("1000000\n"), 0o600)
	// half a second later the counter is 250 000 µJ further: half a watt
	tuner.Sleep = func(time.Duration) { _ = os.WriteFile(counter, []byte("1250000\n"), 0o600) }
	if w := tuner.Status().PackageWatts; w == nil || *w < 0.49 || *w > 0.51 {
		t.Fatalf("%v", w)
	}
}

// A setting that freezes the machine must not come back at every start: a start that finds the last trial unfinished
// writes nothing, says so, and leaves it to the person.
func TestAStartAfterABoxThatStoppedMidTrialWritesNothing(t *testing.T) {
	tuner, sys := box(t)
	var ends []func()
	tuner.After = func(_ time.Duration, f func()) { ends = append(ends, f) }
	control := filepath.Join(sys, "bus", "pci", "devices", "0000:00:14.0", "power", "control")
	if err := tuner.Set("pci:0000:00:14.0", true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tuner.marker()); err != nil {
		t.Fatal("no marker while the setting is tried")
	}

	// the box freezes and is restarted: the trial never ended
	_ = os.WriteFile(control, []byte("on\n"), 0o644)
	restarted := &Tuner{Sys: sys, Proc: tuner.Proc, Etc: tuner.Etc, State: tuner.State, Sleep: tuner.Sleep, After: func(time.Duration, func()) {}}
	if errs := restarted.Apply(); len(errs) != 1 || content(t, control) != "on" {
		t.Fatalf("written again after a stop mid-trial: %v %s", errs, content(t, control))
	}
	if s := restarted.Status(); !s.Held || !s.Items[0].Chosen || s.Items[0].Saving {
		t.Fatalf("%+v", s)
	}
	// and again at the next start, until the person acts
	again := &Tuner{Sys: sys, Proc: tuner.Proc, Etc: tuner.Etc, State: tuner.State, Sleep: tuner.Sleep, After: func(time.Duration, func()) {}}
	if errs := again.Apply(); len(errs) != 1 || content(t, control) != "on" {
		t.Fatal("the hold did not last a second start")
	}
	if err := again.Restore(); err != nil {
		t.Fatal(err)
	}
	if s := again.Status(); s.Held || s.Items[0].Chosen {
		t.Fatalf("%+v", s)
	}
	if _, err := os.Stat(again.marker()); err == nil {
		t.Fatal("the marker outlived everything being put back")
	}
}

func TestATrialThatEndsLetsTheNextStartWrite(t *testing.T) {
	tuner, sys := box(t)
	var ends []func()
	tuner.After = func(_ time.Duration, f func()) { ends = append(ends, f) }
	control := filepath.Join(sys, "bus", "pci", "devices", "0000:00:14.0", "power", "control")
	if err := tuner.Set("pci:0000:00:14.0", true); err != nil {
		t.Fatal(err)
	}
	if err := tuner.Set("pci:0000:00:1f.3", true); err != nil {
		t.Fatal(err)
	}
	// the first trial's end does not remove the marker of the second
	ends[0]()
	if _, err := os.Stat(tuner.marker()); err != nil {
		t.Fatal("the marker went before the last trial ended")
	}
	ends[1]()
	if _, err := os.Stat(tuner.marker()); err == nil {
		t.Fatal("the marker stayed after the trials")
	}
	_ = os.WriteFile(control, []byte("on\n"), 0o644)
	_ = os.Remove(tuner.marker()) // the trial ended: two minutes passed
	if errs := tuner.Apply(); len(errs) != 0 || content(t, control) != "auto" {
		t.Fatalf("%v", errs)
	}
}

func TestWhatWasNotChosenHereIsNotUndone(t *testing.T) {
	tuner, sys := box(t)
	control := filepath.Join(sys, "bus", "pci", "devices", "0000:00:14.0", "power", "control")
	_ = os.WriteFile(control, []byte("auto\n"), 0o644) // the kernel's own default on this controller
	if err := tuner.Set("pci:0000:00:14.0", false); err != nil || content(t, control) != "auto" {
		t.Fatalf("%v %s", err, content(t, control))
	}
	// chosen here on top of it, then taken back: it goes back to auto, as it was
	if err := tuner.Set("pci:0000:00:14.0", true); err != nil {
		t.Fatal(err)
	}
	if err := tuner.Set("pci:0000:00:14.0", false); err != nil || content(t, control) != "auto" {
		t.Fatalf("%v %s", err, content(t, control))
	}
}

func TestAPreferenceOneCoreRefusesIsPutBackOnTheOthers(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes a read-only file")
	}
	tuner, sys := box(t)
	refusing := filepath.Join(sys, "devices", "system", "cpu", "cpufreq", "policy1", "energy_performance_preference")
	if err := os.Chmod(refusing, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := tuner.SetPreference("power"); err == nil {
		t.Fatal("no error")
	}
	if got := content(t, sys, "devices", "system", "cpu", "cpufreq", "policy0", "energy_performance_preference"); got != "balance_performance" {
		t.Fatalf("policy0 left at %s", got)
	}
	if tuner.Status().CPU.Chosen {
		t.Fatal("kept although it was not written")
	}
}

func TestAFileThatCannotBeReadIsKeptBeside(t *testing.T) {
	tuner, _ := box(t)
	if err := os.MkdirAll(filepath.Dir(tuner.State), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(tuner.State, []byte("{not json"), 0o600)
	if s := tuner.Status(); len(s.Items) == 0 {
		t.Fatal("nothing offered")
	}
	if _, err := os.Stat(tuner.State + ".bad"); err != nil {
		t.Fatal("the file was not kept")
	}
}

// The two settings of the kernel PowerTOP changes: written, kept across a start, and put back to the exact value held before.
func TestTheKernelSettingsAreSetAndPutBackAsTheyWere(t *testing.T) {
	tuner, _ := box(t)
	watchdog := filepath.Join(tuner.Proc, "sys", "kernel", "nmi_watchdog")
	writeback := filepath.Join(tuner.Proc, "sys", "vm", "dirty_writeback_centisecs")
	for _, id := range []string{"sys:nmi_watchdog", "sys:writeback"} {
		if err := tuner.Set(id, true); err != nil {
			t.Fatal(err)
		}
	}
	if content(t, watchdog) != "0" || content(t, writeback) != "1500" {
		t.Fatalf("%s %s", content(t, watchdog), content(t, writeback))
	}
	// a boot puts the kernel's own values back; the start of the box writes ours again
	_ = os.WriteFile(watchdog, []byte("1\n"), 0o644)
	_ = os.WriteFile(writeback, []byte("500\n"), 0o644)
	_ = os.Remove(tuner.marker())
	if errs := tuner.Apply(); len(errs) != 0 || content(t, watchdog) != "0" || content(t, writeback) != "1500" {
		t.Fatalf("%v %s %s", errs, content(t, watchdog), content(t, writeback))
	}
	if err := tuner.Restore(); err != nil {
		t.Fatal(err)
	}
	if content(t, watchdog) != "1" || content(t, writeback) != "500" {
		t.Fatalf("not as they were: %s %s", content(t, watchdog), content(t, writeback))
	}
}

func TestEverythingOfferedIsTurnedOnAtOnceAndNothingElse(t *testing.T) {
	tuner, sys := box(t)
	if err := tuner.SetAll(); err != nil {
		t.Fatal(err)
	}
	for _, item := range tuner.Status().Items {
		if !item.Saving || !item.Chosen {
			t.Errorf("%s not on", item.ID)
		}
	}
	// the network card, the storage controller, the port with a disk and the bridge are as they were
	for _, left := range [][]string{{"0000:00:1f.6"}, {"0000:00:17.0"}, {"0000:00:17.0", "ata1"}, {"0000:00:1c.0"}, {"0000:00:0d.0"}} {
		path := append(append([]string{sys, "bus", "pci", "devices"}, left...), "power", "control")
		if content(t, path...) != "on" {
			t.Errorf("%v was touched", left)
		}
	}
}

func TestOtherToolsThatWriteTheSameSettingsAreTold(t *testing.T) {
	tuner, _ := box(t)
	if got := tuner.Status().Conflicts; len(got) != 0 {
		t.Fatalf("%v", got)
	}
	wants := filepath.Join(tuner.Etc, "systemd", "system", "multi-user.target.wants")
	if err := os.MkdirAll(wants, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, unit := range []string{"powertop.service", "tuned.service", "ssh.service"} {
		_ = os.WriteFile(filepath.Join(wants, unit), nil, 0o644)
	}
	if got := strings.Join(tuner.Status().Conflicts, ","); got != "powertop,tuned" {
		t.Fatalf("%s", got)
	}
}
