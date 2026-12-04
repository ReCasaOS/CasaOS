package alerts

import (
	"strconv"
	"time"
)

// MonitorDown is pkg/monitors' hook: an address the owner has the box watch has failed three
// reads in a row (down, with why), or answers again. since is when that outage began: each
// outage is its own alert, so one that comes hours after another that was resolved is told
// too, and not counted as a repeat of the first. The sentence names the address by the name
// the owner gave it and never quotes it: its query may carry a key.
func (h *Hub) MonitorDown(id, name, reason string, since time.Time, down bool) {
	key := "monitor:" + id + ":down:" + strconv.FormatInt(since.Unix(), 10)
	if down {
		h.raise(alert{key: key, category: Monitors, sentence: "The address " + name + " does not answer: " + reason + "."})
		return
	}
	h.resolve(alert{key: key, category: Monitors, sentence: "Resolved: the address " + name + " answers again."})
}
