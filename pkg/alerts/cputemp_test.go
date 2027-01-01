package alerts

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCPUTemperatureAlert(t *testing.T) {
	c := &cpuHeat{}
	look := func(temp int) (string, bool) {
		a, resolved, ok := c.look(temp, 85)
		if !ok {
			return "", false
		}
		if a.key != "cpu:temp" || a.category != Resources {
			t.Fatalf("alert = %+v", a)
		}
		return a.sentence, resolved
	}
	// a spike, then a dip: the count starts again
	for _, temp := range []int{90, 90, 90, 90, 84, 90, 90, 90, 90} {
		if s, _ := look(temp); s != "" {
			t.Fatalf("at %d: %q", temp, s)
		}
	}
	s, resolved := look(92)
	if want := "CPU at 92 °C for 5 minutes, at or above the 85 °C set: check its cooling."; s != want || resolved {
		t.Fatalf("fifth hot look = %q, %v", s, resolved)
	}
	// still hot, or not cool enough: nothing new
	for _, temp := range []int{92, 82} {
		if s, _ := look(temp); s != "" {
			t.Fatalf("at %d: %q", temp, s)
		}
	}
	s, resolved = look(80)
	if want := "Resolved: CPU is back to 80 °C."; s != want || !resolved {
		t.Fatalf("cool = %q, %v", s, resolved)
	}
	// no reading says nothing and breaks the count
	look(90)
	look(0)
	if c.hot != 0 {
		t.Fatalf("hot = %d after no reading", c.hot)
	}
}

func TestCPUTemperatureThreshold(t *testing.T) {
	h := New(t.TempDir())
	for _, bad := range []int{59, 106} {
		if _, err := h.Update(Change{CPUTemp: &bad}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%d: %v", bad, err)
		}
	}
	good := 80
	if status, err := h.Update(Change{CPUTemp: &good}); err != nil || status.CPUTemp != 80 {
		t.Fatalf("80: %+v, %v", status, err)
	}
}

// A processor that stays hot after a dip is told again once the six hours are over.
func TestCPUStillHotAfterADipIsToldAgain(t *testing.T) {
	h := New(t.TempDir())
	now := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	temp := 95
	var mu sync.Mutex
	var sent []string
	h.Now = func() time.Time { return now }
	h.CPUTemperature = func() int { return temp }
	h.Send = func(_, _, message string) error {
		mu.Lock()
		defer mu.Unlock()
		sent = append(sent, message)
		return nil
	}
	c := defaults()
	c.Channels = []Channel{{ID: "a", Name: "Phone", URL: "ntfy://ntfy.sh/box"}}
	if err := h.save(c); err != nil {
		t.Fatal(err)
	}
	heat := &cpuHeat{}
	for minute := 0; minute < 8*60; minute++ {
		temp = 95
		if minute == 10 {
			temp = 80
		}
		h.checkCPUTemperature(heat)
		h.sending.Wait()
		now = now.Add(time.Minute)
	}
	if len(sent) != 3 || !strings.HasPrefix(sent[1], "Resolved:") || !strings.HasPrefix(sent[2], "CPU at 95") {
		t.Fatalf("sent = %q", sent)
	}
}

func TestCPUCountStartsAgainOnANewThreshold(t *testing.T) {
	c := &cpuHeat{}
	for range 4 {
		c.look(90, 85)
	}
	if _, _, ok := c.look(90, 80); ok || c.hot != 1 {
		t.Fatalf("hot = %d, raised = %v", c.hot, ok)
	}
}
