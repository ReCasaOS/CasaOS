package gpustats

import "testing"

func TestParseSMILegacy(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []Card
	}{
		{"real line", "0, 00000000:08:00.0, NVIDIA GeForce RTX 3080, 29, 1982, 12288, 31.12, 40.66\n",
			[]Card{{Address: "0000:08:00.0", Vendor: "nvidia", Name: "NVIDIA GeForce RTX 3080", State: "ok",
				Load: ptrTo(29), MemoryUsed: ptrTo(2078277632), MemoryTotal: ptrTo(12884901888), Temperature: ptrTo(31.12), Power: ptrTo(40.66)}}},
		{"n/a power and temperature", "0, 00000000:08:00.0, X, 5, 100, 200, [Not Supported], [N/A]\n",
			[]Card{{Address: "0000:08:00.0", Vendor: "nvidia", Name: "X", State: "ok",
				Load: ptrTo(5), MemoryUsed: ptrTo(100 * 1048576), MemoryTotal: ptrTo(200 * 1048576)}}},
		{"n/a load", "0, 00000000:08:00.0, X, [N/A], 100, 200, 30, 10\n",
			[]Card{{Address: "0000:08:00.0", Vendor: "nvidia", Name: "X", State: "unreadable"}}},
		{"two lines, CRLF", "0, 00000000:08:00.0, A, 1, 1, 2, 3, 4\r\n1, 00000000:09:00.0, B, 2, 1, 2, 3, 4\r\n",
			[]Card{
				{Address: "0000:08:00.0", Vendor: "nvidia", Name: "A", State: "ok", Load: ptrTo(1), MemoryUsed: ptrTo(1048576), MemoryTotal: ptrTo(2 * 1048576), Temperature: ptrTo(3), Power: ptrTo(4)},
				{Address: "0000:09:00.0", Vendor: "nvidia", Name: "B", State: "ok", Load: ptrTo(2), MemoryUsed: ptrTo(1048576), MemoryTotal: ptrTo(2 * 1048576), Temperature: ptrTo(3), Power: ptrTo(4)}}},
		{"empty", "", nil},
		{"short line skipped", "0, 00000000:08:00.0, X, 1\n", nil},
		{"name with comma", "0, 00000000:08:00.0, Foo, Bar 3080, 7, 1, 2, 3, 4\n",
			[]Card{{Address: "0000:08:00.0", Vendor: "nvidia", Name: "Foo, Bar 3080", State: "ok", Load: ptrTo(7), MemoryUsed: ptrTo(1048576), MemoryTotal: ptrTo(2 * 1048576), Temperature: ptrTo(3), Power: ptrTo(4)}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := parseSMI([]byte(c.in), true)
			if len(got) != len(c.want) {
				t.Fatalf("got %d cards: %+v", len(got), got)
			}
			for i, w := range c.want {
				g := got[i]
				if g.Address != w.Address || g.Vendor != w.Vendor || g.Name != w.Name || g.State != w.State ||
					!samePtr(g.Load, w.Load) || !samePtr(g.MemoryUsed, w.MemoryUsed) || !samePtr(g.MemoryTotal, w.MemoryTotal) ||
					!samePtr(g.Temperature, w.Temperature) || !samePtr(g.Power, w.Power) ||
					!samePtr(g.Load3D, w.Load) || g.LoadVideo != nil {
					t.Errorf("card %d: got %+v want %+v", i, g, w)
				}
			}
		})
	}
}

func TestParseSMIVideo(t *testing.T) {
	const head = "0, 00000000:08:00.0, NVIDIA GeForce RTX 3080, "
	cases := []struct {
		name, in                     string
		state                        string
		load, load3D, loadVideo, mem *float64
	}{
		{"real line", head + "29, 1982, 12288, 31.12, 40.66, 55, 12\n", StateOK, ptrTo(55), ptrTo(29), ptrTo(55), ptrTo(2078277632)},
		{"engines n/a", head + "29, 1982, 12288, 31.12, 40.66, [N/A], [N/A]\n", StateOK, ptrTo(29), ptrTo(29), nil, ptrTo(2078277632)},
		{"all loads n/a", head + "[N/A], 1982, 12288, 31.12, 40.66, [N/A], [N/A]\n", StateUnreadable, nil, nil, nil, nil},
		{"gpu n/a, encoder 40", head + "[N/A], 1982, 12288, 31.12, 40.66, 40, 0\n", StateOK, ptrTo(40), nil, ptrTo(40), ptrTo(2078277632)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := parseSMI([]byte(c.in), false)
			if len(got) != 1 {
				t.Fatalf("got %+v", got)
			}
			g := got[0]
			if g.State != c.state || !samePtr(g.Load, c.load) || !samePtr(g.Load3D, c.load3D) || !samePtr(g.LoadVideo, c.loadVideo) || !samePtr(g.MemoryUsed, c.mem) {
				t.Errorf("got %+v", g)
			}
			if c.state == StateOK && (g.Name != "NVIDIA GeForce RTX 3080" || !samePtr(g.MemoryTotal, ptrTo(12884901888)) || !samePtr(g.Temperature, ptrTo(31.12)) || !samePtr(g.Power, ptrTo(40.66))) {
				t.Errorf("figures: %+v", g)
			}
		})
	}
	if got := parseSMI([]byte("0, 00000000:08:00.0, Foo, Bar 3080, 7, 1, 2, 3, 4, 5, 6\n"), false); len(got) != 1 || got[0].Name != "Foo, Bar 3080" {
		t.Errorf("comma name: %+v", got)
	}
	if got := parseSMI([]byte("0, 00000000:08:00.0, X, 1, 1, 2, 3, 4, 5\n"), false); got != nil {
		t.Errorf("short line kept: %+v", got)
	}
}
