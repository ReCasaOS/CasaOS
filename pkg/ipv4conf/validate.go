package ipv4conf

import (
	"bytes"
	"encoding/json"
	"io"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var ifaceName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,15}$`)

// ValidIfaceName says whether a name can be a card's name at all.
func ValidIfaceName(name string) bool {
	return ifaceName.MatchString(name) && name != "." && name != ".."
}

type request struct {
	Method  string          `json:"method"`
	Address *string         `json:"address"`
	Prefix  json.RawMessage `json:"prefix"`
	Gateway *string         `json:"gateway"`
	DNS     []string        `json:"dns"`
}

// ParseRequest reads the body of an apply: strict JSON, every value parsed and written back in its
// canonical form. It returns the DHCP setting, or the static one.
func ParseRequest(body []byte) (Setting, *static, error) {
	var req request
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || !AtEOF(dec) {
		return Setting{}, nil, badRequest("body")
	}
	switch req.Method {
	case MethodDHCP:
		if req.Address != nil || len(req.Prefix) != 0 || req.Gateway != nil || req.DNS != nil {
			return Setting{}, nil, badRequest("method")
		}
		return Setting{Method: MethodDHCP}, nil, nil
	case MethodStatic:
	default:
		return Setting{}, nil, badRequest("method")
	}
	if req.Address == nil || req.Gateway == nil {
		if req.Address == nil {
			return Setting{}, nil, badRequest("address")
		}
		return Setting{}, nil, badRequest("gateway")
	}
	addr, ok := unicast4(*req.Address)
	if !ok {
		return Setting{}, nil, badRequest("address")
	}
	bits, ok := parsePrefix(req.Prefix)
	if !ok {
		return Setting{}, nil, badRequest("prefix")
	}
	network := netip.PrefixFrom(addr, bits).Masked()
	if addr == network.Addr() || addr == broadcast(network) {
		return Setting{}, nil, badRequest("address")
	}
	gateway, ok := unicast4(*req.Gateway)
	if !ok || gateway == addr || !network.Contains(gateway) || gateway == network.Addr() || gateway == broadcast(network) {
		return Setting{}, nil, badRequest("gateway")
	}
	if len(req.DNS) < 1 || len(req.DNS) > 3 {
		return Setting{}, nil, badRequest("dns")
	}
	s := &static{addr: addr, prefix: network, gateway: gateway}
	seen := map[netip.Addr]bool{}
	for _, d := range req.DNS {
		server, ok := unicast4(d)
		if !ok || seen[server] {
			return Setting{}, nil, badRequest("dns")
		}
		seen[server] = true
		s.dns = append(s.dns, server)
	}
	return s.setting(), s, nil
}

// unicast4 parses an IPv4 address a card can have or reach: not 0.0.0.0, loopback, link-local,
// multicast or 255.255.255.255, and not an IPv4 address written as IPv6.
func unicast4(text string) (netip.Addr, bool) {
	a, err := netip.ParseAddr(strings.TrimSpace(text))
	if err != nil || !a.Is4() || a.Zone() != "" {
		return netip.Addr{}, false
	}
	if a.IsUnspecified() || a.IsLoopback() || a.IsLinkLocalUnicast() || a.IsMulticast() || a == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return netip.Addr{}, false
	}
	return a, true
}

// parsePrefix takes a length (24, or "24") or a dotted mask ("255.255.255.0"), from 8 to 30.
func parsePrefix(raw json.RawMessage) (int, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		var n int
		if err := json.Unmarshal(raw, &n); err != nil {
			return 0, false
		}
		text = strconv.Itoa(n)
	}
	text = strings.TrimSpace(text)
	bits := -1
	if strings.Contains(text, ".") {
		mask, err := netip.ParseAddr(text)
		if err != nil || !mask.Is4() {
			return 0, false
		}
		b := mask.As4()
		v := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
		ones := 0
		for v&0x80000000 != 0 {
			ones++
			v <<= 1
		}
		if v != 0 { // a one after a zero: not contiguous
			return 0, false
		}
		bits = ones
	} else if n, err := strconv.Atoi(text); err == nil {
		bits = n
	}
	if bits < 8 || bits > 30 {
		return 0, false
	}
	return bits, true
}

func broadcast(p netip.Prefix) netip.Addr {
	b := p.Masked().Addr().As4()
	v := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	v |= 1<<(32-p.Bits()) - 1
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
}

// tailscaleRange is the range Tailscale gives its addresses from.
var tailscaleRange = netip.MustParsePrefix("100.64.0.0/10")

// overlap returns the first other network the new one overlaps, as "name network", or "".
func overlap(network netip.Prefix, others map[string][]netip.Prefix) string {
	if network.Overlaps(tailscaleRange) {
		return "Tailscale " + tailscaleRange.String()
	}
	names := make([]string, 0, len(others))
	for name := range others {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		for _, p := range others[name] {
			if network.Overlaps(p.Masked()) {
				return name + " " + p.Masked().String()
			}
		}
	}
	return ""
}

// AtEOF says whether the decoder has nothing left but white space after the value it decoded.
func AtEOF(dec *json.Decoder) bool {
	var rest json.RawMessage
	return dec.Decode(&rest) == io.EOF
}
