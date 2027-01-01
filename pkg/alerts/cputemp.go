package alerts

import (
	"context"
	"fmt"
	"time"
)

const (
	defaultTempCPU, minTempCPU, maxTempCPU = 85, 60, 105
	// cpuHotAfter looks in a row, a minute apart, make a processor too hot: a boost spike does not.
	cpuHotAfter = 5
	// cpuAgainEvery looks the alert of a processor still hot is raised again: the hub holds it back for
	// six hours, and one it held back for an earlier heat is told once that time is over.
	cpuAgainEvery = 15
)

// cpuHeat counts the looks in a row at or above the threshold.
type cpuHeat struct{ hot, limit int }

// look is what one reading, in °C, shows: an alert on the cpuHotAfter-th hot look and every
// cpuAgainEvery looks after it, and a resolution once it is cool enough. A temperature of 0 is no reading.
func (c *cpuHeat) look(temp, limit int) (a alert, resolved, ok bool) {
	a = alert{key: "cpu:temp", category: Resources}
	// looks counted against another threshold say nothing about this one
	if limit != c.limit {
		c.hot, c.limit = 0, limit
	}
	if temp < limit {
		c.hot = 0
		if temp <= 0 || temp > limit-tempHysteresis {
			return alert{}, false, false
		}
		a.sentence = fmt.Sprintf("Resolved: CPU is back to %d °C.", temp)
		return a, true, true
	}
	if c.hot++; c.hot < cpuHotAfter || (c.hot-cpuHotAfter)%cpuAgainEvery != 0 {
		return alert{}, false, false
	}
	a.sentence = fmt.Sprintf("CPU at %d °C for %d minutes, at or above the %d °C set: check its cooling.", temp, c.hot, limit)
	return a, false, true
}

func (h *Hub) watchCPUTemperature(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	heat := &cpuHeat{}
	for {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
		h.checkCPUTemperature(heat)
	}
}

func (h *Hub) checkCPUTemperature(heat *cpuHeat) {
	c := h.load()
	// nobody to tell: the count starts when someone listens
	if len(c.Channels) == 0 || !c.Categories[Resources] {
		heat.hot = 0
		return
	}
	a, resolved, ok := heat.look(h.CPUTemperature(), c.CPUTemp)
	switch {
	case !ok:
	case resolved:
		h.resolve(a)
	default:
		h.raise(a)
	}
}
