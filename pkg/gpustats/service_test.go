//go:build linux

package gpustats

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

const smiRow = "0, 00000000:08:00.0, RTX, 29, 1000, 2000, 31, 40, 0, 0\n"

func newTestService(t *testing.T, pci string, smi func(context.Context, string) ([]byte, error)) (*Service, *clock) {
	t.Helper()
	logWarn = func(string, string) {}
	clk := &clock{t: time.Unix(1_000_000, 0)}
	s := New(Config{PCIDir: pci, ReservedFile: pci + "/none", SMI: smi, Now: clk.now,
		EventDir: t.TempDir(), OpenCounter: func(uint32, uint64, int) (Counter, error) { return nil, errors.ErrUnsupported }})
	s.smiTimeout = 100 * time.Millisecond
	return s, clk
}

func okSMI(out string, calls *atomic.Int32) func(context.Context, string) ([]byte, error) {
	return func(context.Context, string) ([]byte, error) { calls.Add(1); return []byte(out), nil }
}

func TestServiceRanks(t *testing.T) {
	dir := t.TempDir()
	mkPCIDev(t, dir, "0000:00:01.0", "0x030000", "0x1002", "0x1", "amdgpu")
	mkPCIDev(t, dir, "0000:08:00.0", "0x030000", "0x10de", "0x2", "nvidia")
	putFile(t, dir, "0000:00:01.0/gpu_busy_percent", "5\n")
	var n atomic.Int32
	s, _ := newTestService(t, dir, okSMI(smiRow, &n))
	s.tick(context.Background())
	got := s.Latest()
	if len(got) != 2 || got[0].Vendor != VendorNVIDIA || got[0].Index != 0 || got[1].Vendor != VendorAMD || got[1].Index != 1 {
		t.Fatalf("got %+v", got)
	}
	if got[0].State != StateOK || got[0].Name != "RTX" || !samePtr(got[0].Load, ptrTo(29)) {
		t.Fatalf("nvidia %+v", got[0])
	}
	if got[1].State != StateOK || !samePtr(got[1].Load, ptrTo(5)) {
		t.Fatalf("amd %+v", got[1])
	}
}

func TestServiceSMIOnlyCard(t *testing.T) {
	var n atomic.Int32
	s, _ := newTestService(t, t.TempDir(), okSMI(smiRow, &n))
	s.tick(context.Background())
	got := s.Latest()
	if len(got) != 1 || got[0].Index != 0 || got[0].State != StateOK || got[0].Address != "0000:08:00.0" {
		t.Fatalf("got %+v", got)
	}
}

func TestServiceKeepsTwoCards(t *testing.T) {
	var warned []string
	var n atomic.Int32
	s, _ := newTestService(t, t.TempDir(), okSMI(smiRow+
		"1, 00000000:09:00.0, B, 1, 1, 2, 3, 4, 0, 0\n2, 00000000:0a:00.0, C, 1, 1, 2, 3, 4, 0, 0\n", &n))
	logWarn = func(_, addr string) { warned = append(warned, addr) }
	s.tick(context.Background())
	s.tick(context.Background())
	got := s.Latest()
	if len(got) != 2 || got[0].Address != "0000:08:00.0" || got[1].Address != "0000:09:00.0" {
		t.Fatalf("got %+v", got)
	}
	if len(warned) != 1 || warned[0] != "0000:0a:00.0" {
		t.Fatalf("warned %v", warned)
	}
}

func TestServiceReservedNeverQueried(t *testing.T) {
	dir := t.TempDir()
	mkPCIDev(t, dir, "0000:08:00.0", "0x030000", "0x10de", "0x2", "vfio-pci")
	var n atomic.Int32
	s, _ := newTestService(t, dir, okSMI(smiRow, &n))
	s.tick(context.Background())
	got := s.Latest()
	if n.Load() != 0 || len(got) != 1 || got[0].State != StateReserved || got[0].Load != nil {
		t.Fatalf("calls %d got %+v", n.Load(), got)
	}
}

func TestServiceReservedRowIgnoredAndOtherCardQueried(t *testing.T) {
	dir := t.TempDir()
	mkPCIDev(t, dir, "0000:08:00.0", "0x030000", "0x10de", "0x2", "vfio-pci")
	mkPCIDev(t, dir, "0000:09:00.0", "0x030000", "0x10de", "0x2", "nvidia")
	var n atomic.Int32
	s, _ := newTestService(t, dir, okSMI(smiRow+"1, 00000000:09:00.0, B, 7, 1, 2, 3, 4, 0, 0\n", &n))
	s.tick(context.Background())
	got := s.Latest()
	if len(got) != 2 || got[0].State != StateReserved || got[0].Load != nil || got[1].State != StateOK || !samePtr(got[1].Load, ptrTo(7)) {
		t.Fatalf("got %+v", got)
	}
}

func TestServiceNvidiaCardWithoutRowIsUnreadable(t *testing.T) {
	dir := t.TempDir()
	mkPCIDev(t, dir, "0000:09:00.0", "0x030000", "0x10de", "0x2", "nvidia")
	var n atomic.Int32
	s, _ := newTestService(t, dir, okSMI(smiRow, &n))
	s.tick(context.Background())
	got := s.Latest()
	if len(got) != 2 || got[0].Address != "0000:09:00.0" || got[0].State != StateUnreadable {
		t.Fatalf("got %+v", got)
	}
}

func TestServiceTimeoutBacksOff(t *testing.T) {
	var n atomic.Int32
	fail := true
	s, clk := newTestService(t, t.TempDir(), func(context.Context, string) ([]byte, error) {
		n.Add(1)
		if fail {
			return nil, context.DeadlineExceeded
		}
		return []byte(smiRow), nil
	})
	s.tick(context.Background())
	if n.Load() != 1 || s.Latest() != nil {
		t.Fatalf("calls %d latest %+v", n.Load(), s.Latest())
	}
	fail = false
	clk.add(59 * time.Second)
	s.tick(context.Background())
	if n.Load() != 1 {
		t.Fatalf("called during the pause: %d", n.Load())
	}
	clk.add(2 * time.Second)
	s.tick(context.Background())
	got := s.Latest()
	if n.Load() != 2 || len(got) != 1 || got[0].State != StateOK {
		t.Fatalf("calls %d got %+v", n.Load(), got)
	}
}

func TestServiceTimeoutMakesKnownCardUnreadable(t *testing.T) {
	var n atomic.Int32
	hang := false
	s, clk := newTestService(t, t.TempDir(), func(context.Context, string) ([]byte, error) {
		n.Add(1)
		if hang {
			return nil, context.DeadlineExceeded
		}
		return []byte(smiRow), nil
	})
	s.tick(context.Background())
	hang = true
	clk.add(5 * time.Second)
	s.tick(context.Background())
	got := s.Latest()
	if len(got) != 1 || got[0].State != StateUnreadable || got[0].Load != nil {
		t.Fatalf("got %+v", got)
	}
	clk.add(5 * time.Second) // inside the pause: still unreadable, not the old figures
	s.tick(context.Background())
	if got = s.Latest(); got[0].State != StateUnreadable || got[0].Load != nil {
		t.Fatalf("got %+v", got)
	}
}

func TestServiceStaleness(t *testing.T) {
	var n atomic.Int32
	s, clk := newTestService(t, t.TempDir(), okSMI(smiRow, &n))
	s.tick(context.Background())
	clk.add(14 * time.Second)
	if got := s.Latest(); got[0].State != StateOK || got[0].Load == nil {
		t.Fatalf("14 s: %+v", got)
	}
	clk.add(2 * time.Second)
	if got := s.Latest(); got[0].State != StateUnreadable || got[0].Load != nil || got[0].MemoryUsed != nil || got[0].Power != nil {
		t.Fatalf("16 s: %+v", got)
	}
}

func TestServiceStaleKeepsSysfsStates(t *testing.T) {
	dir := t.TempDir()
	mkPCIDev(t, dir, "0000:08:00.0", "0x030000", "0x10de", "0x2", "vfio-pci")
	mkPCIDev(t, dir, "0000:09:00.0", "0x030000", "0x1002", "0x1", "amdgpu")
	putFile(t, dir, "0000:09:00.0/power/runtime_status", "suspended\n")
	s, clk := newTestService(t, dir, nil)
	s.tick(context.Background())
	clk.add(time.Minute)
	got := s.Latest()
	if len(got) != 2 || got[0].State != StateReserved || got[1].State != StateAsleep {
		t.Fatalf("got %+v", got)
	}
}

func TestServiceVanishedCardStaysListedWithItsRank(t *testing.T) {
	dir := t.TempDir()
	mkPCIDev(t, dir, "0000:08:00.0", "0x030000", "0x10de", "0x2", "nvidia")
	var rows atomic.Value
	rows.Store(smiRow)
	s, clk := newTestService(t, dir, func(context.Context, string) ([]byte, error) { return []byte(rows.Load().(string)), nil })
	s.tick(context.Background())
	if err := removeAll(dir + "/0000:08:00.0"); err != nil {
		t.Fatal(err)
	}
	rows.Store("")
	clk.add(5 * time.Second)
	s.tick(context.Background())
	got := s.Latest()
	if len(got) != 1 || got[0].Index != 0 || got[0].State != StateUnreadable || got[0].Load != nil {
		t.Fatalf("got %+v", got)
	}
}

func TestServiceRankIsStable(t *testing.T) {
	dir := t.TempDir()
	var rows atomic.Value
	rows.Store("1, 00000000:09:00.0, B, 1, 1, 2, 3, 4, 0, 0\n")
	s, clk := newTestService(t, dir, func(context.Context, string) ([]byte, error) { return []byte(rows.Load().(string)), nil })
	s.tick(context.Background())
	rows.Store(smiRow + "1, 00000000:09:00.0, B, 1, 1, 2, 3, 4, 0, 0\n") // an address sorting first appears later
	clk.add(5 * time.Second)
	s.tick(context.Background())
	got := s.Latest()
	if len(got) != 2 || got[0].Address != "0000:09:00.0" || got[0].Index != 0 || got[1].Address != "0000:08:00.0" || got[1].Index != 1 {
		t.Fatalf("got %+v", got)
	}
}

func TestServiceBlockedSMI(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	var n atomic.Int32
	s, clk := newTestService(t, t.TempDir(), func(context.Context, string) ([]byte, error) {
		n.Add(1)
		started <- struct{}{}
		<-release
		return []byte(smiRow), nil
	})
	defer close(release)
	s.smiTimeout = time.Minute // the tick stays in its wait: only a lock held across the call could delay Latest
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.tick(ctx); close(done) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("SMI was not called")
	}
	got := make(chan []Card, 1)
	go func() { got <- s.Latest() }()
	select {
	case g := <-got:
		if g != nil {
			t.Fatalf("got %+v", g)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("Latest blocked while a read was in progress")
	}
	cancel() // shutdown ends the tick; the fake call keeps running, like a command that ignores its context
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("tick did not return when its context ended")
	}
	clk.add(2 * time.Minute) // any pause is over, the first call is still running
	s.tick(context.Background())
	if n.Load() != 1 {
		t.Fatalf("a second call started: %d", n.Load())
	}
}

func TestServiceLatestReturnsCopies(t *testing.T) {
	var n atomic.Int32
	s, _ := newTestService(t, t.TempDir(), okSMI(smiRow, &n))
	s.tick(context.Background())
	a := s.Latest()
	*a[0].Load = 99
	a[0].State = "x"
	if b := s.Latest(); !samePtr(b[0].Load, ptrTo(29)) || b[0].State != StateOK {
		t.Fatalf("state mutated: %+v", b[0])
	}
}

func TestServiceNoCard(t *testing.T) {
	var n atomic.Int32
	s, _ := newTestService(t, t.TempDir(), okSMI("", &n))
	s.tick(context.Background())
	if s.Latest() != nil {
		t.Fatalf("got %+v", s.Latest())
	}
	var nilSvc *Service
	if nilSvc.Latest() != nil {
		t.Fatal("nil service")
	}
}

func TestServiceRunStopsWithContext(t *testing.T) {
	var n atomic.Int32
	s, _ := newTestService(t, t.TempDir(), okSMI(smiRow, &n))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	for i := 0; i < 200 && s.Latest() == nil; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if s.Latest() == nil {
		t.Fatal("Run did not read at once")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not stop")
	}
}

func removeAll(p string) error { return os.RemoveAll(p) }

func smiBusy(s *Service) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.smiBusy
}

func TestServiceDriverNameWinsAndStaysWhenARowIsMissing(t *testing.T) {
	dir := t.TempDir()
	mkPCIDev(t, dir, "0000:08:00.0", "0x030000", "0x10de", "0x2", "nvidia")
	out := "0, 00000000:08:00.0, NVIDIA GeForce RTX 3080, 29, 1000, 2000, 31, 40, 0, 0\n"
	s, clk := newTestService(t, dir, func(context.Context, string) ([]byte, error) { return []byte(out), nil })
	s.cfg.NameOf = func(string, string) string { return "GA102 [GeForce RTX 3080]" }
	s.tick(context.Background())
	if got := s.Latest(); len(got) != 1 || got[0].Name != "NVIDIA GeForce RTX 3080" {
		t.Fatalf("got %+v", got)
	}
	out = ""
	clk.add(time.Second)
	s.tick(context.Background())
	if got := s.Latest(); len(got) != 1 || got[0].State != StateUnreadable || got[0].Name != "NVIDIA GeForce RTX 3080" {
		t.Fatalf("got %+v", got)
	}
}

func TestServiceFailingSMIPausesForAMinute(t *testing.T) {
	for name, fail := range map[string]func(context.Context, string) ([]byte, error){
		"exit": func(context.Context, string) ([]byte, error) {
			return nil, &exec.ExitError{Stderr: []byte("driver mismatch")}
		},
		"killed": func(ctx context.Context, _ string) ([]byte, error) {
			<-ctx.Done()
			return nil, errors.New("signal: killed")
		},
	} {
		t.Run(name, func(t *testing.T) {
			var n atomic.Int32
			s, clk := newTestService(t, t.TempDir(), func(ctx context.Context, _ string) ([]byte, error) { n.Add(1); return fail(ctx, "") })
			s.tick(context.Background())
			clk.add(59 * time.Second)
			s.tick(context.Background())
			if n.Load() != 1 {
				t.Fatalf("called during the pause: %d", n.Load())
			}
			// the call given up on ends by itself, a moment after tick returned: until then
			// it counts as still running, and no other is started
			for i := 0; i < 200 && smiBusy(s); i++ {
				time.Sleep(5 * time.Millisecond)
			}
			clk.add(2 * time.Second)
			s.tick(context.Background())
			if n.Load() != 2 {
				t.Fatalf("not called after the pause: %d", n.Load())
			}
		})
	}
}

func TestServiceSMIFallsBackToLegacy(t *testing.T) {
	const marker = "Field \"utilization.encoder\" is not a valid field to query.\n"
	legacyRow := "0, 00000000:08:00.0, RTX, 29, 1000, 2000, 31, 40\n"
	for name, refuse := range map[string]func() ([]byte, error){
		"stdout": func() ([]byte, error) { return []byte(marker), errors.New("exit status 2") },
		"stderr": func() ([]byte, error) { return nil, &exec.ExitError{Stderr: []byte(marker)} },
	} {
		t.Run(name, func(t *testing.T) {
			var queries []string
			var warns int
			s, _ := newTestService(t, t.TempDir(), func(_ context.Context, q string) ([]byte, error) {
				queries = append(queries, q)
				if q == smiQuery {
					return refuse()
				}
				return []byte(legacyRow), nil
			})
			logWarn = func(string, string) { warns++ }
			s.tick(context.Background())
			got := s.Latest()
			if len(got) != 1 || got[0].State != StateOK || !samePtr(got[0].Load, ptrTo(29)) || got[0].LoadVideo != nil {
				t.Fatalf("got %+v", got)
			}
			s.tick(context.Background())
			if len(queries) != 3 || queries[0] != smiQuery || queries[1] != smiQueryLegacy || queries[2] != smiQueryLegacy {
				t.Fatalf("queries: %v", queries)
			}
			if warns != 1 {
				t.Fatalf("warnings: %d", warns)
			}
			if !s.smiUntil.IsZero() {
				t.Fatal("smiUntil set")
			}
		})
	}
}

func TestLatestCopiesEngineLoads(t *testing.T) {
	var n atomic.Int32
	s, _ := newTestService(t, t.TempDir(), okSMI("0, 00000000:08:00.0, RTX, 29, 1, 2, 3, 4, 55, 12\n", &n))
	s.tick(context.Background())
	*s.Latest()[0].LoadVideo = 1
	*s.Latest()[0].Load3D = 2
	if c := s.Latest()[0]; !samePtr(c.LoadVideo, ptrTo(55)) || !samePtr(c.Load3D, ptrTo(29)) {
		t.Fatalf("shared: %+v", c)
	}
}

func TestServiceIntelCardIsNotTreatedAsNvidia(t *testing.T) {
	pci, ev := intelBox(t, "i915")
	var n atomic.Int32
	s, _, p := newIntelService(t, pci, ev, okSMI("", &n))
	s.tick(context.Background())
	// like an AMD-only box, nvidia-smi is still asked; the Intel card is read, and listed from its second tick
	if n.Load() != 1 || len(s.Latest()) != 0 || p.opens != 2 {
		t.Fatalf("calls %d got %+v opens %d", n.Load(), s.Latest(), p.opens)
	}
}
