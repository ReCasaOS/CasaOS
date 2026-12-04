package alerts

// MonitorDown is pkg/monitors' hook: an address the owner has the box watch has failed three
// reads in a row (down, with why), or answers again. The sentence names the address by the
// name the owner gave it and never quotes it: its query may carry a key.
func (h *Hub) MonitorDown(id, name, reason string, down bool) {
	key := "monitor:" + id + ":down"
	if down {
		h.raise(alert{key: key, category: Monitors, sentence: "The address " + name + " does not answer: " + reason + "."})
		return
	}
	h.resolve(alert{key: key, category: Monitors, sentence: "Resolved: the address " + name + " answers again."})
}
