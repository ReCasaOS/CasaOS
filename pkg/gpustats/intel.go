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

// intelState is what the service keeps of an Intel card between ticks.
type intelState struct {
	counters []Counter
	classes  []string // the class of each counter, "3d" or "video"
	last     []uint64 // their values at readAt
	readAt   time.Time
	pause    time.Time // no open before this, after a failure
	warned   bool      // a failure was logged: once per card
}

func isI915(dir string) bool {
	link, err := os.Readlink(filepath.Join(dir, "driver"))
	return err == nil && filepath.Base(link) == "i915"
}

// intelCards reads the Intel cards (by address) and returns those that enter this tick's list,
// after the cards of ahead. A card the two-rank limit leaves out opens nothing.
func (s *Service) intelCards(intel, ahead []Card) []Card {
	s.mu.Lock()
	free := 0
	for _, e := range s.cards {
		if e == nil {
			free++
		}
	}
	for _, c := range ahead {
		if _, known := s.rank[c.Address]; !known && free > 0 {
			free--
		}
	}
	s.mu.Unlock()

	lacking := 0 // i915 cards with no source named after them
	for _, c := range intel {
		if c.State != StateReserved && isI915(filepath.Join(s.cfg.PCIDir, c.Address)) && intelSource(s.cfg.EventDir, c.Address, false) == "" {
			lacking++
		}
	}
	var out []Card
	inPCI := map[string]bool{}
	held := false // a new card is on its reference tick: it holds a rank the list does not show yet
	for _, c := range intel {
		inPCI[c.Address] = true
		r, known := s.rankOf(c.Address)
		switch {
		case known && r >= 0:
		case !known && free > 0:
			free-- // held on the reference tick too, when the card is not listed yet
		default:
			s.closeIntel(c.Address) // a card ahead may have taken the rank after its counters were opened
			if !known {             // marked here: a card on its reference tick holds a rank the list does not show
				s.mu.Lock()
				s.rank[c.Address] = -1
				s.mu.Unlock()
				logWarn(dropWarn, c.Address)
			}
			continue
		}
		if !s.readIntel(&c, lacking == 1) {
			held = true
			continue
		}
		if held && !known {
			continue // listed next tick, after the held card: ranks follow addresses
		}
		out = append(out, c)
	}
	for a := range s.intel {
		if !inPCI[a] {
			s.closeIntel(a)
		}
	}
	return out
}

func (s *Service) rankOf(address string) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, known := s.rank[address]
	return r, known
}

// readIntel fills c and says whether it enters this tick's list. Counters just opened are read once
// as the reference: the card is then listed only if it was listed before, unreadable.
func (s *Service) readIntel(c *Card, bareOK bool) (list bool) {
	if c.State == StateReserved {
		s.closeIntel(c.Address)
		return true
	}
	c.State = StateUnreadable
	dir := filepath.Join(s.cfg.PCIDir, c.Address)
	if !isI915(dir) {
		s.closeIntel(c.Address)
		return true
	}
	st := s.intel[c.Address]
	if st == nil {
		st = &intelState{}
		s.intel[c.Address] = st
	}
	fresh := len(st.counters) == 0
	if fresh {
		if s.cfg.Now().Before(st.pause) {
			return true
		}
		if err := s.openIntel(st, c.Address, bareOK); err != nil {
			s.failIntel(st, c.Address, err)
			return true
		}
	}
	vals := make([]uint64, len(st.counters))
	for i, k := range st.counters { // read even asleep, to keep the reference fresh: it wakes nothing
		v, err := k.Read()
		if err != nil {
			s.failIntel(st, c.Address, err)
			return true
		}
		vals[i] = v
	}
	at := s.cfg.Now() // after the reads: nvidia-smi may have held this tick for up to 3 s
	prev, elapsed := st.last, at.Sub(st.readAt)
	st.last, st.readAt = vals, at
	if fresh {
		r, known := s.rankOf(c.Address)
		return known && r >= 0
	}
	var load3D, loadVideo *float64
	for i, v := range vals {
		if p := busyPercent(prev[i], v, elapsed); st.classes[i] == "3d" {
			load3D = maxOf(load3D, p)
		} else {
			loadVideo = maxOf(loadVideo, p)
		}
	}
	if rs := readTrim(filepath.Join(dir, "power", "runtime_status")); rs != "" && rs != "active" && rs != "unsupported" {
		c.State = StateAsleep
		return true
	}
	if c.Load = maxOf(load3D, loadVideo); c.Load != nil {
		c.State, c.Load3D, c.LoadVideo, c.Temperature = StateOK, load3D, loadVideo, readTemp(dir)
	}
	return true
}

// openIntel opens one counter per 3D or video engine. On an error the ones opened stay in st, for
// failIntel to close.
func (s *Service) openIntel(st *intelState, address string, bareOK bool) error {
	src := intelSource(s.cfg.EventDir, address, bareOK)
	if src == "" {
		return errors.New("no counter source")
	}
	typ, cpu, events, err := intelEvents(src)
	if err != nil {
		return err
	}
	for _, e := range events {
		k, err := s.cfg.OpenCounter(typ, e.Config, cpu)
		if err != nil {
			return err
		}
		st.counters, st.classes = append(st.counters, k), append(st.classes, e.Class)
	}
	return nil
}

// failIntel closes the counters after a failed open or read: no new open for 60 s, one log line per card.
func (s *Service) failIntel(st *intelState, address string, err error) {
	st.close()
	st.pause = s.cfg.Now().Add(intelPause)
	if !st.warned {
		st.warned = true
		logWarn("gpustats: the Intel graphics counters cannot be read: "+err.Error(), address)
	}
}

func (st *intelState) close() {
	for _, k := range st.counters {
		k.Close()
	}
	st.counters, st.classes, st.last = nil, nil, nil
}

// closeIntel closes the card's counters and forgets its state.
func (s *Service) closeIntel(address string) {
	if st := s.intel[address]; st != nil {
		st.close()
		delete(s.intel, address)
	}
}
