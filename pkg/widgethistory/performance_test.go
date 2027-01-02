package widgethistory

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// BenchmarkHistory measures a full seven-day window with minute observations.
// The setup uses the normal recorder and batch writer, but advances its clock
// so the benchmark avoids real network traffic or a week of wall-clock time.
func BenchmarkHistory(b *testing.B) {
	for _, widgets := range []int{1, 10, 50} {
		b.Run(fmt.Sprintf("%d_widgets", widgets), func(b *testing.B) {
			dir := filepath.Join(b.TempDir(), "history")
			s, err := Open(dir)
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { s.Close() })
			at := time.Now().Truncate(time.Minute).Add(-7 * 24 * time.Hour)
			configs := make([]Config, 0, min(widgets, 12))
			for i := 0; i < widgets; i++ {
				c, err := s.Configure(fmt.Sprintf("widget%02d", i), "source", 0, PolicyInput{
					State: "active", IntervalSec: 60, RetentionDays: 7, Selection: []Selection{first, second},
				}, at)
				if errors.Is(err, ErrQuota) && i >= 12 {
					continue
				}
				if err != nil {
					b.Fatal(err)
				}
				configs = append(configs, c)
			}
			b.StopTimer()
			start := time.Now()
			for minute := 0; minute < 7*24*60; minute++ {
				clock := at.Add(time.Duration(minute) * time.Minute)
				for _, c := range configs {
					if err := s.Record(c.WidgetID, c.SourceTag, c.Revision, clock, values(float64(minute%100), float64(minute)), false); err != nil {
						b.Fatal(err)
					}
				}
				if minute%5 == 4 {
					if err := s.Flush(); err != nil {
						b.Fatal(err)
					}
				}
			}
			if err := s.Flush(); err != nil {
				b.Fatal(err)
			}
			info, err := os.Stat(filepath.Join(dir, "history.sqlite"))
			if err != nil {
				b.Fatal(err)
			}
			fillSeconds := time.Since(start).Seconds()
			c := configs[0]
			ids := []string{c.Series[0].ID, c.Series[1].ID}
			now := at.Add(7 * 24 * time.Hour)
			b.ReportAllocs()
			b.ResetTimer()
			b.StartTimer()
			for i := 0; i < b.N; i++ {
				h, err := s.Query(c.WidgetID, c.SourceTag, ids, "7d", 360, now)
				if err != nil || h.Series[0].Summary.N != 7*24*60 {
					b.Fatalf("query: n=%d err=%v", h.Series[0].Summary.N, err)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(info.Size()), "db_bytes")
			b.ReportMetric(fillSeconds, "fill_seconds")
			b.ReportMetric(float64(len(configs)), "active_widgets")
		})
	}
}
