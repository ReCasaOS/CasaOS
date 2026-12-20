// Package monitors watches the addresses the owner names: each is asked every
// minute by the box, dashboard open or not, and the owner hears when one stops
// answering and when it answers again.
//
// An address answers when its status is 2xx or 3xx: a redirect to a sign-in page
// is an app that lives. It is down after three failed reads in a row. The state
// is kept in memory: a restart of the core starts every address anew.
package monitors

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ReCasaOS/CasaOS/pkg/apiwidgets"
	"github.com/ReCasaOS/CasaOS/pkg/utils/file"
)

// ConfigFile holds the addresses (root, 0600: a query may carry a key).
const ConfigFile = "/var/lib/casaos/monitors.json"

const (
	maxMonitors = 20
	maxName     = 60
	maxURL      = 2048
	every       = time.Minute
	// the apps of the box start with it: a failed read this soon after the start is no outage, nor its beginning
	startGrace = 5 * time.Minute
	// downAfter failed reads in a row make an address down: one slow answer is not an outage
	downAfter = 3
	// at most this many addresses are read at once: 20 addresses of 5 s each end well within the minute
	atOnce = 4
	// what is read of an answer before the connection is closed; the rest is not needed
	maxBody = 64 << 10

	idLetters = "abcdefghijklmnopqrstuvwxyz0123456789"
)

// The states of an address.
const (
	Pending = "pending" // not read yet, or never answered and not down yet
	Up      = "up"
	Down    = "down"
)

var (
	ErrNotFound = errors.New("no such address")
	// ErrInvalid is a change the box refuses; its text says what.
	ErrInvalid = errors.New("the address is refused")
	// ErrFile is a monitors.json that cannot be read: nothing is written over it.
	ErrFile = errors.New("the file of the addresses cannot be read: nothing was written")

	idPattern = regexp.MustCompile(`^[a-z0-9]{8}$`)
)

// invalid is an ErrInvalid whose text may be shown as it is.
type invalid string

func (i invalid) Error() string        { return string(i) }
func (i invalid) Is(target error) bool { return target == ErrInvalid }

// Monitor is one address to watch.
type Monitor struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	URL         string `json:"url"`
	InsecureTLS bool   `json:"insecure_tls"`
}

// View is an address and what its last read said.
type View struct {
	Monitor
	Status string `json:"status"`
	// Code and Millis are the status and the time to the answer of the last read; Error is why it failed.
	Code   int    `json:"code,omitempty"`
	Millis int64  `json:"ms,omitempty"`
	Error  string `json:"error,omitempty"`
	// Since is when the address went up, or the first failed read of the outage.
	Since   *time.Time `json:"since,omitempty"`
	Checked *time.Time `json:"checked,omitempty"`
}

type config struct {
	Monitors []Monitor `json:"monitors"`
}

// state is what the reads of one address said; url and insecure are the address they were made on.
type state struct {
	url      string
	insecure bool
	status   string
	code     int
	millis   int64
	err      string
	failures int
	// failing is the first failed read of the current run of failures
	failing, since, checked time.Time
}

// Hub is the watched addresses of one box.
type Hub struct {
	Root string
	Now  func() time.Time
	// Changed is told when an address goes down (with why) and when it answers again; since is the first failed
	// read of that outage, the same in both calls. Set before Run.
	Changed func(id, name, reason string, since time.Time, down bool)
	// Paused says whether the reads are to be skipped now: an update of Docker stops every app. Set before Run.
	Paused func() bool

	// client is the guarded one; tests set theirs to reach the loopback.
	client func(insecureTLS bool) *http.Client

	mu     sync.Mutex
	states map[string]*state
	// failed reads before it are shown but not counted (startGrace after Run)
	graceUntil time.Time
}

// Default is the box's own.
var Default = New("/")

// New keeps monitors.json under root and reads through the guarded client.
func New(root string) *Hub {
	return &Hub{Root: root, Now: time.Now, client: apiwidgets.Client, states: map[string]*state{}}
}

func (h *Hub) path() string { return filepath.Join(h.Root, ConfigFile) }

// load reads the addresses; h.mu is held. No file is no address; a file that is not what save wrote is an error.
func (h *Hub) load() ([]Monitor, error) {
	data, err := os.ReadFile(h.path())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	var c config
	if err == nil {
		err = json.Unmarshal(data, &c)
	}
	if err != nil || len(c.Monitors) > maxMonitors || slices.ContainsFunc(c.Monitors, func(m Monitor) bool {
		return !idPattern.MatchString(m.ID) || check(&m) != nil
	}) {
		return nil, ErrFile
	}
	return c.Monitors, nil
}

func (h *Hub) save(monitors []Monitor) error {
	data, err := json.Marshal(config{Monitors: monitors})
	if err != nil {
		return err
	}
	return file.WriteFileAtomic(h.path(), data)
}

// check trims m and says what the box refuses of it.
func check(m *Monitor) error {
	m.Name = strings.TrimSpace(m.Name)
	m.URL = strings.TrimSpace(m.URL)
	plain := func(s string) bool {
		return utf8.ValidString(s) && !strings.ContainsFunc(s, unicode.IsControl)
	}
	switch {
	case m.Name == "" || utf8.RuneCountInString(m.Name) > maxName || !plain(m.Name):
		return invalid(fmt.Sprintf("the name takes 1 to %d characters", maxName))
	case len(m.URL) > maxURL || !plain(m.URL):
		return invalid("the address is not valid")
	}
	u, err := url.Parse(m.URL)
	switch {
	case err != nil || u.Host == "" || u.Hostname() == "":
		return invalid("the address is not valid")
	case u.Scheme != "http" && u.Scheme != "https":
		return invalid("the address starts with http:// or https://")
	case u.User != nil:
		return invalid("the address takes no user name or password")
	case u.Fragment != "":
		return invalid("the address takes no # part")
	}
	return nil
}

func newID() string {
	id := make([]byte, 8)
	rand.Read(id) // never fails
	for i, b := range id {
		id[i] = idLetters[int(b)%len(idLetters)]
	}
	return string(id)
}

// view is m with its state; h.mu is held. A state made on another address says nothing of this one.
func (h *Hub) view(m Monitor) View {
	v := View{Monitor: m, Status: Pending}
	s := h.states[m.ID]
	if s == nil || s.url != m.URL || s.insecure != m.InsecureTLS {
		return v
	}
	v.Status, v.Code, v.Millis, v.Error = s.status, s.code, s.millis, s.err
	if !s.since.IsZero() {
		v.Since = &s.since
	}
	if !s.checked.IsZero() {
		v.Checked = &s.checked
	}
	return v
}

// List is the addresses, in the order they were added, each with its state.
func (h *Hub) List() ([]View, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	monitors, err := h.load()
	views := make([]View, 0, len(monitors))
	for _, m := range monitors {
		views = append(views, h.view(m))
	}
	return views, err
}

// Create adds an address, twenty at most, and reads it at once.
func (h *Hub) Create(m Monitor) (View, error) {
	if err := check(&m); err != nil {
		return View{}, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	monitors, err := h.load()
	if err != nil {
		return View{}, err
	}
	if len(monitors) >= maxMonitors {
		return View{}, invalid(fmt.Sprintf("%d addresses at most", maxMonitors))
	}
	for m.ID = newID(); slices.ContainsFunc(monitors, func(o Monitor) bool { return o.ID == m.ID }); {
		m.ID = newID()
	}
	if err := h.save(append(monitors, m)); err != nil {
		return View{}, err
	}
	go h.read(context.Background(), m)
	return h.view(m), nil
}

// Update replaces an address. When what is read changes, its state starts anew and it is read at once.
func (h *Hub) Update(id string, m Monitor) (View, error) {
	if err := check(&m); err != nil {
		return View{}, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	monitors, err := h.load()
	if err != nil {
		return View{}, err
	}
	i := slices.IndexFunc(monitors, func(o Monitor) bool { return o.ID == id })
	if i < 0 {
		return View{}, ErrNotFound
	}
	m.ID = id
	old := monitors[i]
	monitors[i] = m
	if err := h.save(monitors); err != nil {
		return View{}, err
	}
	if old.URL != m.URL || old.InsecureTLS != m.InsecureTLS {
		delete(h.states, id)
		go h.read(context.Background(), m)
	}
	return h.view(m), nil
}

// Delete removes an address and what was known of it.
func (h *Hub) Delete(id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	monitors, err := h.load()
	if err != nil {
		return err
	}
	i := slices.IndexFunc(monitors, func(o Monitor) bool { return o.ID == id })
	if i < 0 {
		return ErrNotFound
	}
	if err := h.save(slices.Delete(monitors, i, i+1)); err != nil {
		return err
	}
	delete(h.states, id)
	return nil
}

// Run reads every address at once, then each minute. For five minutes a failed read is shown but makes no outage.
func (h *Hub) Run(ctx context.Context) {
	h.mu.Lock()
	h.graceUntil = h.Now().Add(startGrace)
	h.mu.Unlock()
	h.pass(ctx)
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			h.pass(ctx)
		case <-ctx.Done():
			return
		}
	}
}

// pass reads every address once, a few at a time, and forgets the addresses that are gone.
func (h *Hub) pass(ctx context.Context) {
	if h.Paused != nil && h.Paused() {
		return
	}
	h.mu.Lock()
	monitors, _ := h.load()
	for id := range h.states {
		if !slices.ContainsFunc(monitors, func(m Monitor) bool { return m.ID == id }) {
			delete(h.states, id)
		}
	}
	h.mu.Unlock()
	var wg sync.WaitGroup
	slots := make(chan struct{}, atOnce)
	for _, m := range monitors {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			h.read(ctx, m)
		}()
	}
	wg.Wait()
}

// read asks m once and records what it said.
func (h *Hub) read(ctx context.Context, m Monitor) {
	code, millis, reason := h.ask(ctx, m)
	h.record(m, code, millis, reason)
}

// ask reads m: the status and the time to the answer, or why there was none. A status that is not 2xx or 3xx is a reason too.
func (h *Hub) ask(ctx context.Context, m Monitor) (code int, millis int64, reason string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.URL, nil)
	if err != nil {
		return 0, 0, "the address is not valid"
	}
	start := time.Now()
	resp, err := h.client(m.InsecureTLS).Do(req)
	millis = time.Since(start).Milliseconds()
	if err != nil {
		return 0, 0, apiwidgets.Reason(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxBody))
	if resp.StatusCode < 200 || resp.StatusCode > 399 {
		return resp.StatusCode, millis, fmt.Sprintf("the address answered %d", resp.StatusCode)
	}
	return resp.StatusCode, millis, ""
}

// record keeps a read of m and tells Changed when the address goes down or answers again. A read made on an address
// that was changed or removed meanwhile is dropped.
func (h *Hub) record(m Monitor, code int, millis int64, reason string) {
	now := h.Now()
	h.mu.Lock()
	monitors, _ := h.load()
	if !slices.Contains(monitors, m) {
		h.mu.Unlock()
		return
	}
	s := h.states[m.ID]
	if s == nil || s.url != m.URL || s.insecure != m.InsecureTLS {
		s = &state{url: m.URL, insecure: m.InsecureTLS, status: Pending}
		h.states[m.ID] = s
	}
	s.code, s.millis, s.err, s.checked = code, millis, reason, now
	was, outage := s.status, s.since
	if reason == "" {
		s.failures = 0
		if was != Up {
			s.status, s.since = Up, now
		}
	} else if now.Before(h.graceUntil) {
		// the address may be an app of the box still starting
	} else {
		if s.failures == 0 {
			s.failing = now
		}
		s.failures++
		if s.failures >= downAfter && was != Down {
			s.status, s.since = Down, s.failing
		}
	}
	status := s.status
	if status == Down {
		outage = s.since
	}
	h.mu.Unlock()
	if h.Changed == nil {
		return
	}
	switch {
	case status == Down && was != Down:
		h.Changed(m.ID, m.Name, reason, outage, true)
	case status == Up && was == Down:
		h.Changed(m.ID, m.Name, "", outage, false)
	}
}
