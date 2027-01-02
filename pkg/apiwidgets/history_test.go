package apiwidgets

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS/pkg/widgethistory"
)

func historyHub(t *testing.T) (*Hub, string) {
	t.Helper()
	h := testHub(t)
	epoch := filepath.Join(h.Root, "epoch")
	if err := os.WriteFile(epoch, []byte("0123456789abcdef0123456789abcdef\n"), 0600); err != nil {
		t.Fatal(err)
	}
	h.history = newHistory(filepath.Join(h.Root, "stats", "widget-history"), epoch)
	t.Cleanup(func() {
		h.history.mu.Lock()
		defer h.history.mu.Unlock()
		if h.history.store != nil {
			_ = h.history.store.Close()
		}
	})
	return h, epoch
}

func historyRecipe(t *testing.T, label string) []byte {
	return widgetRecipe(t, func(m map[string]any) {
		m["refresh"] = 60
		m["rows"] = []any{
			map[string]any{"label": label, "value": "/n", "format": "number", "unit": "Mbit/s", "rules": []any{map[string]any{"op": "gt", "to": 1, "level": "ok", "text": "Fast"}}},
			map[string]any{"label": "Progress", "value": "/progress", "format": "ratio"},
			map[string]any{"label": "Total", "value": "/total", "format": "bytes"},
			map[string]any{"label": "State", "value": "/state", "format": "text"},
		}
	})
}

func enableHistory(t *testing.T, h *Hub, id string) HistoryConfig {
	t.Helper()
	cfg, tag, err := h.HistoryConfig(id)
	if err != nil {
		t.Fatal(err)
	}
	input := widgethistory.PolicyInput{State: "active", IntervalSec: 60, RetentionDays: 7, Selection: []widgethistory.Selection{
		{FieldRef: cfg.Candidates[0].FieldRef, Kind: "gauge"}, {FieldRef: cfg.Candidates[1].FieldRef, Kind: "gauge"}, {FieldRef: cfg.Candidates[2].FieldRef, Kind: "counter"},
	}}
	cfg, _, err = h.ConfigureHistory(id, tag, input, false)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestHistoricalCardSingleFetchAndProjection(t *testing.T) {
	h, _ := historyHub(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `{"n":42.5,"progress":0.83,"total":1099511627776,"state":"idle"}`)
	}))
	defer srv.Close()
	view, err := h.Create(Change{Base: srv.URL, Recipe: historyRecipe(t, "Speed"), Secrets: filled()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(h.history.dir); !os.IsNotExist(err) {
		t.Fatal("history written without activation")
	}
	cfg := enableHistory(t, h, view.ID)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			card, err := h.Card(context.Background(), view.ID)
			if err != nil || len(card.Rows) != 4 || card.Rows[0].Value.Text != "Fast" {
				t.Errorf("card %v %v", card, err)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("expected one GET, got %d", calls.Load())
	}
	ids := []string{cfg.Series[0].ID, cfg.Series[1].ID, cfg.Series[2].ID}
	h.Now = func() time.Time { return time.Now().Add(time.Second) }
	history, err := h.QueryHistory(view.ID, ids, "1h", 60)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []float64{42.5, 83, 1099511627776} {
		s := history.Series[i]
		if s.Last == nil || s.Last.Value != want || s.Summary.N != 1 {
			t.Fatalf("series %d: %+v", i, s)
		}
		if i == 2 && s.Summary.Mean != nil {
			t.Fatal("counter averaged")
		}
	}
	if calls.Load() != 1 {
		t.Fatal("history query made network request")
	}
}

func TestHistoryRestoreAndRebinding(t *testing.T) {
	h, epoch := historyHub(t)
	srv := httptest.NewServer(answer(`{"n":2,"progress":0.2,"total":20}`))
	defer srv.Close()
	view, err := h.Create(Change{Base: srv.URL, Recipe: historyRecipe(t, "Speed"), Secrets: filled()})
	if err != nil {
		t.Fatal(err)
	}
	cfg := enableHistory(t, h, view.ID)
	id := cfg.Series[0].ID
	mustCard(t, h, view.ID)
	if _, err = h.Update(view.ID, Change{Base: srv.URL, Recipe: historyRecipe(t, "Renamed")}); err != nil {
		t.Fatal(err)
	}
	cfg2, _, err := h.HistoryConfig(view.ID)
	if err != nil || cfg2.Series[0].ID != id || cfg2.State != "active" {
		t.Fatalf("cosmetic change %+v %v", cfg2, err)
	}
	if _, err = h.Update(view.ID, Change{Base: srv.URL, Recipe: historyRecipe(t, "Renamed"), Secrets: map[string]string{"k": "changed"}}); err != nil {
		t.Fatal(err)
	}
	cfg2, _, err = h.HistoryConfig(view.ID)
	if err != nil || cfg2.State != "off" || len(cfg2.Series) != 0 {
		t.Fatalf("source change %+v %v", cfg2, err)
	}
	cfg2 = enableHistory(t, h, view.ID)
	mustCard(t, h, view.ID)
	if err = os.WriteFile(epoch, []byte("11111111111111111111111111111111\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg2, _, err = h.HistoryConfig(view.ID)
	if err != nil || cfg2.State != "off" || len(cfg2.Series) != 0 {
		t.Fatalf("epoch change %+v %v", cfg2, err)
	}
}

func TestHistoryBackgroundAndDisabled(t *testing.T) {
	h, _ := historyHub(t)
	var count atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		fmt.Fprint(w, `{"n":2,"progress":0.2,"total":20}`)
	}))
	defer srv.Close()
	w, err := h.Create(Change{Base: srv.URL, Recipe: historyRecipe(t, "Speed"), Secrets: filled()})
	if err != nil {
		t.Fatal(err)
	}
	go h.history.run(h)
	t.Cleanup(h.StopHistory)
	// No request for an inactive widget.
	time.Sleep(25 * time.Millisecond)
	if count.Load() != 0 {
		t.Fatal("disabled widget fetched")
	}
	enableHistory(t, h, w.ID)
	deadline := time.Now().Add(3 * time.Second)
	for count.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if count.Load() != 1 {
		t.Fatalf("scheduler fetched %d times", count.Load())
	}
	mustCard(t, h, w.ID)
	if count.Load() != 1 {
		t.Fatal("card bypassed scheduled cache")
	}
}

func TestHistoryPolicyStrict(t *testing.T) {
	for _, body := range []string{
		`{"state":"active","state":"paused"}`,
		`{"state":"active","selection":[{"fieldRef":"value","kind":"gauge","unit":"secret"}]}`,
		`{"state":"active","url":"http://127.0.0.1"}`,
	} {
		if _, err := DecodeHistoryPolicy([]byte(body)); err == nil {
			t.Fatalf("accepted %s", body)
		}
	}
}
