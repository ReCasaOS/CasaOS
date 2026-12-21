package ipv4conf

import (
	"bufio"
	"context"
	"encoding/hex"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	yaml "go.yaml.in/yaml/v3"
)

// Where the managers keep their files.
const (
	nmRunDir      = "/run/NetworkManager/system-connections"
	nmEtcDir      = "/etc/NetworkManager/system-connections"
	netplanDir    = "/etc/netplan"
	networkdRun   = "/run/systemd/network"
	cloudInitFile = "/etc/netplan/50-cloud-init.yaml"
)

// ourNetplanFile is the netplan file the core writes for a card.
func ourNetplanFile(iface string) string { return netplanDir + "/90-recasaos-" + iface + ".yaml" }

var netplanID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// nmProfile is the NetworkManager profile that is active on a card.
type nmProfile struct {
	UUID      string
	File      string
	IfaceName string
	Method    string
	Addresses []string
	Gateway   string
	DNS       []string
	Routes    string
	// rendered by netplan from /etc/netplan/90-NM-<UUID>.yaml, which is on disk
	NetplanYAML string
}

// skipped names: virtual cards that may look wired
var virtualPrefixes = []string{"lo", "docker", "br-", "veth", "virbr", "vnet", "tailscale", "wg", "zt", "tun", "tap", "bond", "team"}

// wiredCards lists the physical Ethernet cards: a device behind them, type 1 (Ethernet), not
// wireless, not a bridge, a bond or a member of one.
func (s *system) wiredCards() []string {
	entries, err := os.ReadDir(s.path("/sys/class/net"))
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if !ValidIfaceName(name) || hasAnyPrefix(name, virtualPrefixes) {
			continue
		}
		dir := "/sys/class/net/" + name
		if !s.exists(dir+"/device") || s.read(dir+"/type") != "1" {
			continue
		}
		if s.exists(dir+"/wireless") || s.exists(dir+"/phy80211") || s.exists(dir+"/bridge") || s.exists(dir+"/bonding") || s.exists(dir+"/brport") || s.exists(dir+"/master") {
			continue
		}
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func hasAnyPrefix(name string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// defaultRoute reads /proc/net/route: the cards a default route leaves by, with its gateway and metric
// (the lowest metric of each card).
type defaultVia struct {
	gateway netip.Addr
	metric  int
}

func (s *system) defaultRoute() map[string]defaultVia {
	out := map[string]defaultVia{}
	f, err := os.Open(s.path("/proc/net/route"))
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 8 || fields[1] != "00000000" || fields[7] != "00000000" {
			continue
		}
		b, err := hex.DecodeString(fields[2])
		if err != nil || len(b) != 4 {
			continue
		}
		metric, err := strconv.Atoi(fields[6])
		if err != nil {
			continue
		}
		if seen, ok := out[fields[0]]; !ok || metric < seen.metric {
			out[fields[0]] = defaultVia{gateway: netip.AddrFrom4([4]byte{b[3], b[2], b[1], b[0]}), metric: metric}
		}
	}
	return out
}

// otherNetworks is the networks of Docker's and libvirt's bridges, which a new address must not overlap.
func (s *system) otherNetworks() map[string][]netip.Prefix {
	out := map[string][]netip.Prefix{}
	entries, _ := os.ReadDir(s.path("/sys/class/net"))
	for _, e := range entries {
		name := e.Name()
		if name == "docker0" || strings.HasPrefix(name, "br-") || strings.HasPrefix(name, "virbr") {
			if p := s.addrs(name); len(p) > 0 {
				out[name] = p
			}
		}
	}
	return out
}

// list reads every wired card and says who manages it and whether the dashboard can change it.
func (s *system) list(ctx context.Context) []Iface {
	cards := s.wiredCards()
	routes := s.defaultRoute()
	// the kernel takes the default route of the lowest metric
	defaultCard := ""
	for _, c := range cards {
		if r, ok := routes[c]; ok && (defaultCard == "" || r.metric < routes[defaultCard].metric) {
			defaultCard = c
		}
	}
	nmActive := s.active(ctx, "NetworkManager")
	networkdActive := s.active(ctx, "systemd-networkd")
	nmDevices := map[string]string{}
	if nmActive {
		out, _ := s.run(ctx, "nmcli", "-t", "-f", "UUID,DEVICE", "connection", "show", "--active")
		for _, line := range strings.Split(out, "\n") {
			uuid, device, ok := strings.Cut(strings.TrimSpace(line), ":")
			if ok && device != "" {
				nmDevices[device] = uuid
			}
		}
	}
	var list []Iface
	for _, name := range cards {
		it := Iface{Name: name, MAC: s.read("/sys/class/net/" + name + "/address"), Default: name == defaultCard, DNS: []string{}}
		if p := s.addrs(name); len(p) > 0 {
			it.Address, it.Prefix = p[0].Addr().String(), p[0].Bits()
		}
		if r, ok := routes[name]; ok {
			gw := r.gateway
			it.Gateway = gw.String()
		}
		s.manage(ctx, &it, len(cards), nmDevices, networkdActive)
		list = append(list, it)
	}
	return list
}

// manage finds the card's manager and fills the rest.
func (s *system) manage(ctx context.Context, it *Iface, wired int, nmDevices map[string]string, networkdActive bool) {
	var claims []string
	var networkFile string
	if _, ok := nmDevices[it.Name]; ok {
		claims = append(claims, ManagerNetworkManager)
	}
	if networkdActive {
		out, _ := s.run(ctx, "networkctl", "status", it.Name)
		file, state := "", ""
		for _, line := range strings.Split(out, "\n") {
			key, value, ok := strings.Cut(strings.TrimSpace(line), ":")
			if !ok {
				continue
			}
			switch strings.TrimSpace(key) {
			case "Network File":
				file = strings.TrimSpace(value)
			case "State":
				state = strings.TrimSpace(value)
			}
		}
		if file != "" && file != "n/a" && strings.Contains(state, "configured") && !strings.Contains(state, "unmanaged") {
			claims = append(claims, ManagerNetworkd)
			networkFile = file
		}
	}
	if s.ifupdownStanza(it.Name) && strings.Contains(" "+strings.Join(strings.Fields(s.read("/run/network/ifstate")), " ")+" ", " "+it.Name+"=") {
		claims = append(claims, ManagerIfupdown)
	}
	switch {
	case len(claims) == 0:
		it.Manager, it.Reason = ManagerNone, ReasonUnknownManager
		return
	case len(claims) > 1:
		it.Manager, it.Reason = ManagerSeveral, ReasonSeveralManagers
		return
	}
	switch claims[0] {
	case ManagerNetworkManager:
		it.Manager = ManagerNetworkManager
		s.manageNM(ctx, it, wired, nmDevices[it.Name])
	case ManagerNetworkd:
		dir, base := path.Split(filepath.ToSlash(networkFile))
		id := strings.TrimSuffix(strings.TrimPrefix(base, "10-netplan-"), ".network")
		if strings.TrimSuffix(dir, "/") != networkdRun || !strings.HasPrefix(base, "10-netplan-") || !netplanID.MatchString(id) {
			it.Manager, it.Reason = ManagerNetworkd, ReasonManagerUnsupported
			return
		}
		it.Manager = ManagerNetplan
		s.manageNetplan(ctx, it, id)
	default:
		it.Manager, it.Reason = ManagerIfupdown, ReasonManagerUnsupported
	}
}

// ifupdownStanza says whether /etc/network/interfaces or a file of interfaces.d has "iface <card> inet".
func (s *system) ifupdownStanza(name string) bool {
	files := []string{s.path("/etc/network/interfaces")}
	more, _ := filepath.Glob(s.path("/etc/network/interfaces.d/*"))
	files = append(files, more...)
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 3 && fields[0] == "iface" && fields[1] == name && fields[2] == "inet" {
				return true
			}
		}
	}
	return false
}

func (s *system) nmProfile(ctx context.Context, uuid string) (*nmProfile, error) {
	out, err := s.run(ctx, "nmcli", "-t", "-f", "connection.uuid,connection.interface-name,ipv4.method,ipv4.addresses,ipv4.gateway,ipv4.dns,ipv4.routes", "connection", "show", uuid)
	if err != nil {
		return nil, err
	}
	p := &nmProfile{UUID: uuid}
	for _, line := range strings.Split(out, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		switch key {
		case "connection.interface-name":
			p.IfaceName = value
		case "ipv4.method":
			p.Method = value
		case "ipv4.addresses":
			p.Addresses = splitList(value)
		case "ipv4.gateway":
			if value != "--" {
				p.Gateway = value
			}
		case "ipv4.dns":
			p.DNS = splitList(value)
		case "ipv4.routes":
			if value != "--" {
				p.Routes = value
			}
		}
	}
	// the file of a profile is a column of the list of profiles, not a setting of one
	list, err := s.run(ctx, "nmcli", "-t", "-f", "UUID,FILENAME", "connection", "show")
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(list, "\n") {
		if id, file, ok := strings.Cut(line, ":"); ok && id == uuid {
			p.File = unescapeTerse(file)
		}
	}
	return p, nil
}

// unescapeTerse undoes the escapes of nmcli's terse output: "\:" and "\\".
func unescapeTerse(v string) string {
	var b strings.Builder
	for i := 0; i < len(v); i++ {
		if v[i] == '\\' && i+1 < len(v) {
			i++
		}
		b.WriteByte(v[i])
	}
	return b.String()
}

func splitList(value string) []string {
	var out []string
	for _, v := range strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ' ' }) {
		if v != "" && v != "--" {
			out = append(out, v)
		}
	}
	return out
}

func (s *system) manageNM(ctx context.Context, it *Iface, wired int, uuid string) {
	p, err := s.nmProfile(ctx, uuid)
	if err != nil || p.File == "" {
		it.Reason = ReasonUnknownManager
		return
	}
	it.nm = p
	if out, err := s.run(ctx, "nmcli", "-t", "-f", "IP4.DNS", "device", "show", it.Name); err == nil {
		for _, line := range strings.Split(out, "\n") {
			if _, v, ok := strings.Cut(strings.TrimSpace(line), ":"); ok {
				if a, err := netip.ParseAddr(v); err == nil && a.Is4() {
					it.DNS = append(it.DNS, a.String())
				}
			}
		}
	}
	it.CanDHCP = true
	switch p.Method {
	case "auto":
		it.Method = MethodDHCP
	case "manual":
		it.Method = MethodStatic
	}
	base := path.Base(filepath.ToSlash(p.File))
	if strings.HasPrefix(filepath.ToSlash(p.File), nmRunDir+"/netplan-") {
		yamlFile := netplanDir + "/90-NM-" + p.UUID + ".yaml"
		if base != "netplan-NM-"+p.UUID+".nmconnection" || !s.exists(yamlFile) {
			it.Reason = ReasonNetplanNMProfile
			return
		}
		p.NetplanYAML = yamlFile
	}
	if p.IfaceName != it.Name && !(p.IfaceName == "" && wired == 1) {
		it.Reason = ReasonProfileNotBound
		return
	}
	if reason := representable(p.Method == "manual", p.Addresses, p.Gateway, p.Routes != ""); reason != "" {
		it.Reason = reason
		return
	}
	it.Editable = true
}

// representable says why a configured static setting cannot be shown in the form, or "".
func representable(static bool, addresses []string, gateway string, extraRoutes bool) string {
	var v4 []netip.Prefix
	for _, a := range addresses {
		if p, err := netip.ParsePrefix(a); err == nil && p.Addr().Is4() {
			v4 = append(v4, p)
		} else if addr, err := netip.ParseAddr(a); err == nil && addr.Is4() {
			v4 = append(v4, netip.PrefixFrom(addr, 32))
		}
	}
	if len(v4) > 1 {
		return ReasonMultipleAddresses
	}
	if extraRoutes {
		return ReasonExtraRoutes
	}
	if static && len(v4) == 1 && gateway != "" {
		gw, err := netip.ParseAddr(gateway)
		if err != nil || v4[0].Bits() >= 31 || !v4[0].Masked().Contains(gw) {
			return ReasonGatewayOutside
		}
	}
	return ""
}

// netplanCard is what netplan says of a card's IPv4 (netplan get ethernets.<id>).
type netplanCard struct {
	DHCP4       *bool       `yaml:"dhcp4"`
	Addresses   []yaml.Node `yaml:"addresses"`
	Gateway4    string      `yaml:"gateway4"`
	Routes      []netplanRoute
	Nameservers struct {
		Addresses []string `yaml:"addresses"`
	} `yaml:"nameservers"`
}

type netplanRoute struct {
	To  string `yaml:"to"`
	Via string `yaml:"via"`
}

// v4Addresses is the card's IPv4 addresses (an address may be a key with its options under it).
func (c netplanCard) v4Addresses() []string {
	var out []string
	for _, n := range c.Addresses {
		text := n.Value
		if n.Kind == yaml.MappingNode && len(n.Content) > 0 {
			text = n.Content[0].Value
		}
		if p, err := netip.ParsePrefix(text); err == nil && p.Addr().Is4() {
			out = append(out, p.String())
		}
	}
	return out
}

func (c netplanCard) v4DNS() []string {
	var out []string
	for _, d := range c.Nameservers.Addresses {
		if a, err := netip.ParseAddr(d); err == nil && a.Is4() {
			out = append(out, a.String())
		}
	}
	return out
}

// gatewayAndExtra is the IPv4 default gateway and whether other IPv4 routes are set.
func (c netplanCard) gatewayAndExtra() (string, bool) {
	gateway, extra := c.Gateway4, false
	for _, r := range c.Routes {
		if r.Via != "" {
			if a, err := netip.ParseAddr(r.Via); err == nil && !a.Is4() {
				continue
			}
		}
		if (r.To == "default" || r.To == "0.0.0.0/0") && gateway == "" {
			gateway = r.Via
			continue
		}
		if p, err := netip.ParsePrefix(r.To); err == nil && !p.Addr().Is4() {
			continue
		}
		extra = true
	}
	return gateway, extra
}

func (s *system) netplanGet(ctx context.Context, id string) (netplanCard, error) {
	var card netplanCard
	out, err := s.run(ctx, "netplan", "get", "ethernets."+id)
	if err != nil {
		return card, err
	}
	err = yaml.Unmarshal([]byte(out), &card)
	return card, err
}

// netplanIDsFor counts the netplan files networkd has that take the card.
func (s *system) netplanIDsFor(name, mac string) int {
	files, _ := filepath.Glob(s.path(networkdRun + "/10-netplan-*.network"))
	n := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		if networkMatches(string(b), name, mac) {
			n++
		}
	}
	return n
}

// networkMatches reads the [Match] section of a .network file: every key it has must take the card.
func networkMatches(text, name, mac string) bool {
	inMatch, keys := false, 0
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			inMatch = line == "[Match]"
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !inMatch || !ok {
			continue
		}
		keys++
		values := strings.Fields(value)
		took := false
		switch key {
		case "Name":
			for _, v := range values {
				if m, _ := path.Match(v, name); m {
					took = true
				}
			}
		case "MACAddress", "PermanentMACAddress":
			for _, v := range values {
				if strings.EqualFold(v, mac) {
					took = true
				}
			}
		default:
			took = true // a key we do not read does not make the file another card's
		}
		if !took {
			return false
		}
	}
	return keys > 0
}

func (s *system) manageNetplan(ctx context.Context, it *Iface, id string) {
	it.netplanID = id
	if out, err := s.run(ctx, "resolvectl", "dns", it.Name); err == nil {
		if _, servers, ok := strings.Cut(out, ":"); ok {
			for _, v := range strings.Fields(servers) {
				if a, err := netip.ParseAddr(v); err == nil && a.Is4() {
					it.DNS = append(it.DNS, a.String())
				}
			}
		}
	}
	if s.netplanIDsFor(it.Name, it.MAC) > 1 {
		it.Reason = ReasonSeveralNetplanIDs
		return
	}
	card, err := s.netplanGet(ctx, id)
	if err != nil {
		it.Reason = ReasonUnknownManager
		return
	}
	addresses := card.v4Addresses()
	gateway, extra := card.gatewayAndExtra()
	switch {
	case card.DHCP4 != nil && *card.DHCP4:
		it.Method = MethodDHCP
	case len(addresses) > 0:
		it.Method = MethodStatic
	}
	it.CloudInit = s.cloudInitHas(id)
	ours, oursErr := s.readOurs(it.Name, id)
	it.ours = oursErr == nil && it.Method == MethodStatic && equalStrings(addresses, ours.v4Addresses())
	it.CanDHCP = it.Method == MethodDHCP || it.ours
	if it.Method == MethodDHCP && len(addresses) > 0 {
		// DHCP and a fixed address together: more than the form shows
		it.Reason = ReasonMultipleAddresses
		return
	}
	if reason := representable(it.Method == MethodStatic, addresses, gateway, extra); reason != "" {
		it.Reason = reason
		return
	}
	it.Editable = true
}

// netplanDoc is a netplan file.
type netplanDoc struct {
	Network struct {
		Ethernets map[string]netplanCard `yaml:"ethernets"`
	} `yaml:"network"`
}

func (s *system) cloudInitHas(id string) bool {
	b, err := os.ReadFile(s.path(cloudInitFile))
	if err != nil {
		return false
	}
	var doc netplanDoc
	if yaml.Unmarshal(b, &doc) != nil {
		return false
	}
	_, ok := doc.Network.Ethernets[id]
	return ok
}

func (s *system) readOurs(iface, id string) (netplanCard, error) {
	var doc netplanDoc
	b, err := os.ReadFile(s.path(ourNetplanFile(iface)))
	if err != nil {
		return netplanCard{}, err
	}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return netplanCard{}, err
	}
	card, ok := doc.Network.Ethernets[id]
	if !ok {
		return netplanCard{}, os.ErrNotExist
	}
	return card, nil
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
