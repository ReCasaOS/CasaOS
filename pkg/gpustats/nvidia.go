package gpustats

import (
	"math"
	"strconv"
	"strings"
)

// smiQueryLegacy is for drivers that do not know the encoder and decoder fields.
const smiQueryLegacy = "--query-gpu=index,pci.bus_id,name,utilization.gpu,memory.used,memory.total,temperature.gpu,power.draw"

const smiQuery = smiQueryLegacy + ",utilization.encoder,utilization.decoder"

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

// parseSMI turns the csv (no header, no units) of smiQuery (smiQueryLegacy when legacy) into cards.
// Bad lines are skipped.
func parseSMI(out []byte, legacy bool) []Card {
	fixed := 7 // gpu, memory used, memory total, temperature, power, encoder, decoder
	if legacy {
		fixed = 5
	}
	var cards []Card
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Split(strings.TrimSpace(line), ",")
		if len(f) < 3+fixed {
			continue
		}
		// the first 2 and the last fixed fields are fixed, a name may hold commas
		for i := range f {
			f[i] = strings.TrimSpace(f[i])
		}
		n := len(f)
		addr := strings.ToLower(f[1])
		if i := strings.IndexByte(addr, ':'); i > 4 {
			addr = addr[i-4:]
		}
		c := Card{Address: addr, Vendor: VendorNVIDIA, Name: strings.Join(f[2:n-fixed], ", "), State: StateUnreadable}
		c.Load = num(f[n-fixed], 1)
		if !legacy { // an old driver has no engine detail: the card is read without Video · 3D
			c.Load3D = c.Load
			c.LoadVideo = maxOf(num(f[n-2], 1), num(f[n-1], 1))
			c.Load = maxOf(c.Load3D, c.LoadVideo)
		}
		if c.Load != nil {
			c.State = StateOK
			c.MemoryUsed = num(f[n-fixed+1], mib)
			c.MemoryTotal = num(f[n-fixed+2], mib)
			c.Temperature = num(f[n-fixed+3], 1)
			c.Power = num(f[n-fixed+4], 1)
		}
		cards = append(cards, c)
	}
	return cards
}
