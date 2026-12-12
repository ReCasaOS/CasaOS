package share

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ReCasaOS/CasaOS/pkg/utils/file"
)

// The owner's domains (CasaOS#294): a name the owner holds, pointed at an app of this box and served by the
// Gateway over HTTPS, with a certificate from Let's Encrypt by HTTP-01, by DNS-01 through the owner's Cloudflare
// zone, or one the owner imports. Domains keeps
// the list, gets and renews the certificates, and pushes the list to the Gateway, which serves it. Once there is
// a domain, the Gateway answers the dashboard on local addresses only, unless the owner keeps it open.

const (
	CertLetsEncrypt = "letsencrypt"
	CertImported    = "imported"
	// CertWildcard is what the Gateway is told for a domain served by the certificate of *.<its parent>: a domain
	// on Let's Encrypt with a Wildcard. Not a value of domains.json.
	CertWildcard = "wildcard"

	// ChallengeDNS has Let's Encrypt check a domain by a TXT record in its Cloudflare zone (DNS-01): the name may
	// point to a local address, and ports 80 and 443 stay closed. "" is HTTP-01, on port 80.
	ChallengeDNS = "dns"

	DomainsFile = "domains.json"
	// DNSFile holds the Cloudflare token: root's alone, and left out of the box's backups (AppManagement), so a
	// restore asks for it again.
	DNSFile = "dns.json"

	maxDomains  = 100
	domainsTick = 15 * time.Minute
	// an empty list of apps that lasts this long is the last app removed, not AppManagement loading at boot
	appsGoneAfter = 5 * time.Minute
	retryFloor    = 15 * time.Minute // Let's Encrypt takes 5 failed validations of a name an hour: never sooner than this
	checkTimeout  = 10 * time.Second
	zonesTimeout  = 30 * time.Second // every page of a token's zones; under the UI's 60 s
)

var (
	ErrBadDomain        = errors.New("this is not a domain name: type it as app.example.com")
	ErrDomainExists     = errors.New("this domain is already set")
	ErrNoDomain         = errors.New("no such domain")
	ErrDomainShared     = errors.New("this name belongs to public sharing: choose a name of your own")
	ErrDomainDashboard  = errors.New("you are opening the dashboard by this name, and the domain would take it over: open the dashboard by its address first")
	ErrTooManyDomains   = fmt.Errorf("no more than %d domains", maxDomains)
	ErrPortNotPublished = errors.New("the app does not publish this port")
	ErrNotLocal         = errors.New("you are connected from outside your network: closing the dashboard to the internet would cut you off. Connect from your network or through a VPN first")
	ErrGatewayNoDomains = errors.New("the gateway on this box does not support domains yet: update ReCasaOS")
	ErrBadChallenge     = errors.New("the check is http or dns")
	ErrNoDNSToken       = errors.New("no Cloudflare token is saved on this box: save one in Domains first")
	ErrDNSInUse         = errors.New("a domain is checked through Cloudflare: change its check to port 80, or remove it, first")

	ErrBadWildcard       = errors.New("one certificate for every name under it needs a parent name of your own, like home.example.com in app.home.example.com")
	ErrNoWildcard        = errors.New("no such wildcard certificate")
	ErrWildcardInUse     = errors.New("a domain is served by this wildcard certificate: remove that domain first")
	ErrGatewayNoWildcard = errors.New("the gateway on this box does not serve wildcard certificates yet: update ReCasaOS")
	ErrWildcardByDNS     = errors.New("a domain under a wildcard certificate is checked as that certificate, by DNS: remove the domain and add it again to check it by port 80")
	ErrDashboardNoApp    = errors.New("the dashboard's own name points to the dashboard, not to an app")
	ErrDashboardWildcard = errors.New("the dashboard's own name takes a certificate of its own, not a wildcard certificate")
	ErrDashboardHasName  = errors.New("the dashboard already has a name: remove it first")
	ErrNameWasDashboard  = errors.New("this name has served the dashboard: an app takes a name the dashboard never had")
	ErrNameWasApp        = errors.New("this name has served an app: the dashboard takes a name no app has had")
	ErrGatewayNoSwitches = errors.New("the gateway on this box does not support local-only domains or the dashboard's own name yet: update ReCasaOS")
)

// ErrGatewaySaid is a refusal of the Gateway, in its own words: a certificate that does not check, a plain port
// that speaks HTTPS. Its text never quotes a key.
type ErrGatewaySaid struct{ Message string }

func (e ErrGatewaySaid) Error() string { return e.Message }

// DomainsState is domains.json.
type DomainsState struct {
	DashboardPublic bool          `json:"dashboard_public"` // the owner keeps the dashboard open to the internet
	Domains         []DomainEntry `json:"domains"`
	// Wildcards are the parents whose certificate *.<parent> Let's Encrypt issues by DNS-01, once for every domain
	// one label under it; one stays when its last domain goes, until the owner removes it.
	Wildcards []string `json:"wildcards,omitempty"`

	// a name never moves between the dashboard and an app: the names that have served the dashboard (its own
	// name, or the name the owner opened it by to add a domain), and those that have served an app
	DashboardNames []string `json:"dashboard_names,omitempty"`
	AppNames       []string `json:"app_names,omitempty"`
}

// remember adds name to names once.
func remember(names *[]string, name string) {
	if !slices.Contains(*names, name) {
		*names = append(*names, name)
	}
}

type DomainEntry struct {
	Host      string `json:"host"`
	App       string `json:"app"`
	Port      string `json:"port,omitempty"`      // "" follows the app's web port
	Cert      string `json:"cert"`                // CertLetsEncrypt or CertImported
	Target    string `json:"target"`              // where the app was last found; "" when it is gone
	Challenge string `json:"challenge,omitempty"` // "" HTTP-01, or ChallengeDNS; the Gateway is not told
	Wildcard  string `json:"wildcard,omitempty"`  // a parent in Wildcards: on Let's Encrypt, served by *.<Wildcard>

	LocalOnly bool `json:"local_only,omitempty"` // the Gateway answers local and VPN callers only
	Dashboard bool `json:"dashboard,omitempty"`  // the dashboard's own name: no app, under the dashboard's lock
}

// DomainSwitches are what Add takes beyond an app. A nil LocalOnly is the default: on for a domain checked by DNS,
// whose name may point to a local address, off for one checked on port 80, and off for the dashboard's own name
// added from outside.
type DomainSwitches struct {
	LocalOnly *bool
	Dashboard bool // the dashboard's own name: no app and no port; one at most
}

// DomainsView is what the API answers.
type DomainsView struct {
	DashboardPublic bool         `json:"dashboard_public"`
	Locked          bool         `json:"locked"`       // the dashboard answers local addresses only
	CallerLocal     bool         `json:"caller_local"` // the one asking is on the local network or a VPN, as the Gateway says
	TOSURL          string       `json:"tos_url"`
	Domains         []DomainView `json:"domains"`
	DNS             DNSView      `json:"dns"`
	Wildcards       []DomainView `json:"wildcards"`      // host *.<parent>; no app
	DashboardHost   string       `json:"dashboard_host"` // the dashboard's own name, "" when it has none
}

// DNSView is what the box holds to make TXT records: never the token itself.
type DNSView struct {
	Cloudflare CloudflareView `json:"cloudflare"`
}

type CloudflareView struct {
	Set   bool     `json:"set"`
	Zones []string `json:"zones"` // as the token saw them when it was saved
}

type DomainView struct {
	Host      string     `json:"host"`
	App       string     `json:"app"`
	Port      string     `json:"port"`
	Cert      string     `json:"cert"`
	Challenge string     `json:"challenge"` // http or dns
	State     string     `json:"state"`     // pending, valid, expired or none
	NotAfter  *time.Time `json:"not_after"`
	Issuer    string     `json:"issuer"`
	Error     string     `json:"error"`
	NextTry   *time.Time `json:"next_try"` // no request to Let's Encrypt before
	Wildcard  string     `json:"wildcard"` // the parent of its wildcard: *.<parent> serves it, or will back from an import; "" none
	LocalOnly bool       `json:"local_only"`
	Dashboard bool       `json:"dashboard"`
}

// Domains is the owner's domains; DefaultDomains is the box's.
type Domains struct {
	Root    string
	Gateway Gateway
	Apps    Apps
	Share   *Service // whose names are not the owner's to take; nil: none
	Now     func() time.Time
	Log     func(msg string, err error)

	// What is checked before Let's Encrypt is asked; nil is the real one. Tests replace them.
	LookupIP func(ctx context.Context, host string) ([]net.IP, error)
	PublicIP func(ctx context.Context) string                                    // this box's public IPv4, "" when unknown
	OwnAddrs func() []net.IP                                                     // the addresses of this box's interfaces
	Fetch    func(ctx context.Context, url string, ips []net.IP) (string, error) // url from one of ips only

	newClient func(key crypto.Signer) acmeAPI                                  // nil: Let's Encrypt; tests: a fake CA
	lookupTXT func(ctx context.Context, server, name string) ([]string, error) // nil: asks the zone's servers; tests: a fake

	certMu sync.Mutex // an import, or a sweep: the sweep never sees an import's file before its domain says so
	opMu   sync.Mutex // one change at a time, across its calls to the Gateway and its save

	mu         sync.Mutex // work, emptySince
	work       map[string]*domainWork
	emptySince time.Time // since when AppManagement lists no app at all; zero: it lists some
	wake       chan struct{}
}

// domainWork is where a domain's certificate stands in this run; the loop's, read by View under mu.
type domainWork struct {
	acme     *ACME
	checking bool
	checkErr string    // why Let's Encrypt was not asked
	appErr   string    // the app is gone, or no longer publishes the port
	next     time.Time // no attempt before
	last     time.Time // the last attempt
	delay    time.Duration
	edits    int // checks changed by Edit: one changed during an attempt is not kept waiting by its backoff
}

var DefaultDomains = NewDomains("/", Default)

// NewDomains keeps the domains and their certificates under root, beside sh's sharing, through its Gateway and Apps.
func NewDomains(root string, sh *Service) *Domains {
	return &Domains{Root: root, Gateway: sh.Gateway, Apps: sh.Apps, Share: sh, work: map[string]*domainWork{}, wake: make(chan struct{}, 1)}
}

func (d *Domains) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d *Domains) log(msg string, err error) {
	if d.Log != nil {
		d.Log(msg, err)
	}
}

func (d *Domains) path() string { return filepath.Join(d.Root, "var/lib/casaos/domains", DomainsFile) }

func (d *Domains) dnsPath() string { return filepath.Join(d.Root, "var/lib/casaos/domains", DNSFile) }

// certPath is the file of host's certificate and key from one source; the Gateway names it the same
// (common.DomainCertPath).
func (d *Domains) certPath(host string, imported bool) string {
	ext := ".acme.pem"
	if imported {
		ext = ".imported.pem"
	}
	if parent, ok := strings.CutPrefix(host, "*."); ok {
		host = wildcardPrefix + parent // common.WildcardCertPath: "_" is in no domain name
	}
	return filepath.Join(d.Root, "var/lib/casaos/tls/domains", filepath.Base(host)+ext) // a checked name: Base changes nothing
}

// wildcardPrefix starts the file name of the certificate of *.<parent>.
const wildcardPrefix = "_wildcard."

// maxWildcardParent is the longest parent whose certificate's file name fits in 255 bytes, most filesystems' limit.
const maxWildcardParent = 255 - len(wildcardPrefix) - len(".acme.pem")

// read is domains.json; none is no domain. A file that does not read is an error, and changes nothing anywhere.
func (d *Domains) read() (DomainsState, error) {
	var st DomainsState
	data, err := os.ReadFile(d.path())
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &st)
	}
	if err != nil {
		return DomainsState{}, fmt.Errorf("the domains could not be read: %w", err)
	}
	for _, e := range st.Domains { // a parent its domains name is kept, from a file edited by hand or partly restored
		if e.Wildcard != "" && !slices.Contains(st.Wildcards, e.Wildcard) {
			st.Wildcards = append(st.Wildcards, e.Wildcard)
		}
	}
	return st, nil
}

// change runs f on the domains, has the Gateway take the result, then saves it. Nothing is saved that the Gateway
// refused, and the Gateway keeps nothing that is not saved.
func (d *Domains) change(ctx context.Context, f func(*DomainsState) error) error {
	return d.commit(ctx, f, nil)
}

// commit is change, then done once the change is saved, still under the lock of the changes.
func (d *Domains) commit(ctx context.Context, f func(*DomainsState) error, done func()) error {
	d.opMu.Lock()
	defer d.opMu.Unlock()

	st, err := d.read()
	if err != nil {
		return err
	}
	was := DomainsState{DashboardPublic: st.DashboardPublic, Domains: slices.Clone(st.Domains)}
	if err := f(&st); err != nil {
		return err
	}
	if err := d.Gateway.SetDomains(ctx, gatewayDomains(st)); err != nil {
		if !errors.Is(err, ErrGatewayNoSwitches) {
			return err
		}
		// a Gateway that cannot keep the switches took the list, with no app behind a switched name. A change that
		// sets a switch anew is refused, and the Gateway gets the saved list back; any other goes on, the switches
		// already saved waiting for the Gateway's update
		if switchedAnew(was, st) {
			bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if berr := d.Gateway.SetDomains(bctx, gatewayDomains(was)); berr != nil && !errors.Is(berr, ErrGatewayNoSwitches) {
				d.log("domains: the Gateway keeps a list that is not saved until the next pass", berr)
			}
			return err
		}
	}
	if err := d.save(st); err != nil {
		// the Gateway gets the saved list back. Nothing wakes the loop, which would try the same change again at
		// once: a change of its own is tried again at the next tick, and each pass pushes the saved list anyway.
		bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if berr := d.Gateway.SetDomains(bctx, gatewayDomains(was)); berr != nil {
			d.log("domains: the Gateway keeps a list that is not saved until the next pass", berr)
		}
		return err
	}
	if done != nil {
		done()
	}
	d.Wake()
	return nil
}

func (d *Domains) save(st DomainsState) error {
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(d.path()), 0o700); err != nil {
		return err
	}
	return file.WriteFileAtomic(d.path(), data)
}

// push has the Gateway take the saved domains. Each pass pushes them: the Gateway keeps them over its restarts,
// but one whose own copy does not read keeps the dashboard closed, and serves no domain, until it is pushed.
func (d *Domains) push(ctx context.Context) error {
	d.opMu.Lock()
	defer d.opMu.Unlock()
	st, err := d.read()
	if err != nil {
		return err
	}
	err = d.Gateway.SetDomains(ctx, gatewayDomains(st))
	if errors.Is(err, ErrGatewayNoDomains) && len(st.Domains) == 0 {
		err = nil // an older Gateway, and nothing to serve
	}
	if errors.Is(err, ErrGatewayNoSwitches) {
		// it took them, serving no app by a switched name: the other domains still follow their apps and renew
		d.log("domains: switched domains wait for the Gateway's update", err)
		err = nil
	}
	return err
}

// switchedAnew is whether st turns on a switch was had off: a domain local-only, or the dashboard's own name, anew.
// Turning one off is not.
func switchedAnew(was, st DomainsState) bool {
	for _, e := range st.Domains {
		var before DomainEntry
		if i := slices.IndexFunc(was.Domains, func(w DomainEntry) bool { return w.Host == e.Host }); i >= 0 {
			before = was.Domains[i]
		}
		if (e.LocalOnly && !before.LocalOnly) || (e.Dashboard && !before.Dashboard) {
			return true
		}
	}
	return false
}

func gatewayDomains(st DomainsState) GatewayDomains {
	c := GatewayDomains{DashboardPublic: st.DashboardPublic, Domains: make([]GatewayDomain, 0, len(st.Domains))}
	for _, e := range st.Domains {
		g := GatewayDomain{Host: e.Host, Target: e.Target, Cert: e.Cert, LocalOnly: e.LocalOnly, Dashboard: e.Dashboard}
		if e.Cert == CertLetsEncrypt && e.Wildcard != "" {
			g.Cert, g.Wildcard = CertWildcard, e.Wildcard
		}
		if e.LocalOnly {
			g.Target, g.LocalTarget = "", e.Target
		}
		c.Domains = append(c.Domains, g)
	}
	return c
}

func index(st *DomainsState, host string) int {
	return slices.IndexFunc(st.Domains, func(e DomainEntry) bool { return e.Host == host })
}

var domainPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)

// domainName is s lowercased, without a trailing dot, when it is a name Let's Encrypt can issue for alone (not
// an address, not a wildcard).
func domainName(s string) (string, error) {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), ".")
	if len(h) > 253 || !domainPattern.MatchString(h) || net.ParseIP(h) != nil {
		return "", ErrBadDomain
	}
	return h, nil
}

// hostOf is the name in a Host header, without its port.
func hostOf(h string) string {
	if name, _, err := net.SplitHostPort(h); err == nil {
		h = name
	}
	return strings.TrimSuffix(strings.ToLower(h), ".")
}

// add points host at app: its web port when port is "", else one it publishes; checked by challenge ("" or
// "http": port 80, "dns": Cloudflare, whose token must see the name's zone). dashboardHost is the name the
// owner is using for the dashboard. The first domain closes the dashboard to the internet (Option A) only when
// the owner adds it from a local address: from outside, they would be cut off (a server rented in a data
// centre, reached by its public address alone), so it stays open, and the page says how to close it.
// sw makes it local-only or not, or the dashboard's own name, which takes a certificate of its own.
func (d *Domains) add(ctx context.Context, host, app, port, challenge string, wildcard, callerLocal bool, dashboardHost string, sw DomainSwitches) error {
	host, err := domainName(host)
	if err != nil {
		return err
	}
	if sw.Dashboard && (app != "" || port != "") {
		return ErrDashboardNoApp
	}
	if sw.Dashboard && wildcard {
		return ErrDashboardWildcard
	}
	check, parent := host, ""
	if wildcard {
		// *.parent covers one label: the parent is host minus its first, never what a caller says it is
		if _, parent, _ = strings.Cut(host, "."); !domainPattern.MatchString(parent) || len(parent) > maxWildcardParent {
			return ErrBadWildcard
		}
		check, challenge = parent, ChallengeDNS // Let's Encrypt checks a wildcard by DNS only
	}
	challenge, checked, err := d.checkChallenge(ctx, check, challenge)
	if err != nil {
		return err
	}
	if host == hostOf(dashboardHost) && !sw.Dashboard { // the dashboard's own name takes nothing over
		return ErrDomainDashboard
	}
	if d.shared(host) {
		return ErrDomainShared
	}
	target := ""
	if !sw.Dashboard {
		if target, err = d.target(ctx, app, port); err != nil {
			return err
		}
	}
	// the dashboard's own name, local-only, would cut off an owner who adds it from outside: not by default, and
	// refused when asked, as SetLocalOnly does
	localOnly := challenge == ChallengeDNS && (callerLocal || !sw.Dashboard)
	if sw.LocalOnly != nil {
		localOnly = *sw.LocalOnly
	}
	if localOnly && sw.Dashboard && !callerLocal {
		return ErrNotLocal
	}

	return d.change(ctx, func(st *DomainsState) error {
		if index(st, host) >= 0 {
			return ErrDomainExists
		}
		if len(st.Domains) >= maxDomains {
			return ErrTooManyDomains
		}
		if sw.Dashboard && slices.ContainsFunc(st.Domains, func(e DomainEntry) bool { return e.Dashboard }) {
			return ErrDashboardHasName
		}
		switch {
		case !sw.Dashboard && slices.Contains(st.DashboardNames, host):
			return ErrNameWasDashboard
		case sw.Dashboard && slices.Contains(st.AppNames, host):
			return ErrNameWasApp
		}
		if name, err := domainName(hostOf(dashboardHost)); err == nil {
			remember(&st.DashboardNames, name)
		}
		if challenge == ChallengeDNS {
			if err := d.sameToken(checked); err != nil {
				return err
			}
		}
		if parent != "" && !slices.Contains(st.Wildcards, parent) {
			if len(st.Wildcards) >= maxDomains {
				return ErrTooManyDomains
			}
			st.Wildcards = append(st.Wildcards, parent)
		}
		if len(st.Domains) == 0 {
			st.DashboardPublic = !callerLocal
		}
		st.Domains = append(st.Domains, DomainEntry{Host: host, App: app, Port: port, Cert: CertLetsEncrypt, Target: target, Challenge: challenge,
			Wildcard: parent, LocalOnly: localOnly, Dashboard: sw.Dashboard})
		return nil
	})
}

// Add is add with its own certificate; switches, when given, make it local-only or not, or the dashboard's own name.
func (d *Domains) Add(ctx context.Context, host, app, port, challenge string, callerLocal bool, dashboardHost string, switches ...DomainSwitches) error {
	return d.add(ctx, host, app, port, challenge, false, callerLocal, dashboardHost, firstSwitches(switches))
}

func firstSwitches(switches []DomainSwitches) DomainSwitches {
	if len(switches) > 0 {
		return switches[0]
	}
	return DomainSwitches{}
}

// AddUnderWildcard is add through Cloudflare, with host served by one certificate for every name one label under
// its parent, *.<parent>: Let's Encrypt issues it once for them all, and the names stay out of the public
// certificate logs.
func (d *Domains) AddUnderWildcard(ctx context.Context, host, app, port string, callerLocal bool, dashboardHost string, switches ...DomainSwitches) error {
	return d.add(ctx, host, app, port, ChallengeDNS, true, callerLocal, dashboardHost, firstSwitches(switches))
}

// RemoveWildcard forgets the certificate of *.parent, unless a domain is served by it. A domain on a certificate of
// its own import lets go of it.
func (d *Domains) RemoveWildcard(ctx context.Context, parent string) error {
	parent = strings.TrimPrefix(hostOf(parent), "*.")
	err := d.change(ctx, func(st *DomainsState) error {
		i := slices.Index(st.Wildcards, parent)
		if i < 0 {
			return ErrNoWildcard
		}
		for j, e := range st.Domains {
			if e.Wildcard != parent {
				continue
			}
			if e.Cert != CertImported {
				return ErrWildcardInUse
			}
			st.Domains[j].Wildcard = "" // served by its own import: back on Let's Encrypt, it gets a certificate of its own
		}
		st.Wildcards = slices.Delete(st.Wildcards, i, i+1)
		return nil
	})
	if err != nil {
		return err
	}

	d.mu.Lock()
	delete(d.work, "*."+parent)
	d.mu.Unlock()
	d.sweep()
	return nil
}

// shared reports a name under the domain of public sharing: the relay's, not the owner's.
func (d *Domains) shared(host string) bool {
	if d.Share == nil {
		return false
	}
	st := d.Share.read()
	for _, under := range []string{st.Host, shareDomain(st)} {
		if under != "" && (host == under || strings.HasSuffix(host, "."+under)) {
			return true
		}
	}
	return false
}

// Edit points host at another app or port, and changes how Let's Encrypt checks it unless challenge is nil. The
// dashboard's own name has no app: its edit gives none, and changes its check only.
func (d *Domains) Edit(ctx context.Context, host, app, port string, challenge *string) error {
	var target string
	var err error
	if app != "" || port != "" {
		if target, err = d.target(ctx, app, port); err != nil {
			return err
		}
	}

	host = hostOf(host)
	var method, checked string
	check := host // a domain under a wildcard is checked as its wildcard is: at its parent
	if challenge != nil {
		if st, rerr := d.read(); rerr == nil {
			if i := index(&st, host); i >= 0 {
				check = dnsSubject(st.Domains[i])
			}
		}
		if method, checked, err = d.checkChallenge(ctx, check, *challenge); err != nil {
			return err
		}
	}
	changed := false
	return d.commit(ctx, func(st *DomainsState) error {
		i := index(st, host)
		switch {
		case i < 0:
			return ErrNoDomain
		case st.Domains[i].Dashboard && target != "":
			return ErrDashboardNoApp
		case !st.Domains[i].Dashboard && target == "":
			return ErrUnknownApp
		case !st.Domains[i].Dashboard:
			st.Domains[i].App, st.Domains[i].Port, st.Domains[i].Target = app, port, target
		}
		if challenge != nil {
			if st.Domains[i].Wildcard != "" && method != ChallengeDNS {
				return ErrWildcardByDNS
			}
			if method == ChallengeDNS {
				if dnsSubject(st.Domains[i]) != check { // its wildcard was removed, or given, meanwhile
					return ErrCloudflare{Message: "the certificate of this domain changed while it was checked: try again"}
				}
				if err := d.sameToken(checked); err != nil {
					return err
				}
			}
			changed = st.Domains[i].Challenge != method
			st.Domains[i].Challenge = method
		}
		return nil
	}, func() { // what the app said goes once the edit holds; a new check is tried as Retry would
		d.setWork(host, func(w *domainWork) {
			w.appErr = ""
			if changed {
				w.edits++
				w.checkErr = ""
				if floor := w.last.Add(retryFloor); w.next.After(floor) {
					w.next = floor
				}
			}
		})
	})
}

// checkChallenge is challenge as saved ("" for port 80), once Cloudflare said the token sees host's zone; for
// DNS, with the token that said so.
func (d *Domains) checkChallenge(ctx context.Context, host, challenge string) (method, token string, err error) {
	switch challenge {
	case "", "http":
		return "", "", nil
	case ChallengeDNS:
		cf := d.cloudflare()
		if cf == nil {
			return "", "", ErrNoDNSToken
		}
		cctx, cancel := context.WithTimeout(ctx, checkTimeout)
		defer cancel()
		if _, err := cf.zoneOf(cctx, host); err != nil {
			return "", "", err
		}
		return ChallengeDNS, cf.Token, nil
	}
	return "", "", ErrBadChallenge
}

// dnsSubject is the name whose zone Cloudflare must see for e: its wildcard's parent, else its own host.
func dnsSubject(e DomainEntry) string {
	if e.Wildcard != "" {
		return e.Wildcard
	}
	return e.Host
}

// sameToken says, under opMu, that the token saved is still the one that saw the zone: it may have been removed
// or replaced by one for other zones meanwhile.
func (d *Domains) sameToken(checked string) error {
	cf := d.cloudflare()
	switch {
	case cf == nil:
		return ErrNoDNSToken
	case cf.Token != checked:
		return ErrCloudflare{Message: "the Cloudflare token changed while this domain was checked: try again"}
	}
	return nil
}

// Remove forgets host and its certificates.
func (d *Domains) Remove(ctx context.Context, host string) error {
	host = hostOf(host)
	err := d.change(ctx, func(st *DomainsState) error {
		i := index(st, host)
		if i < 0 {
			return ErrNoDomain
		}
		if st.Domains[i].Dashboard {
			remember(&st.DashboardNames, host)
		} else {
			remember(&st.AppNames, host)
		}
		st.Domains = slices.Delete(st.Domains, i, i+1)
		return nil
	})
	if err != nil {
		return err
	}

	d.mu.Lock()
	delete(d.work, host)
	d.mu.Unlock()
	d.sweep() // against the list as it is then: the same name added again keeps its certificates
	return nil
}

// Import serves the owner's own certificate for host instead of Let's Encrypt's. The Gateway checks it as the
// HTTPS port's, and keeps it.
func (d *Domains) Import(ctx context.Context, host, certPEM, keyPEM string) error {
	d.certMu.Lock() // the Gateway writes the file before the domain says imported
	defer d.certMu.Unlock()
	host = hostOf(host)
	st, err := d.read()
	if err != nil {
		return err
	}
	if index(&st, host) < 0 {
		return ErrNoDomain
	}
	if err := d.Gateway.ImportDomainCert(ctx, host, certPEM, keyPEM); err != nil {
		return err
	}
	return d.setCert(ctx, host, CertImported)
}

// UseLetsEncrypt goes back to Let's Encrypt for host, and forgets its import.
func (d *Domains) UseLetsEncrypt(ctx context.Context, host string) error {
	if err := d.setCert(ctx, hostOf(host), CertLetsEncrypt); err != nil {
		return err
	}
	d.sweep() // the import goes, unless the owner imported again meanwhile
	return nil
}

func (d *Domains) setCert(ctx context.Context, host, cert string) error {
	return d.change(ctx, func(st *DomainsState) error {
		i := index(st, host)
		if i < 0 {
			return ErrNoDomain
		}
		st.Domains[i].Cert = cert
		return nil
	})
}

// Retry asks for host's certificate again at once, or 15 minutes after the last request to Let's Encrypt.
func (d *Domains) Retry(host string) error {
	host = hostOf(host)
	st, err := d.read()
	if err != nil {
		return err
	}
	i := index(&st, host)
	switch parent, wildcard := strings.CutPrefix(host, "*."); {
	case wildcard && slices.Contains(st.Wildcards, parent):
	case i < 0:
		return ErrNoDomain
	case st.Domains[i].Cert == CertLetsEncrypt && st.Domains[i].Wildcard != "":
		host = "*." + st.Domains[i].Wildcard // its certificate is the wildcard's
	}
	d.setWork(host, func(w *domainWork) {
		if floor := w.last.Add(retryFloor); w.next.After(floor) {
			w.next = floor
		}
	})
	d.Wake()
	return nil
}

// SetDashboardPublic keeps the dashboard open to the internet, or closes it to all but local addresses; closing
// it is refused to a caller who is not local, who would be cut off.
func (d *Domains) SetDashboardPublic(ctx context.Context, public, callerLocal bool) error {
	if !public && !callerLocal {
		return ErrNotLocal
	}
	return d.change(ctx, func(st *DomainsState) error {
		st.DashboardPublic = public
		return nil
	})
}

// SetLocalOnly has the Gateway answer host to local and VPN callers only, or to everyone (the dashboard's own name
// then follows the dashboard's lock). Making the dashboard's own name local-only is refused to a caller who is not
// local, who may be using it.
func (d *Domains) SetLocalOnly(ctx context.Context, host string, on, callerLocal bool) error {
	host = hostOf(host)
	return d.change(ctx, func(st *DomainsState) error {
		i := index(st, host)
		switch {
		case i < 0:
			return ErrNoDomain
		case on && st.Domains[i].Dashboard && !callerLocal:
			return ErrNotLocal
		}
		st.Domains[i].LocalOnly = on
		return nil
	})
}

// target is where the Gateway reaches app on port ("" its web port).
func (d *Domains) target(ctx context.Context, app, port string) (string, error) {
	apps, err := d.Apps.List(ctx)
	if err != nil {
		return "", err
	}
	i := slices.IndexFunc(apps, func(a Installed) bool { return a.Name == app })
	if i < 0 {
		return "", ErrUnknownApp
	}
	return domainTarget(ctx, apps[i], port)
}

func domainTarget(ctx context.Context, a Installed, port string) (string, error) {
	if port == "" || port == a.Port {
		if a.Port == "" {
			return "", ErrNoPort
		}
		return target(a), nil
	}
	if !slices.Contains(a.Ports, port) {
		return "", ErrPortNotPublished
	}
	if answersTLS(ctx, port) {
		return "https://127.0.0.1:" + port, nil
	}
	return "http://127.0.0.1:" + port, nil
}

// answersTLS reports a TLS server on 127.0.0.1:port: one that shows a certificate, trusted or not (an app's is
// mostly its own); nothing is sent.
func answersTLS(ctx context.Context, port string) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	d := tls.Dialer{Config: &tls.Config{ServerName: "localhost"}}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", port))
	var shown *tls.CertificateVerificationError
	if errors.As(err, &shown) {
		return true
	}
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// dnsState is dns.json.
type dnsState struct {
	Cloudflare *struct {
		Token string   `json:"token"`
		Zones []string `json:"zones"`
	} `json:"cloudflare,omitempty"`
}

// readDNS is dns.json; none, or one that does not read, is no token.
func (d *Domains) readDNS() dnsState {
	var st dnsState
	if data, err := os.ReadFile(d.dnsPath()); err == nil && json.Unmarshal(data, &st) == nil && st.Cloudflare != nil && st.Cloudflare.Token != "" {
		return st
	}
	return dnsState{}
}

// cloudflare is the API with the saved token; nil when there is none.
func (d *Domains) cloudflare() *Cloudflare {
	if st := d.readDNS(); st.Cloudflare != nil {
		return &Cloudflare{Token: st.Cloudflare.Token}
	}
	return nil
}

// tokenPattern is printable ASCII without spaces: it goes in a header.
var tokenPattern = regexp.MustCompile(`^[!-~]{1,512}$`)

// SetCloudflareToken saves token once Cloudflare showed it sees a zone at least, with those zones' names.
func (d *Domains) SetCloudflareToken(ctx context.Context, token string) error {
	token = strings.TrimSpace(token)
	if !tokenPattern.MatchString(token) {
		return ErrCloudflare{Message: "this is not a Cloudflare API token: paste the token Cloudflare showed when you made it"}
	}
	cctx, cancel := context.WithTimeout(ctx, zonesTimeout)
	defer cancel()
	zones, err := (&Cloudflare{Token: token}).Zones(cctx)
	if err != nil {
		return err
	}
	if len(zones) == 0 {
		return ErrCloudflare{Message: "Cloudflare takes this token, but it sees no zone: give it Zone Read and DNS Edit on your zone"}
	}
	var st dnsState
	st.Cloudflare = &struct {
		Token string   `json:"token"`
		Zones []string `json:"zones"`
	}{token, zones}
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	d.opMu.Lock() // beside a domain being added to Cloudflare, or the token being removed
	defer d.opMu.Unlock()
	domains, err := d.read()
	if err != nil {
		return err
	}
	for _, e := range domains.Domains {
		if e.Challenge == ChallengeDNS && !slices.ContainsFunc(zones, func(z string) bool { return e.Host == z || strings.HasSuffix(e.Host, "."+z) }) {
			return ErrCloudflare{Message: "this token does not see the zone of " + e.Host + ", which is checked through Cloudflare: give it that zone too, or change the check of that domain first"}
		}
	}
	for _, p := range domains.Wildcards {
		if !slices.ContainsFunc(zones, func(z string) bool { return p == z || strings.HasSuffix(p, "."+z) }) {
			return ErrCloudflare{Message: "this token does not see the zone of *." + p + ", a wildcard certificate renewed through Cloudflare: give it that zone too, or remove that certificate first"}
		}
	}
	if err := os.MkdirAll(filepath.Dir(d.dnsPath()), 0o700); err != nil {
		return err
	}
	if err := file.WriteFileAtomic(d.dnsPath(), data); err != nil { // 0600, as its temporary file is made
		return err
	}
	// a domain or wildcard that failed for the token before is tried again as an edit asks, not after its backoff
	again := func(w *domainWork) {
		w.edits++
		w.checkErr = ""
		if floor := w.last.Add(retryFloor); w.next.After(floor) {
			w.next = floor
		}
	}
	for _, e := range domains.Domains {
		if e.Challenge == ChallengeDNS {
			d.setWork(e.Host, again)
		}
	}
	for _, p := range domains.Wildcards {
		d.setWork("*."+p, again)
	}
	d.Wake()
	return nil
}

// RemoveCloudflareToken forgets the token, unless a domain is checked through it.
func (d *Domains) RemoveCloudflareToken() error {
	d.opMu.Lock()
	defer d.opMu.Unlock()
	st, err := d.read()
	if err != nil {
		return err
	}
	if slices.ContainsFunc(st.Domains, func(e DomainEntry) bool { return e.Challenge == ChallengeDNS }) || len(st.Wildcards) > 0 {
		return ErrDNSInUse
	}
	if err := os.Remove(d.dnsPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// CloudflareView says whether a token is saved, and the zones it saw then. Cloudflare is not asked.
func (d *Domains) CloudflareView() CloudflareView {
	v := CloudflareView{Zones: []string{}}
	if st := d.readDNS(); st.Cloudflare != nil {
		v.Set, v.Zones = true, append(v.Zones, st.Cloudflare.Zones...)
	}
	return v
}

// Wake makes Run look at the domains now. It never blocks.
func (d *Domains) Wake() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// View is the domains and where each certificate stands.
func (d *Domains) View(callerLocal bool) (DomainsView, error) {
	st, err := d.read()
	if err != nil {
		return DomainsView{}, err
	}
	v := DomainsView{DashboardPublic: st.DashboardPublic, Locked: len(st.Domains) > 0 && !st.DashboardPublic,
		CallerLocal: callerLocal, TOSURL: TOSURL, Domains: make([]DomainView, 0, len(st.Domains)),
		DNS: DNSView{Cloudflare: d.CloudflareView()}, Wildcards: make([]DomainView, 0, len(st.Wildcards))}
	now := d.now()
	// each wildcard is seen as a domain of its own, *.<parent>, on Let's Encrypt by DNS
	entries := slices.Clone(st.Domains)
	for _, p := range st.Wildcards {
		entries = append(entries, DomainEntry{Host: "*." + p, Cert: CertLetsEncrypt, Challenge: ChallengeDNS})
	}
	for _, e := range entries {
		dv := DomainView{Host: e.Host, App: e.App, Port: e.Port, Cert: e.Cert, Challenge: "http", State: "none", LocalOnly: e.LocalOnly, Dashboard: e.Dashboard}
		if e.Challenge == ChallengeDNS {
			dv.Challenge = ChallengeDNS
		}
		key := e.Host // whose certificate serves it
		if e.Cert == CertLetsEncrypt && e.Wildcard != "" {
			key = "*." + e.Wildcard
		}
		dv.Wildcard = e.Wildcard // an import's too: the owner sees where Back to Let's Encrypt takes it
		var w domainWork
		var acmeErr string
		d.mu.Lock()
		if p := d.work[key]; p != nil {
			w = *p
		}
		w.appErr = "" // the app's error stays the domain's own, whichever certificate serves it
		if p := d.work[e.Host]; p != nil {
			w.appErr = p.appErr
		}
		d.mu.Unlock()
		if w.acme != nil {
			st := w.acme.Status()
			w.checking = w.checking || st.Pending
			acmeErr = st.Error
		}

		if leaf := readLeaf(d.certPath(key, e.Cert == CertImported)); leaf != nil {
			dv.NotAfter, dv.Issuer, dv.State = &leaf.NotAfter, leaf.Issuer.CommonName, "valid"
			if now.After(leaf.NotAfter) {
				dv.State = "expired"
			}
		}
		if e.Cert == CertLetsEncrypt {
			if w.checking {
				dv.State = "pending"
			}
			if w.next.After(now) {
				dv.NextTry = &w.next
			}
		}
		for _, msg := range []string{w.appErr, w.checkErr, acmeErr} {
			if msg != "" && (e.Cert == CertLetsEncrypt || msg == w.appErr) {
				dv.Error = msg
				break
			}
		}
		if strings.HasPrefix(e.Host, "*.") {
			v.Wildcards = append(v.Wildcards, dv)
			continue
		}
		v.Domains = append(v.Domains, dv)
		if e.Dashboard {
			v.DashboardHost = e.Host
		}
	}
	return v, nil
}

// Run keeps the Gateway to the domains and their certificates until ctx is done: at once, every 15 minutes and
// on every change; sooner after the Gateway did not answer.
func (d *Domains) Run(ctx context.Context) {
	for {
		wait := domainsTick
		if err := d.pass(ctx); err != nil && ctx.Err() == nil {
			d.log("domains: the Gateway does not take the domains yet", err)
			wait = 30 * time.Second
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		case <-d.wake:
			t.Stop()
		}
	}
}

// pass pushes the domains, sweeps the certificates no domain uses, follows the apps to their ports, and gets or
// renews what Let's Encrypt must issue.
func (d *Domains) pass(ctx context.Context) error {
	st, err := d.read()
	if err != nil {
		return err
	}

	// a Gateway older than wildcards keeps the list it took before: its names are still renewed, the owner told why
	pushed := d.push(ctx)
	if pushed != nil && !errors.Is(pushed, ErrGatewayNoWildcard) {
		return pushed
	}
	d.sweep() // also once the last domain is gone: a request under way as it went may have left its files
	if len(st.Domains) > 0 {
		d.followApps(ctx, st) // before any certificate work, which can wait minutes on DNS
	}
	// each wildcard, one kept with no domain under it too: the owner keeps it
	for _, p := range st.Wildcards {
		d.renew(ctx, "*."+p)
	}
	for _, e := range st.Domains {
		if e.Cert == CertLetsEncrypt {
			d.renew(ctx, e.Host)
		}
	}
	return pushed
}

// followApps moves each domain to its app's port when the app changed it, and to nowhere when the app is gone.
// AppManagement lists no app while it loads at boot: an empty list counts once it has lasted appsGoneAfter, as
// when the last app was removed.
func (d *Domains) followApps(ctx context.Context, st DomainsState) {
	apps, err := d.Apps.List(ctx)
	if err != nil {
		return
	}
	d.mu.Lock()
	since := d.emptySince
	switch {
	case len(apps) > 0:
		d.emptySince = time.Time{}
	case since.IsZero():
		d.emptySince = d.now()
	}
	d.mu.Unlock()
	if len(apps) == 0 && (since.IsZero() || d.now().Sub(since) < appsGoneAfter) {
		return
	}

	type found struct{ app, port, from, to, reason string }
	seen := map[string]found{}
	moved := false
	for _, e := range st.Domains {
		if e.Dashboard {
			continue // no app to follow
		}
		reason, to := "", ""
		if i := slices.IndexFunc(apps, func(a Installed) bool { return a.Name == e.App }); i < 0 {
			reason = "the app " + e.App + " is not installed"
		} else if to, err = domainTarget(ctx, apps[i], e.Port); err != nil {
			reason = "the app " + e.App + ": " + err.Error()
		}
		seen[e.Host] = found{e.App, e.Port, e.Target, to, reason}
		moved = moved || to != e.Target
	}
	// what was found holds for a domain still pointed at that app and port: one the owner pointed elsewhere since
	// the list was read keeps what they chose, and says nothing of the app it left
	same := func(e DomainEntry) (found, bool) {
		f, ok := seen[e.Host]
		return f, ok && f.app == e.App && f.port == e.Port
	}
	d.opMu.Lock()
	if cur, err := d.read(); err == nil {
		for _, e := range cur.Domains {
			if f, ok := same(e); ok {
				d.setWork(e.Host, func(w *domainWork) { w.appErr = f.reason })
			}
		}
	}
	d.opMu.Unlock()
	if !moved {
		return
	}
	if err := d.change(ctx, func(st *DomainsState) error {
		for i, e := range st.Domains {
			// a target saved since the list was read (the owner's edit found the app anew) is newer than what this
			// pass found
			if f, ok := same(e); ok && f.to != f.from && e.Target == f.from {
				st.Domains[i].Target = f.to
			}
		}
		return nil
	}); err != nil {
		d.log("domains: cannot follow an app to its port", err)
	}
}

// sweep removes the certificates no domain uses: those of domains gone (one being issued as its domain was
// removed), and the import of a domain back on Let's Encrypt. It reads the list under the lock of the changes,
// after any import under way: what a domain uses then stays.
func (d *Domains) sweep() {
	d.certMu.Lock()
	defer d.certMu.Unlock()
	d.opMu.Lock()
	defer d.opMu.Unlock()
	st, err := d.read()
	if err != nil {
		return
	}
	dir := filepath.Dir(d.certPath("x", false))
	entries, _ := os.ReadDir(dir)
	for _, f := range entries {
		keep := true
		if host, ok := strings.CutSuffix(f.Name(), ".acme.pem"); ok {
			keep = index(&st, host) >= 0
			if parent, wildcard := strings.CutPrefix(host, wildcardPrefix); wildcard {
				keep = slices.Contains(st.Wildcards, parent)
			}
		} else if host, ok := strings.CutSuffix(f.Name(), ".imported.pem"); ok {
			i := index(&st, host)
			keep = i >= 0 && st.Domains[i].Cert == CertImported
		}
		if !keep {
			_ = os.Remove(filepath.Join(dir, f.Name()))
		}
	}
}

func (d *Domains) setWork(host string, f func(*domainWork)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	w := d.work[host]
	if w == nil {
		path := d.certPath(host, false)
		w = &domainWork{delay: retryMin, acme: &ACME{AccountFile: filepath.Join(d.Root, "var/lib/casaos/domains/acme-account.json"),
			KeyFile: path, CertFile: path, HTTP: d.Gateway, Now: d.Now, newClient: d.newClient}}
		d.work[host] = w
	}
	f(w)
}

// renew gets host's certificate when there is none or it ends within 30 days. Let's Encrypt is asked only once
// precheck finds nothing in the way; after it refused, again in an hour, then two, up to a day.
func (d *Domains) renew(ctx context.Context, host string) {
	// the pass read the list before an earlier domain's request: one removed or imported since asks nothing
	e, ok := d.wantsLetsEncrypt(host)
	if !ok {
		return
	}

	var a *ACME
	var next time.Time
	var edits int // a check changed before this is seen below, when the entry is read again
	d.setWork(host, func(w *domainWork) { a, next, edits = w.acme, w.next, w.edits })
	now := d.now()
	if !a.Needs(host, now) {
		d.setWork(host, func(w *domainWork) { w.checkErr = "" })
		return
	}
	if now.Before(next) {
		return
	}

	d.setWork(host, func(w *domainWork) { w.checking = true })
	defer d.setWork(host, func(w *domainWork) { w.checking = false })

	// the check is read from the list at each attempt: an edit changes it at once
	var txt TXT
	var err error
	if e.Challenge == ChallengeDNS {
		txt, err = d.precheckDNS(ctx, host)
	} else {
		err = d.precheck(ctx, host)
	}
	if err != nil {
		d.setWork(host, func(w *domainWork) { w.checkErr = err.Error() })
		return
	}
	if now, ok := d.wantsLetsEncrypt(host); !ok || now.Challenge != e.Challenge { // removed, imported or changed while it was checked
		return
	}
	d.setWork(host, func(w *domainWork) { w.checkErr, w.last = "", now })

	actx, cancel := context.WithTimeout(ctx, attemptTimeout)
	if txt != nil {
		err = a.ObtainNameDNS(actx, host, txt)
	} else {
		err = a.ObtainName(actx, host)
	}
	cancel()
	d.setWork(host, func(w *domainWork) {
		switch {
		case err == nil:
			w.next, w.delay = time.Time{}, retryMin
		case ctx.Err() == nil && w.edits != edits:
			// the check was changed during this attempt: the new one is tried as the edit asked, not after this backoff
			w.next = w.last.Add(retryFloor)
		case ctx.Err() == nil:
			w.next, w.delay = d.now().Add(w.delay), min(w.delay*2, retryMax)
		}
	})
}

// wantsLetsEncrypt is host's entry, when it is set with a certificate from Let's Encrypt.
func (d *Domains) wantsLetsEncrypt(host string) (DomainEntry, bool) {
	st, err := d.read()
	if parent, ok := strings.CutPrefix(host, "*."); ok { // a wildcard, by DNS
		return DomainEntry{Host: host, Cert: CertLetsEncrypt, Challenge: ChallengeDNS}, err == nil && slices.Contains(st.Wildcards, parent)
	}
	i := index(&st, host)
	if err != nil || i < 0 || st.Domains[i].Cert != CertLetsEncrypt || st.Domains[i].Wildcard != "" { // a wildcard serves it
		return DomainEntry{}, false
	}
	return st.Domains[i], true
}

// precheckDNS is the TXT of host's DNS-01, once Cloudflare showed the token sees its zone. Where the name
// points does not matter: Let's Encrypt reads the record, never connects to the box.
func (d *Domains) precheckDNS(ctx context.Context, host string) (TXT, error) {
	cf := d.cloudflare()
	if cf == nil {
		return nil, errors.New("no Cloudflare token on this box (a restore leaves it out): save it again in Domains")
	}
	cctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	host = strings.TrimPrefix(host, "*.") // *.parent is checked at _acme-challenge.<parent> (RFC 8555 8.4)
	zone, err := cf.zoneOf(cctx, host)
	if err != nil {
		return nil, err
	}
	name := "_acme-challenge." + host
	if err := cf.clearLeft(cctx, zone, name); err != nil { // the attempt says what is wrong, if anything
		d.log("domains: the TXT records left at Cloudflare by an earlier attempt could not be deleted", err)
	}
	return &cloudflareTXT{cf: cf, zone: zone, name: name, lookup: d.lookupTXT, log: d.log}, nil
}

// precheck says why Let's Encrypt cannot validate host now, without asking it: no attempt is spent on a domain
// that does not point to this box, or whose port 80 does not answer. nil when nothing is in the way, or when
// this box cannot tell: a router does not always let a box reach its own public address.
func (d *Domains) precheck(ctx context.Context, host string) error {
	cctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()

	ips, err := d.lookupIP(cctx, host)
	if err != nil || len(ips) == 0 {
		return fmt.Errorf("%s has no address in DNS yet: add an A record that points to this box's public address", host)
	}

	own := d.ownAddrs()
	mine := func(ip net.IP) bool { return slices.ContainsFunc(own, ip.Equal) }
	var v4 []string
	var toBox, toBoxPublic, allLocal = false, false, true
	for _, ip := range ips {
		switch {
		case mine(ip):
			toBox = true
			toBoxPublic = toBoxPublic || !notPublic(ip)
		case ip.To4() == nil && !notPublic(ip):
			return fmt.Errorf("%s has an AAAA record, %s, that is not this box, and Let's Encrypt tries it first: remove it, or point it to this box's IPv6 address", host, ip)
		}
		allLocal = allLocal && notPublic(ip)
		if ip.To4() != nil {
			v4 = append(v4, ip.String())
		}
	}

	// an address of this box's own, even a local one, goes on to the probe: with split-horizon DNS the box finds its
	// LAN address where Let's Encrypt finds the public one. The probe connects to the addresses that lead to this
	// box only: its own, or else its public one (any public one when it is not known), never another in the answer.
	reach := slices.DeleteFunc(slices.Clone(ips), func(ip net.IP) bool { return !mine(ip) })
	if !toBox {
		if allLocal {
			return fmt.Errorf("%s points to %s, a local address: Let's Encrypt needs this box's public address", host, ips[0])
		}
		pub := d.publicIP(cctx)
		if pub != "" && len(v4) > 0 && !slices.Contains(v4, pub) {
			return fmt.Errorf("%s points to %s, but this box's public address is %s: change its A record", host, strings.Join(v4, ", "), pub)
		}
		reach = slices.DeleteFunc(slices.Clone(ips), func(ip net.IP) bool { return notPublic(ip) || pub != "" && ip.String() != pub })
	}

	reached, err := d.probe(ctx, host, reach)
	if err != nil {
		return err
	}
	if !reached && toBoxPublic {
		return fmt.Errorf("port 80 of %s does not answer: the dashboard must listen on port 80, and the firewall let it through", host)
	}
	return nil
}

// notPublic is an address Let's Encrypt cannot reach: loopback, private, link-local or CGNAT.
func notPublic(ip net.IP) bool {
	a, _ := netip.AddrFromSlice(ip)
	a = a.Unmap()
	return !a.IsValid() || a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsUnspecified() || cgnat.Contains(a)
}

// probe serves a token of its own as a challenge of host and fetches it as Let's Encrypt would, from this box, at
// the addresses precheck looked at.
func (d *Domains) probe(ctx context.Context, host string, ips []net.IP) (bool, error) {
	token, keyAuth := randomToken(), randomToken()+"."+randomToken()
	if err := d.Gateway.SetChallenge(ctx, host, token, keyAuth); err != nil {
		return false, err
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = d.Gateway.ClearChallenge(cctx, host, token)
	}()

	fctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	fetch := d.Fetch
	if fetch == nil {
		fetch = fetchPlain
	}
	body, err := fetch(fctx, "http://"+host+"/.well-known/acme-challenge/"+token, ips)
	return err == nil && body == keyAuth, nil
}

func randomToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// fetchPlain is the body of a 200 at url, redirects not followed. It connects to ips only: DNS asked a second time
// could answer another address than the one checked.
func fetchPlain(ctx context.Context, url string, ips []net.IP) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	var dialer net.Dialer
	transport := &http.Transport{DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
		_, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		err = errors.New("no address to reach")
		for _, ip := range ips {
			conn, derr := dialer.DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), port))
			if derr == nil {
				return conn, nil
			}
			err = derr
		}
		return nil, err
	}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("answered %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
	return strings.TrimSpace(string(body)), err
}

func (d *Domains) lookupIP(ctx context.Context, host string) ([]net.IP, error) {
	if d.LookupIP != nil {
		return d.LookupIP(ctx, host)
	}
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	ips := make([]net.IP, 0, len(addrs))
	for _, a := range addrs {
		ips = append(ips, a.IP)
	}
	return ips, err
}

func (d *Domains) ownAddrs() []net.IP {
	if d.OwnAddrs != nil {
		return d.OwnAddrs()
	}
	addrs, _ := net.InterfaceAddrs()
	ips := make([]net.IP, 0, len(addrs))
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			ips = append(ips, n.IP)
		}
	}
	return ips
}

// publicIP asks api.ipify.org, as CasaOS always did (pkg/utils/ip_helper), only while a domain waits for a
// certificate.
func (d *Domains) publicIP(ctx context.Context) string {
	if d.PublicIP != nil {
		return d.PublicIP(ctx)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.ipify.org", nil)
	if err != nil {
		return ""
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64))
	if ip := net.ParseIP(strings.TrimSpace(string(body))); ip != nil && ip.To4() != nil {
		return ip.String()
	}
	return ""
}
