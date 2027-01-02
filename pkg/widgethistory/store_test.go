package widgethistory

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var first = Selection{FieldRef: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Kind: "gauge", Unit: "°C"}
var second = Selection{FieldRef: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Kind: "counter", Unit: "kWh"}

func testStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "history"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err = s.BindEpoch("epoch"); err != nil {
		t.Fatal(err)
	}
	return s
}

func configure(t *testing.T, s *Store, id string, now time.Time, selection ...Selection) Config {
	t.Helper()
	c, err := s.Configure(id, "source", 0, PolicyInput{State: "active", IntervalSec: 60, RetentionDays: 7, Selection: selection}, now)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func values(a, b float64) map[string]*float64 {
	return map[string]*float64{first.FieldRef: &a, second.FieldRef: &b}
}

func TestStoreObservationsAndRecovery(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "history")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.BindEpoch("epoch"); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Truncate(time.Minute)
	c := configure(t, s, "abcd1234", at, first, second)
	for i := 0; i < 5; i++ {
		if err = s.Record(c.WidgetID, c.SourceTag, c.Revision, at.Add(time.Duration(i)*time.Minute), values(float64(i*2-4), float64(i*100)), i == 2); err != nil {
			t.Fatal(err)
		}
	}
	ids := []string{c.Series[0].ID, c.Series[1].ID}
	check := func(s *Store) {
		t.Helper()
		h, err := s.Query(c.WidgetID, c.SourceTag, ids, "1h", 360, at.Add(5*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		g, counter := h.Series[0], h.Series[1]
		if g.Summary.N != 4 || *g.Summary.Mean != 0 || *g.Summary.Min != -4 || *g.Summary.Max != 4 || g.Unit != "°C" || len(g.Points) != 5 || g.Points[2].Q != "error" || g.Points[3].Q != "break" {
			t.Fatalf("gauge: %+v", g)
		}
		if counter.Summary.N != 4 || counter.Summary.Mean != nil || *counter.Summary.Last != 400 || counter.Unit != "kWh" {
			t.Fatalf("counter: %+v", counter)
		}
	}
	check(s)
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err = s.BindEpoch("epoch"); err != nil {
		t.Fatal(err)
	}
	check(s)
	if err = s.BindEpoch("new epoch"); err != nil {
		t.Fatal(err)
	}
	config, err := s.Config(c.WidgetID, c.SourceTag)
	if err != nil || config.State != "off" || len(config.Series) != 0 {
		t.Fatalf("restore: %+v %v", config, err)
	}
}

func TestConcurrentRecordAndQuota(t *testing.T) {
	s := testStore(t)
	at := time.Now().Truncate(time.Minute)
	c := configure(t, s, "abcd1234", at, first, second)
	var wg sync.WaitGroup
	for range 25 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Record(c.WidgetID, c.SourceTag, c.Revision, at, values(1, 2), false); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	h, err := s.Query(c.WidgetID, c.SourceTag, []string{c.Series[0].ID}, "1h", 12, at.Add(time.Minute))
	if err != nil || h.Series[0].Summary.N != 1 {
		t.Fatalf("duplicates: %+v %v", h, err)
	}
	for i := 0; i < 11; i++ {
		configure(t, s, fmt.Sprintf("widget%02d", i), at, first, second)
	}
	for i := 12; i < 50; i++ {
		if _, err = s.Configure(fmt.Sprintf("widget%02d", i), "source", 0, PolicyInput{State: "active", IntervalSec: 60, RetentionDays: 7, Selection: []Selection{first, second}}, at); !errors.Is(err, ErrQuota) {
			t.Fatal(err)
		}
	}
	if err = s.Forget(c.WidgetID); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Remaining(); err != nil || n != 2 {
		t.Fatalf("remaining %d %v", n, err)
	}
}

func TestPolicyReconcileAndRetention(t *testing.T) {
	s := testStore(t)
	at := time.Now().Truncate(time.Minute)
	c := configure(t, s, "abcd1234", at, first, second)
	if err := s.Record(c.WidgetID, c.SourceTag, c.Revision, at.Add(-48*time.Hour), values(4, 5), false); err != nil {
		t.Fatal(err)
	}
	// Flush before updating the recipe.
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := s.Invalidate(c.WidgetID); err != nil {
		t.Fatal(err)
	}
	if err := s.Record(c.WidgetID, c.SourceTag, c.Revision, at, values(5, 6), false); !errors.Is(err, ErrBinding) {
		t.Fatal(err)
	}
	if err := s.Reconcile(c.WidgetID, c.SourceTag, c.SourceTag, []string{first.FieldRef}, true); err != nil {
		t.Fatal(err)
	}
	updated, err := s.Config(c.WidgetID, c.SourceTag)
	if err != nil || updated.Series[0].ID != c.Series[0].ID || !updated.Series[1].Closed || updated.State != "active" {
		t.Fatalf("reconcile: %+v %v", updated, err)
	}
	updated, err = s.Configure(c.WidgetID, c.SourceTag, updated.Revision, PolicyInput{State: "active", IntervalSec: 60, RetentionDays: 1, Selection: []Selection{first}}, at)
	if err != nil {
		t.Fatal(err)
	}
	h, err := s.Query(c.WidgetID, c.SourceTag, []string{c.Series[0].ID}, "7d", 360, at)
	if err != nil || !h.RetentionLimited || h.Series[0].Summary.N != 0 {
		t.Fatalf("cutoff: %+v %v", h, err)
	}
	if err = s.Sweep(at); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = s.db.QueryRow("SELECT COUNT(*) FROM sample").Scan(&count); err != nil || count != 0 {
		t.Fatalf("expired: %v %d", err, count)
	}
	if err = s.Invalidate(c.WidgetID); err != nil {
		t.Fatal(err)
	}
	if err = s.Reconcile(c.WidgetID, c.SourceTag, "new source", []string{first.FieldRef}, false); err != nil {
		t.Fatal(err)
	}
	updated, err = s.Config(c.WidgetID, "new source")
	if err != nil || updated.State != "off" || len(updated.Series) != 0 {
		t.Fatalf("source switch: %+v %v", updated, err)
	}
}

func TestPageAndBufferBounds(t *testing.T) {
	s := testStore(t)
	at := time.Now()
	var pages int
	if err := s.db.QueryRow("PRAGMA max_page_count").Scan(&pages); err != nil || pages != 8192 {
		t.Fatalf("page cap %d %v", pages, err)
	}
	c := configure(t, s, "abcd1234", at, first, second)
	for i := 0; i < maxBuffered/2; i++ {
		if err := s.Record(c.WidgetID, c.SourceTag, c.Revision, at.Add(time.Duration(i)*time.Minute), values(1, 2), false); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Record(c.WidgetID, c.SourceTag, c.Revision, at.Add(maxBuffered*time.Minute), values(1, 2), false); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
}

func TestMissingInvalidAndGap(t *testing.T) {
	s := testStore(t)
	at := time.Now().Truncate(time.Minute)
	c := configure(t, s, "abcd1234", at, first, second)
	if err := s.Record(c.WidgetID, c.SourceTag, c.Revision, at, values(math.NaN(), -1), false); err != nil {
		t.Fatal(err)
	}
	if err := s.Record(c.WidgetID, c.SourceTag, c.Revision, at.Add(time.Minute), values(4, 4.2), false); err != nil {
		t.Fatal(err)
	}
	if err := s.Record(c.WidgetID, c.SourceTag, c.Revision, at.Add(4*time.Minute), values(6, 5), false); err != nil {
		t.Fatal(err)
	}
	ids := []string{c.Series[0].ID, c.Series[1].ID}
	h, err := s.Query(c.WidgetID, c.SourceTag, ids, "1h", 360, at.Add(5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	for _, series := range h.Series {
		if len(series.Points) != 3 || series.Points[0].Q != "missing" || series.Points[0].V != nil || series.Points[1].Q != "break" || series.Points[2].Q != "break" || series.Summary.N != 2 {
			t.Fatalf("gap: %+v", series)
		}
	}
	if _, err = s.Query(c.WidgetID, "wrong", ids, "1h", 144, at); !errors.Is(err, ErrBinding) {
		t.Fatal(err)
	}
	other := configure(t, s, "abcd1235", at, first)
	if _, err = s.Query(c.WidgetID, c.SourceTag, []string{other.Series[0].ID}, "1h", 144, at); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	h, err = s.Query(other.WidgetID, other.SourceTag, []string{other.Series[0].ID}, "1h", 144, at)
	raw, marshalErr := json.Marshal(h)
	if err != nil || marshalErr != nil || !strings.Contains(string(raw), `"summary":{"n":0,"min":null,"max":null,"mean":null}`) {
		t.Fatalf("empty summary: %s %v", raw, err)
	}
}

func TestInvalidatePreservesAcceptedSamples(t *testing.T) {
	s := testStore(t)
	at := time.Now().Truncate(time.Minute)
	c := configure(t, s, "abcd1234", at, first)
	if err := s.Record(c.WidgetID, c.SourceTag, c.Revision, at, values(11, 0), false); err != nil {
		t.Fatal(err)
	}
	if err := s.Invalidate(c.WidgetID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Query(c.WidgetID, c.SourceTag, []string{c.Series[0].ID}, "1h", 12, at.Add(time.Minute)); !errors.Is(err, ErrBinding) {
		t.Fatal(err)
	}
	if err := s.Reconcile(c.WidgetID, c.SourceTag, c.SourceTag, []string{first.FieldRef}, true); err != nil {
		t.Fatal(err)
	}
	h, err := s.Query(c.WidgetID, c.SourceTag, []string{c.Series[0].ID}, "1h", 12, at.Add(time.Minute))
	if err != nil || h.Series[0].Summary.N != 1 {
		t.Fatalf("accepted sample lost: %+v %v", h, err)
	}
}
