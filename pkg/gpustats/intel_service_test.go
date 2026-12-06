//go:build linux

package gpustats

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	intelAddr = "0000:01:00.0"
	rcs0      = 0x0
	vcs0      = 0x2000
)

// fakePerf stands for perf_event_open: a counter reads the value the test set for its config.
type fakePerf struct {
	mu                   sync.Mutex
	val                  map[uint64]uint64
	failFrom             int // every open from this attempt on (1-based) fails; 0 = none
	failRead             bool
	opens, reads, closes int // opens counts the attempts
}

type fakeCounter struct {
	p      *fakePerf
	config uint64
}

func (p *fakePerf) open(_ uint32, config uint64, _ int) (Counter, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.opens++
	if p.failFrom > 0 && p.opens >= p.failFrom {
		return nil, errors.New("permission denied")
	}
	return &fakeCounter{p, config}, nil
}

func (p *fakePerf) add(config, ns uint64) { p.mu.Lock(); p.val[config] += ns; p.mu.Unlock() }

func (p *fakePerf) count() (opens, reads, closes int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.opens, p.reads, p.closes
}

func (c *fakeCounter) Read() (uint64, error) {
	c.p.mu.Lock()
	defer c.p.mu.Unlock()
	c.p.reads++
	if c.p.failRead {
		return 0, errors.New("read failed")
	}
	return c.p.val[c.config], nil
}

func (c *fakeCounter) Close() error { c.p.mu.Lock(); c.p.closes++; c.p.mu.Unlock(); return nil }

func mkIntel(t *testing.T, pci, addr, driver string) {
	t.Helper()
	mkPCIDev(t, pci, addr, "0x030000", "0x8086", "0x46a6", driver)
	putFile(t, pci, addr+"/power/runtime_status", "active\n")
}

// addSource adds a counter source with rcs0-busy and vcs0-busy, as on the box.
func addSource(t *testing.T, events, name string) {
	t.Helper()
	putFile(t, events, name+"/type", "10\n")
	putFile(t, events, name+"/events/rcs0-busy", "config=0x0\n")
	putFile(t, events, name+"/events/vcs0-busy", "config=0x2000\n")
}

// intelBox is one awake card at intelAddr with the given driver, and its named counter source.
func intelBox(t *testing.T, driver string) (pci, events string) {
	t.Helper()
	pci, events = t.TempDir(), t.TempDir()
	mkIntel(t, pci, intelAddr, driver)
	addSource(t, events, "i915_0000_01_00.0")
	return pci, events
}

// newIntelService has no nvidia-smi row unless smi says so, and fake counters.
func newIntelService(t *testing.T, pci, events string, smi func(context.Context, string) ([]byte, error)) (*Service, *clock, *fakePerf) {
	t.Helper()
	if smi == nil {
		var n atomic.Int32
		smi = okSMI("", &n)
	}
	s, clk := newTestService(t, pci, smi)
	p := &fakePerf{val: map[uint64]uint64{}}
	s.cfg.EventDir, s.cfg.OpenCounter = events, p.open
	return s, clk, p
}

// intelCard is the Intel card of Latest, or nil.
func intelCard(s *Service) *Card {
	for _, c := range s.Latest() {
		if c.Vendor == VendorIntel {
			return &c
		}
	}
	return nil
}

// twoTicks reads the reference, then the first figures 5 s later.
func twoTicks(t *testing.T, s *Service, clk *clock) {
	t.Helper()
	s.tick(context.Background())
	clk.add(5 * time.Second)
	s.tick(context.Background())
}

func TestIntelFirstTickIsAReference(t *testing.T) {
	pci, ev := intelBox(t, "i915")
	s, clk, p := newIntelService(t, pci, ev, nil)
	s.cfg.NameOf = func(v, d string) string {
		if v == "0x8086" && d == "0x46a6" {
			return "Alder Lake-P Integrated Graphics Controller"
		}
		return ""
	}
	s.tick(context.Background())
	if got := s.Latest(); len(got) != 0 {
		t.Fatalf("listed on its reference tick: %+v", got)
	}
	clk.add(5 * time.Second)
	p.add(vcs0, 2_500_000_000)
	p.add(rcs0, 200_000_000)
	s.tick(context.Background())
	got := s.Latest()
	if len(got) != 1 {
		t.Fatalf("got %+v", got)
	}
	c := got[0]
	if c.Vendor != VendorIntel || c.State != StateOK || c.Index != 0 || c.Address != intelAddr ||
		c.Name != "Alder Lake-P Integrated Graphics Controller" ||
		!samePtr(c.Load, ptrTo(50)) || !samePtr(c.LoadVideo, ptrTo(50)) || !samePtr(c.Load3D, ptrTo(4)) ||
		c.Temperature != nil || c.MemoryUsed != nil || c.MemoryTotal != nil || c.Power != nil {
		t.Fatalf("got %+v", c)
	}
}

func TestIntelOpenFailureRetriesAfter60s(t *testing.T) {
	pci, ev := intelBox(t, "i915")
	s, clk, p := newIntelService(t, pci, ev, nil)
	var warned []string
	logWarn = func(_, addr string) { warned = append(warned, addr) }
	p.failFrom = 1
	s.tick(context.Background())
	if c := intelCard(s); c == nil || c.State != StateUnreadable || p.opens != 1 || len(warned) != 1 || warned[0] != intelAddr {
		t.Fatalf("tick 1: %+v opens %d warned %v", c, p.opens, warned)
	}
	for _, d := range []time.Duration{5 * time.Second, 50 * time.Second} { // 5 s and 55 s after the failure
		clk.add(d)
		s.tick(context.Background())
		if c := intelCard(s); c == nil || c.State != StateUnreadable || p.opens != 1 || len(warned) != 1 {
			t.Fatalf("inside the pause: %+v opens %d warned %v", c, p.opens, warned)
		}
	}
	clk.add(6 * time.Second) // 61 s: the retry fails again, silently, and the pause restarts
	s.tick(context.Background())
	if c := intelCard(s); c == nil || c.State != StateUnreadable || p.opens != 2 || len(warned) != 1 {
		t.Fatalf("second failure: %+v opens %d warned %v", c, p.opens, warned)
	}
	for _, d := range []time.Duration{5 * time.Second, 50 * time.Second} { // 5 s and 55 s after the second failure
		clk.add(d)
		s.tick(context.Background())
		if c := intelCard(s); c == nil || c.State != StateUnreadable || p.opens != 2 || len(warned) != 1 {
			t.Fatalf("inside the second pause: %+v opens %d warned %v", c, p.opens, warned)
		}
	}
	p.failFrom = 0
	clk.add(6 * time.Second) // 61 s after the second failure
	s.tick(context.Background())
	if c := intelCard(s); c == nil || c.State != StateUnreadable || p.opens != 4 {
		t.Fatalf("reopened: %+v opens %d", c, p.opens)
	}
	clk.add(5 * time.Second)
	s.tick(context.Background())
	if c := intelCard(s); c == nil || c.State != StateOK || !samePtr(c.Load, ptrTo(0)) || len(warned) != 1 {
		t.Fatalf("after the reference: %+v warned %v", c, warned)
	}

	// an open that fails half-way closes the counter it had opened
	pci, ev = intelBox(t, "i915")
	s, _, p = newIntelService(t, pci, ev, nil)
	p.failFrom = 2
	s.tick(context.Background())
	if c := intelCard(s); c == nil || c.State != StateUnreadable || p.opens != 2 || p.closes != 1 {
		t.Fatalf("half-way: %+v opens %d closes %d", c, p.opens, p.closes)
	}
}

func TestIntelReadErrorClosesCounters(t *testing.T) {
	pci, ev := intelBox(t, "i915")
	s, clk, p := newIntelService(t, pci, ev, nil)
	twoTicks(t, s, clk)
	p.failRead = true
	clk.add(5 * time.Second)
	s.tick(context.Background())
	clk.add(5 * time.Second)
	s.tick(context.Background())
	if c := intelCard(s); c == nil || c.State != StateUnreadable || c.Load != nil || p.opens != 2 || p.closes != 2 {
		t.Fatalf("got %+v opens %d closes %d", c, p.opens, p.closes)
	}
}

func TestIntelAsleepKeepsReading(t *testing.T) {
	pci, ev := intelBox(t, "i915")
	s, clk, p := newIntelService(t, pci, ev, nil)
	twoTicks(t, s, clk)
	if c := intelCard(s); c == nil || c.State != StateOK {
		t.Fatalf("awake: %+v", c)
	}
	putFile(t, pci, intelAddr+"/power/runtime_status", "suspended\n")
	p.add(vcs0, 2_000_000_000) // read while asleep: the next figure starts from here
	reads := p.reads
	clk.add(5 * time.Second)
	s.tick(context.Background())
	if c := intelCard(s); c == nil || c.State != StateAsleep || c.Load != nil || c.Load3D != nil || c.LoadVideo != nil || p.reads != reads+2 {
		t.Fatalf("asleep: %+v reads %d", c, p.reads-reads)
	}
	putFile(t, pci, intelAddr+"/power/runtime_status", "active\n")
	p.add(vcs0, 1_000_000_000)
	clk.add(5 * time.Second)
	s.tick(context.Background())
	if c := intelCard(s); c == nil || c.State != StateOK || !samePtr(c.LoadVideo, ptrTo(20)) || !samePtr(c.Load, ptrTo(20)) {
		t.Fatalf("awake again: %+v", c)
	}
}

func TestIntelReservedClosesCounters(t *testing.T) {
	pci, ev := intelBox(t, "i915")
	s, clk, p := newIntelService(t, pci, ev, nil)
	twoTicks(t, s, clk)
	putFile(t, pci, "none", intelAddr+"\n") // newTestService's reserved file
	reads := p.reads
	for i := 0; i < 2; i++ {
		clk.add(5 * time.Second)
		s.tick(context.Background())
		if c := intelCard(s); c == nil || c.State != StateReserved || c.Load != nil || p.closes != 2 || p.reads != reads || p.opens != 2 {
			t.Fatalf("tick %d: %+v reads %d closes %d opens %d", i, c, p.reads-reads, p.closes, p.opens)
		}
	}
}

func TestIntelGoneClosesCounters(t *testing.T) {
	pci, ev := intelBox(t, "i915")
	s, clk, p := newIntelService(t, pci, ev, nil)
	twoTicks(t, s, clk)
	if err := os.RemoveAll(filepath.Join(pci, intelAddr)); err != nil {
		t.Fatal(err)
	}
	clk.add(5 * time.Second)
	s.tick(context.Background())
	if c := intelCard(s); c == nil || c.State != StateUnreadable || c.Load != nil || p.closes != 2 {
		t.Fatalf("got %+v closes %d", c, p.closes)
	}
}

func TestIntelXeIsUnreadable(t *testing.T) {
	pci, ev := intelBox(t, "xe")
	s, _, p := newIntelService(t, pci, ev, nil)
	s.tick(context.Background())
	if c := intelCard(s); c == nil || c.State != StateUnreadable || p.opens != 0 {
		t.Fatalf("got %+v opens %d", c, p.opens)
	}
}

func TestIntelTwoBareCards(t *testing.T) {
	pci, ev := t.TempDir(), t.TempDir()
	mkIntel(t, pci, "0000:00:02.0", "i915")
	mkIntel(t, pci, "0000:03:00.0", "i915")
	addSource(t, ev, "i915")
	s, _, p := newIntelService(t, pci, ev, nil)
	s.tick(context.Background())
	if got := s.Latest(); len(got) != 2 || got[0].State != StateUnreadable || got[1].State != StateUnreadable || p.opens != 0 {
		t.Fatalf("got %+v opens %d", got, p.opens)
	}

	// once the other card has its own source, the bare one is the first card's
	addSource(t, ev, "i915_0000_03_00.0")
	s, clk, p := newIntelService(t, pci, ev, nil)
	twoTicks(t, s, clk)
	got := s.Latest()
	if p.opens != 4 || len(got) != 2 || got[0].State != StateOK || got[1].State != StateOK {
		t.Fatalf("opens %d got %+v", p.opens, got)
	}
}

// the bare "i915" source, when it is the only one, is the only card's
func TestIntelBareSourceIsRead(t *testing.T) {
	pci, ev := t.TempDir(), t.TempDir()
	mkIntel(t, pci, "0000:00:02.0", "i915")
	addSource(t, ev, "i915")
	s, clk, p := newIntelService(t, pci, ev, nil)
	s.tick(context.Background())
	clk.add(5 * time.Second)
	p.add(rcs0, 1_000_000_000)
	p.add(vcs0, 500_000_000)
	s.tick(context.Background())
	c := intelCard(s)
	if c == nil || c.State != StateOK || !samePtr(c.Load3D, ptrTo(20)) || !samePtr(c.LoadVideo, ptrTo(10)) || !samePtr(c.Load, ptrTo(20)) {
		t.Fatalf("got %+v", c)
	}
}

// a driver change closes the counters like a reservation does
func TestIntelDriverChangeClosesCounters(t *testing.T) {
	pci, ev := intelBox(t, "i915")
	s, clk, p := newIntelService(t, pci, ev, nil)
	twoTicks(t, s, clk)
	if c := intelCard(s); c == nil || c.State != StateOK {
		t.Fatalf("before: %+v", c)
	}
	if err := os.Remove(filepath.Join(pci, intelAddr, "driver")); err != nil {
		t.Fatal(err)
	}
	mkIntel(t, pci, intelAddr, "xe")
	clk.add(5 * time.Second)
	s.tick(context.Background())
	if c := intelCard(s); c == nil || c.State != StateUnreadable || c.Load != nil || p.closes != 2 {
		t.Fatalf("got %+v closes %d", c, p.closes)
	}
}

func TestIntelBackwardCounter(t *testing.T) {
	pci, ev := intelBox(t, "i915")
	s, clk, p := newIntelService(t, pci, ev, nil)
	p.add(rcs0, 5_000_000_000)
	p.add(vcs0, 5_000_000_000)
	twoTicks(t, s, clk)
	p.val[rcs0], p.val[vcs0] = 1_000_000_000, 1_000_000_000
	clk.add(5 * time.Second)
	s.tick(context.Background())
	if c := intelCard(s); c == nil || c.State != StateUnreadable || c.Load != nil || c.Load3D != nil || c.LoadVideo != nil {
		t.Fatalf("went back: %+v", c)
	}
	p.add(vcs0, 1_000_000_000)
	clk.add(5 * time.Second)
	s.tick(context.Background())
	if c := intelCard(s); c == nil || c.State != StateOK || !samePtr(c.LoadVideo, ptrTo(20)) {
		t.Fatalf("next tick: %+v", c)
	}
}

func TestIntelTemperature(t *testing.T) {
	pci, ev := intelBox(t, "i915")
	putFile(t, pci, intelAddr+"/hwmon/hwmon2/temp1_input", "45000\n")
	s, clk, _ := newIntelService(t, pci, ev, nil)
	twoTicks(t, s, clk)
	if c := intelCard(s); c == nil || c.State != StateOK || !samePtr(c.Temperature, ptrTo(45)) {
		t.Fatalf("with hwmon: %+v", c)
	}
	if err := os.RemoveAll(filepath.Join(pci, intelAddr, "hwmon")); err != nil {
		t.Fatal(err)
	}
	clk.add(5 * time.Second)
	s.tick(context.Background())
	if c := intelCard(s); c == nil || c.State != StateOK || c.Temperature != nil {
		t.Fatalf("without hwmon: %+v", c)
	}
}

func TestIntelElapsedIsTheReadTime(t *testing.T) {
	pci, ev := intelBox(t, "i915")
	var calls atomic.Int32
	var clk *clock
	s, c, p := newIntelService(t, pci, ev, func(context.Context, string) ([]byte, error) {
		if calls.Add(1) == 1 {
			clk.add(3 * time.Second) // nvidia-smi held the first tick for 3 s
		}
		return []byte(smiRow), nil
	})
	clk = c
	s.tick(context.Background()) // Intel reference read at T+3
	clk.add(5 * time.Second)
	p.add(vcs0, 2_500_000_000)
	s.tick(context.Background()) // read at T+8
	got := s.Latest()
	if len(got) != 2 || got[0].Vendor != VendorNVIDIA || got[1].Vendor != VendorIntel || got[1].State != StateOK || !samePtr(got[1].LoadVideo, ptrTo(50)) {
		t.Fatalf("got %+v", got)
	}
}

func TestIntelRanks(t *testing.T) {
	t.Run("after nvidia", func(t *testing.T) {
		pci, ev := intelBox(t, "i915")
		var n atomic.Int32
		s, clk, _ := newIntelService(t, pci, ev, okSMI(smiRow, &n))
		twoTicks(t, s, clk)
		got := s.Latest()
		if len(got) != 2 || got[0].Vendor != VendorNVIDIA || got[0].Index != 0 || got[1].Vendor != VendorIntel || got[1].Index != 1 || got[1].State != StateOK {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("third card", func(t *testing.T) {
		pci, ev := intelBox(t, "i915")
		mkPCIDev(t, pci, "0000:00:01.0", "0x030000", "0x1002", "0x1", "amdgpu")
		putFile(t, pci, "0000:00:01.0/gpu_busy_percent", "5\n")
		var n atomic.Int32
		s, clk, p := newIntelService(t, pci, ev, okSMI(smiRow, &n))
		var warned []string
		logWarn = func(_, addr string) { warned = append(warned, addr) }
		twoTicks(t, s, clk)
		got := s.Latest()
		if len(got) != 2 || got[0].Vendor != VendorNVIDIA || got[1].Vendor != VendorAMD || got[1].Index != 1 {
			t.Fatalf("got %+v", got)
		}
		if len(warned) != 1 || warned[0] != intelAddr || p.opens != 0 {
			t.Fatalf("warned %v opens %d", warned, p.opens)
		}
	})
	t.Run("two new intel cards, one free rank", func(t *testing.T) {
		pci, ev := intelBox(t, "i915")
		mkIntel(t, pci, "0000:02:00.0", "i915")
		addSource(t, ev, "i915_0000_02_00.0")
		var n atomic.Int32
		s, clk, p := newIntelService(t, pci, ev, okSMI(smiRow, &n))
		var warned []string
		logWarn = func(_, addr string) { warned = append(warned, addr) }
		twoTicks(t, s, clk)
		got := s.Latest()
		if len(got) != 2 || got[0].Vendor != VendorNVIDIA || got[1].Address != intelAddr || got[1].State != StateOK {
			t.Fatalf("got %+v", got)
		}
		if len(warned) != 1 || warned[0] != "0000:02:00.0" || p.opens != 2 {
			t.Fatalf("warned %v opens %d", warned, p.opens)
		}
	})
}

func TestIntelRanksFollowAddressesAcrossTheReferenceTick(t *testing.T) {
	for name, tc := range map[string]struct {
		driver, state string
		reserve       bool
	}{
		"xe":        {"xe", StateUnreadable, false},
		"reserved":  {"i915", StateReserved, true},
		"no source": {"i915", StateUnreadable, false},
	} {
		t.Run(name, func(t *testing.T) {
			pci, ev := t.TempDir(), t.TempDir()
			mkIntel(t, pci, "0000:00:02.0", "i915")
			addSource(t, ev, "i915_0000_00_02.0")
			mkIntel(t, pci, "0000:03:00.0", tc.driver) // listed at once while 0000:00:02.0 is on its reference tick
			if tc.reserve {
				putFile(t, pci, "none", "0000:03:00.0\n")
			}
			s, clk, _ := newIntelService(t, pci, ev, nil)
			twoTicks(t, s, clk)
			got := s.Latest()
			if len(got) != 2 || got[0].Address != "0000:00:02.0" || got[0].Index != 0 || got[0].State != StateOK ||
				got[1].Address != "0000:03:00.0" || got[1].Index != 1 || got[1].State != tc.state {
				t.Fatalf("got %+v", got)
			}
		})
	}
}

func TestIntelRankTakenAfterItsReferenceClosesCounters(t *testing.T) {
	pci, ev := intelBox(t, "i915")
	var rows atomic.Value
	rows.Store(smiRow)
	s, clk, p := newIntelService(t, pci, ev, func(context.Context, string) ([]byte, error) { return []byte(rows.Load().(string)), nil })
	var warned []string
	logWarn = func(_, addr string) { warned = append(warned, addr) }
	s.tick(context.Background()) // Intel reference: counters open, not listed
	rows.Store(smiRow + "1, 00000000:09:00.0, B, 1, 1, 2, 3, 4, 0, 0\n")
	for i := 0; i < 2; i++ {
		clk.add(5 * time.Second)
		s.tick(context.Background())
		if c := intelCard(s); c != nil || p.opens != 2 || p.closes != 2 || len(warned) != 1 || warned[0] != intelAddr {
			t.Fatalf("tick %d: %+v opens %d closes %d warned %v", i, c, p.opens, p.closes, warned)
		}
	}
}

func TestRunClosesIntelCounters(t *testing.T) {
	pci, ev := intelBox(t, "i915")
	s, _, p := newIntelService(t, pci, ev, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	for i := 0; i < 200; i++ {
		if opens, _, _ := p.count(); opens == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
	if opens, _, closes := p.count(); opens != 2 || closes != 2 {
		t.Fatalf("opens %d closes %d", opens, closes)
	}
}
