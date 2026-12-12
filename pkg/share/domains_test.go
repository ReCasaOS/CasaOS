package share

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeDomainGateway is the Gateway's domain routes: it keeps the last list pushed and the challenges it serves, and
// answers the next push with status and message when status is set.
type fakeDomainGateway struct {
	mu         sync.Mutex
	pushes     []GatewayDomains
	challenges map[string]string // "host/token" → key authorization
	calls      []string
	status     int
	message    string
	onPush     func() // run as a list is pushed, before it is taken; nil: nothing
	old        bool   // a Gateway before lot 3 of CasaOS#294: it takes local_only and dashboard without a word, and drops them
}

func (g *fakeDomainGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls = append(g.calls, r.Method+" "+r.URL.Path)
	rest, ok := strings.CutPrefix(r.URL.Path, "/v1/gateway/domains")
	switch {
	case !ok:
		w.WriteHeader(http.StatusNotFound)
	case rest == "" && r.Method == http.MethodPut:
		if g.status != 0 {
			w.WriteHeader(g.status)
			json.NewEncoder(w).Encode(map[string]string{"message": g.message})
			g.status = 0
			return
		}
		if g.onPush != nil {
			g.onPush()
		}
		var c GatewayDomains
		json.Unmarshal(body, &c)
		g.pushes = append(g.pushes, c)
		if !g.old && slices.ContainsFunc(c.Domains, func(d GatewayDomain) bool { return d.LocalOnly || d.Dashboard }) {
			io.WriteString(w, `{"success":200,"message":"ok","data":{"local_only":true,"dashboard":true}}`)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case strings.Contains(rest, "/challenges/"):
		key := strings.Replace(strings.TrimPrefix(rest, "/"), "/challenges/", "/", 1)
		if r.Method == http.MethodPut {
			var b struct {
				KeyAuthorization string `json:"key_authorization"`
			}
			json.Unmarshal(body, &b)
			g.challenges[key] = b.KeyAuthorization
		} else {
			delete(g.challenges, key)
		}
		w.WriteHeader(http.StatusNoContent)
	case strings.HasSuffix(rest, "/certificate") && r.Method == http.MethodPut:
		io.WriteString(w, `{}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// last is the last list the Gateway took.
func (g *fakeDomainGateway) last(t *testing.T) GatewayDomains {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.pushes) == 0 {
		t.Fatal("no list was pushed to the Gateway")
	}
	return g.pushes[len(g.pushes)-1]
}

func (g *fakeDomainGateway) pushed() int { g.mu.Lock(); defer g.mu.Unlock(); return len(g.pushes) }
func (g *fakeDomainGateway) served() int { g.mu.Lock(); defer g.mu.Unlock(); return len(g.challenges) }

func (g *fakeDomainGateway) seen() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.calls...)
}

// fetch is port 80 of the box as Let's Encrypt reaches it: the challenges the Gateway serves.
func (g *fakeDomainGateway) fetch(_ context.Context, raw string, _ []net.IP) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	token := strings.TrimPrefix(u.Path, "/.well-known/acme-challenge/")
	g.mu.Lock()
	defer g.mu.Unlock()
	if v, ok := g.challenges[u.Host+"/"+token]; ok {
		return v, nil
	}
	return "", errors.New("answered 404")
}

type domainsFixture struct {
	d       *Domains
	gw      *fakeDomainGateway
	compose *fakeCompose
	ca      *fakeACME
	log     *callLog

	mu  sync.Mutex
	now time.Time
	dns map[string][]net.IP
}

func (f *domainsFixture) clock() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.now }
func (f *domainsFixture) advance(d time.Duration) {
	f.mu.Lock()
	f.now = f.now.Add(d)
	f.mu.Unlock()
}

// newDomainsFixture is Domains wired to fakes: a Gateway, AppManagement with jellyfin (web port 8096, also
// publishing 8920), a fake CA, and DNS where app.example.com points to this box's public address, 203.0.113.7.
func newDomainsFixture(t *testing.T) *domainsFixture {
	t.Helper()
	f := &domainsFixture{gw: &fakeDomainGateway{challenges: map[string]string{}}, compose: &fakeCompose{apps: map[string]Installed{}},
		log: newCallLog(), now: time.Now().Truncate(time.Second),
		dns: map[string][]net.IP{"app.example.com": {net.ParseIP("203.0.113.7")}}}
	f.ca = newFakeACME(f.log)
	f.compose.set("jellyfin", "8096", "http")
	f.compose.setPorts("jellyfin", "8096", "8920")
	gw := httptest.NewServer(f.gw)
	t.Cleanup(gw.Close)
	compose := httptest.NewServer(f.compose)
	t.Cleanup(compose.Close)
	rt := fakeRuntime(t, "management.url", gw)
	if err := os.WriteFile(filepath.Join(rt(), "app-management.url"), []byte(compose.URL), 0o600); err != nil {
		t.Fatal(err)
	}
	f.d = &Domains{Root: t.TempDir(), Gateway: Gateway{RuntimePath: rt}, Apps: Apps{RuntimePath: rt}, Now: f.clock,
		work: map[string]*domainWork{}, wake: make(chan struct{}, 1), newClient: f.ca.newClient,
		LookupIP: func(_ context.Context, host string) ([]net.IP, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.dns[host], nil
		},
		PublicIP: func(context.Context) string { return "203.0.113.7" },
		OwnAddrs: func() []net.IP { return []net.IP{net.ParseIP("192.168.1.5")} },
		Fetch:    f.gw.fetch}
	return f
}

func (f *domainsFixture) saved(t *testing.T) DomainsState {
	t.Helper()
	st, err := f.d.read()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func (f *domainsFixture) view(t *testing.T, host string) DomainView {
	t.Helper()
	v, err := f.d.View(true)
	if err != nil {
		t.Fatal(err)
	}
	for _, dv := range v.Domains {
		if dv.Host == host {
			return dv
		}
	}
	t.Fatalf("%s is not in the view: %+v", host, v)
	return DomainView{}
}

func TestTheFirstDomainClosesTheDashboardOnlyFromALocalAddress(t *testing.T) {
	ctx := context.Background()

	t.Run("from home", func(t *testing.T) {
		f := newDomainsFixture(t)
		if err := f.d.Add(ctx, "App.Example.com.", "jellyfin", "", "", true, "192.168.1.5"); err != nil {
			t.Fatal(err)
		}
		got := f.gw.last(t)
		if got.DashboardPublic || len(got.Domains) != 1 || got.Domains[0] != (GatewayDomain{Host: "app.example.com", Target: "http://127.0.0.1:8096", Cert: CertLetsEncrypt}) {
			t.Fatalf("the Gateway took %+v", got)
		}
		if v, _ := f.d.View(true); !v.Locked {
			t.Fatalf("the dashboard is not closed to the internet: %+v", v)
		}
	})

	t.Run("from outside, as on a rented server", func(t *testing.T) {
		f := newDomainsFixture(t)
		if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", "", false, "203.0.113.7"); err != nil {
			t.Fatal(err)
		}
		if !f.gw.last(t).DashboardPublic || !f.saved(t).DashboardPublic {
			t.Fatal("a first domain added from outside closed the dashboard to its owner")
		}
		// A second domain, from home, leaves the owner's choice as it is.
		f.dns["tv.example.com"] = f.dns["app.example.com"]
		if err := f.d.Add(ctx, "tv.example.com", "jellyfin", "8920", "", true, "192.168.1.5"); err != nil {
			t.Fatal(err)
		}
		if !f.saved(t).DashboardPublic {
			t.Fatal("a second domain changed whether the dashboard is open")
		}
		// Closing it is refused from outside, and done from home.
		if err := f.d.SetDashboardPublic(ctx, false, false); !errors.Is(err, ErrNotLocal) {
			t.Fatalf("closed from outside: %v", err)
		}
		if !f.saved(t).DashboardPublic {
			t.Fatal("a refused close changed the file")
		}
		if err := f.d.SetDashboardPublic(ctx, false, true); err != nil {
			t.Fatal(err)
		}
		if f.gw.last(t).DashboardPublic {
			t.Fatal("the Gateway still keeps the dashboard open")
		}
		// Opening it again is allowed from anywhere: it cuts nobody off.
		if err := f.d.SetDashboardPublic(ctx, true, false); err != nil {
			t.Fatal(err)
		}
	})
}

func TestADomainIsCheckedBeforeAnythingIsSaved(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	share := New(t.TempDir())
	if err := saveState(share.statePath(), State{Name: "box", Host: "box.recasaos.link"}); err != nil {
		t.Fatal(err)
	}
	f.d.Share = share
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", "", true, ""); err != nil {
		t.Fatal(err)
	}
	pushes := f.gw.pushed()

	for _, c := range []struct {
		name, host, app, port, dashboard string
		want                             error
	}{
		{"an address", "203.0.113.7", "jellyfin", "", "", ErrBadDomain},
		{"a wildcard", "*.example.com", "jellyfin", "", "", ErrBadDomain},
		{"a bare word", "nas", "jellyfin", "", "", ErrBadDomain},
		{"the dashboard's own name", "nas.example.com", "jellyfin", "", "nas.example.com:443", ErrDomainDashboard},
		{"a name of public sharing", "jellyfin.box.recasaos.link", "jellyfin", "", "", ErrDomainShared},
		{"an app not installed", "tv.example.com", "plex", "", "", ErrUnknownApp},
		{"a port the app does not publish", "tv.example.com", "jellyfin", "22", "", ErrPortNotPublished},
		{"a domain already set", "app.example.com", "jellyfin", "", "", ErrDomainExists},
	} {
		if err := f.d.Add(ctx, c.host, c.app, c.port, "", true, c.dashboard); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}

	// The Gateway's refusal, in its words, saves nothing.
	f.gw.mu.Lock()
	f.gw.status, f.gw.message = http.StatusBadRequest, "the plain port speaks HTTPS"
	f.gw.mu.Unlock()
	var said ErrGatewaySaid
	if err := f.d.Add(ctx, "tv.example.com", "jellyfin", "", "", true, ""); !errors.As(err, &said) || said.Message != "the plain port speaks HTTPS" {
		t.Fatalf("the Gateway's refusal: %v", err)
	}
	if st := f.saved(t); len(st.Domains) != 1 || f.gw.pushed() != pushes {
		t.Fatalf("a refused domain changed things: %+v, %d pushes", st, f.gw.pushed())
	}
}

func TestADomainGetsItsCertificateByHTTP01(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", "", true, ""); err != nil {
		t.Fatal(err)
	}
	if dv := f.view(t, "app.example.com"); dv.State != "none" {
		t.Fatalf("before the pass: %+v", dv)
	}
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}

	if got := f.log.joined(); !strings.Contains(got, "Order:app.example.com HTTP01:authz-1 Accept Finalize csr:app.example.com") {
		t.Fatalf("the CA saw: %s", got)
	}
	calls := strings.Join(f.gw.seen(), " ")
	for _, want := range []string{"PUT /v1/gateway/domains/app.example.com/challenges/token-1", "DELETE /v1/gateway/domains/app.example.com/challenges/token-1"} {
		if !strings.Contains(calls, want) {
			t.Errorf("the Gateway was not asked %s: %s", want, calls)
		}
	}
	if f.gw.served() != 0 {
		t.Fatalf("challenges left served: %v", f.gw.challenges)
	}

	// One file, chain then key, the Gateway's name for it; root's alone.
	path := f.d.certPath("app.example.com", false)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(data), "-----BEGIN CERTIFICATE-----") || !strings.Contains(string(data), "EC PRIVATE KEY") {
		t.Fatalf("the certificate file holds:\n%s", data)
	}
	if fi, _ := os.Stat(path); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("the certificate file is %v", fi.Mode().Perm())
	}
	dv := f.view(t, "app.example.com")
	if dv.State != "valid" || dv.NotAfter == nil || dv.Error != "" || dv.NextTry != nil {
		t.Fatalf("after the pass: %+v", dv)
	}

	// A valid certificate is not asked for again; one ending within 30 days is.
	before := len(f.log.all())
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.log.all()) != before {
		t.Fatalf("Let's Encrypt was asked again: %s", f.log.joined())
	}
	f.advance(61 * 24 * time.Hour)
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.log.all()) == before {
		t.Fatal("a certificate ending within 30 days was not renewed")
	}
}

func TestRefusedAttemptsBackOffAndRetryKeepsLetsEncryptsPace(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", "", true, ""); err != nil {
		t.Fatal(err)
	}
	f.ca.SetFail("Accept", errors.New("acme: urn:ietf:params:acme:error:connection: Fetching http://app.example.com/.well-known/acme-challenge/token-1: Timeout"))
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	dv := f.view(t, "app.example.com")
	if dv.State != "none" || dv.Error == "" || dv.NextTry == nil || !dv.NextTry.Equal(f.clock().Add(time.Hour)) {
		t.Fatalf("after a refusal: %+v", dv)
	}
	orders := strings.Count(f.log.joined(), "Order:")

	// No request before the next try.
	f.advance(10 * time.Minute)
	f.d.pass(ctx)
	if n := strings.Count(f.log.joined(), "Order:"); n != orders {
		t.Fatalf("asked again before the next try: %d orders", n)
	}
	// Retry brings the next try to 15 minutes after the last attempt, not sooner.
	if err := f.d.Retry("app.example.com"); err != nil {
		t.Fatal(err)
	}
	if dv := f.view(t, "app.example.com"); dv.NextTry == nil || !dv.NextTry.Equal(f.clock().Add(5*time.Minute)) {
		t.Fatalf("after Retry: %+v", dv)
	}
	f.advance(5 * time.Minute)
	f.d.pass(ctx)
	if n := strings.Count(f.log.joined(), "Order:"); n != orders+1 {
		t.Fatalf("Retry did not ask again: %d orders", n)
	}
	// The second refusal waits two hours.
	if dv := f.view(t, "app.example.com"); dv.NextTry == nil || !dv.NextTry.Equal(f.clock().Add(2*time.Hour)) {
		t.Fatalf("after a second refusal: %+v", dv)
	}
	if err := f.d.Retry("nope.example.com"); !errors.Is(err, ErrNoDomain) {
		t.Fatalf("Retry of an unknown domain: %v", err)
	}
}

func TestPrecheckSaysWhatIsInTheWayWithoutAskingLetsEncrypt(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name  string
		ips   []string
		port  bool // port 80 reaches this box
		want  string
		asked bool
	}{
		{"no record", nil, true, "has no address in DNS yet", false},
		{"a local address", []string{"192.168.1.20"}, true, "a local address", false},
		{"another public address", []string{"198.51.100.9"}, true, "this box's public address is 203.0.113.7", false},
		{"an AAAA elsewhere", []string{"203.0.113.7", "2001:db8::1"}, true, "has an AAAA record", false},
		{"this box, port 80 closed", []string{"203.0.113.7"}, false, "", true}, // the box cannot always reach its own public address
		{"this box's own public address, port 80 closed", []string{"198.51.100.9"}, false, "", false},
		{"all in order", []string{"203.0.113.7"}, true, "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newDomainsFixture(t)
			var ips []net.IP
			for _, s := range c.ips {
				ips = append(ips, net.ParseIP(s))
			}
			f.dns["app.example.com"] = ips
			if c.name == "this box's own public address, port 80 closed" {
				f.d.OwnAddrs = func() []net.IP { return []net.IP{net.ParseIP("198.51.100.9")} }
				c.want = "port 80 of app.example.com does not answer"
			}
			if !c.port {
				f.d.Fetch = func(context.Context, string, []net.IP) (string, error) { return "", errors.New("timeout") }
			}
			if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", "", true, ""); err != nil {
				t.Fatal(err)
			}
			f.d.pass(ctx)
			dv := f.view(t, "app.example.com")
			if c.want == "" && dv.Error != "" || !strings.Contains(dv.Error, c.want) {
				t.Errorf("the page says %q, want %q", dv.Error, c.want)
			}
			if asked := strings.Contains(f.log.joined(), "Order:"); asked != c.asked {
				t.Errorf("Let's Encrypt asked: %v, want %v (%s)", asked, c.asked, f.log.joined())
			}
			if f.gw.served() != 0 {
				t.Errorf("the probe left a challenge: %v", f.gw.challenges)
			}
		})
	}
}

func TestADomainFollowsItsApp(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	f.ca.SetFail("Order", errors.New("not now")) // this test is about the target
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", "", true, ""); err != nil {
		t.Fatal(err)
	}
	f.compose.set("jellyfin", "8097", "http")
	f.d.pass(ctx)
	if got := f.gw.last(t).Domains[0].Target; got != "http://127.0.0.1:8097" {
		t.Fatalf("the domain did not follow the app's new port: %s", got)
	}

	f.compose.set("other", "9000", "http") // AppManagement still lists apps
	f.compose.remove("jellyfin")
	f.d.pass(ctx)
	if got := f.gw.last(t).Domains[0].Target; got != "" {
		t.Fatalf("a domain of an app gone still points at %s", got)
	}
	if dv := f.view(t, "app.example.com"); dv.Error != "the app jellyfin is not installed" {
		t.Fatalf("the page says %q", dv.Error)
	}
}

func TestRemovingADomainForgetsItsCertificates(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", "", true, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	stray := f.d.certPath("old.example.com", true)
	if err := os.WriteFile(stray, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Remove(ctx, "APP.example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.d.certPath("app.example.com", false)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the certificate of a removed domain is left: %v", err)
	}
	if got := f.gw.last(t); len(got.Domains) != 0 {
		t.Fatalf("the Gateway still serves %+v", got)
	}
	// The next pass sweeps what was left beside.
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", "", true, ""); err != nil {
		t.Fatal(err)
	}
	f.d.pass(ctx)
	if _, err := os.Stat(stray); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a stray certificate is left: %v", err)
	}
	if err := f.d.Remove(ctx, "nope.example.com"); !errors.Is(err, ErrNoDomain) {
		t.Fatalf("removing an unknown domain: %v", err)
	}
}

func TestAnImportedCertificateStopsLetsEncrypt(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", "", true, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Import(ctx, "app.example.com", "CERT", "KEY"); err != nil {
		t.Fatal(err)
	}
	if got := f.gw.last(t).Domains[0].Cert; got != CertImported {
		t.Fatalf("the Gateway serves %s", got)
	}
	// the files the Gateway and Let's Encrypt left: both stay while the import is served
	imported, issued := f.d.certPath("app.example.com", true), f.d.certPath("app.example.com", false)
	os.MkdirAll(filepath.Dir(imported), 0o700)
	for _, p := range []string{imported, issued} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.d.pass(ctx)
	for _, p := range []string{imported, issued} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("a pass removed a certificate the domain uses: %v", err)
		}
	}
	if strings.Contains(f.log.joined(), "Order:") {
		t.Fatalf("Let's Encrypt was asked for an imported domain: %s", f.log.joined())
	}
	if !slices.Contains(f.gw.seen(), "PUT /v1/gateway/domains/app.example.com/certificate") {
		t.Fatalf("the Gateway did not check the certificate: %v", f.gw.seen())
	}
	if err := f.d.UseLetsEncrypt(ctx, "app.example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(imported); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("back to Let's Encrypt, the import stays: %v", err)
	}
	f.d.pass(ctx)
	if !strings.Contains(f.log.joined(), "Order:app.example.com") {
		t.Fatal("back to Let's Encrypt, no certificate was asked for")
	}
	if err := f.d.Import(ctx, "nope.example.com", "CERT", "KEY"); !errors.Is(err, ErrNoDomain) {
		t.Fatalf("importing for an unknown domain: %v", err)
	}
}

func TestADomainChangedDuringAPassAsksNothing(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", "", true, ""); err != nil {
		t.Fatal(err)
	}
	// as a pass does with the list it read before the owner imported a certificate, then removed the domain
	if err := f.d.Import(ctx, "app.example.com", "CERT", "KEY"); err != nil {
		t.Fatal(err)
	}
	f.d.renew(ctx, "app.example.com")
	if err := f.d.Remove(ctx, "app.example.com"); err != nil {
		t.Fatal(err)
	}
	f.d.renew(ctx, "app.example.com")
	if strings.Contains(f.log.joined(), "Order:") {
		t.Fatalf("Let's Encrypt was asked: %s", f.log.joined())
	}
}

func TestAnOlderGatewayWithoutDomains(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	old := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(old.Close)
	f.d.Gateway = Gateway{RuntimePath: fakeRuntime(t, "management.url", old)}

	if err := f.d.pass(ctx); err != nil {
		t.Fatalf("no domain, an older Gateway: %v", err)
	}
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", "", true, ""); !errors.Is(err, ErrGatewayNoDomains) {
		t.Fatalf("adding a domain on an older Gateway: %v", err)
	}
	if st := f.saved(t); len(st.Domains) != 0 {
		t.Fatalf("saved on an older Gateway: %+v", st)
	}
}

func TestEachPassGivesTheGatewayTheSavedList(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", "", true, ""); err != nil {
		t.Fatal(err)
	}
	f.ca.SetFail("Order", errors.New("not now"))
	// A new run of casaos pushes the list, and so does each pass: a Gateway whose own copy did not read has
	// nothing, and keeps the dashboard closed, until it is pushed.
	d2 := &Domains{Root: f.d.Root, Gateway: f.d.Gateway, Apps: f.d.Apps, Now: f.clock, work: map[string]*domainWork{},
		wake: make(chan struct{}, 1), newClient: f.ca.newClient, LookupIP: f.d.LookupIP, PublicIP: f.d.PublicIP,
		OwnAddrs: f.d.OwnAddrs, Fetch: f.d.Fetch}
	before := f.gw.pushed()
	d2.pass(ctx)
	d2.pass(ctx)
	if n := f.gw.pushed() - before; n != 2 {
		t.Fatalf("pushed %d times in 2 passes", n)
	}
}

func TestAListTheBoxCannotSaveIsPushedBackToTheGateway(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", "", true, ""); err != nil {
		t.Fatal(err)
	}
	<-f.d.wake
	// the Gateway takes the next list, then the disk refuses it: a folder stands where domains.json goes
	path := f.d.path()
	f.gw.onPush = func() {
		f.gw.onPush = nil
		os.Rename(path, path+".kept")
		os.MkdirAll(filepath.Join(path, "busy"), 0o700)
	}
	if err := f.d.SetDashboardPublic(ctx, true, true); err == nil {
		t.Fatal("a change that was not saved said it was")
	}
	if f.gw.last(t).DashboardPublic {
		t.Fatal("the Gateway keeps the list that was not saved")
	}
	if len(f.d.wake) > 0 {
		t.Fatal("a change that was not saved wakes the loop, which would try it again at once")
	}
}

func TestAMoveTheBoxCannotSaveIsTriedAtTheTickOnly(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	f.ca.SetFail("Order", errors.New("not now"))
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", "", true, ""); err != nil {
		t.Fatal(err)
	}
	<-f.d.wake
	f.compose.set("jellyfin", "8097", "http") // a move to follow, which the disk refuses
	path := f.d.path()
	n := 0
	f.gw.onPush = func() {
		switch n++; n % 3 {
		case 2: // the move: a folder stands where domains.json goes
			os.Rename(path, path+".kept")
			os.MkdirAll(filepath.Join(path, "busy"), 0o700)
		case 0: // the saved list goes back
			os.RemoveAll(path)
			os.Rename(path+".kept", path)
		}
	}
	before := f.gw.pushed()
	for range 3 {
		if err := f.d.pass(ctx); err != nil {
			t.Fatal(err)
		}
		if len(f.d.wake) > 0 {
			t.Fatal("a move that was not saved wakes the loop at once")
		}
	}
	if got := f.gw.pushed() - before; got != 9 {
		t.Fatalf("%d pushes in 3 passes: each pass pushes the list, the move and the saved list back", got)
	}
	if got := f.gw.last(t).Domains[0].Target; got != "http://127.0.0.1:8096" {
		t.Fatalf("the Gateway keeps a target that is not saved: %s", got)
	}
}

func TestCertificatesLeftByADomainGoneAreSweptOnceNoneIsLeft(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", "", true, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Remove(ctx, "app.example.com"); err != nil {
		t.Fatal(err)
	}
	// a request under way as the domain went lands its files after
	late := f.d.certPath("app.example.com", false)
	os.MkdirAll(filepath.Dir(late), 0o700)
	if err := os.WriteFile(late, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(late); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the files of a domain gone are kept: %v", err)
	}
}

func TestADomainImportedWhileItIsCheckedAsksNothing(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", "", true, ""); err != nil {
		t.Fatal(err)
	}
	lookup := f.d.LookupIP
	f.d.LookupIP = func(ctx context.Context, host string) ([]net.IP, error) {
		if err := f.d.Import(ctx, host, "CERT", "KEY"); err != nil {
			t.Error(err)
		}
		return lookup(ctx, host)
	}
	f.d.renew(ctx, "app.example.com")
	if strings.Contains(f.log.joined(), "Order:") {
		t.Fatalf("Let's Encrypt was asked for a domain imported meanwhile: %s", f.log.joined())
	}
}

func TestAPortMoveKeepsOffADomainPointedElsewhereMeanwhile(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	f.ca.SetFail("Order", errors.New("not now"))
	f.compose.set("other", "9000", "http")
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", "", true, ""); err != nil {
		t.Fatal(err)
	}
	f.compose.set("jellyfin", "8097", "http") // a move to follow
	var edited atomic.Bool                    // the Edit asks AppManagement too
	f.compose.onList = func() {
		if edited.CompareAndSwap(false, true) {
			if err := f.d.Edit(ctx, "app.example.com", "other", "", nil); err != nil {
				t.Error(err)
			}
		}
	}
	f.d.pass(ctx)
	if got := f.gw.last(t).Domains[0].Target; got != "http://127.0.0.1:9000" {
		t.Fatalf("the domain points at %s, not at the app the owner chose", got)
	}
}

func TestADomainWhoseLastAppIsGoneSaysSo(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	f.ca.SetFail("Order", errors.New("not now"))
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", "", true, ""); err != nil {
		t.Fatal(err)
	}
	f.compose.remove("jellyfin")

	// AppManagement loading at boot lists nothing for a moment: nothing moves
	f.d.pass(ctx)
	if got := f.gw.last(t).Domains[0].Target; got != "http://127.0.0.1:8096" {
		t.Fatalf("an empty list moved the domain at once: %q", got)
	}
	f.advance(appsGoneAfter)
	f.d.pass(ctx)
	if got := f.gw.last(t).Domains[0].Target; got != "" {
		t.Fatalf("a domain of an app gone still points at %s", got)
	}
	if dv := f.view(t, "app.example.com"); dv.Error != "the app jellyfin is not installed" {
		t.Fatalf("the page says %q", dv.Error)
	}
}

func TestAnAppIsToldHTTPSByTheCertificateItShows(t *testing.T) {
	ctx := context.Background()
	portOf := func(s *httptest.Server) string {
		_, port, _ := net.SplitHostPort(s.Listener.Addr().String())
		return port
	}
	own := httptest.NewTLSServer(http.NotFoundHandler()) // its own certificate, as most apps have
	t.Cleanup(own.Close)
	plain := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(plain.Close)
	if !answersTLS(ctx, portOf(own)) {
		t.Fatal("an app over HTTPS with its own certificate was taken for plain HTTP")
	}
	if answersTLS(ctx, portOf(plain)) {
		t.Fatal("an app over plain HTTP was taken for HTTPS")
	}
}

func TestAnAppErrorIsNotPinnedOnTheAppTheOwnerChoseSince(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	f.ca.SetFail("Order", errors.New("not now"))
	f.compose.set("other", "9000", "http")
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", "", true, ""); err != nil {
		t.Fatal(err)
	}
	f.compose.remove("jellyfin")
	var edited atomic.Bool // the owner points the domain at an app that is there while the pass looks
	f.compose.onList = func() {
		if edited.CompareAndSwap(false, true) {
			if err := f.d.Edit(ctx, "app.example.com", "other", "", nil); err != nil {
				t.Error(err)
			}
		}
	}
	f.d.pass(ctx)
	v, err := f.d.View(true)
	if err != nil {
		t.Fatal(err)
	}
	if e := v.Domains[0].Error; strings.Contains(e, "jellyfin") {
		t.Fatalf("a domain on the app chosen says: %s", e)
	}
}

func TestPortsPublishedOnAnotherAddressOnlyAreNotTheAppsOnLoopback(t *testing.T) {
	compose := json.RawMessage(`{"services":{"app":{"ports":[
		{"published":"8080"},
		{"host_ip":"0.0.0.0","published":"8081"},
		{"host_ip":"127.0.0.1","published":"8082"},
		{"host_ip":"192.168.1.10","published":"8083"},
		{"host_ip":"::","published":"8084"},
		{"published":"8085","protocol":"udp"}]}}}`)
	if got := publishedPorts(compose); !slices.Equal(got, []string{"8080", "8081", "8082"}) {
		t.Fatalf("published on loopback: %v", got)
	}
}

func TestTheProbeReachesTheAddressesCheckedOnly(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "token.key") }))
	t.Cleanup(app.Close)
	_, port, _ := net.SplitHostPort(app.Listener.Addr().String())
	url := "http://box.invalid:" + port + "/.well-known/acme-challenge/token" // a name DNS does not answer
	if got, err := fetchPlain(context.Background(), url, []net.IP{net.ParseIP("127.0.0.1")}); err != nil || got != "token.key" {
		t.Fatalf("the address checked was not reached: %q, %v", got, err)
	}
	if _, err := fetchPlain(context.Background(), url, nil); err == nil {
		t.Fatal("no address checked, and the probe reached one")
	}
}

func TestTheProbeConnectsToAddressesThatLeadToTheBoxOnly(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name string
		ips  []string
		own  string
		want []string
	}{
		{"the box's own, beside another local one", []string{"192.168.1.20", "10.0.0.99"}, "192.168.1.20", []string{"192.168.1.20"}},
		{"its public address, beside others", []string{"10.0.0.99", "203.0.113.7", "198.51.100.20"}, "192.168.1.20", []string{"203.0.113.7"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newDomainsFixture(t)
			var ips []net.IP
			for _, s := range c.ips {
				ips = append(ips, net.ParseIP(s))
			}
			f.dns["app.example.com"] = ips
			f.d.OwnAddrs = func() []net.IP { return []net.IP{net.ParseIP(c.own)} }
			var dialed []string
			f.d.Fetch = func(_ context.Context, _ string, reach []net.IP) (string, error) {
				for _, ip := range reach {
					dialed = append(dialed, ip.String())
				}
				return "", errors.New("timeout")
			}
			_ = f.d.precheck(ctx, "app.example.com")
			if !slices.Equal(dialed, c.want) {
				t.Fatalf("the probe would connect to %v, not %v", dialed, c.want)
			}
		})
	}
}

func TestAMoveFoundBeforeAnEditKeepsOffTheTargetTheEditSaved(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	f.ca.SetFail("Order", errors.New("not now"))
	f.compose.set("other", "9000", "http")
	for _, h := range []string{"app.example.com", "other.example.com"} {
		app := map[string]string{"app.example.com": "jellyfin", "other.example.com": "other"}[h]
		if err := f.d.Add(ctx, h, app, "", "", true, ""); err != nil {
			t.Fatal(err)
		}
	}
	f.compose.set("other", "9001", "http") // a move this pass follows
	var edited atomic.Bool
	f.compose.onList = func() {
		if edited.CompareAndSwap(false, true) {
			// meanwhile jellyfin moves, and the owner's edit, on the same app and port, saves where it is now
			f.compose.set("jellyfin", "8097", "http")
			if err := f.d.Edit(ctx, "app.example.com", "jellyfin", "", nil); err != nil {
				t.Error(err)
			}
			f.compose.set("jellyfin", "8096", "http") // what the pass reads is older than the edit
		}
	}
	f.d.pass(ctx)
	got := map[string]string{}
	for _, e := range f.saved(t).Domains {
		got[e.Host] = e.Target
	}
	if got["app.example.com"] != "http://127.0.0.1:8097" || got["other.example.com"] != "http://127.0.0.1:9001" {
		t.Fatalf("targets after the pass: %v", got)
	}
}

func TestAnEditTheGatewayRefusesKeepsWhatTheAppSaid(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	f.ca.SetFail("Order", errors.New("not now"))
	f.compose.set("other", "9000", "http")
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", "", true, ""); err != nil {
		t.Fatal(err)
	}
	f.compose.remove("jellyfin")
	f.d.pass(ctx)
	f.gw.mu.Lock()
	f.gw.status, f.gw.message = http.StatusBadRequest, "no"
	f.gw.mu.Unlock()
	if err := f.d.Edit(ctx, "app.example.com", "other", "", nil); err == nil {
		t.Fatal("an edit the Gateway refused said it was done")
	}
	v, err := f.d.View(true)
	if err != nil {
		t.Fatal(err)
	}
	if e := v.Domains[0].Error; !strings.Contains(e, "jellyfin is not installed") {
		t.Fatalf("the domain still on jellyfin says: %q", e)
	}
}
