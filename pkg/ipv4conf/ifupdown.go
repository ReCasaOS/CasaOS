package ipv4conf

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Debian's ifupdown. The setting of a card is a stanza of /etc/network/interfaces, or of a file it sources, and
// belongs to the person: the stanza is changed in place, as a second one would add to it, not replace it.
//
// ifdown reads the file as it is now to know what to take down, so the card goes down before its file changes.
// ifup is started in a scope of its own: the DHCP client it leaves behind would otherwise die with the core. That
// ifup succeeds says nothing: dhcpcd and dhclient can both be done without an IPv4 address.

const (
	interfacesFile = "/etc/network/interfaces"
	resolvConf     = "/etc/resolv.conf"
	ifstateFile    = "/run/network/ifstate"

	// how long a card has to get its address, from the start of ifup
	ifupTime = 45 * time.Second
	// ifup waits up to a minute for a DHCP server that does not answer, and ifdown for the ifup of the boot
	ifdownTime = 120 * time.Second
)

// ifupCard is what the writer needs of a card ifupdown holds.
type ifupCard struct {
	file       string
	text       string // of the file, when the stanza was read
	stanza     stanza
	client     string // the DHCP client ifupdown starts, or ""
	resolvconf bool   // the resolvconf package reads dns-nameservers; otherwise /etc/resolv.conf is a plain file
}

type option struct{ key, value string }

// stanza is an "iface" stanza: the lines [start, end) of its file, end being after its last option.
type stanza struct {
	file, name, family, method string
	start, end                 int
	options                    []option
	odd                        bool // an inherits, or a line continued on the next
}

func (s stanza) get(key string) (value string, n int) {
	for _, o := range s.options {
		if o.key == key {
			value = o.value
			n++
		}
	}
	return value, n
}

// interfaces is /etc/network/interfaces with the files it sources.
type interfaces struct {
	stanzas []stanza
	atBoot  map[string]bool // cards of an auto or allow-hotplug line
	odd     bool            // mapping, rename, a pattern, or a source line this parser does not expand
}

// parseInterfaces reads the files as ifupdown does (its config.c). read gives a file's text; expand gives the files
// of a source line (directory: the entries source-directory takes), and false when it cannot tell.
func parseInterfaces(read func(string) (string, bool), expand func(pattern string, directory bool) ([]string, bool), file string) *interfaces {
	t := &interfaces{atBoot: map[string]bool{}}
	t.parse(read, expand, file, map[string]bool{})
	return t
}

func (t *interfaces) parse(read func(string) (string, bool), expand func(string, bool) ([]string, bool), file string, seen map[string]bool) {
	if seen[file] {
		return
	}
	seen[file] = true
	text, ok := read(file)
	if !ok || len(seen) > 100 {
		t.odd = true
		return
	}
	lines := strings.Split(text, "\n")
	current := -1 // the stanza the options go to
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" || line[0] == '#' {
			continue
		}
		start := i
		// the backslash must be the last character of the line
		for strings.HasSuffix(strings.TrimSuffix(lines[i], "\r"), "\\") && i+1 < len(lines) {
			i++
			line = strings.TrimSuffix(line, "\\") + " " + strings.TrimSpace(lines[i])
		}
		w := strings.Fields(line)
		rest := strings.TrimSpace(strings.TrimPrefix(line, w[0]))
		switch {
		case w[0] == "iface":
			s := stanza{file: file, start: start, end: i + 1, odd: i > start || len(w) != 4}
			for n, field := range []*string{&s.name, &s.family, &s.method} {
				if len(w) > n+1 {
					*field = w[n+1]
				}
			}
			t.stanzas = append(t.stanzas, s)
			current = len(t.stanzas) - 1
		case w[0] == "auto" || strings.HasPrefix(w[0], "allow-"):
			if len(w) == 1 && current >= 0 {
				t.odd = true // it names the stanza it is in
				continue
			}
			for _, name := range w[1:] {
				t.odd = t.odd || strings.ContainsAny(name, "/*?[=")
				if w[0] == "auto" || w[0] == "allow-auto" || w[0] == "allow-hotplug" {
					t.atBoot[name] = true
				}
			}
			current = -1
		case w[0] == "source" || strings.HasPrefix(w[0], "source-dir"):
			current = -1
			if !path.IsAbs(rest) {
				rest = path.Join(path.Dir(file), rest)
			}
			var files []string
			ok := false
			if expand != nil && !strings.ContainsAny(rest, " \t$~`\"'\\{}[]") {
				files, ok = expand(rest, w[0] != "source")
			}
			t.odd = t.odd || !ok
			for _, f := range files {
				t.parse(read, expand, f, seen)
			}
		case w[0] == "mapping" || w[0] == "rename":
			t.odd = true
			current = -1
		case w[0] == "no-auto-down" || w[0] == "no-scripts":
			if len(w) > 1 {
				current = -1
			}
		case current >= 0:
			s := &t.stanzas[current]
			s.options = append(s.options, option{w[0], rest})
			s.end = i + 1
			s.odd = s.odd || i > start
		default:
			// an option outside a stanza: ifupdown stops reading there, or it is a mapping's
			t.odd = true
		}
	}
}

func (t *interfaces) inet(name string) []stanza {
	var out []stanza
	for _, s := range t.stanzas {
		if s.name == name && s.family == "inet" {
			out = append(out, s)
		}
	}
	return out
}

// usedElsewhere says whether another card's stanza stands on this card: a bridge, a bond, a VLAN or an alias of it.
func (t *interfaces) usedElsewhere(name string) bool {
	uses := func(word string) bool {
		return word == name || strings.HasPrefix(word, name+".") || strings.HasPrefix(word, name+":")
	}
	for _, s := range t.stanzas {
		if s.name == name {
			continue
		}
		if uses(s.name) {
			return true
		}
		for _, o := range s.options {
			for _, word := range strings.Fields(o.value) {
				if uses(word) {
					return true
				}
			}
		}
	}
	return false
}

func (s *system) interfaces() *interfaces {
	return parseInterfaces(func(p string) (string, bool) {
		b, err := os.ReadFile(s.path(p))
		return string(b), err == nil
	}, func(pattern string, directory bool) ([]string, bool) {
		found, err := filepath.Glob(s.path(pattern))
		if err != nil {
			return nil, false
		}
		sort.Strings(found)
		var out []string
		for _, full := range found {
			p := path.Join(path.Dir(pattern), filepath.Base(full))
			if strings.Contains(path.Dir(pattern), "*") || strings.Contains(path.Dir(pattern), "?") {
				return nil, false // a pattern in a folder's name
			}
			if strings.HasPrefix(path.Base(p), ".") && !strings.HasPrefix(path.Base(pattern), ".") {
				continue // the shell's * leaves hidden files out
			}
			if !directory {
				out = append(out, p)
				continue
			}
			entries, err := os.ReadDir(full)
			if err != nil {
				continue
			}
			for _, e := range entries {
				if strings.Trim(e.Name(), "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-") == "" {
					out = append(out, p+"/"+e.Name())
				}
			}
		}
		return out, true
	}, interfacesFile)
}

// ifstate gives the logical name a card is up under, when ifupdown brought it up.
func (s *system) ifstate(name string) (string, bool) {
	for _, line := range strings.Split(s.read(ifstateFile), "\n") {
		if logical, ok := strings.CutPrefix(strings.TrimSpace(line), name+"="); ok {
			return logical, true
		}
	}
	return "", false
}

// ifupdownVariant says whether ifupdown2 or ifupdown-ng is there in place of ifupdown: they keep their state elsewhere.
func (s *system) ifupdownVariant() bool {
	return !s.exists(ifstateFile) && (s.exists("/usr/share/ifupdown2") || s.exists("/usr/libexec/ifupdown-ng"))
}

// ifupdownClaims says whether ifupdown holds a card. A card another manager holds counts as ifupdown's too when
// ifupdown is told to bring it up at the next start: the two would fight over it.
func (s *system) ifupdownClaims(name string, held bool) bool {
	if _, up := s.ifstate(name); up && (!held || len(s.interfaces().inet(name)) > 0) {
		return true
	}
	if held {
		return (s.exists("/usr/sbin/ifup") || s.exists("/sbin/ifup")) && s.interfaces().atBoot[name]
	}
	return s.ifupdownVariant() && len(s.interfaces().inet(name)) > 0
}

// dhcpClient is the client ifupdown starts: the first of its own list that is installed.
func (s *system) dhcpClient() string {
	for _, c := range []string{"dhclient", "udhcpc", "dhcpcd"} {
		for _, dir := range []string{"/usr/sbin/", "/sbin/", "/usr/bin/", "/bin/"} {
			if s.exists(dir + c) {
				return c
			}
		}
	}
	return ""
}

// options of a stanza the change replaces, and those it leaves as they are; any other keeps the card from a change
var (
	replacedOptions = map[string]bool{"address": true, "netmask": true, "broadcast": true, "network": true, "gateway": true, "dns-nameservers": true}
	keptOptions     = map[string]bool{"mtu": true, "hwaddress": true, "metric": true, "hostname": true, "leasetime": true, "vendor": true, "client": true, "dns-search": true, "dns-domain": true}
)

func isCommand(key string) bool {
	switch key {
	case "up", "down", "pre-up", "post-up", "pre-down", "post-down":
		return true
	}
	return false
}

// ipv4 is the fixed setting of a stanza; false when its address or its mask cannot be read.
func (s stanza) ipv4() (p netip.Prefix, gateway string, ok bool) {
	address, n := s.get("address")
	if n != 1 {
		return p, "", false
	}
	gateway, n = s.get("gateway")
	if n > 1 {
		return p, "", false
	}
	mask, n := s.get("netmask")
	if !strings.Contains(address, "/") {
		bits, okMask := parsePrefix([]byte(`"` + mask + `"`))
		if n != 1 || !okMask {
			return p, "", false
		}
		address = fmt.Sprintf("%s/%d", address, bits)
	}
	p, err := netip.ParsePrefix(address)
	return p, gateway, err == nil && p.Addr().Is4()
}

func (s *system) manageIfupdown(ctx context.Context, it *Iface) {
	it.Manager = ManagerIfupdown
	it.DNS = s.nameservers()
	if s.ifupdownVariant() {
		it.Reason = ReasonIfupdownVariant
		return
	}
	tree := s.interfaces()
	it.Reason = ReasonInterfacesComplex
	mine := tree.inet(it.Name)
	for _, st := range mine {
		// Debian's cloud images declare the card twice: cloud-init's file, and one made for it under /run
		if b, _ := os.ReadFile(s.path(st.file)); strings.Contains(string(b), "cloud-init") || strings.HasPrefix(path.Base(st.file), "50-cloud-init") {
			it.CloudInit, it.Reason = true, ReasonInterfacesCloudInit
			return
		}
	}
	logical, _ := s.ifstate(it.Name)
	if len(mine) != 1 || logical != it.Name {
		return
	}
	st := mine[0]
	client := s.dhcpClient()
	switch st.method {
	case "dhcp":
		it.Method = MethodDHCP
	case "static":
		it.Method = MethodStatic
	default:
		return
	}
	it.CanDHCP = it.Method == MethodDHCP || client != ""

	if info, err := os.Lstat(s.path(st.file)); err != nil || !info.Mode().IsRegular() || !strings.HasPrefix(st.file, "/etc/network/") {
		return
	}
	if tree.odd || st.odd || !tree.atBoot[it.Name] || tree.usedElsewhere(it.Name) {
		return
	}
	for _, o := range st.options {
		if !replacedOptions[o.key] && !keptOptions[o.key] {
			return
		}
	}
	for _, other := range tree.stanzas {
		if other.name != it.Name {
			continue
		}
		for _, o := range other.options {
			if isCommand(o.key) {
				return
			}
		}
	}
	want := Setting{Method: MethodDHCP}
	if it.Method == MethodStatic {
		p, gateway, ok := st.ipv4()
		if !ok {
			return
		}
		if reason := representable(true, []string{p.String()}, gateway, false); reason != "" {
			it.Reason = reason
			return
		}
		want = Setting{Method: MethodStatic, Address: p.Addr().String(), Prefix: p.Bits(), Gateway: gateway}
		if it.Address == "" {
			it.Address, it.Prefix = want.Address, want.Prefix // no cable: the setting is what the file says
		}
		it.Gateway = gateway
		if it.Address != want.Address || it.Prefix != want.Prefix {
			return // the file was changed since the card came up
		}
	}
	text, err := os.ReadFile(s.path(st.file))
	if err != nil {
		return
	}
	// ifupdown's own reading of the files is the authority on ours
	if got, err := s.ifquery(ctx, it.Name); err != nil || !got.is(want) {
		return
	}

	card := &ifupCard{file: st.file, text: string(text), stanza: st, client: client}
	info, err := os.Lstat(s.path(resolvConf))
	switch {
	case s.active(ctx, "systemd-resolved") || err != nil:
		it.Reason = ReasonDNSTool
		return
	case info.Mode()&os.ModeSymlink != 0:
		to, _ := os.Readlink(s.path(resolvConf))
		if !strings.HasSuffix(filepath.ToSlash(to), "/run/resolvconf/resolv.conf") {
			it.Reason = ReasonDNSTool
			return
		}
		card.resolvconf = true
	case s.exists("/etc/resolvconf.conf"): // openresolv writes the file
		it.Reason = ReasonDNSTool
		return
	}
	it.ifup, it.Editable, it.Reason = card, true, ""
}

// nameservers is the IPv4 servers of /etc/resolv.conf.
func (s *system) nameservers() []string {
	out := []string{}
	for _, line := range strings.Split(s.read(resolvConf), "\n") {
		if w := strings.Fields(line); len(w) > 1 && w[0] == "nameserver" {
			if a, err := netip.ParseAddr(w[1]); err == nil && a.Is4() && !a.IsLoopback() {
				out = append(out, a.String())
			}
		}
	}
	return out
}

// queried is the IPv4 part of what ifquery says of a card.
type queried struct{ addresses, masks, gateways, dns []string }

func (s *system) ifquery(ctx context.Context, args ...string) (queried, error) {
	var q queried
	out, err := s.run(ctx, "ifquery", args...)
	if err != nil {
		return q, err
	}
	for _, line := range strings.Split(out, "\n") {
		key, value, _ := strings.Cut(strings.TrimSpace(line), ": ")
		if key == "dns-nameservers" {
			q.dns = append(q.dns, strings.Fields(value)...)
			continue
		}
		host, bits, _ := strings.Cut(value, "/")
		a, err := netip.ParseAddr(host)
		if err != nil || !a.Is4() {
			continue // the inet6 stanza of the card
		}
		switch key {
		case "address":
			q.addresses = append(q.addresses, host)
			if bits != "" {
				q.masks = append(q.masks, bits)
			}
		case "netmask":
			q.masks = append(q.masks, value)
		case "gateway":
			q.gateways = append(q.gateways, host)
		}
	}
	return q, nil
}

// is says whether ifquery read this setting: one address, with its mask and gateway, or none for DHCP.
func (q queried) is(s Setting) bool {
	if s.Method != MethodStatic {
		return len(q.addresses) == 0
	}
	if !equalStrings(q.addresses, []string{s.Address}) || len(q.masks) == 0 || len(q.gateways) > 1 || strings.Join(q.gateways, "") != s.Gateway {
		return false
	}
	for _, mask := range q.masks {
		if bits, ok := parsePrefix([]byte(`"` + mask + `"`)); !ok || bits != s.Prefix {
			return false
		}
	}
	return true
}

// editStanza writes the setting in the stanza of a file's text (st nil: DHCP). Every line outside the stanza, and in
// it every comment and every option the change does not replace, stays as it is.
func editStanza(text string, s stanza, st *static, dns bool) string {
	lines := strings.Split(text, "\n")
	head := lines[s.start]
	cr := ""
	if strings.Contains(text, "\r\n") {
		cr = "\r"
	}
	lead := head[:len(head)-len(strings.TrimLeft(head, " \t"))]
	indent := lead + "    "
	for _, l := range lines[s.start+1 : s.end] {
		if t := strings.TrimLeft(l, " \t"); strings.TrimSpace(t) != "" && t[0] != '#' {
			indent = l[:len(l)-len(t)]
			break
		}
	}
	out := append([]string{}, lines[:s.start]...)
	if st == nil {
		out = append(out, lead+"iface "+s.name+" inet dhcp"+cr)
	} else {
		v := st.setting()
		add := []string{lead + "iface " + s.name + " inet static", fmt.Sprintf("%saddress %s/%d", indent, v.Address, v.Prefix), indent + "gateway " + v.Gateway}
		if dns {
			add = append(add, indent+"dns-nameservers "+strings.Join(v.DNS, " "))
		}
		for _, l := range add {
			out = append(out, l+cr)
		}
	}
	for _, l := range lines[s.start+1 : s.end] {
		if w := strings.Fields(l); len(w) > 0 && replacedOptions[w[0]] {
			continue
		}
		out = append(out, l)
	}
	if s.end == len(lines) { // the file ends with the stanza, without a line end
		out[len(out)-1] = strings.TrimSuffix(out[len(out)-1], "\r")
	}
	return strings.Join(append(out, lines[s.end:]...), "\n")
}

// resolvText puts the servers in the place of those a resolv.conf has, and keeps its other lines.
func resolvText(text string, servers []string) string {
	var out []string
	at := -1
	for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		if w := strings.Fields(line); len(w) > 0 && w[0] == "nameserver" {
			if at < 0 {
				at = len(out)
			}
			continue
		}
		if line != "" || text != "" {
			out = append(out, line)
		}
	}
	if at < 0 {
		at = len(out)
	}
	var add []string
	for _, s := range servers {
		add = append(add, "nameserver "+s)
	}
	out = append(out[:at], append(add, out[at:]...)...)
	return strings.Join(out, "\n") + "\n"
}

// writeIfupdown makes the new texts in the journal's folder. The files themselves change once the card is down.
func (m *Manager) writeIfupdown(ctx context.Context, card *Iface, j *journal, st *static) error {
	stage := func(i int, text string) error {
		name := j.Copies[i].Backup + ".new"
		if err := writeAtomic(filepath.Join(m.file(j.ID), name), []byte(text), 0o600); err != nil {
			return err
		}
		j.Copies[i].New = name
		return nil
	}
	old, err := os.ReadFile(filepath.Join(m.file(j.ID), j.Copies[0].Backup))
	if err != nil {
		return err
	}
	if string(old) != card.ifup.text {
		return fmt.Errorf("%s changed meanwhile", card.ifup.file)
	}
	if err := stage(0, editStanza(string(old), card.ifup.stanza, st, card.ifup.resolvconf)); err != nil {
		return err
	}
	got, err := m.sys.ifquery(ctx, "--interfaces="+filepath.Join(m.file(j.ID), j.Copies[0].New), card.Name)
	if err != nil {
		return err
	}
	want := Setting{Method: MethodDHCP}
	if st != nil {
		want = st.setting()
	}
	if !got.is(want) || (card.ifup.resolvconf && st != nil && !equalStrings(got.dns, want.DNS)) {
		return &Refusal{Status: http.StatusConflict, Code: "merge_mismatch"}
	}
	if st != nil && !card.ifup.resolvconf {
		old, err := os.ReadFile(filepath.Join(m.file(j.ID), j.Copies[1].Backup))
		if err != nil {
			return err
		}
		if err := stage(1, resolvText(string(old), want.DNS)); err != nil {
			return err
		}
	}
	if err := m.canReplace(j); err != nil {
		return err
	}
	return m.writeJournal(pendingFile, j)
}

// applyIfupdown takes the card down, changes its files and brings it up. It holds the journal's lock all along: a
// revert asked for meanwhile waits, rather than putting the files back under a running ifup.
func (m *Manager) applyIfupdown(ctx context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	unlock, err := m.lock()
	if err != nil {
		return err
	}
	defer unlock()
	j, err := m.readJournal(pendingFile)
	if err != nil || j.ID != id {
		return nil // reverted meanwhile
	}
	for _, c := range j.Copies {
		old, err := os.ReadFile(filepath.Join(m.file(j.ID), c.Backup))
		if err != nil {
			return err
		}
		if now, err := os.ReadFile(m.sys.path(c.Path)); c.New != "" && (err != nil || string(now) != string(old)) {
			return fmt.Errorf("%s changed meanwhile", c.Path)
		}
	}
	j.Touched = true
	if err := m.writeJournal(pendingFile, j); err != nil {
		return err
	}
	if err := m.ifdown(ctx, j.Iface); err != nil {
		return err
	}
	m.resetIPv6(j)
	for _, c := range j.Copies {
		if c.New == "" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(m.file(j.ID), c.New))
		if err != nil {
			return err
		}
		if err := writeAtomic(m.sys.path(c.Path), b, c.Mode); err != nil {
			return err
		}
	}
	start := m.clock()
	if err := m.ifup(ctx, j.Iface, ifupTime); err != nil {
		return err
	}
	if !m.hasAddress(ctx, j.Iface, j.New, start) {
		return errors.New("the card got no IPv4 address")
	}
	// under the same lock: the backup timer that waits for it finds the new deadline
	j.Applied, j.Deadline = true, m.clock().Add(TrialSeconds*time.Second)
	return m.writeJournal(pendingFile, j)
}

// restoreIfupdown brings the old setting back, from wherever the change stopped. Once the card is down it always
// brings it up again, whatever fails in between: a card left down is a box nobody reaches.
func (m *Manager) restoreIfupdown(ctx context.Context, j *journal) error {
	if !j.Touched {
		return nil // the card and its files are as they were
	}
	_, up := m.sys.ifstate(j.Iface)
	if err := m.canReplace(j); err != nil && up {
		return err // the card is up: the box stays where it can be reached
	}
	m.settle(ctx, j.Iface)
	var force []string
	if _, up = m.sys.ifstate(j.Iface); !up || m.ifdown(ctx, j.Iface) != nil {
		// ifup failed or never ran: ifdown has nothing to go by. None of these may be possible, the card gone included
		switch j.Client {
		case "dhclient":
			_, _ = m.sys.run(ctx, "dhclient", "-4", "-x", "-pf", "/run/dhclient."+j.Iface+".pid", j.Iface)
		case "dhcpcd":
			_, _ = m.sys.run(ctx, "dhcpcd", "-k", j.Iface)
		}
		_, _ = m.sys.run(ctx, "ip", "-4", "addr", "flush", "dev", j.Iface)
		_, _ = m.sys.run(ctx, "ip", "link", "set", "dev", j.Iface, "down")
		force = []string{"--force"}
	}
	m.resetIPv6(j)
	m.saveEdited(j)
	_, filesErr := m.restoreFiles(j)
	start := m.clock()
	err := m.ifup(ctx, j.Iface, ifdownTime, force...)
	// the card tells whether the setting is back, not ifup: a script of /etc/network/if-up.d that fails when it runs
	// again would keep the trial open for ever
	if err == nil || m.hasAddress(ctx, j.Iface, j.Old, start) {
		err = nil
		if j.Old.Method != MethodStatic {
			// the client is back; a router that does not answer gives no address, and that is no failure
			m.hasAddress(ctx, j.Iface, j.Old, start)
		} else if !m.hasAddress(ctx, j.Iface, j.Old, start) {
			err = fmt.Errorf("%s does not have %s back", j.Iface, j.Old.Address)
		} else if via, ok := m.sys.defaultRoute()[j.Iface]; j.Old.Gateway != "" && (!ok || via.gateway.String() != j.Old.Gateway) {
			err = fmt.Errorf("%s does not have its gateway %s back", j.Iface, j.Old.Gateway)
		}
	}
	return errors.Join(filesErr, err)
}

// canReplace writes each file of the trial again as it is: one that cannot be replaced (an immutable resolv.conf, a
// full disk) is found while the card is up.
func (m *Manager) canReplace(j *journal) error {
	for _, c := range j.Copies {
		b, err := os.ReadFile(m.sys.path(c.Path))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err == nil {
			err = writeAtomic(m.sys.path(c.Path), b, c.Mode)
		}
		if err != nil {
			return fmt.Errorf("%s cannot be replaced: %w", c.Path, err)
		}
	}
	return nil
}

// saveEdited keeps what a person wrote in the card's file during the trial, which the old text is about to replace.
func (m *Manager) saveEdited(j *journal) {
	c := j.Copies[0]
	now, err := os.ReadFile(m.sys.path(c.Path))
	if err != nil {
		return
	}
	for _, name := range []string{c.Backup, c.New} {
		if b, err := os.ReadFile(filepath.Join(m.file(j.ID), name)); err == nil && string(b) == string(now) {
			return
		}
	}
	to := m.file("edited-" + path.Base(c.Path))
	if writeAtomic(to, now, 0o600) == nil {
		j.Note = "what " + c.Path + " had when the old setting came back is kept in " + to
		_ = m.writeJournal(revertingFile, j) // for the next try, if this one fails
	}
}

func (m *Manager) ifdown(ctx context.Context, iface string) error {
	ctx, cancel := context.WithTimeout(ctx, ifdownTime)
	defer cancel()
	_, err := m.sys.run(ctx, "ifdown", iface)
	return err
}

func (m *Manager) ifup(ctx context.Context, iface string, limit time.Duration, options ...string) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	args := append([]string{"--scope", "--quiet", "ifup"}, options...)
	_, err := m.sys.run(ctx, "systemd-run", append(args, iface)...)
	if err != nil && len(err.Error()) > 400 { // a DHCP client says a lot
		err = errors.New("ifup " + iface + ": …" + strings.ToValidUTF8(err.Error()[len(err.Error())-400:], ""))
	}
	return err
}

// hasAddress waits for the card to have the setting's address, any but a link-local one for DHCP, until ifupTime
// after ifup started.
func (m *Manager) hasAddress(ctx context.Context, iface string, s Setting, start time.Time) bool {
	for end := start.Add(ifupTime); ; {
		for _, p := range m.sys.addrs(iface) {
			if s.Method == MethodStatic && p.Addr().String() == s.Address || s.Method != MethodStatic && !p.Addr().IsLinkLocalUnicast() {
				return true
			}
		}
		if !m.clock().Before(end) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-m.wait(500 * time.Millisecond):
		}
	}
}

// settle waits for the boot to be done with the card.
func (m *Manager) settle(ctx context.Context, iface string) {
	for end := m.clock().Add(6 * time.Minute); m.clock().Before(end); {
		busy := false
		for _, unit := range []string{"networking.service", "ifup@" + iface + ".service"} {
			out, _ := m.sys.run(ctx, "systemctl", "show", "-p", "ActiveState", "--value", unit)
			busy = busy || strings.TrimSpace(out) == "activating"
		}
		if !busy {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-m.wait(2 * time.Second):
		}
	}
}

// resetIPv6 gives the card the kernel's IPv6 settings of a new card. dhcpcd turns them off to do that work itself, and
// leaves them off when it stops: the card would have no IPv6 until the next restart. Done while the card is down.
func (m *Manager) resetIPv6(j *journal) {
	if j.Client != "dhcpcd" || (j.Old.Method == MethodStatic && j.New.Method == MethodStatic) {
		return
	}
	for _, key := range []string{"addr_gen_mode", "accept_ra", "autoconf"} {
		value := m.sys.read("/proc/sys/net/ipv6/conf/default/" + key)
		file := "/proc/sys/net/ipv6/conf/" + j.Iface + "/" + key
		if value != "" && m.sys.exists(file) {
			_ = os.WriteFile(m.sys.path(file), []byte(value), 0o644)
		}
	}
}
