package gpustats

import "testing"

func f(v float64) *float64 { return &v }

func eq(a, b *float64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func TestParseSMI(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []Card
	}{
		{"real line", "0, 00000000:08:00.0, NVIDIA GeForce RTX 3080, 29, 1982, 12288, 31.12, 40.66\n",
			[]Card{{Address: "0000:08:00.0", Vendor: "nvidia", Name: "NVIDIA GeForce RTX 3080", State: "ok",
				Load: f(29), MemoryUsed: f(2078277632), MemoryTotal: f(12884901888), Temperature: f(31.12), Power: f(40.66)}}},
		{"n/a power and temperature", "0, 00000000:08:00.0, X, 5, 100, 200, [Not Supported], [N/A]\n",
			[]Card{{Address: "0000:08:00.0", Vendor: "nvidia", Name: "X", State: "ok",
				Load: f(5), MemoryUsed: f(100 * 1048576), MemoryTotal: f(200 * 1048576)}}},
		{"n/a load", "0, 00000000:08:00.0, X, [N/A], 100, 200, 30, 10\n",
			[]Card{{Address: "0000:08:00.0", Vendor: "nvidia", Name: "X", State: "unreadable"}}},
		{"two lines, CRLF", "0, 00000000:08:00.0, A, 1, 1, 2, 3, 4\r\n1, 00000000:09:00.0, B, 2, 1, 2, 3, 4\r\n",
			[]Card{
				{Address: "0000:08:00.0", Vendor: "nvidia", Name: "A", State: "ok", Load: f(1), MemoryUsed: f(1048576), MemoryTotal: f(2 * 1048576), Temperature: f(3), Power: f(4)},
				{Address: "0000:09:00.0", Vendor: "nvidia", Name: "B", State: "ok", Load: f(2), MemoryUsed: f(1048576), MemoryTotal: f(2 * 1048576), Temperature: f(3), Power: f(4)}}},
		{"empty", "", nil},
		{"short line skipped", "0, 00000000:08:00.0, X, 1\n", nil},
		{"name with comma", "0, 00000000:08:00.0, Foo, Bar 3080, 7, 1, 2, 3, 4\n",
			[]Card{{Address: "0000:08:00.0", Vendor: "nvidia", Name: "Foo, Bar 3080", State: "ok", Load: f(7), MemoryUsed: f(1048576), MemoryTotal: f(2 * 1048576), Temperature: f(3), Power: f(4)}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := parseSMI([]byte(c.in))
			if len(got) != len(c.want) {
				t.Fatalf("got %d cards: %+v", len(got), got)
			}
			for i, w := range c.want {
				g := got[i]
				if g.Address != w.Address || g.Vendor != w.Vendor || g.Name != w.Name || g.State != w.State ||
					!eq(g.Load, w.Load) || !eq(g.MemoryUsed, w.MemoryUsed) || !eq(g.MemoryTotal, w.MemoryTotal) ||
					!eq(g.Temperature, w.Temperature) || !eq(g.Power, w.Power) {
					t.Errorf("card %d: got %+v want %+v", i, g, w)
				}
			}
		})
	}
}
