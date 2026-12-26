package widgethistory

import (
	"context"
	"database/sql"
	"math"
	"slices"
	"time"
)

func rangeDuration(name string) time.Duration {
	switch name {
	case "1h":
		return time.Hour
	case "24h":
		return 24 * time.Hour
	case "7d":
		return 7 * 24 * time.Hour
	default:
		return 0
	}
}

// Query reads local observations only. The lock includes buffered observations
// and the database so an in-progress transaction cannot produce a duplicate.
func (s *Store) Query(widgetID, sourceTag string, ids []string, rangeName string, maxPoints int, now time.Time) (History, error) {
	duration := rangeDuration(rangeName)
	if duration == 0 || maxPoints < 12 || maxPoints > 360 || len(ids) < 1 || len(ids) > MaxPerWidget {
		return History{}, ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.config(widgetID)
	if err != nil {
		return History{}, err
	}
	if c.State == "off" {
		return History{}, ErrNotFound
	}
	if c.State == "pending" || c.SourceTag != sourceTag {
		return History{}, ErrBinding
	}
	to := now.UnixMilli()
	from := to - duration.Milliseconds()
	cutoff := now.Add(-time.Duration(c.RetentionDays) * 24 * time.Hour).UnixMilli()
	h := History{Revision: c.Revision, From: from, To: to, StepMs: (to - from + int64(maxPoints) - 1) / int64(maxPoints), RetentionLimited: from < cutoff, Series: []SeriesHistory{}}
	seen := map[string]bool{}
	series := make([]Series, 0, len(ids))
	for _, id := range ids {
		if !fieldPattern.MatchString(id) || seen[id] {
			return History{}, ErrInvalid
		}
		seen[id] = true
		i := slices.IndexFunc(c.Series, func(x Series) bool { return x.ID == id })
		if i < 0 {
			return History{}, ErrNotFound
		}
		series = append(series, c.Series[i])
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, x := range series {
		result, err := s.querySeries(ctx, x, cutoff, h)
		if err != nil {
			return History{}, err
		}
		h.Series = append(h.Series, result)
	}
	return h, nil
}

type aggregate struct {
	n                 int
	sum, lo, hi, last float64
}

func (a *aggregate) add(v float64) {
	if a.n == 0 {
		a.lo = v
		a.hi = v
	} else {
		a.lo = math.Min(a.lo, v)
		a.hi = math.Max(a.hi, v)
	}
	a.n++
	a.sum += v
	a.last = v
}

type bin struct {
	aggregate
	q string
}

type collector struct {
	result         SeriesHistory
	from, to, step int64
	all            aggregate
	bins           []bin
	previous       sample
	havePrevious   bool
}

func (c *collector) add(p sample) {
	if p.at >= c.to {
		return
	}
	c.result.LastAttempt = p.quality
	if p.value != nil {
		c.result.Last = &Observation{At: p.at, Value: *p.value}
	}
	if p.at < c.from {
		return
	}
	i := int((p.at - c.from) / c.step)
	b := &c.bins[i]
	split := !c.havePrevious || c.previous.quality != "ok" || p.segment != c.previous.segment ||
		p.at-c.previous.at > int64(c.previous.interval)*1500
	if p.value == nil {
		if b.n > 0 {
			b.q = "isolated"
		} else {
			b.q = p.quality
		}
	} else {
		if b.q == "missing" || b.q == "error" || split && b.n > 0 {
			b.q = "isolated"
		} else if b.q == "" {
			b.q = "ok"
			if split && c.havePrevious {
				b.q = "break"
			}
		}
		b.add(*p.value)
		c.all.add(*p.value)
	}
	c.previous = p
	c.havePrevious = true
}

func (c *collector) finish() SeriesHistory {
	previousIsolated := false
	for i, b := range c.bins {
		if b.q == "" {
			continue
		}
		p := Point{I: i, N: b.n, Q: b.q}
		if b.n > 0 {
			if c.result.Kind == "counter" {
				p.V = &b.last
			} else {
				average := b.sum / float64(b.n)
				p.V = &average
				p.Lo = &b.lo
				p.Hi = &b.hi
			}
			if previousIsolated && p.Q == "ok" {
				p.Q = "break"
			}
		}
		previousIsolated = b.q == "isolated"
		c.result.Points = append(c.result.Points, p)
	}
	c.result.Summary.N = c.all.n
	c.result.Summary.counter = c.result.Kind == "counter"
	if c.all.n > 0 {
		if c.result.Kind == "counter" {
			c.result.Summary.Last = &c.all.last
		} else {
			average := c.all.sum / float64(c.all.n)
			c.result.Summary.Min = &c.all.lo
			c.result.Summary.Max = &c.all.hi
			c.result.Summary.Mean = &average
		}
	}
	return c.result
}

func scanSample(row interface{ Scan(...any) error }) (sample, error) {
	var p sample
	var v sql.NullFloat64
	err := row.Scan(&p.at, &v, &p.quality, &p.segment, &p.interval)
	if v.Valid {
		p.value = &v.Float64
	}
	return p, err
}

func (s *Store) querySeries(ctx context.Context, x Series, cutoff int64, h History) (SeriesHistory, error) {
	result := SeriesHistory{ID: x.ID, Kind: x.Kind, Unit: x.Unit, LastAttempt: "none", Points: []Point{}}
	c := collector{result: result, from: h.From, to: h.To, step: h.StepMs, bins: make([]bin, (h.To-h.From+h.StepMs-1)/h.StepMs)}
	start := max(cutoff, h.From)
	// Most recent observation and successful observation before the visible window.
	// These need not be the same row.
	for _, clause := range []string{" AND quality='ok'", ""} {
		p, err := scanSample(s.db.QueryRowContext(ctx, "SELECT at_ms,value,quality,segment,interval_s FROM sample WHERE sid=? AND at_ms>=? AND at_ms<?"+clause+" ORDER BY at_ms DESC LIMIT 1", x.sid, cutoff, start))
		if err == nil {
			c.add(p)
		} else if err != sql.ErrNoRows {
			return result, err
		}
	}
	rows, err := s.db.QueryContext(ctx, "SELECT at_ms,value,quality,segment,interval_s FROM sample WHERE sid=? AND at_ms>=? AND at_ms<? ORDER BY at_ms", x.sid, start, h.To)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		p, err := scanSample(rows)
		if err != nil {
			return result, err
		}
		c.add(p)
	}
	if err = rows.Err(); err != nil {
		return result, err
	}
	// Buffered values are always newer than the committed samples for a series.
	for _, p := range s.pending {
		if p.sid == x.sid && p.at >= cutoff {
			c.add(p)
		}
	}
	return c.finish(), nil
}
