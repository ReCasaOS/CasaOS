package widgethistory

import (
	"database/sql"
	"math"
	"time"
)

// Record adds a single set of selected numeric observations at its original fetch time.
// The caller controls scheduling. Duplicate and early reads do not become samples.
func (s *Store) Record(widgetID, sourceTag string, revision int64, at time.Time, values map[string]*float64, failed bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.config(widgetID)
	if err != nil {
		return err
	}
	if c.State != "active" || c.SourceTag != sourceTag {
		return ErrBinding
	}
	if c.Revision != revision {
		return ErrStale
	}
	if !storageAvailable(s.dir) {
		s.health[widgetID] = "full"
		return ErrUnavailable
	}
	if !c.LastAt.IsZero() {
		if at.Before(c.LastAt) {
			s.health[widgetID] = "clock"
			return ErrClock
		}
		if at.Sub(c.LastAt) < time.Duration(c.IntervalSec)*time.Second {
			return nil
		}
	}
	active := 0
	for _, series := range c.Series {
		if !series.Closed {
			active++
		}
	}
	if len(s.pending)+active > maxBuffered {
		s.health[widgetID] = "full"
		return ErrUnavailable
	}
	for _, series := range c.Series {
		if series.Closed {
			continue
		}
		p := sample{sid: series.sid, at: at.UnixMilli(), quality: "missing", segment: revision, interval: c.IntervalSec}
		value := values[series.FieldRef]
		if failed {
			p.quality = "error"
		} else if value != nil && !math.IsNaN(*value) && !math.IsInf(*value, 0) && math.Abs(*value) <= 9007199254740991 && (series.Kind != "counter" || *value >= 0) {
			v := *value
			p.value = &v
			p.quality = "ok"
		}
		s.pending = append(s.pending, p)
	}
	if failed {
		s.health[widgetID] = "unavailable"
	} else {
		s.health[widgetID] = "ok"
	}
	return nil
}

func (s *Store) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.flush()
}

func (s *Store) flush() error {
	if len(s.pending) == 0 {
		return nil
	}
	if !storageAvailable(s.dir) {
		return ErrUnavailable
	}
	err := s.transaction(func(tx *sql.Tx) error {
		stmt, err := tx.Prepare("INSERT INTO sample(sid,at_ms,value,quality,segment,interval_s) VALUES(?,?,?,?,?,?) ON CONFLICT(sid,at_ms) DO NOTHING")
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, p := range s.pending {
			if _, err = stmt.Exec(p.sid, p.at, p.value, p.quality, p.segment, p.interval); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		s.pending = nil
	}
	return err
}

// Sweep prunes expired records in limited transactions. Queries apply the same
// retention cutoff before the physical deletion finishes.
func (s *Store) Sweep(now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// If the wall clock moved backwards, defer maintenance until a valid time
	// returns. The oldest allowed calendar date also prevents an unset system clock.
	if now.Year() < 2020 {
		return ErrClock
	}
	// time.Sub uses Go's monotonic clock when both readings carry it.
	// Detect wall jumps during this process's lifetime. Across a restart only
	// the persisted sample timestamps and the calendar sanity check remain.
	drift := now.UnixMilli() - s.clockAnchor.UnixMilli() - now.Sub(s.clockAnchor).Milliseconds()
	if drift > 2*60*1000 || drift < -2*60*1000 {
		return ErrClock
	}
	var last sql.NullInt64
	if err := s.db.QueryRow("SELECT MAX(at_ms) FROM sample").Scan(&last); err != nil {
		return err
	}
	if last.Valid && now.UnixMilli() < last.Int64 {
		return ErrClock
	}
	// A shrinking retention can expire a full week at once. Bound each
	// maintenance call to eight commits; queries already hide expired values.
	for batch := 0; batch < 8; batch++ {
		result, err := s.db.Exec(`DELETE FROM sample WHERE (sid,at_ms) IN (
SELECT sample.sid,sample.at_ms FROM sample JOIN series USING(sid) JOIN policy USING(widget_id)
WHERE at_ms < ? - retention_days*86400000 LIMIT 512)`, now.UnixMilli())
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n < 512 {
			break
		}
	}
	_, err := s.db.Exec(`DELETE FROM series WHERE closed_ms IS NOT NULL AND NOT EXISTS
		(SELECT 1 FROM sample WHERE sample.sid=series.sid) AND closed_ms < ? - 86400000*(SELECT retention_days FROM policy WHERE policy.widget_id=series.widget_id)`, now.UnixMilli())
	if err != nil {
		return err
	}
	return s.flush()
}
