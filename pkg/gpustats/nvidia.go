package gpustats

import (
	"math"
	"strconv"
	"strings"
)

const smiQuery = "--query-gpu=index,pci.bus_id,name,utilization.gpu,memory.used,memory.total,temperature.gpu,power.draw"

const mib = 1048576

// num parses a figure; anything that is not a finite number ("[N/A]", "[Not Supported]") is nil.
func num(s string, mul float64) *float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	v *= mul
	return &v
}

// parseSMI turns the csv (no header, no units) of smiQuery into cards. Bad lines are skipped.
func parseSMI(out []byte) []Card {
	var cards []Card
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Split(strings.TrimSpace(line), ",")
		if len(f) < 8 {
			continue
		}
		// the first 2 and the last 5 fields are fixed, a name may hold commas
		for i := range f {
			f[i] = strings.TrimSpace(f[i])
		}
		n := len(f)
		addr := strings.ToLower(f[1])
		if i := strings.IndexByte(addr, ':'); i > 4 {
			addr = addr[i-4:]
		}
		c := Card{Address: addr, Vendor: VendorNVIDIA, Name: strings.Join(f[2:n-5], ", "), State: StateUnreadable}
		if c.Load = num(f[n-5], 1); c.Load != nil {
			c.State = StateOK
			c.MemoryUsed = num(f[n-4], mib)
			c.MemoryTotal = num(f[n-3], mib)
			c.Temperature = num(f[n-2], 1)
			c.Power = num(f[n-1], 1)
		}
		cards = append(cards, c)
	}
	return cards
}
