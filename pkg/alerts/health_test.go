package alerts

import (
	"context"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func count(v int64) *int64 { return &v }

func sentences(alerts []alert) []string {
	var out []string
	for _, a := range alerts {
		out = append(out, a.key+" "+a.sentence)
	}
	slices.Sort(out)
	return out
}

func TestWhatTheDisksHealthShows(t *testing.T) {
	hdd := diskHealth{Name: "sdb", Serial: "WD-1", Model: "WDC WD40", Rotational: true, Temperature: 51, State: "ok", Reallocated: count(8), Pending: count(0), Uncorrectable: count(0)}
	nvme := diskHealth{Name: "nvme0n1", Serial: "N1", Model: "Samsung 980", Temperature: 64, State: "ok", MediaErrors: count(2)}
	usb := diskHealth{Name: "sdc", Serial: "U1", Model: "Elements", Rotational: true, State: "unreadable"}
	before := map[string]known{
		"WD-1": {Readable: true, Counts: map[string]int64{"reallocated": 3, "pending": 1, "uncorrectable": 0}},
		"N1":   {Readable: true, Counts: map[string]int64{"media_errors": 2}},
		"U1":   {Readable: true, Misses: 1},
		"GONE": {Readable: true, Counts: map[string]int64{"reallocated": 1}},
	}
	// two enclosures that give the same serial: neither is followed
	twins := []diskHealth{{Name: "sdx", Serial: "TWIN", Temperature: 99, State: "ok"}, {Name: "sdy", Serial: "TWIN", Temperature: 30, State: "ok"}}

	raise, resolve, rises, after := healthAlerts(before, append([]diskHealth{usb, nvme, hdd, {Name: "sdz", State: "ok", Temperature: 99}}, twins...), 50, 70)

	if len(rises) != 1 || rises[0].key != "disk:WD-1:reallocated:8" || rises[0].previous != 3 || rises[0].counter != "reallocated" ||
		rises[0].sentence != "Disk sdb (WDC WD40) has 8 reallocated sectors, up from 3: copy its data elsewhere and plan to replace it." {
		t.Errorf("rises %+v", rises)
	}
	if got, want := sentences(raise), []string{
		"disk:U1:unreadable The SMART of disk sdc (Elements) can no longer be read: check its cable, its enclosure or its power.",
		"disk:WD-1:temp Disk sdb (WDC WD40) is at 51 °C, at or above the 50 °C set for a hard disk: check its cooling.",
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("raised %q, want %q", got, want)
	}
	// the SSD at 64 °C is 6 under its 70: cool again; the counts that went down raise nothing
	if got, want := sentences(resolve), []string{
		"disk:N1:temp Resolved: disk nvme0n1 (Samsung 980) is back to 64 °C.",
		"disk:N1:unreadable Resolved: the SMART of disk nvme0n1 (Samsung 980) can be read again.",
		"disk:WD-1:unreadable Resolved: the SMART of disk sdb (WDC WD40) can be read again.",
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("resolved %q, want %q", got, want)
	}
	want := map[string]known{
		"WD-1": {Readable: true, Counts: map[string]int64{"reallocated": 8, "pending": 0, "uncorrectable": 0}},
		"N1":   {Readable: true, Counts: map[string]int64{"media_errors": 2}},
		"U1":   {Readable: true, Misses: 2},
		"GONE": {Readable: true, Counts: map[string]int64{"reallocated": 1}},
	}
	if !reflect.DeepEqual(after, want) {
		t.Errorf("kept %+v, want %+v", after, want)
	}
}

func TestADiskNeverReadOrAsleepOrMissedOnceIsNotToldUnreadable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before known
		state  string
	}{
		{"never read: a USB bridge that passes no SMART", known{Misses: 5}, "unreadable"},
		{"one look only: a disk spinning up", known{Readable: true}, "unreadable"},
		{"asleep", known{Readable: true, Misses: 1}, "asleep"},
		{"no SMART", known{Readable: true}, "no_smart"},
	} {
		raise, _, _, after := healthAlerts(map[string]known{"S": tc.before}, []diskHealth{{Name: "sdb", Serial: "S", State: tc.state}}, 50, 70)
		if len(raise) != 0 || after["S"].Readable != tc.before.Readable {
			t.Errorf("%s: raised %+v, kept %+v", tc.name, raise, after["S"])
		}
	}
}

func TestATemperatureBetweenTheThresholdAndFiveUnderSaysNothing(t *testing.T) {
	for temp, want := range map[int]string{0: "", 49: "", 46: "", 45: "resolve", 50: "raise"} {
		raise, resolve, _, _ := healthAlerts(nil, []diskHealth{{Name: "sdb", Serial: "S", Rotational: true, Temperature: temp, State: "asleep"}}, 50, 70)
		got := ""
		if len(raise) > 0 {
			got = "raise"
		} else if len(resolve) > 0 {
			got = "resolve"
		}
		if got != want {
			t.Errorf("%d °C: %q, want %q", temp, got, want)
		}
	}
}

func TestPollingTheDisksHealth(t *testing.T) {
	h, o, now := newHub(t)
	runtimePath := t.TempDir()
	h.RuntimePath = func() string { return runtimePath }
	f := newLocalStorage(t, runtimePath)
	poll := func(disks []diskHealth) {
		t.Helper()
		f.mu.Lock()
		f.health = disks
		f.mu.Unlock()
		h.pollHealth(context.Background())
		h.sending.Wait()
	}
	hot := func(temp int, reallocated int64) []diskHealth {
		return []diskHealth{{Name: "sdb", Serial: "WD-1", Model: "WDC", Rotational: true, Temperature: temp, State: "ok", Reallocated: count(reallocated)}}
	}
	address := "\nhttp://192.168.1.20"

	poll(nil) // an older LocalStorage: 404, nothing kept
	if _, err := os.Stat(h.healthPath()); !os.IsNotExist(err) {
		t.Fatalf("disk-health.json written for a LocalStorage that did not answer: %v", err)
	}
	poll(hot(40, 0)) // the first look only learns the counts
	poll(hot(52, 0))
	poll(hot(53, 0)) // still hot: counted, not sent again
	*now = now.Add(15 * 60e9)
	// the core restarts: the counts are read back from the file
	h2 := New(h.Root)
	h2.Now, h2.Hostname, h2.Address, h2.Send, h2.RuntimePath = h.Now, h.Hostname, h.Address, h.Send, h.RuntimePath
	h2.sent = h.sent
	h2.pollHealth(context.Background())
	h = h2
	poll(hot(44, 2))
	// every channel down: the rise to 5 is kept for the next look, not lost
	o.fail[phone], o.fail[mail] = errors.New("down"), errors.New("down")
	poll(hot(44, 5))
	delete(o.fail, phone)
	delete(o.fail, mail)
	poll(hot(44, 5))

	got := o.texts(phone)
	want := []string{
		"Disk sdb (WDC) is at 52 °C, at or above the 50 °C set for a hard disk: check its cooling." + address,
		"Resolved: disk sdb (WDC) is back to 44 °C." + address,
		"Disk sdb (WDC) has 2 reallocated sectors, up from 0: copy its data elsewhere and plan to replace it." + address,
		"Disk sdb (WDC) has 5 reallocated sectors, up from 2: copy its data elsewhere and plan to replace it." + address,
	}
	// the sends of one look go out together, in no set order
	slices.Sort(got)
	slices.Sort(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("sent %q, want %q", got, want)
	}
}

func TestNoDiskIsReadWithNobodyToTell(t *testing.T) {
	h, o, _ := newHub(t)
	runtimePath := t.TempDir()
	h.RuntimePath = func() string { return runtimePath }
	f := newLocalStorage(t, runtimePath)
	f.health = []diskHealth{{Name: "sdb", Serial: "S", Rotational: true, Temperature: 60, State: "ok"}}
	if _, err := h.Update(Change{Categories: map[string]bool{Disks: false}}); err != nil {
		t.Fatal(err)
	}

	h.pollHealth(context.Background())
	h.sending.Wait()

	if _, err := os.Stat(h.healthPath()); !os.IsNotExist(err) || len(o.texts(phone)) != 0 {
		t.Fatalf("read with the disks' alerts off: %v, sent %q", err, o.texts(phone))
	}
}

func TestTheTemperatureThresholds(t *testing.T) {
	h, _, _ := newHub(t)
	if c := h.load(); c.DiskTempHDD != 50 || c.DiskTempSSD != 70 {
		t.Fatalf("a file without them: %d / %d, want 50 / 70", c.DiskTempHDD, c.DiskTempSSD)
	}
	status, err := h.Update(Change{DiskTempHDD: new(45), DiskTempSSD: new(80)})
	if err != nil || status.DiskTempHDD != 45 || status.DiskTempSSD != 80 {
		t.Fatalf("PUT answered %+v, %v", status, err)
	}
	for _, c := range []Change{{DiskTempHDD: new(34)}, {DiskTempHDD: new(71)}, {DiskTempSSD: new(39)}, {DiskTempSSD: new(91)}} {
		if _, err := h.Update(c); err == nil {
			t.Errorf("%+v accepted", c)
		}
	}
	writeConfigFile(t, h, `{"channels":[],"disk_threshold":90,"disk_temp_hdd":200,"disk_temp_ssd":60}`)
	if c := h.load(); c.DiskTempHDD != 50 || c.DiskTempSSD != 60 || c.DiskThreshold != 90 {
		t.Fatalf("a threshold out of bounds: %+v, want the default for it alone", c)
	}
}

// nvmeOf is an NVMe disk whose health log reads as given.
func nvmeOf(warning, spare, threshold, used int64) diskHealth {
	return diskHealth{Name: "nvme0n1", Serial: "N1", Model: "Samsung 980", State: "ok",
		CriticalWarning: count(warning), AvailableSpare: count(spare), AvailableSpareThreshold: count(threshold), PercentageUsed: count(used)}
}

func TestWhatAnNVMeDisksHealthLogRaises(t *testing.T) {
	for _, tc := range []struct {
		name string
		disk diskHealth
		want []string // the keys raised, without "disk:N1:"
	}{
		{"healthy, a real Samsung's numbers", nvmeOf(0, 100, 10, 16), nil},
		{"a real warning: volatile memory backup failed", nvmeOf(16, 100, 10, 0), []string{"warning:10"}},
		{"spare under its threshold", nvmeOf(0, 5, 10, 0), []string{"spare"}},
		{"spare at its threshold", nvmeOf(0, 10, 10, 0), nil},
		{"a threshold of 0, as an Intel Optane's", nvmeOf(0, 100, 0, 0), nil},
		{"the spare bit alone", nvmeOf(1, 100, 10, 0), []string{"spare"}},
		{"the spare and its bit are one alert", nvmeOf(1, 5, 10, 0), []string{"spare"}},
		{"every other bit", nvmeOf(0xfe, 100, 10, 0), []string{"warning:10", "warning:2", "warning:20", "warning:4", "warning:40", "warning:8", "warning:80"}},
		{"89 % used", nvmeOf(0, 100, 10, 89), nil},
		{"90 % used", nvmeOf(0, 100, 10, 90), []string{"wear:90"}},
		{"past 100 at first sight: the 100 alone", nvmeOf(0, 100, 10, 104), []string{"wear:100"}},
	} {
		raise, _, rises, _ := healthAlerts(nil, []diskHealth{tc.disk}, 50, 70)
		for _, r := range rises {
			raise = append(raise, r.alert)
		}
		var got []string
		for _, a := range raise {
			got = append(got, strings.TrimPrefix(a.key, "disk:N1:"))
		}
		slices.Sort(got)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: raised %q, want %q", tc.name, got, tc.want)
		}
	}
}

// each bit resolves on its own, the two unnamed ones too
func TestAClearedWarningBitIsResolvedAlone(t *testing.T) {
	_, resolve, _, _ := healthAlerts(nil, []diskHealth{nvmeOf(0x80, 100, 10, 0)}, 50, 70)
	cleared := map[string]bool{}
	for _, a := range resolve {
		cleared[a.key] = true
	}
	if !cleared["disk:N1:warning:40"] || cleared["disk:N1:warning:80"] {
		t.Errorf("resolved %+v", resolve)
	}
}

// an ATA disk, or a LocalStorage that does not send the log: nothing raised, resolved or forgotten
func TestADiskWithoutAnNVMeLogSaysNothingOfIt(t *testing.T) {
	before := map[string]known{"N1": {Counts: map[string]int64{"wear": 90}}}
	raise, resolve, rises, after := healthAlerts(before, []diskHealth{{Name: "nvme0n1", Serial: "N1", State: "ok"}}, 50, 70)
	if len(raise) != 0 || len(rises) != 0 || len(resolve) != 1 || resolve[0].key != "disk:N1:unreadable" || after["N1"].Counts["wear"] != 90 {
		t.Errorf("raised %+v %+v, resolved %+v, kept %+v", raise, rises, resolve, after["N1"])
	}
}

func TestWearIsToldOncePerLevel(t *testing.T) {
	before := map[string]known{}
	var told []string
	for _, used := range []int64{89, 91, 95, 100, 104, 99} {
		_, _, rises, after := healthAlerts(before, []diskHealth{nvmeOf(0, 100, 10, used)}, 50, 70)
		for _, r := range rises {
			told = append(told, r.sentence)
		}
		before = after
	}
	want := []string{
		"Disk nvme0n1 (Samsung 980) has used 91 % of the life its maker rates it for: plan to replace it.",
		"Disk nvme0n1 (Samsung 980) has used 100 % of the life its maker rates it for: copy its data elsewhere and replace it.",
	}
	if !reflect.DeepEqual(told, want) {
		t.Errorf("told %q, want %q", told, want)
	}
}

func TestPollingAnNVMeDisk(t *testing.T) {
	h, o, _ := newHub(t)
	runtimePath := t.TempDir()
	h.RuntimePath = func() string { return runtimePath }
	f := newLocalStorage(t, runtimePath)
	poll := func(d diskHealth) {
		t.Helper()
		f.mu.Lock()
		f.health = []diskHealth{d}
		f.mu.Unlock()
		h.pollHealth(context.Background())
		h.sending.Wait()
	}

	// every channel down: the wear level waits for the next look
	o.fail[phone], o.fail[mail] = errors.New("down"), errors.New("down")
	poll(nvmeOf(0, 100, 10, 92))
	delete(o.fail, phone)
	delete(o.fail, mail)
	poll(nvmeOf(16, 100, 10, 92))
	poll(nvmeOf(16, 100, 10, 93))
	poll(diskHealth{Name: "nvme0n1", Serial: "N1", State: "ok"}) // an older LocalStorage: no "resolved"
	poll(nvmeOf(0, 100, 10, 93))

	address := "\nhttp://192.168.1.20"
	got := o.texts(phone)
	want := []string{
		"Disk nvme0n1 (Samsung 980) has used 92 % of the life its maker rates it for: plan to replace it." + address,
		"Disk nvme0n1 (Samsung 980) reports a critical warning, volatile memory backup failed: a power cut could lose data, plan to replace it." + address,
		"Resolved: disk nvme0n1 (Samsung 980) no longer reports this critical warning: volatile memory backup failed." + address,
	}
	slices.Sort(got)
	slices.Sort(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("sent %q, want %q", got, want)
	}
}
