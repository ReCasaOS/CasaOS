package ipv4conf

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	yaml "go.yaml.in/yaml/v3"
)

func yamlUnmarshal(b []byte, v any) error { return yaml.Unmarshal(b, v) }

// fake is a machine in a folder: its files under root, its programs answered by handlers.
type fake struct {
	t     *testing.T
	root  string
	mu    sync.Mutex
	calls []string
	// answers by command line (name and arguments joined by spaces); a func sees the machine
	answers map[string]func() (string, error)
	addrs   map[string][]netip.Prefix
	taken   bool
	// failPrefix fails every command that starts with it
	failPrefix string
	// ifupdown: a program that acts on the files, the DHCP client running, a DHCP server that does not answer
	dynamic            func(line string) (string, error, bool)
	client, silentDHCP bool
}

func newFake(t *testing.T) *fake {
	f := &fake{t: t, root: t.TempDir(), answers: map[string]func() (string, error){}, addrs: map[string][]netip.Prefix{}}
	f.answer("systemctl is-active NetworkManager", "inactive\n")
	f.answer("systemctl is-active systemd-networkd", "inactive\n")
	return f
}

func (f *fake) answer(cmd, out string) {
	f.answers[cmd] = func() (string, error) { return out, nil }
}

func (f *fake) run(_ context.Context, name string, args ...string) (string, error) {
	line := strings.Join(append([]string{name}, args...), " ")
	f.mu.Lock()
	f.calls = append(f.calls, line)
	h, ok := f.answers[line]
	fail := f.failPrefix != "" && strings.HasPrefix(line, f.failPrefix)
	f.mu.Unlock()
	if fail {
		return "", errors.New(name + ": exit status 1")
	}
	if ok {
		return h()
	}
	if f.dynamic != nil {
		if out, err, ok := f.dynamic(line); ok {
			return out, err
		}
	}
	return "", nil
}

func (f *fake) write(p, text string) {
	f.t.Helper()
	full := filepath.Join(f.root, filepath.FromSlash(p))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fake) readFile(p string) (string, bool) {
	b, err := os.ReadFile(filepath.Join(f.root, filepath.FromSlash(p)))
	return string(b), err == nil
}

// card makes a wired card in /sys/class/net.
func (f *fake) card(name, mac string) {
	f.write("/sys/class/net/"+name+"/type", "1\n")
	f.write("/sys/class/net/"+name+"/address", mac+"\n")
	f.write("/sys/class/net/"+name+"/device/uevent", "")
}

func (f *fake) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fake) resetCalls() {
	f.mu.Lock()
	f.calls = nil
	f.mu.Unlock()
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }

// after moves the clock and answers at once
func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	c.mu.Unlock()
	ch := make(chan time.Time, 1)
	ch <- now
	return ch
}

func (f *fake) manager() (*Manager, *fakeClock) {
	clock := &fakeClock{now: time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)}
	m := &Manager{
		Dir:  filepath.Join(f.root, "var/lib/casaos/network"),
		Self: "/usr/bin/casaos",
		sys: &system{root: f.root, run: f.run, addrs: func(name string) []netip.Prefix { return f.addrs[name] },
			probe: func(context.Context, string, netip.Addr) (bool, bool) { return f.taken, true }},
		now:   clock.Now,
		after: clock.After,
	}
	return m, clock
}

const routeTable = "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n" +
	"ens3\t00000000\t0202000A\t0003\t0\t0\t100\t00000000\t0\t0\t0\n" +
	"ens3\t0002000A\t00000000\t0001\t0\t0\t100\t00FFFFFF\t0\t0\t0\n"

// netplanBox is an Ubuntu cloud image: netplan, networkd, cloud-init, ens3 in DHCP.
func netplanBox(t *testing.T) *fake {
	f := newFake(t)
	f.card("ens3", "52:54:00:12:34:56")
	f.write("/sys/class/net/docker0/type", "1\n")
	f.write("/sys/class/net/docker0/bridge/x", "")
	f.addrs["ens3"] = []netip.Prefix{netip.MustParsePrefix("10.0.2.15/24")}
	f.addrs["docker0"] = []netip.Prefix{netip.MustParsePrefix("172.17.0.1/16")}
	f.write("/proc/net/route", routeTable)
	f.write("/etc/netplan/50-cloud-init.yaml", "network:\n  version: 2\n  ethernets:\n    ens3:\n      match:\n        macaddress: \"52:54:00:12:34:56\"\n      dhcp4: true\n      set-name: \"ens3\"\n")
	f.write("/run/systemd/network/10-netplan-ens3.network", "[Match]\nPermanentMACAddress=52:54:00:12:34:56\nName=ens3\n\n[Network]\nDHCP=yes\n")
	f.answer("systemctl is-active systemd-networkd", "active\n")
	f.answer("networkctl status ens3", "● 2: ens3\n                Network File: /run/systemd/network/10-netplan-ens3.network\n                       State: routable (configured)\n")
	f.answer("resolvectl dns ens3", "Link 2 (ens3): 10.0.2.3\n")
	// netplan get: our file, when it is there, over the base (what netplan does with one id)
	f.answers["netplan get ethernets.ens3"] = func() (string, error) {
		base := "match:\n  macaddress: \"52:54:00:12:34:56\"\ndhcp4: true\nset-name: \"ens3\"\n"
		if ours, ok := f.readFile("/etc/netplan/90-recasaos-ens3.yaml"); ok {
			var doc netplanDoc
			if err := yamlUnmarshal([]byte(ours), &doc); err != nil {
				return "", err
			}
			c := doc.Network.Ethernets["ens3"]
			out := "match:\n  macaddress: \"52:54:00:12:34:56\"\naddresses:\n"
			for _, a := range c.v4Addresses() {
				out += "- \"" + a + "\"\n"
			}
			out += "nameservers:\n  addresses:\n"
			for _, d := range c.Nameservers.Addresses {
				out += "  - " + d + "\n"
			}
			out += "dhcp4: false\nroutes:\n"
			for _, r := range c.Routes {
				out += "- to: \"" + r.To + "\"\n  via: \"" + r.Via + "\"\n"
			}
			return out, nil
		}
		return base, nil
	}
	return f
}

// nmBox is a Debian with NetworkManager: the profile of ens3 in memory only (/run).
func nmBox(t *testing.T) *fake {
	f := newFake(t)
	f.card("ens3", "52:54:00:12:34:56")
	f.addrs["ens3"] = []netip.Prefix{netip.MustParsePrefix("10.0.2.15/24")}
	f.write("/proc/net/route", routeTable)
	f.write(nmRunDir+"/Wired connection 1.nmconnection", "[connection]\nid=Wired connection 1\nuuid=d6e7\n")
	f.answer("systemctl is-active NetworkManager", "active\n")
	f.answer("nmcli -t -f UUID,DEVICE connection show --active", "d6e7:ens3\n70811b48:br-17519b879fc2\nea20:docker0\n")
	f.answer("nmcli -t -f connection.uuid,connection.interface-name,ipv4.method,ipv4.addresses,ipv4.gateway,ipv4.dns,ipv4.routes connection show d6e7",
		"connection.uuid:d6e7\nconnection.interface-name:ens3\nipv4.method:auto\nipv4.addresses:\nipv4.gateway:--\nipv4.dns:\nipv4.routes:\n")
	f.answer("nmcli -t -f UUID,FILENAME connection show", "70811b48:/run/NetworkManager/system-connections/br-17519b879fc2.nmconnection\nd6e7:"+nmRunDir+"/Wired connection 1.nmconnection\n")
	f.answer("nmcli -t -f IP4.DNS device show ens3", "IP4.DNS[1]:10.0.2.3\n")
	f.answer("nmcli -t -f RUNNING general", "running\n")
	// the first modify writes the profile to /etc, as NetworkManager does
	f.answers["nmcli connection modify d6e7 ipv4.method manual ipv4.addresses 10.0.2.50/24 ipv4.gateway 10.0.2.2 ipv4.dns 10.0.2.3,9.9.9.9"] = func() (string, error) {
		f.write(nmEtcDir+"/Wired connection 1.nmconnection", "[connection]\nuuid=d6e7\n[ipv4]\nmethod=manual\n")
		return "", nil
	}
	return f
}

const staticBody = `{"method":"static","address":"10.0.2.50","prefix":24,"gateway":"10.0.2.2","dns":["10.0.2.3","9.9.9.9"]}`

func card(t *testing.T, m *Manager, name string) Iface {
	t.Helper()
	list, _ := m.List(context.Background())
	for _, it := range list {
		if it.Name == name {
			return it
		}
	}
	t.Fatalf("no card %s in %+v", name, list)
	return Iface{}
}

func refusal(t *testing.T, err error) *Refusal {
	t.Helper()
	var r *Refusal
	if !errors.As(err, &r) {
		t.Fatalf("not a refusal: %v", err)
	}
	return r
}

func TestParseRequest(t *testing.T) {
	ok := []struct{ body, want string }{
		{staticBody, "10.0.2.50/24 via 10.0.2.2 dns [10.0.2.3 9.9.9.9]"},
		{`{"method":"static","address":" 192.168.1.20","prefix":"255.255.255.0","gateway":"192.168.1.1","dns":["1.1.1.1"]}`, "192.168.1.20/24 via 192.168.1.1 dns [1.1.1.1]"},
		{`{"method":"static","address":"10.1.2.3","prefix":"16","gateway":"10.1.0.1","dns":["10.1.0.1"]}`, "10.1.2.3/16 via 10.1.0.1 dns [10.1.0.1]"},
	}
	for _, c := range ok {
		s, st, err := ParseRequest([]byte(c.body))
		if err != nil || st == nil {
			t.Fatalf("%s: %v", c.body, err)
		}
		got := s.Address + "/" + itoa(s.Prefix) + " via " + s.Gateway + " dns [" + strings.Join(s.DNS, " ") + "]"
		if got != c.want {
			t.Errorf("%s: got %s, want %s", c.body, got, c.want)
		}
	}
	if s, st, err := ParseRequest([]byte(`{"method":"dhcp"}`)); err != nil || st != nil || s.Method != MethodDHCP {
		t.Errorf("dhcp: %+v %v %v", s, st, err)
	}
	bad := []struct{ body, field string }{
		{`{"method":"dhcp","address":"10.0.2.50"}`, "method"},
		{`{"method":"manual"}`, "method"},
		{`{"method":"static","address":"10.0.2.50","prefix":24,"gateway":"10.0.2.2","dns":["10.0.2.3"],"x":1}`, "body"},
		{`{"method":"static"} {}`, "body"},
		{`not json`, "body"},
		{`{"method":"static","prefix":24,"gateway":"10.0.2.2","dns":["10.0.2.3"]}`, "address"},
		{`{"method":"static","address":"10.0.2.50","prefix":24,"dns":["10.0.2.3"]}`, "gateway"},
		{`{"method":"static","address":"::ffff:10.0.2.50","prefix":24,"gateway":"10.0.2.2","dns":["10.0.2.3"]}`, "address"},
		{`{"method":"static","address":"fe80::1","prefix":24,"gateway":"10.0.2.2","dns":["10.0.2.3"]}`, "address"},
		{`{"method":"static","address":"0.0.0.0","prefix":24,"gateway":"10.0.2.2","dns":["10.0.2.3"]}`, "address"},
		{`{"method":"static","address":"127.0.0.5","prefix":24,"gateway":"127.0.0.1","dns":["10.0.2.3"]}`, "address"},
		{`{"method":"static","address":"169.254.1.5","prefix":16,"gateway":"169.254.1.1","dns":["10.0.2.3"]}`, "address"},
		{`{"method":"static","address":"224.0.0.5","prefix":24,"gateway":"10.0.2.2","dns":["10.0.2.3"]}`, "address"},
		{`{"method":"static","address":"255.255.255.255","prefix":24,"gateway":"10.0.2.2","dns":["10.0.2.3"]}`, "address"},
		{`{"method":"static","address":"10.0.2.0","prefix":24,"gateway":"10.0.2.2","dns":["10.0.2.3"]}`, "address"},
		{`{"method":"static","address":"10.0.2.255","prefix":24,"gateway":"10.0.2.2","dns":["10.0.2.3"]}`, "address"},
		{`{"method":"static","address":"10.0.2.50","prefix":7,"gateway":"10.0.2.2","dns":["10.0.2.3"]}`, "prefix"},
		{`{"method":"static","address":"10.0.2.50","prefix":31,"gateway":"10.0.2.2","dns":["10.0.2.3"]}`, "prefix"},
		{`{"method":"static","address":"10.0.2.50","prefix":"255.0.255.0","gateway":"10.0.2.2","dns":["10.0.2.3"]}`, "prefix"},
		{`{"method":"static","address":"10.0.2.50","gateway":"10.0.2.2","dns":["10.0.2.3"]}`, "prefix"},
		{`{"method":"static","address":"10.0.2.50","prefix":24,"gateway":"10.0.3.1","dns":["10.0.2.3"]}`, "gateway"},
		{`{"method":"static","address":"10.0.2.50","prefix":24,"gateway":"10.0.2.50","dns":["10.0.2.3"]}`, "gateway"},
		{`{"method":"static","address":"10.0.2.50","prefix":24,"gateway":"10.0.2.255","dns":["10.0.2.3"]}`, "gateway"},
		{`{"method":"static","address":"10.0.2.50","prefix":24,"gateway":"10.0.2.2","dns":[]}`, "dns"},
		{`{"method":"static","address":"10.0.2.50","prefix":24,"gateway":"10.0.2.2","dns":["1.1.1.1","8.8.8.8","9.9.9.9","1.0.0.1"]}`, "dns"},
		{`{"method":"static","address":"10.0.2.50","prefix":24,"gateway":"10.0.2.2","dns":["127.0.0.53"]}`, "dns"},
		{`{"method":"static","address":"10.0.2.50","prefix":24,"gateway":"10.0.2.2","dns":["1.1.1.1","1.1.1.1"]}`, "dns"},
		{`{"method":"static","address":"10.0.2.50","prefix":24,"gateway":"10.0.2.2","dns":["1.1.1.1; rm -rf /"]}`, "dns"},
	}
	for _, c := range bad {
		_, _, err := ParseRequest([]byte(c.body))
		if r := refusal(t, err); r.Status != http.StatusBadRequest || r.Field != c.field {
			t.Errorf("%s: got %+v, want field %s", c.body, r, c.field)
		}
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestOverlap(t *testing.T) {
	others := map[string][]netip.Prefix{"docker0": {netip.MustParsePrefix("172.17.0.1/16")}}
	if got := overlap(netip.MustParsePrefix("172.17.5.0/24"), others); got != "docker0 172.17.0.0/16" {
		t.Errorf("docker: %q", got)
	}
	if got := overlap(netip.MustParsePrefix("100.100.0.0/16"), others); got != "Tailscale 100.64.0.0/10" {
		t.Errorf("tailscale: %q", got)
	}
	if got := overlap(netip.MustParsePrefix("192.168.1.0/24"), others); got != "" {
		t.Errorf("free: %q", got)
	}
}

func TestDetectNetplanCloudImage(t *testing.T) {
	f := netplanBox(t)
	m, _ := f.manager()
	list, trial := m.List(context.Background())
	if len(list) != 1 || trial != nil {
		t.Fatalf("docker0 is not a wired card, and no trial: %+v %+v", list, trial)
	}
	it := list[0]
	if it.Name != "ens3" || it.Manager != ManagerNetplan || !it.Default || !it.Editable || it.Method != MethodDHCP || !it.CloudInit || !it.CanDHCP ||
		it.Address != "10.0.2.15" || it.Prefix != 24 || it.Gateway != "10.0.2.2" || strings.Join(it.DNS, ",") != "10.0.2.3" || it.MAC != "52:54:00:12:34:56" {
		t.Errorf("ens3: %+v", it)
	}
}

func TestDetectRefusals(t *testing.T) {
	t.Run("a second netplan id takes the card", func(t *testing.T) {
		f := netplanBox(t)
		f.write("/run/systemd/network/10-netplan-other.network", "[Match]\nName=ens*\n")
		m, _ := f.manager()
		if it := card(t, m, "ens3"); it.Editable || it.Reason != ReasonSeveralNetplanIDs {
			t.Errorf("%+v", it)
		}
	})
	t.Run("a file of another card does not count", func(t *testing.T) {
		f := netplanBox(t)
		f.write("/run/systemd/network/10-netplan-other.network", "[Match]\nName=eth9\n")
		m, _ := f.manager()
		if it := card(t, m, "ens3"); !it.Editable {
			t.Errorf("%+v", it)
		}
	})
	for _, c := range []struct{ name, get, reason string }{
		{"two addresses", "addresses:\n- \"10.0.2.50/24\"\n- \"10.0.2.51/24\"\ndhcp4: false\n", ReasonMultipleAddresses},
		{"a route besides the gateway", "addresses:\n- \"10.0.2.50/24\"\ndhcp4: false\nroutes:\n- to: default\n  via: 10.0.2.2\n- to: 192.168.5.0/24\n  via: 10.0.2.9\n", ReasonExtraRoutes},
		{"an address in /32 with an on-link gateway", "addresses:\n- \"203.0.113.5/32\"\ndhcp4: false\nroutes:\n- to: default\n  via: 203.0.113.1\n", ReasonGatewayOutside},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := netplanBox(t)
			f.answer("netplan get ethernets.ens3", c.get)
			m, _ := f.manager()
			if it := card(t, m, "ens3"); it.Editable || it.Reason != c.reason || it.Method != MethodStatic || it.CanDHCP {
				t.Errorf("%+v", it)
			}
		})
	}
	t.Run("no manager", func(t *testing.T) {
		f := newFake(t)
		f.card("enp1s0", "aa:bb:cc:dd:ee:ff")
		m, _ := f.manager()
		if it := card(t, m, "enp1s0"); it.Editable || it.Manager != ManagerNone || it.Reason != ReasonUnknownManager {
			t.Errorf("%+v", it)
		}
	})
	t.Run("two managers", func(t *testing.T) {
		f := netplanBox(t)
		f.write("/etc/network/interfaces", "iface ens3 inet dhcp\n")
		f.write("/run/network/ifstate", "ens3=ens3\n")
		m, _ := f.manager()
		if it := card(t, m, "ens3"); it.Editable || it.Manager != ManagerSeveral || it.Reason != ReasonSeveralManagers {
			t.Errorf("%+v", it)
		}
	})
	t.Run("networkd alone", func(t *testing.T) {
		f := netplanBox(t)
		f.answer("networkctl status ens3", "Network File: /etc/systemd/network/20-wired.network\nState: routable (configured)\n")
		m, _ := f.manager()
		if it := card(t, m, "ens3"); it.Editable || it.Manager != ManagerNetworkd || it.Reason != ReasonManagerUnsupported {
			t.Errorf("%+v", it)
		}
	})
	t.Run("a Wi-Fi card, a bridge member and a VLAN are not listed", func(t *testing.T) {
		f := netplanBox(t)
		f.card("wlp2s0", "11:22:33:44:55:66")
		f.write("/sys/class/net/wlp2s0/wireless/x", "")
		f.card("enp3s0", "11:22:33:44:55:77")
		f.write("/sys/class/net/enp3s0/brport/x", "")
		f.write("/sys/class/net/ens3.10/type", "1\n")
		m, _ := f.manager()
		if list, _ := m.List(context.Background()); len(list) != 1 {
			t.Errorf("%+v", list)
		}
	})
	t.Run("NetworkManager profile not bound to the card", func(t *testing.T) {
		f := nmBox(t)
		f.card("ens4", "52:54:00:12:34:57")
		f.answer("nmcli -t -f connection.uuid,connection.interface-name,ipv4.method,ipv4.addresses,ipv4.gateway,ipv4.dns,ipv4.routes connection show d6e7",
			"connection.interface-name:\nipv4.method:auto\n")
		m, _ := f.manager()
		if it := card(t, m, "ens3"); it.Editable || it.Reason != ReasonProfileNotBound {
			t.Errorf("%+v", it)
		}
	})
	t.Run("NetworkManager profile from another netplan file", func(t *testing.T) {
		f := nmBox(t)
		f.answer("nmcli -t -f connection.uuid,connection.interface-name,ipv4.method,ipv4.addresses,ipv4.gateway,ipv4.dns,ipv4.routes connection show d6e7",
			"connection.interface-name:ens3\nipv4.method:auto\n")
		f.answer("nmcli -t -f UUID,FILENAME connection show", "d6e7:"+nmRunDir+"/netplan-ens3.nmconnection\n")
		m, _ := f.manager()
		if it := card(t, m, "ens3"); it.Editable || it.Reason != ReasonNetplanNMProfile {
			t.Errorf("%+v", it)
		}
	})
}

func TestDetectNetworkManager(t *testing.T) {
	f := nmBox(t)
	m, _ := f.manager()
	it := card(t, m, "ens3")
	if it.Manager != ManagerNetworkManager || !it.Editable || it.Method != MethodDHCP || !it.CanDHCP || it.nm.UUID != "d6e7" || strings.Join(it.DNS, ",") != "10.0.2.3" {
		t.Errorf("%+v", it)
	}
}

func TestNetplanTrialRevertsAtTheDeadline(t *testing.T) {
	f := netplanBox(t)
	m, clock := f.manager()
	started, err := m.Apply(context.Background(), "ens3", []byte(staticBody), false)
	if err != nil {
		t.Fatal(err)
	}
	if started.Code == "" || started.ID == "" || started.Seconds != TrialSeconds || started.Old.Method != MethodDHCP || started.New.Address != "10.0.2.50" || !started.AddressChecked {
		t.Errorf("%+v", started)
	}
	ours, ok := f.readFile("/etc/netplan/90-recasaos-ens3.yaml")
	if !ok || !strings.Contains(ours, "ens3:") || !strings.Contains(ours, "dhcp4: false") || !strings.Contains(ours, "10.0.2.50/24") ||
		!strings.Contains(ours, "via: 10.0.2.2") || !strings.Contains(ours, "- 9.9.9.9") {
		t.Errorf("our file:\n%s", ours)
	}
	if info, err := os.Stat(filepath.Join(f.root, "etc/netplan/90-recasaos-ens3.yaml")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode: %v %v", info, err)
	}
	cmds := strings.Join(f.commands(), "\n")
	for _, want := range []string{"systemd-run --unit=casaos-network-revert-" + started.ID + " --on-active=120s --timer-property=AccuracySec=1s /usr/bin/casaos network revert-at " + started.ID, "netplan generate", "netplan apply"} {
		if !strings.Contains(cmds, want) {
			t.Errorf("missing %q in\n%s", want, cmds)
		}
	}
	if !m.Open() {
		t.Fatal("the trial is open")
	}
	if it := card(t, m, "ens3"); it.Editable || it.Reason != ReasonTrialOpen {
		t.Errorf("a card is not editable during a trial: %+v", it)
	}
	if _, err := m.Apply(context.Background(), "ens3", []byte(staticBody), false); refusal(t, err).Code != "trial_open" {
		t.Errorf("second trial: %v", err)
	}
	st, err := m.TrialStatus(started.ID, started.Code)
	if err != nil || st.State != "open" || st.SecondsLeft != TrialSeconds || st.NewAddress != "10.0.2.50" || st.OldAddress != "10.0.2.15" {
		t.Errorf("status %+v %v", st, err)
	}
	f.resetCalls()
	m.watch(context.Background(), started.ID, EndTimeout)
	if _, ok := f.readFile("/etc/netplan/90-recasaos-ens3.yaml"); ok {
		t.Error("our file is gone after the revert")
	}
	cmds = strings.Join(f.commands(), "\n")
	if !strings.Contains(cmds, "netplan generate\nnetplan apply") || !strings.Contains(cmds, "systemctl stop casaos-network-revert-"+started.ID+".timer") {
		t.Errorf("revert commands:\n%s", cmds)
	}
	last := m.LastTrial()
	if last == nil || last.State != "reverted" || last.Reason != EndTimeout || last.ID != started.ID || !last.At.Equal(clock.Now()) {
		t.Errorf("last %+v", last)
	}
	if m.Open() {
		t.Error("nothing is open after the revert")
	}
	if _, err := m.Keep(context.Background(), started.ID, started.Code); refusal(t, err).Code != "reverted" {
		t.Errorf("keep after the revert: %v", err)
	}
	if st, err := m.TrialStatus(started.ID, started.Code); err != nil || st.State != "reverted" || st.Reason != EndTimeout {
		t.Errorf("status after: %+v %v", st, err)
	}
	entries, _ := os.ReadDir(m.Dir)
	for _, e := range entries {
		if e.Name() != lastFile && e.Name() != lockFile {
			t.Errorf("left in the journal: %s", e.Name())
		}
	}
}

func TestNetplanKeepThenAgainRestoresOurFile(t *testing.T) {
	f := netplanBox(t)
	m, _ := f.manager()
	first, err := m.Apply(context.Background(), "ens3", []byte(staticBody), false)
	if err != nil {
		t.Fatal(err)
	}
	if st, err := m.Keep(context.Background(), first.ID, first.Code); err != nil || st.State != "kept" {
		t.Fatalf("keep %+v %v", st, err)
	}
	if st, err := m.Keep(context.Background(), first.ID, first.Code); err != nil || st.State != "kept" {
		t.Errorf("keep again %+v %v", st, err)
	}
	kept, _ := f.readFile("/etc/netplan/90-recasaos-ens3.yaml")
	it := card(t, m, "ens3")
	if !it.Editable || it.Method != MethodStatic || !it.CanDHCP {
		t.Errorf("after keep: %+v", it)
	}
	// a second change, not kept: our file of the first change comes back byte for byte
	second, err := m.Apply(context.Background(), "ens3", []byte(`{"method":"static","address":"10.0.2.60","prefix":24,"gateway":"10.0.2.2","dns":["10.0.2.3"]}`), false)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Revert(context.Background(), "", EndAsked, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.readFile("/etc/netplan/90-recasaos-ens3.yaml"); got != kept {
		t.Errorf("our file after the revert:\n%s\nwant\n%s", got, kept)
	}
	if last := m.LastTrial(); last.ID != second.ID || last.Reason != EndAsked {
		t.Errorf("%+v", last)
	}
	// back to DHCP: our file goes, and comes back on a revert
	third, err := m.Apply(context.Background(), "ens3", []byte(`{"method":"dhcp"}`), false)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := f.readFile("/etc/netplan/90-recasaos-ens3.yaml"); ok {
		t.Error("DHCP removes our file")
	}
	if err := m.Revert(context.Background(), third.ID, EndAsked, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.readFile("/etc/netplan/90-recasaos-ens3.yaml"); got != kept {
		t.Error("our file is back after the revert of DHCP")
	}
}

func TestNetplanMergeMismatchAppliesNothing(t *testing.T) {
	f := netplanBox(t)
	f.write("/etc/netplan/60-other.yaml", "x")
	f.answers["netplan get ethernets.ens3"] = func() (string, error) {
		if _, ok := f.readFile("/etc/netplan/90-recasaos-ens3.yaml"); ok {
			return "addresses:\n- \"192.168.9.9/24\"\n- \"10.0.2.50/24\"\ndhcp4: false\nroutes:\n- to: default\n  via: 10.0.2.2\nnameservers:\n  addresses: [10.0.2.3, 9.9.9.9]\n", nil
		}
		return "dhcp4: true\n", nil
	}
	m, _ := f.manager()
	_, err := m.Apply(context.Background(), "ens3", []byte(staticBody), false)
	if refusal(t, err).Code != "merge_mismatch" {
		t.Fatalf("%v", err)
	}
	if _, ok := f.readFile("/etc/netplan/90-recasaos-ens3.yaml"); ok {
		t.Error("our file is removed")
	}
	for _, c := range f.commands() {
		if strings.HasPrefix(c, "netplan apply") || strings.HasPrefix(c, "netplan generate") || strings.HasPrefix(c, "systemd-run") {
			t.Errorf("nothing is applied: %s", c)
		}
	}
	if m.Open() || m.LastTrial() != nil {
		t.Error("no trial")
	}
}

func TestApplyRefusals(t *testing.T) {
	t.Run("busy", func(t *testing.T) {
		f := netplanBox(t)
		m, _ := f.manager()
		m.Busy = func() (string, bool) { return "an upgrade of the operating system is open", true }
		if r := refusal(t, firstErr(m.Apply(context.Background(), "ens3", []byte(staticBody), false))); r.Code != "busy" || r.Reason == "" {
			t.Errorf("%+v", r)
		}
	})
	t.Run("unknown card", func(t *testing.T) {
		f := netplanBox(t)
		m, _ := f.manager()
		if r := refusal(t, firstErr(m.Apply(context.Background(), "eth7", []byte(staticBody), false))); r.Status != http.StatusNotFound {
			t.Errorf("%+v", r)
		}
	})
	t.Run("address taken", func(t *testing.T) {
		f := netplanBox(t)
		f.taken = true
		m, _ := f.manager()
		if r := refusal(t, firstErr(m.Apply(context.Background(), "ens3", []byte(staticBody), false))); r.Code != "address_in_use" {
			t.Errorf("%+v", r)
		}
	})
	t.Run("overlaps Docker", func(t *testing.T) {
		f := netplanBox(t)
		m, _ := f.manager()
		r := refusal(t, firstErr(m.Apply(context.Background(), "ens3", []byte(`{"method":"static","address":"172.17.5.5","prefix":24,"gateway":"172.17.5.1","dns":["1.1.1.1"]}`), false)))
		if r.Code != "overlaps" || r.Network != "docker0 172.17.0.0/16" {
			t.Errorf("%+v", r)
		}
	})
	t.Run("DHCP when the static setting is in another file", func(t *testing.T) {
		f := netplanBox(t)
		f.answer("netplan get ethernets.ens3", "addresses:\n- \"10.0.2.50/24\"\ndhcp4: false\nroutes:\n- to: default\n  via: 10.0.2.2\n")
		m, _ := f.manager()
		if r := refusal(t, firstErr(m.Apply(context.Background(), "ens3", []byte(`{"method":"dhcp"}`), false))); r.Code != "dhcp_not_possible" {
			t.Errorf("%+v", r)
		}
	})
	t.Run("not editable", func(t *testing.T) {
		f := newFake(t)
		f.card("enp1s0", "aa:bb:cc:dd:ee:ff")
		m, _ := f.manager()
		if r := refusal(t, firstErr(m.Apply(context.Background(), "enp1s0", []byte(staticBody), false))); r.Code != "not_editable" || r.Reason != ReasonUnknownManager {
			t.Errorf("%+v", r)
		}
	})
}

func firstErr(_ *Started, err error) error { return err }

func TestApplyFailureGoesBack(t *testing.T) {
	f := netplanBox(t)
	f.answers["netplan apply"] = func() (string, error) {
		if _, ok := f.readFile("/etc/netplan/90-recasaos-ens3.yaml"); ok {
			return "", errors.New("netplan apply: exit status 1")
		}
		return "", nil
	}
	m, _ := f.manager()
	if r := refusal(t, firstErr(m.Apply(context.Background(), "ens3", []byte(staticBody), false))); r.Code != "apply_failed" {
		t.Errorf("%+v", r)
	}
	if _, ok := f.readFile("/etc/netplan/90-recasaos-ens3.yaml"); ok {
		t.Error("our file is removed")
	}
	if last := m.LastTrial(); last == nil || last.State != "reverted" || last.Reason != EndApplyFailed || last.Error == "" {
		t.Errorf("%+v", last)
	}
}

func TestWrongCodeAndNoTrialAnswerTheSame(t *testing.T) {
	f := netplanBox(t)
	m, _ := f.manager()
	_, errNone := m.TrialStatus("t-1", "x")
	started, err := m.Apply(context.Background(), "ens3", []byte(staticBody), false)
	if err != nil {
		t.Fatal(err)
	}
	_, errCode := m.TrialStatus(started.ID, started.Code+"x")
	_, errID := m.TrialStatus("t-0", started.Code)
	_, errKeep := m.Keep(context.Background(), started.ID, "")
	for _, e := range []error{errNone, errCode, errID, errKeep} {
		if e != errNoTrial {
			t.Errorf("%v", e)
		}
	}
	if !m.Open() {
		t.Error("a wrong code changes nothing")
	}
}

func TestStartWithATrialOpenGoesBack(t *testing.T) {
	for _, from := range []string{pendingFile, revertingFile} {
		t.Run(from, func(t *testing.T) {
			f := netplanBox(t)
			m, _ := f.manager()
			started, err := m.Apply(context.Background(), "ens3", []byte(staticBody), false)
			if err != nil {
				t.Fatal(err)
			}
			if from == revertingFile {
				if err := os.Rename(m.file(pendingFile), m.file(revertingFile)); err != nil {
					t.Fatal(err)
				}
			}
			// a new process: another manager on the same journal
			m2, _ := f.manager()
			f.resetCalls()
			m2.RecoverAtStart(context.Background())
			if _, ok := f.readFile("/etc/netplan/90-recasaos-ens3.yaml"); ok || m2.Open() {
				t.Error("back to the old setting")
			}
			if last := m2.LastTrial(); last.ID != started.ID || last.Reason != EndRestart {
				t.Errorf("%+v", last)
			}
			if !strings.Contains(strings.Join(f.commands(), "\n"), "netplan apply") {
				t.Error("netplan applied the old setting")
			}
		})
	}
}

func TestARevertThatFailsKeepsTheJournal(t *testing.T) {
	f := netplanBox(t)
	m, _ := f.manager()
	started, err := m.Apply(context.Background(), "ens3", []byte(staticBody), false)
	if err != nil {
		t.Fatal(err)
	}
	f.answers["netplan apply"] = func() (string, error) { return "", errors.New("netplan apply: exit status 1") }
	if err := m.Revert(context.Background(), started.ID, EndAsked, nil); err == nil {
		t.Fatal("the revert failed")
	}
	if _, err := os.Stat(m.file(revertingFile)); err != nil || !m.Open() {
		t.Fatal("the journal stays for the next try")
	}
	if _, view := m.List(context.Background()); view == nil || view.ID != started.ID || view.SecondsLeft != 0 {
		t.Errorf("a trial going back is still shown until its setting is back: %+v", view)
	}
	if _, err := m.Keep(context.Background(), started.ID, started.Code); refusal(t, err).Code != "reverted" {
		t.Errorf("keep cannot win after the revert claimed the trial: %v", err)
	}
	// the confirm page is told while the old setting comes back: the new address is about to stop answering
	if st, err := m.TrialStatus(started.ID, started.Code); err != nil || st.State != "reverted" {
		t.Errorf("status of a trial going back: %+v %v", st, err)
	}
	if _, err := m.TrialStatus(started.ID, "wrong"); err != errNoTrial {
		t.Errorf("a wrong code of a trial going back: %v", err)
	}
	if _, err := m.Keep(context.Background(), started.ID, "wrong"); err != errNoTrial {
		t.Errorf("keep with a wrong code of a trial going back: %v", err)
	}
	f.answer("netplan apply", "")
	if err := m.ReverterRun(context.Background(), started.ID); err != nil {
		t.Fatal(err)
	}
	if m.Open() || m.LastTrial().State != "reverted" {
		t.Error("the backup timer finished it")
	}
	if _, view := m.List(context.Background()); view != nil {
		t.Errorf("no trial once the old setting is back: %+v", view)
	}
}

func TestKeepStopsTheBackupTimer(t *testing.T) {
	f := netplanBox(t)
	m, _ := f.manager()
	started, err := m.Apply(context.Background(), "ens3", []byte(staticBody), false)
	if err != nil {
		t.Fatal(err)
	}
	f.resetCalls()
	if _, err := m.Keep(context.Background(), started.ID, started.Code); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(f.commands(), "\n"), "systemctl stop casaos-network-revert-"+started.ID+".timer") {
		t.Error("timer stopped")
	}
	// the backup timer fires anyway: nothing to do
	if err := m.ReverterRun(context.Background(), started.ID); err != nil {
		t.Error(err)
	}
	if _, ok := f.readFile("/etc/netplan/90-recasaos-ens3.yaml"); !ok {
		t.Error("the kept file stays")
	}
}

func TestNetworkManagerTrialFullRevert(t *testing.T) {
	f := nmBox(t)
	m, _ := f.manager()
	runBefore, _ := f.readFile(nmRunDir + "/Wired connection 1.nmconnection")
	started, err := m.Apply(context.Background(), "ens3", []byte(staticBody), false)
	if err != nil {
		t.Fatal(err)
	}
	cmds := strings.Join(f.commands(), "\n")
	if !strings.Contains(cmds, "nmcli connection modify d6e7 ipv4.method manual ipv4.addresses 10.0.2.50/24 ipv4.gateway 10.0.2.2 ipv4.dns 10.0.2.3,9.9.9.9\n") ||
		!strings.Contains(cmds, "nmcli connection up d6e7") {
		t.Errorf("apply:\n%s", cmds)
	}
	// a restart empties /run: the profile's file is gone, the one the modify made is there
	if err := os.Remove(filepath.Join(f.root, filepath.FromSlash(nmRunDir+"/Wired connection 1.nmconnection"))); err != nil {
		t.Fatal(err)
	}
	f.write(nmEtcDir+"/unrelated.nmconnection", "[connection]\nuuid=other\n")
	m2, _ := f.manager()
	f.resetCalls()
	m2.RecoverAtStart(context.Background())
	created := nmEtcDir + "/Wired connection 1.nmconnection"
	if _, ok := f.readFile(created); ok {
		t.Error("the file the modify made is removed")
	}
	if _, ok := f.readFile(nmEtcDir + "/unrelated.nmconnection"); !ok {
		t.Error("a file of another profile stays")
	}
	if got, _ := f.readFile(nmRunDir + "/Wired connection 1.nmconnection"); got != runBefore {
		t.Errorf("the /run file is back byte for byte: %q", got)
	}
	want := []string{
		"nmcli -t -f RUNNING general",
		"nmcli connection load " + created,
		"nmcli connection load " + nmRunDir + "/Wired connection 1.nmconnection",
		"nmcli connection up d6e7",
	}
	got := f.commands()
	i := 0
	for _, c := range got {
		if i < len(want) && c == want[i] {
			i++
		}
	}
	if i != len(want) {
		t.Errorf("revert at start:\n%s\nwant in order:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if last := m2.LastTrial(); last.ID != started.ID || last.Reason != EndRestart {
		t.Errorf("%+v", last)
	}
}

func TestNoShell(t *testing.T) {
	allowed := map[string]bool{"systemctl": true, "nmcli": true, "networkctl": true, "netplan": true, "resolvectl": true, "systemd-run": true,
		"ifup": true, "ifdown": true, "ifquery": true, "dhcpcd": true, "dhclient": true, "ip": true}
	f := netplanBox(t)
	m, _ := f.manager()
	if started, err := m.Apply(context.Background(), "ens3", []byte(staticBody), false); err == nil {
		_ = m.Revert(context.Background(), started.ID, EndAsked, nil)
	}
	g := nmBox(t)
	m2, _ := g.manager()
	if started, err := m2.Apply(context.Background(), "ens3", []byte(staticBody), false); err == nil {
		_, _ = m2.Keep(context.Background(), started.ID, started.Code)
	}
	h := ifupdownBox(t)
	m3, _ := h.manager()
	started := mustApply(t, m3, staticBody)
	_ = m3.Revert(context.Background(), started.ID, EndAsked, nil)
	for _, c := range append(append(f.commands(), g.commands()...), h.commands()...) {
		if name := strings.Fields(c)[0]; !allowed[name] {
			t.Errorf("runs %s", c)
		}
	}
}

func TestAsyncApplyAnswersFirst(t *testing.T) {
	f := netplanBox(t)
	release := make(chan struct{})
	applied := make(chan struct{})
	var once sync.Once
	f.answers["netplan apply"] = func() (string, error) {
		<-release
		once.Do(func() { close(applied) })
		return "", nil
	}
	m, _ := f.manager()
	started, err := m.Apply(context.Background(), "ens3", []byte(staticBody), true)
	if err != nil {
		t.Fatal(err)
	}
	if started.Code == "" {
		t.Fatal("answered before the apply")
	}
	close(release)
	select {
	case <-applied:
	case <-time.After(5 * time.Second):
		t.Fatal("applied in the background")
	}
	// the watch then reverts at the deadline (the fake clock moves at once)
	deadline := time.Now().Add(5 * time.Second)
	for m.Open() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if m.Open() || m.LastTrial() == nil || m.LastTrial().Reason != EndTimeout {
		t.Errorf("reverted at the deadline: %+v", m.LastTrial())
	}
}

// asyncHeld starts a dashboard trial whose apply waits for release; done waits for the trial to end.
func asyncHeld(t *testing.T, f *fake, m *Manager) (*Started, func()) {
	t.Helper()
	release := make(chan struct{})
	f.answers["netplan generate"] = func() (string, error) { <-release; return "", nil }
	started, err := m.Apply(context.Background(), "ens3", []byte(staticBody), true)
	if err != nil {
		t.Fatal(err)
	}
	return started, func() {
		close(release)
		for deadline := time.Now().Add(5 * time.Second); m.Open(); {
			if time.Now().After(deadline) {
				t.Fatal("the trial ended")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func TestTheAsyncApplysTimerIsABackupBehindTheWatch(t *testing.T) {
	f := netplanBox(t)
	m, _ := f.manager()
	started, done := asyncHeld(t, f, m)
	defer done()
	want := "systemd-run --unit=casaos-network-revert-" + started.ID + " --on-active=210s --timer-property=AccuracySec=1s /usr/bin/casaos network revert-at " + started.ID
	if !strings.Contains(strings.Join(f.commands(), "\n"), want) {
		t.Errorf("missing %q", want)
	}
}

func TestKeepIsRefusedUntilTheSettingIsApplied(t *testing.T) {
	f := netplanBox(t)
	m, _ := f.manager()
	started, done := asyncHeld(t, f, m)
	defer done()
	if _, err := m.Keep(context.Background(), started.ID, started.Code); refusal(t, err).Code != "applying" {
		t.Fatalf("keep before the apply: %v", err)
	}
	if !m.Open() {
		t.Error("the trial is still open")
	}
}

func TestATimerThatCannotStartAppliesNothing(t *testing.T) {
	f := netplanBox(t)
	m, _ := f.manager()
	f.failPrefix = "systemd-run"
	if _, err := m.Apply(context.Background(), "ens3", []byte(staticBody), false); refusal(t, err).Code != "apply_failed" {
		t.Fatalf("%v", err)
	}
	if _, ok := f.readFile("/etc/netplan/90-recasaos-ens3.yaml"); ok {
		t.Error("our file is gone again")
	}
	if m.Open() {
		t.Error("nothing is left open")
	}
}

func TestARevertThatCannotPutAFileBackKeepsTheJournal(t *testing.T) {
	f := netplanBox(t)
	m, _ := f.manager()
	started, err := m.Apply(context.Background(), "ens3", []byte(staticBody), false)
	if err != nil {
		t.Fatal(err)
	}
	j, err := m.readJournal(pendingFile)
	if err != nil {
		t.Fatal(err)
	}
	j.Copies = append(j.Copies, copied{Path: "/etc/netplan/gone.yaml", Mode: 0o600, Backup: "no-such-backup"})
	if err := m.writeJournal(pendingFile, j); err != nil {
		t.Fatal(err)
	}
	if err := m.Revert(context.Background(), started.ID, EndAsked, nil); err == nil {
		t.Fatal("the revert says it could not put a file back")
	}
	if _, err := os.Stat(m.file(revertingFile)); err != nil {
		t.Error("the journal stays for the next try")
	}
	if _, err := os.Stat(m.file(started.ID)); err != nil {
		t.Error("the copies stay for the next try")
	}
}

func TestTheDefaultCardIsTheLowestMetric(t *testing.T) {
	f := netplanBox(t)
	f.card("ens4", "52:54:00:12:34:57")
	f.addrs["ens4"] = []netip.Prefix{netip.MustParsePrefix("192.168.1.5/24")}
	f.write("/proc/net/route", "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n"+
		"ens3\t00000000\t0202000A\t0003\t0\t0\t600\t00000000\t0\t0\t0\n"+
		"ens4\t00000000\t0101A8C0\t0003\t0\t0\t100\t00000000\t0\t0\t0\n")
	m, _ := f.manager()
	if card(t, m, "ens3").Default || !card(t, m, "ens4").Default {
		t.Error("ens4, metric 100, is the default")
	}
}

func TestNetplanDHCPWithAFixedAddressIsNotEditable(t *testing.T) {
	f := netplanBox(t)
	f.write("/etc/netplan/50-cloud-init.yaml", "network:\n  version: 2\n  ethernets:\n    ens3:\n      match:\n        macaddress: \"52:54:00:12:34:56\"\n      dhcp4: true\n      addresses: [10.0.2.40/24]\n      set-name: \"ens3\"\n")
	f.answer("netplan get ethernets.ens3", "match:\n  macaddress: \"52:54:00:12:34:56\"\ndhcp4: true\naddresses:\n- 10.0.2.40/24\nset-name: \"ens3\"\n")
	m, _ := f.manager()
	if it := card(t, m, "ens3"); it.Editable || it.Reason != ReasonMultipleAddresses {
		t.Errorf("%+v", it)
	}
}

func TestNMProfileFileWithEscapes(t *testing.T) {
	if got := unescapeTerse(`/etc/NetworkManager/system-connections/a\:b\\c.nmconnection`); got != `/etc/NetworkManager/system-connections/a:b\c.nmconnection` {
		t.Errorf("%q", got)
	}
}

func TestRequestsEndAtTheirObject(t *testing.T) {
	for _, body := range []string{`{"method":"dhcp"}]`, `{"method":"dhcp"}}`, `{"method":"dhcp"} {}`} {
		if _, _, err := ParseRequest([]byte(body)); err == nil {
			t.Errorf("%s was taken", body)
		}
	}
	if _, _, err := ParseRequest([]byte("{\"method\":\"dhcp\"}\n  ")); err != nil {
		t.Errorf("white space after the object: %v", err)
	}
}

func TestRevertWithAnIDGoesBackNow(t *testing.T) {
	f := netplanBox(t)
	m, _ := f.manager()
	started, err := m.Apply(context.Background(), "ens3", []byte(staticBody), false)
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut strings.Builder
	if code := m.run(context.Background(), []string{"revert", started.ID}, &out, &errOut); code != 0 {
		t.Fatalf("%d %s", code, errOut.String())
	}
	if m.Open() || m.LastTrial().Reason != EndAsked {
		t.Errorf("reverted at once, as asked: %+v", m.LastTrial())
	}
}

// On Ubuntu desktop, NetworkManager's netplan plugin turns a /run profile that the modify changes into a
// 90-NM yaml and a netplan-NM profile in /run: going back removes both, and netplan renders again.
func TestNetworkManagerNetplanPluginFilesGoAway(t *testing.T) {
	f := nmBox(t)
	f.write(netplanDir+"/01-network-manager-all.yaml", "network:\n  version: 2\n  renderer: NetworkManager\n")
	yaml := netplanDir + "/90-NM-d6e7.yaml"
	rendered := nmRunDir + "/netplan-NM-d6e7.nmconnection"
	f.answers["nmcli connection modify d6e7 ipv4.method manual ipv4.addresses 10.0.2.50/24 ipv4.gateway 10.0.2.2 ipv4.dns 10.0.2.3,9.9.9.9"] = func() (string, error) {
		f.write(yaml, "network:\n  version: 2\n  nm-devices:\n    NM-d6e7: {}\n")
		f.write(rendered, "[connection]\nuuid=d6e7\n")
		return "", nil
	}
	m, _ := f.manager()
	started, err := m.Apply(context.Background(), "ens3", []byte(staticBody), false)
	if err != nil {
		t.Fatal(err)
	}
	f.resetCalls()
	if err := m.Revert(context.Background(), started.ID, EndAsked, nil); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{yaml, rendered} {
		if _, ok := f.readFile(p); ok {
			t.Errorf("%s is removed", p)
		}
	}
	if _, ok := f.readFile(netplanDir + "/01-network-manager-all.yaml"); !ok {
		t.Error("the distribution's netplan file stays")
	}
	cmds := strings.Join(f.commands(), "\n")
	for _, want := range []string{"netplan generate", "nmcli connection reload", "nmcli connection load " + rendered, "nmcli connection up d6e7"} {
		if !strings.Contains(cmds, want) {
			t.Errorf("missing %q in\n%s", want, cmds)
		}
	}
}
