package alerts

import (
	"context"
	"errors"
	"os"
	"reflect"
	"slices"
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
