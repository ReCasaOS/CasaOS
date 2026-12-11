package service

import (
	"path/filepath"
	"testing"

	"github.com/ReCasaOS/CasaOS/model"
)

// The fixtures under testdata/default-route are the kernel's two routing tables
// as /proc/net/route and /proc/net/ipv6_route write them.
func TestMarkDefaultRoute(t *testing.T) {
	v4, v6 := procNetRoute, procNetIPv6Route
	t.Cleanup(func() { procNetRoute, procNetIPv6Route = v4, v6 })

	for _, test := range []struct{ name, ipv4, ipv6, want string }{
		{"the lowest metric wins, over IPv6", "ipv4-two-cards", "ipv6-wifi", "eth0"},
		{"the preferred route leaves by a bridge: no card is marked, whatever else has a route", "ipv4-bridge", "ipv6-wifi", ""},
		{"IPv6 alone, a route that is down does not count", "ipv4-down", "ipv6-wifi", "wlan0"},
		{"no default route", "ipv4-down", "missing", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			procNetRoute = filepath.Join("testdata", "default-route", test.ipv4)
			procNetIPv6Route = filepath.Join("testdata", "default-route", test.ipv6)
			cards := []model.IOCountersStat{{Name: "eth0"}, {Name: "wlan0"}}

			MarkDefaultRoute(cards)

			for _, card := range cards {
				if card.Default != (card.Name == test.want) {
					t.Errorf("%s: default = %v, want the default route on %q", card.Name, card.Default, test.want)
				}
			}
		})
	}
}
