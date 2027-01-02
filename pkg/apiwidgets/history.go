package apiwidgets

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ReCasaOS/CasaOS/pkg/utils/file"
	"github.com/ReCasaOS/CasaOS/pkg/widgethistory"
)

const restoreEpochFile = "/var/lib/casaos/stats/widget-history-restore-epoch"

var epochPattern = regexp.MustCompile("^[0-9a-f]{32}\\n$")

// History is configured once before the HTTP server starts. An unused history
// service has no database, timer or worker. Its mutex never leads to Hub.mu.
type History struct {
	mu             sync.Mutex
	dir, epochPath string
	key            []byte
	store          *widgethistory.Store
	epoch          string
	due            map[string]time.Time
	failures       map[string]int
	running        map[string]bool
	wake           chan struct{}
	ctx            context.Context
	cancel         context.CancelFunc
	done           chan struct{}
	reads          chan struct{}
}

type Candidate struct {
	FieldRef string `json:"fieldRef,omitempty"`
	Row      int    `json:"row"`
	Label    string `json:"label"`
	Format   string `json:"format"`
	Unit     string `json:"unit"`
	Eligible bool   `json:"eligible"`
	Reason   string `json:"reason,omitempty"`
	Inline   bool   `json:"inline"`
}

type HistoryConfig struct {
	widgethistory.Config
	Candidates []Candidate `json:"candidates"`
}

func digest(key []byte, value any) string {
	data, _ := json.Marshal(value)
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(data)
	return hex.EncodeToString(mac.Sum(nil))
}

func fieldCandidate(w stored, i int) Candidate {
	spec := w.Recipe.Rows[i]
	c := Candidate{Row: i, Label: clean(spec.Label), Format: spec.Format, Unit: clean(spec.Unit), Eligible: true, Inline: true}
	switch spec.Format {
	case "bytes":
		c.Unit = "B"
	case "duration":
		c.Unit = "s"
	case "ratio", "percent":
		c.Unit = "%"
	case "count":
		c.Unit = clean(spec.Unit)
	case "number":
	default:
		c.Eligible, c.Reason = false, "text"
	}
	if spec.Each != nil {
		c.Eligible, c.Reason = false, "dynamic"
	}
	// A numeric array index may name a different item on the next read.
	for part := range strings.SplitSeq(spec.Value, "/") {
		if part != "" && strings.Trim(part, "0123456789") == "" {
			c.Eligible, c.Reason = false, "dynamic"
		}
	}
	for _, prev := range w.Recipe.Rows[:i] {
		if prev.Each != nil || clean(prev.Label) == c.Label {
			c.Inline = false
		}
	}
	for _, next := range w.Recipe.Rows[i+1:] {
		if clean(next.Label) == c.Label {
			c.Inline = false
		}
	}
	if c.Eligible {
		c.FieldRef = digest(nil, []string{w.ID, spec.Value, spec.Format, c.Unit})[:32]
	}
	return c
}

func candidates(w stored) []Candidate {
	out := make([]Candidate, 0, len(w.Recipe.Rows))
	seen := map[string]bool{}
	for i := range w.Recipe.Rows {
		c := fieldCandidate(w, i)
		if c.Eligible && seen[c.FieldRef] {
			c.Eligible, c.Reason = false, "duplicate"
		}
		seen[c.FieldRef] = true
		out = append(out, c)
	}
	return out
}

func validPolicy(w stored, c widgethistory.Config) bool {
	if c.IntervalSec < w.Recipe.Refresh {
		return false
	}
	fields := candidates(w)
	for _, s := range c.Series {
		if !s.Closed && !slices.ContainsFunc(fields, func(f Candidate) bool { return f.Eligible && f.FieldRef == s.FieldRef }) {
			return false
		}
	}
	return true
}

func project(w stored, doc any, series []widgethistory.Series) map[string]*float64 {
	out := map[string]*float64{}
	for _, c := range candidates(w) {
		if !c.Eligible {
			continue
		}
		for _, s := range series {
			if s.Closed || s.FieldRef != c.FieldRef {
				continue
			}
			spec := w.Recipe.Rows[c.Row]
			raw, found := lookup(doc, spec.Value)
			shown, _, _ := show(raw, found, spec.Format, spec.Unit, nil)
			if found && shown.Number != nil && math.Abs(*shown.Number) <= 9007199254740991 && (s.Kind != "counter" || *shown.Number >= 0) {
				out[c.FieldRef] = shown.Number
			}
		}
	}
	return out
}

// StartHistory opens only an existing DB. Readiness is evaluated on demand so
// upgrading AppManagement after Core does not require restarting Core.
func (h *Hub) StartHistory(dataRoot string) {
	h.history = newHistory(filepath.Join(dataRoot, "stats", "widget-history"), filepath.Join(h.Root, restoreEpochFile))
	m := h.history
	go m.run(h)
}

func newHistory(dir, epochPath string) *History {
	ctx, cancel := context.WithCancel(context.Background())
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	return &History{dir: dir, epochPath: epochPath, key: key, due: map[string]time.Time{}, failures: map[string]int{}, running: map[string]bool{}, wake: make(chan struct{}, 1), ctx: ctx, cancel: cancel, done: make(chan struct{}), reads: make(chan struct{}, 4)}
}

func (h *Hub) StopHistory() {
	if h.history != nil {
		h.history.cancel()
		<-h.history.done
	}
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func (m *History) deferUntil(id string, at time.Time) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if due, ok := m.due[id]; ok && !time.Now().Before(due) {
		m.due[id] = time.Now().Add(max(time.Second, at.Sub(time.Now())))
	}
}

func (m *History) hasActive() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.due) > 0
}

func (m *History) signal() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func privateRegular(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 128 || info.Mode().Perm()&0077 != 0 {
		return nil, widgethistory.ErrUnavailable
	}
	if !historyOwned(info) {
		return nil, widgethistory.ErrUnavailable
	}
	parent, err := os.Lstat(filepath.Dir(path))
	if err != nil || !parent.IsDir() || !historyOwned(parent) || parent.Mode().Perm()&0022 != 0 {
		return nil, widgethistory.ErrUnavailable
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(info, actual) {
		return nil, widgethistory.ErrUnavailable
	}
	return io.ReadAll(io.LimitReader(f, 129))
}

// open is called with m.mu held. Without an existing store the default
// configuration can be read without creating files. A missing key with an
// existing DB is a fail-closed condition.
func (m *History) open(create bool) error {
	epoch, err := privateRegular(m.epochPath)
	if err != nil || !epochPattern.Match(epoch) {
		return widgethistory.ErrUnavailable
	}
	if m.ctx.Err() != nil {
		return widgethistory.ErrUnavailable
	}
	if m.store != nil {
		if string(epoch) != m.epoch {
			if err = m.store.BindEpoch(string(epoch)); err != nil {
				return err
			}
			clear(m.due)
			clear(m.failures)
			m.epoch = string(epoch)
		}
		return nil
	}
	dbPath := filepath.Join(m.dir, "history.sqlite")
	_, err = os.Lstat(dbPath)
	existing := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return widgethistory.ErrUnavailable
	}
	if !existing && !create {
		m.epoch = string(epoch)
		return nil
	}
	if err = widgethistory.EnsureDirectory(m.dir); err != nil {
		return err
	}
	keyPath := filepath.Join(m.dir, "binding-key")
	key, err := privateRegular(keyPath)
	if errors.Is(err, os.ErrNotExist) && !existing {
		key = m.key
		err = file.WriteFileAtomic(keyPath, key)
	}
	if err != nil || len(key) != 32 {
		return widgethistory.ErrUnavailable
	}
	st, err := widgethistory.Open(m.dir)
	if err != nil {
		return err
	}
	if err = st.BindEpoch(string(epoch)); err != nil {
		_ = st.Close()
		return err
	}
	m.store, m.key, m.epoch = st, key, string(epoch)
	policies, err := st.Policies()
	if err != nil {
		_ = st.Close()
		m.store = nil
		return err
	}
	for _, p := range policies {
		if p.State == "active" {
			// Start at distinct offsets, without reconstructing missed readings.
			offset := time.Duration(sha256.Sum256([]byte(p.WidgetID))[0]%30) * time.Second
			m.due[p.WidgetID] = maxTime(time.Now().Add(offset), p.LastAt.Add(time.Duration(p.IntervalSec)*time.Second))
		}
	}
	m.signal()
	return nil
}

func (m *History) source(w stored) string {
	r := w.Recipe
	return digest(m.key, []any{w.ID, w.Base, w.InsecureTLS, r.Path, r.Query, r.Headers, r.Basic, w.Secrets})
}

func (m *History) config(w stored) (HistoryConfig, string, error) {
	if err := m.open(false); err != nil {
		return HistoryConfig{}, "", err
	}
	c := widgethistory.Config{WidgetID: w.ID, State: "off", IntervalSec: max(300, w.Recipe.Refresh), RetentionDays: 7, Series: []widgethistory.Series{}, Health: "waiting"}
	var err error
	if m.store != nil {
		c, err = m.store.Config(w.ID, m.source(w))
		if errors.Is(err, widgethistory.ErrBinding) {
			// An external change (e.g. editing with an old Core) must not
			// make the old series accessible.
			if err = m.store.Delete(w.ID); err != nil {
				return HistoryConfig{}, "", err
			}
			delete(m.due, w.ID)
			c, err = m.store.Config(w.ID, m.source(w))
		}
		if err != nil {
			return HistoryConfig{}, "", err
		}
		if c.State == "pending" || c.State == "active" && !validPolicy(w, c) {
			if c.State != "pending" {
				if err = m.store.Invalidate(w.ID); err != nil {
					return HistoryConfig{}, "", err
				}
			}
			delete(m.due, w.ID)
			var fields []string
			for _, f := range candidates(w) {
				if f.Eligible {
					fields = append(fields, f.FieldRef)
				}
			}
			if err = m.store.Reconcile(w.ID, m.source(w), m.source(w), fields, false); err != nil {
				return HistoryConfig{}, "", err
			}
			c, err = m.store.Config(w.ID, m.source(w))
			if err != nil {
				return HistoryConfig{}, "", err
			}
		}
		if c.State == "off" {
			c.IntervalSec = max(300, w.Recipe.Refresh)
		}
	}
	tag := "\"" + digest(m.key, []any{w, c.Revision, m.epoch, c.Series}) + "\""
	return HistoryConfig{Config: c, Candidates: candidates(w)}, tag, nil
}

func (h *Hub) current(id string) (stored, error) {
	widgets := h.load()
	if i := find(widgets, id); i >= 0 {
		return widgets[i], nil
	}
	return stored{}, ErrNotFound
}

func (h *Hub) HistoryCapabilities() (int, error) {
	m := h.history
	if m == nil {
		return 0, widgethistory.ErrUnavailable
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.open(false); err != nil {
		return 0, err
	}
	if m.store == nil {
		return 24, nil
	}
	return m.store.Remaining()
}

func (h *Hub) HistoryConfig(id string) (HistoryConfig, string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	w, err := h.current(id)
	if err != nil {
		return HistoryConfig{}, "", err
	}
	m := h.history
	if m == nil {
		return HistoryConfig{}, "", widgethistory.ErrUnavailable
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.config(w)
}

func DecodeHistoryPolicy(data []byte) (widgethistory.PolicyInput, error) {
	var input widgethistory.PolicyInput
	if err := decodeStrict(data, &input); err != nil {
		return input, widgethistory.ErrInvalid
	}
	return input, nil
}

func (h *Hub) ConfigureHistory(id, etag string, input widgethistory.PolicyInput, remove bool) (HistoryConfig, string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	w, err := h.current(id)
	if err != nil {
		return HistoryConfig{}, "", err
	}
	m := h.history
	if m == nil {
		return HistoryConfig{}, "", widgethistory.ErrUnavailable
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	c, tag, err := m.config(w)
	if err != nil {
		return c, "", err
	}
	if etag != tag {
		return c, "", widgethistory.ErrStale
	}
	if remove {
		if m.store != nil {
			err = m.store.Delete(id)
		}
		delete(m.due, id)
	} else {
		if input.IntervalSec < w.Recipe.Refresh || input.IntervalSec > maxRefresh {
			return c, "", widgethistory.ErrInvalid
		}
		for i := range input.Selection {
			s := &input.Selection[i]
			n := slices.IndexFunc(c.Candidates, func(c Candidate) bool { return c.Eligible && c.FieldRef == s.FieldRef })
			if n < 0 {
				return c, "", widgethistory.ErrInvalid
			}
			s.Unit = c.Candidates[n].Unit
		}
		if err = m.open(true); err != nil {
			return c, "", err
		}
		_, err = m.store.Configure(id, m.source(w), c.Revision, input, h.Now())
		if err == nil {
			delete(m.failures, id)
			if input.State == "active" {
				m.due[id] = maxTime(time.Now(), c.LastAt.Add(time.Duration(input.IntervalSec)*time.Second))
			} else {
				delete(m.due, id)
			}
		}
	}
	if err != nil {
		return c, "", err
	}
	m.signal()
	return m.config(w)
}

func (h *Hub) QueryHistory(id string, ids []string, period string, points int) (widgethistory.History, error) {
	h.mu.Lock()
	w, err := h.current(id)
	h.mu.Unlock()
	if err != nil {
		return widgethistory.History{}, err
	}
	m := h.history
	if m == nil {
		return widgethistory.History{}, widgethistory.ErrUnavailable
	}
	m.mu.Lock()
	if err = m.open(false); err != nil || m.store == nil {
		m.mu.Unlock()
		if err == nil {
			err = widgethistory.ErrNotFound
		}
		return widgethistory.History{}, err
	}
	tag := m.source(w)
	epoch := m.epoch
	result, err := m.store.Query(id, tag, ids, period, points, h.Now())
	m.mu.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	current, checkErr := h.current(id)
	if checkErr != nil || !sameRequest(w, current) || !maps.Equal(w.Secrets, current.Secrets) {
		return widgethistory.History{}, widgethistory.ErrNotFound
	}
	if err != nil {
		return result, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	c, _, checkErr := m.config(current)
	if checkErr != nil || c.Revision != result.Revision || epoch != m.epoch || !slices.ContainsFunc(c.Series, func(s widgethistory.Series) bool { return s.ID == ids[0] }) {
		return widgethistory.History{}, widgethistory.ErrStale
	}
	return result, nil
}

// Before a widget edit, make the former policy durably pending. A failure
// leaves the widget file untouched. After a successful save, reconcile the
// unchanged numerical fields; request changes remove the old data.
func (m *History) beforeChange(w stored) (bool, error) {
	if m == nil {
		return false, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.store == nil {
		if _, err := os.Lstat(filepath.Join(m.dir, "history.sqlite")); errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
	}
	if err := m.open(false); err != nil {
		return false, err
	}
	if m.store == nil {
		return false, nil
	}
	c, _, err := m.config(w)
	if err != nil {
		return false, err
	}
	delete(m.due, w.ID)
	if c.State == "off" {
		return false, nil
	}
	return c.State == "active", m.store.Invalidate(w.ID)
}

func (m *History) afterChange(old, next stored, resume bool, removed bool) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.store == nil {
		return nil
	}
	if removed {
		delete(m.failures, old.ID)
		return m.store.Forget(old.ID)
	}
	var fields []string
	for _, c := range candidates(next) {
		if c.Eligible {
			fields = append(fields, c.FieldRef)
		}
	}
	if err := m.store.Reconcile(old.ID, m.source(old), m.source(next), fields, resume); err != nil {
		return err
	}
	c, err := m.store.Config(next.ID, m.source(next))
	if err == nil && c.State == "active" && c.IntervalSec >= next.Recipe.Refresh {
		m.due[next.ID] = maxTime(time.Now(), c.LastAt.Add(time.Duration(c.IntervalSec)*time.Second))
	} else if err == nil && c.State == "active" {
		if err = m.store.Invalidate(next.ID); err == nil {
			err = m.store.Reconcile(next.ID, m.source(next), m.source(next), fields, false)
		}
	}
	m.signal()
	return err
}

type historyObservation struct {
	config widgethistory.Config
	tag    string
	epoch  string
}

func (m *History) observation(w stored) *historyObservation {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	due, ok := m.due[w.ID]
	if !ok || time.Now().Before(due) {
		return nil
	}
	if m.open(false) != nil || m.store == nil {
		m.due[w.ID] = time.Now().Add(time.Minute)
		return nil
	}
	if _, ok = m.due[w.ID]; !ok {
		return nil
	}
	tag := m.source(w)
	c, err := m.store.Config(w.ID, tag)
	if err != nil || c.State != "active" || !validPolicy(w, c) {
		delete(m.due, w.ID)
		return nil
	}
	return &historyObservation{c, tag, m.epoch}
}

func (m *History) record(w stored, probe *historyObservation, at time.Time, doc any, failed bool) {
	if probe == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.store == nil || m.open(false) != nil {
		return
	}
	c := probe.config
	if probe.epoch != m.epoch {
		return
	}
	current, err := m.store.Config(w.ID, probe.tag)
	if err != nil || current.Revision != c.Revision || current.State != "active" || !slices.Equal(current.Series, c.Series) {
		return
	}
	err = m.store.Record(w.ID, probe.tag, c.Revision, at, project(w, doc, c.Series), failed)
	if err != nil {
		if !errors.Is(err, widgethistory.ErrStale) && !errors.Is(err, widgethistory.ErrBinding) {
			m.due[w.ID] = time.Now().Add(time.Duration(c.IntervalSec) * time.Second)
		}
		return
	}
	delay := time.Duration(c.IntervalSec) * time.Second
	if failed {
		m.failures[w.ID]++
		delay = min(delay*time.Duration(1<<min(m.failures[w.ID], 4)), max(delay, 15*time.Minute))
	} else {
		delete(m.failures, w.ID)
	}
	m.due[w.ID] = time.Now().Add(delay)
	m.signal()
}

func (m *History) run(h *Hub) {
	defer close(m.done)
	workers := make(chan struct{}, 2)
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	lastFlush, lastSweep := time.Now(), time.Now()
	// An existing database may precede the restore marker at service startup.
	_, statErr := os.Lstat(filepath.Join(m.dir, "history.sqlite"))
	retryOpen := !errors.Is(statErr, os.ErrNotExist)
	retryAt := time.Now()
	backoff := time.Minute
	for {
		m.mu.Lock()
		wait := time.Hour
		now := time.Now()
		if retryOpen && m.store == nil {
			if !now.Before(retryAt) {
				if err := m.open(false); err != nil {
					log.Print("widget history unavailable, retrying")
					retryAt = now.Add(backoff)
					backoff = min(backoff*2, 15*time.Minute)
				} else {
					retryOpen = false
				}
			}
			if retryOpen {
				wait = time.Until(retryAt)
			}
		}
		if m.store != nil {
			retryOpen = false
			if now.Sub(lastFlush) >= 5*time.Minute {
				if err := m.store.Flush(); err != nil {
					log.Print("widget history batch could not be saved")
				}
				lastFlush = now
			}
			if now.Sub(lastSweep) >= time.Hour {
				if err := m.store.Sweep(h.Now()); err != nil {
					log.Print("widget history cleanup deferred")
				}
				lastSweep = now
			}
			wait = min(time.Until(lastFlush.Add(5*time.Minute)), time.Until(lastSweep.Add(time.Hour)))
		}
		for id, due := range m.due {
			if m.running[id] {
				continue
			}
			if now.Before(due) {
				wait = min(wait, time.Until(due))
				continue
			}
			select {
			case workers <- struct{}{}:
				m.running[id] = true
				go func(id string) {
					_, err := h.card(m.ctx, id, true)
					m.mu.Lock()
					delete(m.running, id)
					if errors.Is(err, ErrNotFound) {
						delete(m.due, id)
					} else if due, ok := m.due[id]; ok && !time.Now().Before(due) {
						m.due[id] = time.Now().Add(5 * time.Second)
					}
					m.mu.Unlock()
					<-workers
					m.signal()
				}(id)
			default:
				wait = min(wait, time.Second)
			}
		}
		m.mu.Unlock()
		var tick <-chan time.Time
		if wait < time.Hour {
			timer.Reset(max(wait, time.Millisecond))
			tick = timer.C
		}
		select {
		case <-tick:
		case <-m.wake:
			timer.Stop()
		case <-m.ctx.Done():
			timer.Stop()
			// No new jobs; wait for both workers to return before closing.
			workers <- struct{}{}
			workers <- struct{}{}
			m.mu.Lock()
			if m.store != nil {
				if err := m.store.Close(); err != nil {
					log.Print("widget history shutdown flush failed")
				}
				m.store = nil
			}
			m.mu.Unlock()
			return
		}
	}
}
