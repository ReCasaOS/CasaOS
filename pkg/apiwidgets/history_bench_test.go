package apiwidgets

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS/pkg/widgethistory"
)

// BenchmarkHistoryWorkload compares the shared Card path with and without
// a policy. It advances the observation clock a minute per iteration rather
// than sleeping for a day; the real background timer is tested separately.
func BenchmarkHistoryWorkload(b *testing.B) {
	for _, requested := range []int{1, 10, 50} {
		for _, active := range []bool{false, true} {
			b.Run(fmt.Sprintf("%d/history=%v", requested, active), func(b *testing.B) {
				root := b.TempDir()
				epoch := filepath.Join(root, "epoch")
				if err := os.WriteFile(epoch, []byte("0123456789abcdef0123456789abcdef\n"), 0600); err != nil {
					b.Fatal(err)
				}
				h := New(root)
				h.allowed = anywhere
				h.history = newHistory(filepath.Join(root, "stats", "widget-history"), epoch)
				b.Cleanup(func() {
					if h.history.store != nil {
						_ = h.history.store.Close()
					}
				})
				clock := time.Now()
				h.Now = func() time.Time { return clock }
				var hits atomic.Int64
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					hits.Add(1)
					_, _ = fmt.Fprint(w, `{"download":100,"upload":20,"status":"ok"}`)
				}))
				defer server.Close()
				recipe := []byte(`{"recasaos_widget":1,"name":"Speed","path":"/metrics","layout":"rows","refresh":60,"rows":[{"label":"Download","value":"/download","format":"number","unit":"Mbit/s"},{"label":"Upload","value":"/upload","format":"number","unit":"Mbit/s"},{"label":"State","value":"/status","format":"text"}]}`)
				var ids []string
				for range requested {
					v, err := h.Create(Change{Base: server.URL, Recipe: recipe})
					if err != nil {
						if len(ids) != maxWidgets {
							b.Fatal(err)
						}
						continue
					}
					ids = append(ids, v.ID)
					if active {
						cfg, tag, err := h.HistoryConfig(v.ID)
						if err != nil {
							b.Fatal(err)
						}
						_, _, err = h.ConfigureHistory(v.ID, tag, widgethistory.PolicyInput{State: "active", IntervalSec: 60, RetentionDays: 7, Selection: []widgethistory.Selection{
							{FieldRef: cfg.Candidates[0].FieldRef, Kind: "gauge"}, {FieldRef: cfg.Candidates[1].FieldRef, Kind: "gauge"},
						}}, false)
						if err != nil {
							b.Fatal(err)
						}
					}
				}
				b.ReportAllocs()
				runtime.GC()
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				b.ResetTimer()
				for cycle := 0; cycle < b.N; cycle++ {
					clock = clock.Add(time.Minute)
					for _, id := range ids {
						if active {
							h.history.due[id] = time.Now().Add(-time.Second)
						}
						// Two browser copies every minute; the first fetch is shared.
						_, err := h.Card(context.Background(), id)
						if err != nil {
							b.Fatal(err)
						}
						_, err = h.Card(context.Background(), id)
						if err != nil {
							b.Fatal(err)
						}
					}
					if active && (cycle+1)%5 == 0 {
						if err := h.history.store.Flush(); err != nil {
							b.Fatal(err)
						}
					}
				}
				b.StopTimer()
				runtime.GC()
				runtime.ReadMemStats(&after)
				b.ReportMetric(float64(len(ids)), "widgets")
				b.ReportMetric(float64(hits.Load())/float64(b.N), "GET/cycle")
				b.ReportMetric(float64(int64(after.HeapAlloc)-int64(before.HeapAlloc)), "heap-delta-B")
				if active {
					if err := h.history.store.Flush(); err != nil {
						b.Fatal(err)
					}
					stat, err := os.Stat(filepath.Join(h.history.dir, "history.sqlite"))
					if err != nil {
						b.Fatal(err)
					}
					b.ReportMetric(float64(stat.Size()), "db-B")
				}
			})
		}
	}
}
