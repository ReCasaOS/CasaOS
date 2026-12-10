package alerts

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/model"
	"github.com/ReCasaOS/CasaOS/pkg/utils/file"
)

// The disks' SMART health (CasaOS#278): every 15 minutes LocalStorage reads each disk's SMART
// afresh (GET /v1/disks/health, never waking a disk asleep), and the hub tells a disk too hot for
// its kind, a count of bad sectors that went up, and SMART that can no longer be read from a disk
// that could be read before; and, from an NVMe disk's health log, its critical warnings, spare
// space under its threshold and its rated life 90 % then 100 % used. Disks go by their serial:
// sdb may be sdc after a reboot.

const (
	healthEvery = 15 * time.Minute
	// HealthFile keeps, by serial, what the next look compares with: the counters last seen and
	// whether the disk's SMART was ever read. The core restarts at every update.
	HealthFile = "/var/lib/casaos/disk-health.json"
	// tempHysteresis: a disk too hot is told cool again only this many degrees under its threshold.
	tempHysteresis = 5
)

// diskHealth is a disk of LocalStorage's GET /v1/disks/health. A counter the disk does not report,
// or an older LocalStorage does not send, is nil; a temperature of 0 is no reading.
type diskHealth struct {
	Name          string `json:"name"`
	Serial        string `json:"serial"`
	Model         string `json:"model"`
	Rotational    bool   `json:"rotational"`
	Temperature   int    `json:"temperature"`
	State         string `json:"state"` // ok, failed, asleep, no_smart or unreadable
	Reallocated   *int64 `json:"reallocated"`
	Pending       *int64 `json:"pending"`
	Uncorrectable *int64 `json:"uncorrectable"`
	MediaErrors   *int64 `json:"media_errors"`
	// the rest of an NVMe disk's health log
	CriticalWarning         *int64 `json:"critical_warning"`
	AvailableSpare          *int64 `json:"available_spare"`
	AvailableSpareThreshold *int64 `json:"available_spare_threshold"`
	PercentageUsed          *int64 `json:"percentage_used"`
}

func (d diskHealth) String() string {
	return disk{Name: d.Name, Model: d.Model}.String()
}

// known is what a serial's previous looks left.
type known struct {
	Readable bool             `json:"readable"`
	Misses   int              `json:"misses,omitempty"` // looks in a row that could not read it
	Counts   map[string]int64 `json:"counts,omitempty"`
}

// unreadableAfter: one look that cannot read a disk is a disk spinning up or a busy USB bridge
// that let smartctl's 6 s go by; two in a row are told.
const unreadableAfter = 2

// counters are the counts that only go up as a disk wears out, by their name in disk-health.json,
// and how a message says them.
var counters = []struct {
	key, words string
	of         func(diskHealth) *int64
}{
	{"reallocated", "reallocated sectors", func(d diskHealth) *int64 { return d.Reallocated }},
	{"pending", "sectors waiting to be reallocated", func(d diskHealth) *int64 { return d.Pending }},
	{"uncorrectable", "uncorrectable sectors", func(d diskHealth) *int64 { return d.Uncorrectable }},
	{"media_errors", "media errors", func(d diskHealth) *int64 { return d.MediaErrors }},
}

// criticalWarnings are the bits of an NVMe disk's critical_warning, but the first (spare under its
// threshold), which is told with the spare's numbers. smartctl also fails the SMART check of a disk
// with any of them, so pollDisks tells that too: these say why.
var criticalWarnings = []struct {
	bits          int64
	words, advice string
}{
	{0x02, "temperature outside its limits", "check its cooling"},
	{0x04, "reliability degraded", "copy its data elsewhere and replace it"},
	{0x08, "media now read-only", "copy its data elsewhere and replace it"},
	{0x10, "volatile memory backup failed", "a power cut could lose data, plan to replace it"},
	{0x20, "persistent memory region read-only or unreliable", "plan to replace it"},
	{0x40, "of a kind not known here (bit 6)", "check the disk"},
	{0x80, "of a kind not known here (bit 7)", "check the disk"},
}

// nvmeAlerts is what an NVMe disk's critical warning and spare space show: nothing, raised or
// resolved, for a disk that does not send them.
func nvmeAlerts(d diskHealth) (raise, resolve []alert) {
	warning, spare, threshold := d.CriticalWarning, d.AvailableSpare, d.AvailableSpareThreshold
	if warning == nil || spare == nil || threshold == nil {
		return nil, nil
	}
	key := "disk:" + d.Serial + ":spare"
	if *spare < *threshold || *warning&0x01 != 0 {
		raise = append(raise, alert{key: key, category: Disks, sentence: fmt.Sprintf("Disk %s is running out of spare space (%d %% left, its maker's threshold is %d %%): copy its data elsewhere and replace it.", d, *spare, *threshold)})
	} else {
		resolve = append(resolve, alert{key: key, category: Disks, sentence: fmt.Sprintf("Resolved: disk %s has enough spare space again (%d %% left).", d, *spare)})
	}
	for _, w := range criticalWarnings {
		key := fmt.Sprintf("disk:%s:warning:%x", d.Serial, w.bits)
		if *warning&w.bits != 0 {
			raise = append(raise, alert{key: key, category: Disks, sentence: fmt.Sprintf("Disk %s reports a critical warning, %s: %s.", d, w.words, w.advice)})
		} else {
			resolve = append(resolve, alert{key: key, category: Disks, sentence: fmt.Sprintf("Resolved: disk %s no longer reports this critical warning: %s.", d, w.words)})
		}
	}
	return raise, resolve
}

func (h *Hub) watchHealth(ctx context.Context) {
	timer := time.NewTimer(5 * time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-timer.C:
		case <-ctx.Done():
			return
		}
		h.pollHealth(ctx)
		timer.Reset(healthEvery)
	}
}

// pollHealth asks LocalStorage for its disks' health and raises or resolves what it shows.
// LocalStorage unreachable, or too old to answer: nothing is said, nothing is kept.
func (h *Hub) pollHealth(ctx context.Context) {
	// nobody to tell: no disk is read for nothing (the counts kept still compare once someone listens)
	c := h.load()
	if len(c.Channels) == 0 || !c.Categories[Disks] {
		return
	}
	runtimePath := h.RuntimePath()
	address, err := localStorage(ctx, runtimePath)
	if err != nil {
		return
	}
	var disks []diskHealth
	// a slow USB bridge takes seconds per disk: a minute for them all
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if getWithin(ctx, address+"/v1/disks/health", runtimePath, &model.Result{Data: &disks}) != nil {
		return
	}
	raise, resolve, rises, after := healthAlerts(h.loadHealth(), disks, c.DiskTempHDD, c.DiskTempSSD)
	for _, a := range resolve {
		h.resolve(a)
	}
	for _, a := range raise {
		h.raise(a)
	}
	// a rise is told once, for good: one no channel took keeps the old count, to be told at the next look
	for _, r := range rises {
		if !h.raiseAs(r.alert, true, "") {
			after[r.serial].Counts[r.counter] = r.previous
		}
	}
	_ = h.saveHealth(after) // not written: the next look compares with the old counts and tells again
}

// rise is a counter or a wear level that went up, and what to put back when no channel took its alert.
type rise struct {
	alert
	serial, counter string
	previous        int64
}

// healthAlerts is what one look shows, given what the previous ones left (by serial), and what the
// next one compares with. A disk without a serial is not followed: nothing would tell it apart
// after a reboot; nor are disks that share one, as some cheap USB enclosures do.
func healthAlerts(before map[string]known, disks []diskHealth, tempHDD, tempSSD int) (raise, resolve []alert, rises []rise, after map[string]known) {
	after = make(map[string]known, len(before))
	for serial, k := range before {
		after[serial] = k // a disk absent from this look keeps what it had
	}
	sort.Slice(disks, func(i, j int) bool { return disks[i].Serial < disks[j].Serial })
	serials := map[string]int{}
	for _, d := range disks {
		serials[d.Serial]++
	}
	for _, d := range disks {
		if d.Serial == "" || serials[d.Serial] > 1 {
			continue
		}
		k := after[d.Serial]
		counts := make(map[string]int64, len(counters))
		for name, v := range k.Counts {
			counts[name] = v
		}

		if limit := tempSSD; d.Temperature > 0 {
			kind := "SSD"
			if d.Rotational {
				limit, kind = tempHDD, "hard disk"
			}
			key := "disk:" + d.Serial + ":temp"
			switch {
			case d.Temperature >= limit:
				raise = append(raise, alert{key: key, category: Disks, sentence: fmt.Sprintf("Disk %s is at %d °C, at or above the %d °C set for a %s: check its cooling.", d, d.Temperature, limit, kind)})
			case d.Temperature <= limit-tempHysteresis:
				resolve = append(resolve, alert{key: key, category: Disks, sentence: fmt.Sprintf("Resolved: disk %s is back to %d °C.", d, d.Temperature)})
			}
		}

		unreadable := "disk:" + d.Serial + ":unreadable"
		switch d.State {
		case "ok", "failed":
			k.Readable, k.Misses = true, 0
			resolve = append(resolve, alert{key: unreadable, category: Disks, sentence: "Resolved: the SMART of disk " + d.String() + " can be read again."})
		case "unreadable":
			k.Misses++
			if k.Readable && k.Misses >= unreadableAfter {
				raise = append(raise, alert{key: unreadable, category: Disks, sentence: "The SMART of disk " + d.String() + " can no longer be read: check its cable, its enclosure or its power."})
			}
		default: // asleep or no SMART: it answered
			k.Misses = 0
		}

		for _, c := range counters {
			v := c.of(d)
			if v == nil {
				continue
			}
			if previous, seen := counts[c.key]; seen && *v > previous {
				// each new count is its own alert: a second rise within six hours is not held back
				rises = append(rises, rise{alert{key: fmt.Sprintf("disk:%s:%s:%d", d.Serial, c.key, *v), category: Disks,
					sentence: fmt.Sprintf("Disk %s has %d %s, up from %d: copy its data elsewhere and plan to replace it.", d, *v, c.words, previous)}, d.Serial, c.key, previous})
			}
			counts[c.key] = *v
		}

		warned, cleared := nvmeAlerts(d)
		raise, resolve = append(raise, warned...), append(resolve, cleared...)

		// wear only goes up: each level is told once, and "wear" keeps the highest told. Unlike the
		// counts, a disk first seen past it is told.
		if used := d.PercentageUsed; used != nil && *used >= 90 {
			level, advice := int64(90), "plan to replace it"
			if *used >= 100 {
				level, advice = 100, "copy its data elsewhere and replace it"
			}
			if previous := counts["wear"]; level > previous {
				rises = append(rises, rise{alert{key: fmt.Sprintf("disk:%s:wear:%d", d.Serial, level), category: Disks,
					sentence: fmt.Sprintf("Disk %s has used %d %% of the life its maker rates it for: %s.", d, *used, advice)}, d.Serial, "wear", previous})
				counts["wear"] = level
			}
		}

		if len(counts) > 0 {
			k.Counts = counts
		}
		after[d.Serial] = k
	}
	return raise, resolve, rises, after
}

func (h *Hub) healthPath() string {
	return filepath.Join(h.Root, HealthFile)
}

// loadHealth reads disk-health.json; none, or one that cannot be read, is no disk known yet.
func (h *Hub) loadHealth() map[string]known {
	k := map[string]known{}
	if data, err := os.ReadFile(h.healthPath()); err == nil && json.Unmarshal(data, &k) == nil && k != nil {
		return k
	}
	return map[string]known{}
}

func (h *Hub) saveHealth(k map[string]known) error {
	data, err := json.Marshal(k)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(h.healthPath()), 0o755); err != nil {
		return err
	}
	return file.WriteFileAtomic(h.healthPath(), data)
}
