// Package widgethistory stores bounded observations of explicitly selected API widget fields.
package widgethistory

import (
	"encoding/json"
	"errors"
	"time"
)

const (
	MaxSeries    = 24
	MaxPerWidget = 4
	maxBuffered  = 256
)

var (
	ErrInvalid     = errors.New("invalid history configuration")
	ErrNotFound    = errors.New("history series not found")
	ErrStale       = errors.New("history configuration changed")
	ErrQuota       = errors.New("history series quota reached")
	ErrBinding     = errors.New("history source binding changed")
	ErrUnavailable = errors.New("history storage unavailable")
	ErrClock       = errors.New("history clock moved backwards")
)

type Selection struct {
	FieldRef string `json:"fieldRef"`
	Kind     string `json:"kind"`
	Unit     string `json:"-"`
}

type PolicyInput struct {
	State         string      `json:"state"`
	IntervalSec   int         `json:"intervalSec"`
	RetentionDays int         `json:"retentionDays"`
	Selection     []Selection `json:"selection"`
}

type Config struct {
	WidgetID      string    `json:"-"`
	SourceTag     string    `json:"-"`
	Revision      int64     `json:"revision"`
	State         string    `json:"state"`
	IntervalSec   int       `json:"intervalSec"`
	RetentionDays int       `json:"retentionDays"`
	Series        []Series  `json:"series"`
	Health        string    `json:"health"`
	PurgePending  bool      `json:"purgePending"`
	LastAt        time.Time `json:"-"`
}

type Series struct {
	ID       string `json:"id"`
	FieldRef string `json:"fieldRef"`
	Kind     string `json:"kind"`
	Unit     string `json:"unit"`
	Closed   bool   `json:"closed"`
	sid      int64
}

type History struct {
	Revision         int64           `json:"revision"`
	From             int64           `json:"from"`
	To               int64           `json:"to"`
	StepMs           int64           `json:"stepMs"`
	RetentionLimited bool            `json:"retentionLimited"`
	Series           []SeriesHistory `json:"series"`
}

type Observation struct {
	At    int64   `json:"at"`
	Value float64 `json:"value"`
}

type Summary struct {
	N       int      `json:"n"`
	Min     *float64 `json:"min,omitempty"`
	Max     *float64 `json:"max,omitempty"`
	Mean    *float64 `json:"mean,omitempty"`
	Last    *float64 `json:"last,omitempty"`
	counter bool
}

func (s Summary) MarshalJSON() ([]byte, error) {
	if s.counter {
		return json.Marshal(struct {
			N    int      `json:"n"`
			Last *float64 `json:"last"`
		}{s.N, s.Last})
	}
	return json.Marshal(struct {
		N    int      `json:"n"`
		Min  *float64 `json:"min"`
		Max  *float64 `json:"max"`
		Mean *float64 `json:"mean"`
	}{s.N, s.Min, s.Max, s.Mean})
}

type Point struct {
	I  int      `json:"i"`
	V  *float64 `json:"v"`
	Lo *float64 `json:"lo,omitempty"`
	Hi *float64 `json:"hi,omitempty"`
	N  int      `json:"n"`
	Q  string   `json:"q"`
}

type SeriesHistory struct {
	ID          string       `json:"id"`
	Kind        string       `json:"kind"`
	Unit        string       `json:"unit"`
	Last        *Observation `json:"last"`
	LastAttempt string       `json:"lastAttempt"`
	Summary     Summary      `json:"summary"`
	Points      []Point      `json:"points"`
}
