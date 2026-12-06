package gpustats

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"go.uber.org/zap"
)

const (
	readEvery  = 5 * time.Second
	staleAfter = 15 * time.Second // a successful read older than this counts as absent
	smiTimeout = 3 * time.Second
	smiPause   = 60 * time.Second // no new nvidia-smi call after a timeout
	maxCards   = 2
	intelPause = 60 * time.Second // no new open of an Intel card's counters after a failure
)

// logWarn is replaced by tests: the shared logger is not initialised there.
var logWarn = func(msg, address string) { logger.Warn(msg, zap.String("address", address)) }

const dropWarn = "gpustats: only two graphics cards are shown, this one is left out"

var errNoSMI = errors.New("nvidia-smi is not in the PATH")

type Config struct {
	PCIDir       string                                                  // "" -> /sys/bus/pci/devices
	ReservedFile string                                                  // "" -> /var/lib/casaos/gpu-reserved
	SMI          func(ctx context.Context, query string) ([]byte, error) // nil -> nvidia-smi from the PATH; query is the whole --query-gpu=... argument; absent from the PATH = no NVIDIA figures
	NameOf       func(vendor, device string) string                      // pci.ids; nil -> generic names
	Now          func() time.Time                                        // nil -> time.Now
	EventDir     string                                                  // "" -> /sys/bus/event_source/devices
	OpenCounter  OpenCounter                                             // nil -> openPerf
}

// Service reads the cards in its own goroutine and keeps the last reading in memory:
// Latest never waits for a read.
type Service struct {
	cfg        Config
	smiTimeout time.Duration // a field so that tests need not wait 3 s

	mu        sync.Mutex // held only to copy or to store, never across a read
	cards     [maxCards]*entry
	rank      map[string]int // address -> rank, -1 for a card dropped (third and later)
	smiBusy   bool           // a call is running (it may outlive its timeout if the command ignores ctx)
	smiUntil  time.Time      // no call before this
	smiLegacy bool           // the driver refused the encoder and decoder fields: use smiQueryLegacy
	smiErr    string

	intel map[string]*intelState // address -> its counters; touched only by the tick goroutine
}

type entry struct {
	card    Card
	okAt    time.Time // when its figures were last read
	smiName string    // the driver's name, kept when a later tick has no row
}

// Default is the service of the running core; nil until wired.
var Default *Service

func New(cfg Config) *Service {
	if cfg.PCIDir == "" {
		cfg.PCIDir = "/sys/bus/pci/devices"
	}
	if cfg.ReservedFile == "" {
		cfg.ReservedFile = "/var/lib/casaos/gpu-reserved"
	}
	if cfg.NameOf == nil {
		cfg.NameOf = func(string, string) string { return "" }
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.SMI == nil {
		cfg.SMI = runSMI
	}
	if cfg.EventDir == "" {
		cfg.EventDir = "/sys/bus/event_source/devices"
	}
	if cfg.OpenCounter == nil {
		cfg.OpenCounter = openPerf
	}
	return &Service{cfg: cfg, smiTimeout: smiTimeout, rank: map[string]int{}, intel: map[string]*intelState{}}
}

func runSMI(ctx context.Context, query string) ([]byte, error) {
	path, err := exec.LookPath("nvidia-smi") // at each read: a driver installed later is picked up
	if err != nil {
		return nil, errNoSMI
	}
	return exec.CommandContext(ctx, path, query, "--format=csv,noheader,nounits").Output()
}

// Run reads now, then every 5 s, until ctx ends; it then closes the Intel counters.
func (s *Service) Run(ctx context.Context) {
	defer func() {
		for a := range s.intel {
			s.closeIntel(a)
		}
	}()
	s.tick(ctx)
	t := time.NewTicker(readEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.tick(ctx)
		}
	}
}

// Latest returns copies of the cards seen so far, by rank; nil when none was ever seen.
func (s *Service) Latest() []Card {
	if s == nil {
		return nil
	}
	now := s.cfg.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Card
	for _, e := range s.cards {
		if e == nil {
			continue
		}
		c := e.card
		if c.State == StateOK && now.Sub(e.okAt) > staleAfter {
			c = Card{Index: c.Index, Address: c.Address, Vendor: c.Vendor, Name: c.Name, State: StateUnreadable}
		}
		c.Load, c.Load3D, c.LoadVideo, c.MemoryUsed, c.MemoryTotal, c.Temperature, c.Power =
			cp(c.Load), cp(c.Load3D), cp(c.LoadVideo), cp(c.MemoryUsed), cp(c.MemoryTotal), cp(c.Temperature), cp(c.Power)
		out = append(out, c)
	}
	return out
}

func cp(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// tick scans sysfs, asks nvidia-smi when it should, and stores the result.
func (s *Service) tick(ctx context.Context) {
	now := s.cfg.Now()
	pci := pciCards(s.cfg.PCIDir, s.cfg.ReservedFile, s.cfg.NameOf)
	var nv, amd, intel []Card
	wantSMI := true
	for _, c := range pci {
		switch c.Vendor {
		case VendorNVIDIA:
			nv = append(nv, c)
		case VendorAMD:
			amd = append(amd, c)
		case VendorIntel:
			intel = append(intel, c)
		}
	}
	if len(nv) > 0 {
		wantSMI = false
		for _, c := range nv {
			if c.State != StateReserved {
				wantSMI = true
			}
		}
	}
	var rows []Card
	if wantSMI {
		rows = s.querySMI(ctx, now)
	}
	byAddr := map[string]Card{}
	for _, r := range rows {
		byAddr[r.Address] = r
	}

	var list []Card
	seen := map[string]bool{}
	for _, c := range nv {
		seen[c.Address] = true
		if c.State != StateReserved {
			c = fromRow(c, byAddr[c.Address])
		}
		list = append(list, c)
	}
	for _, r := range rows { // rows with no PCI entry (WSL, containers), in the order of nvidia-smi
		if !seen[r.Address] {
			list = append(list, r)
		}
	}
	for _, c := range amd {
		if c.State != StateReserved {
			readAMD(s.cfg.PCIDir, &c)
		}
		list = append(list, c)
	}
	list = append(list, s.intelCards(intel, list)...)

	s.mu.Lock()
	defer s.mu.Unlock()
	present := map[string]bool{}
	for _, c := range list {
		r, known := s.rank[c.Address]
		if !known {
			r = s.freeRank()
			s.rank[c.Address] = r
			if r < 0 {
				logWarn(dropWarn, c.Address)
			}
		}
		if r < 0 {
			continue
		}
		present[c.Address] = true
		c.Index = r
		e := s.cards[r]
		if e == nil {
			e = &entry{}
			s.cards[r] = e
		}
		if c.State == StateOK {
			e.okAt = now
		}
		if c.Vendor == VendorNVIDIA && c.State != StateReserved {
			if c.State == StateOK {
				e.smiName = c.Name
			} else if e.smiName != "" { // an unreadable tick must not flip back to the pci.ids name
				c.Name = e.smiName
			}
		}
		e.card = c
	}
	for _, e := range s.cards { // seen once, gone now: stays listed
		if e != nil && !present[e.card.Address] {
			e.card = Card{Index: e.card.Index, Address: e.card.Address, Vendor: e.card.Vendor, Name: e.card.Name, State: StateUnreadable}
		}
	}
}

// freeRank is the lowest rank no known card holds, or -1. Called with mu held.
func (s *Service) freeRank() int {
	for r := range s.cards {
		if s.cards[r] == nil {
			return r
		}
	}
	return -1
}

// fromRow completes a PCI NVIDIA card with its nvidia-smi row; no row means unreadable.
func fromRow(c, row Card) Card {
	if row.Address == "" {
		c.State = StateUnreadable
		return c
	}
	if row.Name != "" { // the driver's name is the marketing one, better than pci.ids'
		c.Name = row.Name
	}
	c.State, c.Load, c.Load3D, c.LoadVideo, c.MemoryUsed, c.MemoryTotal, c.Temperature, c.Power =
		row.State, row.Load, row.Load3D, row.LoadVideo, row.MemoryUsed, row.MemoryTotal, row.Temperature, row.Power
	return c
}

type smiResult struct {
	out []byte
	err error
}

// querySMI runs nvidia-smi unless a call is still running or the pause after a timeout is not over.
// It gives up on a call after s.smiTimeout; that call is left to end by itself and its result dropped.
func (s *Service) querySMI(ctx context.Context, now time.Time) []Card {
	s.mu.Lock()
	if s.smiBusy || now.Before(s.smiUntil) {
		s.mu.Unlock()
		return nil
	}
	legacy := s.smiLegacy
	s.smiBusy = true
	s.mu.Unlock()

	query := smiQuery
	if legacy {
		query = smiQueryLegacy
	}
	r := s.callSMI(ctx, query)
	if !legacy && r.err != nil && refusedField(r) {
		s.mu.Lock()
		s.smiLegacy, s.smiBusy = true, true
		s.mu.Unlock()
		logWarn("gpustats: nvidia-smi does not know the encoder and decoder fields, reading the GPU load only", "")
		legacy = true
		r = s.callSMI(ctx, smiQueryLegacy)
	}
	switch {
	case ctx.Err() != nil: // shutting down
		return nil
	case errors.Is(r.err, context.DeadlineExceeded):
		s.mu.Lock()
		s.smiUntil = now.Add(smiPause)
		s.mu.Unlock()
		s.warnSMI("timeout")
		return nil
	case errors.Is(r.err, errNoSMI):
		return nil
	case r.err != nil:
		s.mu.Lock()
		s.smiUntil = now.Add(smiPause) // a failing nvidia-smi is not asked again at every tick
		s.mu.Unlock()
		msg := r.err.Error()
		var ee *exec.ExitError
		if errors.As(r.err, &ee) {
			if se := strings.TrimSpace(string(ee.Stderr)); se != "" {
				if len(se) > 200 {
					se = se[:200]
				}
				msg += ": " + se
			}
		}
		s.warnSMI(msg)
		return nil
	}
	s.warnSMI("")
	return parseSMI(r.out, legacy)
}

// callSMI runs one nvidia-smi call, abandoned after s.smiTimeout. smiBusy must be set; it is
// cleared when the call really ends.
func (s *Service) callSMI(ctx context.Context, query string) smiResult {
	cctx, cancel := context.WithTimeout(ctx, s.smiTimeout)
	defer cancel()
	ch := make(chan smiResult, 1)
	go func() {
		out, err := s.cfg.SMI(cctx, query)
		s.mu.Lock()
		s.smiBusy = false
		s.mu.Unlock()
		ch <- smiResult{out, err}
	}()
	select {
	case r := <-ch:
		if cctx.Err() == context.DeadlineExceeded {
			r.err = context.DeadlineExceeded
		}
		return r
	case <-cctx.Done():
		return smiResult{err: cctx.Err()}
	}
}

// refusedField reports that the driver does not know a queried field (nvidia-smi exits 2 and
// names it on stdout; stderr is checked too).
func refusedField(r smiResult) bool {
	const marker = "is not a valid field"
	if strings.Contains(string(r.out), marker) {
		return true
	}
	var ee *exec.ExitError
	return errors.As(r.err, &ee) && strings.Contains(string(ee.Stderr), marker)
}

// warnSMI logs a failure of nvidia-smi once, until it works again.
func (s *Service) warnSMI(msg string) {
	s.mu.Lock()
	changed := msg != s.smiErr
	s.smiErr = msg
	s.mu.Unlock()
	if changed && msg != "" {
		logWarn("gpustats: nvidia-smi failed: "+msg, "")
	}
}
