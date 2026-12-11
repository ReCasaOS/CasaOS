package service

import (
	"math"
	"os"
	"strconv"
	"strings"

	"github.com/ReCasaOS/CasaOS/model"
)

// The kernel's main routing tables, as variables so the tests read fixtures.
var (
	procNetRoute     = "/proc/net/route"
	procNetIPv6Route = "/proc/net/ipv6_route"
)

// RTF_UP, from linux/route.h.
const routeUp = 0x1

// MarkDefaultRoute sets Default on the card the box's default route leaves by: IPv4's,
// or IPv6's when IPv4 has none. Among several the lowest metric wins, as in the kernel.
// A default route that leaves by something that is not a listed card (a bridge, a bond,
// a VLAN, a VPN) marks none: another card's higher route is not the one in use.
// shortcut: follow /sys/class/net/<name>/lower_* if boxes behind a bridge need the mark.
func MarkDefaultRoute(cards []model.IOCountersStat) {
	for _, table := range []struct {
		path string
		// destination and mask (IPv6: prefix length) read all zeros on a default route
		columns, iface, destination, mask, flags, metric, metricBase int
	}{
		{path: procNetRoute, columns: 8, iface: 0, destination: 1, mask: 7, flags: 3, metric: 6, metricBase: 10},
		{path: procNetIPv6Route, columns: 10, iface: 9, destination: 0, mask: 1, flags: 8, metric: 5, metricBase: 16},
	} {
		content, err := os.ReadFile(table.path)
		if err != nil {
			continue
		}
		via, lowest := "", uint64(math.MaxUint64)
		for _, line := range strings.Split(string(content), "\n") {
			f := strings.Fields(line)
			if len(f) < table.columns || strings.Trim(f[table.destination], "0") != "" || strings.Trim(f[table.mask], "0") != "" {
				continue
			}
			flags, flagsErr := strconv.ParseUint(f[table.flags], 16, 32)
			metric, metricErr := strconv.ParseUint(f[table.metric], table.metricBase, 32)
			if flagsErr != nil || metricErr != nil || flags&routeUp == 0 || metric >= lowest {
				continue
			}
			via, lowest = f[table.iface], metric
		}
		if via != "" {
			for i := range cards {
				cards[i].Default = cards[i].Name == via
			}
			return
		}
	}
}
