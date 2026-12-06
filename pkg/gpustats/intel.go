package gpustats

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Counter is one opened perf counter, in nanoseconds of engine busy time.
type Counter interface {
	Read() (uint64, error)
	Close() error
}

// OpenCounter opens a perf counter of the given event source type on one cpu.
type OpenCounter func(typ uint32, config uint64, cpu int) (Counter, error)

type intelEvent struct {
	Class  string // "3d" | "video"
	Config uint64
}

// bcs (copy) engines match too, and are dropped by the class switch.
var intelBusyRe = regexp.MustCompile(`^(rcs|ccs|vcs|vecs|bcs)\d+-busy(-gt\d+)?$`)

// intelSource is the directory of the card's counter source: the one named after its address,
// else the bare i915 one when bareOK. "" when there is none.
func intelSource(eventDir, address string, bareOK bool) string {
	named := filepath.Join(eventDir, "i915_"+strings.ReplaceAll(address, ":", "_"))
	if _, err := os.Stat(named); err == nil {
		return named
	}
	if bare := filepath.Join(eventDir, "i915"); bareOK {
		if _, err := os.Stat(bare); err == nil {
			return bare
		}
	}
	return ""
}

// intelEvents reads the source's type, the first cpu of its cpumask (0 when absent) and its
// 3D and video engine busy events.
func intelEvents(srcDir string) (typ uint32, cpu int, events []intelEvent, err error) {
	t, err := strconv.ParseUint(readTrim(filepath.Join(srcDir, "type")), 10, 32)
	if err != nil {
		return 0, 0, nil, errors.New("the counter source has no type")
	}
	typ = uint32(t)
	if mask := readTrim(filepath.Join(srcDir, "cpumask")); mask != "" {
		if i := strings.IndexAny(mask, "-,"); i >= 0 {
			mask = mask[:i]
		}
		cpu, _ = strconv.Atoi(mask)
	}
	entries, err := os.ReadDir(filepath.Join(srcDir, "events"))
	if err != nil {
		return 0, 0, nil, err
	}
	for _, e := range entries {
		m := intelBusyRe.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		var class string
		switch m[1] {
		case "rcs", "ccs":
			class = "3d"
		case "vcs", "vecs":
			class = "video"
		default:
			continue
		}
		v, ok := strings.CutPrefix(readTrim(filepath.Join(srcDir, "events", e.Name())), "config=0x")
		if !ok {
			continue
		}
		if cfg, err := strconv.ParseUint(v, 16, 64); err == nil {
			events = append(events, intelEvent{class, cfg})
		}
	}
	if len(events) == 0 {
		return 0, 0, nil, errors.New("the counter source has no engine busy event")
	}
	return typ, cpu, events, nil
}

// busyPercent is the share of elapsed an engine was busy (ns counters), 0 to 100; nil when the
// counter went back or less than a second passed.
func busyPercent(prev, cur uint64, elapsed time.Duration) *float64 {
	if cur < prev || elapsed < time.Second {
		return nil
	}
	p := float64(cur-prev) / float64(elapsed.Nanoseconds()) * 100
	p = min(p, 100)
	return &p
}
