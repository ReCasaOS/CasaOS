package share

import (
	"context"
	"errors"
	"net"
	"reflect"
	"slices"
	"testing"
)

func yes() *bool { v := true; return &v }
func no() *bool  { v := false; return &v }

func TestADomainCheckedByDNSIsLocalOnlyByDefault(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	withCloudflare(t, f)
	f.dns["nas.example.com"] = []net.IP{net.ParseIP("192.168.1.5")}
	f.dns["tv.example.com"] = []net.IP{net.ParseIP("203.0.113.7")}

	for _, c := range []struct {
		host, challenge string
		switches        []DomainSwitches
		want            bool
	}{
		{"app.example.com", "", nil, false},          // port 80: the internet reaches it, as before
		{"nas.example.com", ChallengeDNS, nil, true}, // DNS: the name may point home only
		{"tv.example.com", ChallengeDNS, []DomainSwitches{{LocalOnly: no()}}, false},
		{"music.example.org", "", []DomainSwitches{{LocalOnly: yes()}}, true},
	} {
		f.dns[c.host] = append(f.dns[c.host], net.ParseIP("203.0.113.7"))
		if err := f.d.Add(ctx, c.host, "jellyfin", "", c.challenge, true, "", c.switches...); err != nil {
			t.Fatalf("%s: %v", c.host, err)
		}
		i := slices.IndexFunc(f.gw.last(t).Domains, func(d GatewayDomain) bool { return d.Host == c.host })
		if got := f.gw.last(t).Domains[i]; got.LocalOnly != c.want || got.Dashboard {
			t.Errorf("%s pushed %+v, want local_only %v", c.host, got, c.want)
		}
		if dv := f.view(t, c.host); dv.LocalOnly != c.want {
			t.Errorf("%s viewed %+v", c.host, dv)
		}
	}
}

func TestTheLocalOnlySwitchIsTheDomainsOwn(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", "", true, ""); err != nil {
		t.Fatal(err)
	}

	// from anywhere, either way: it is an app's, not the dashboard's
	for _, on := range []bool{true, false, true} {
		if err := f.d.SetLocalOnly(ctx, "App.Example.com.", on, false); err != nil {
			t.Fatal(err)
		}
		// a local-only domain's app goes where only a Gateway that keeps the switch looks
		app := GatewayDomain{Host: "app.example.com", Target: "http://127.0.0.1:8096", Cert: CertLetsEncrypt}
		if on {
			app.Target, app.LocalOnly, app.LocalTarget = "", true, "http://127.0.0.1:8096"
		}
		if got := f.gw.last(t).Domains[0]; got != app {
			t.Fatalf("pushed %+v, want local_only %v", got, on)
		}
		if st := f.saved(t); st.Domains[0].LocalOnly != on {
			t.Fatalf("saved %+v", st.Domains[0])
		}
	}
	if err := f.d.SetLocalOnly(ctx, "tv.example.com", true, true); !errors.Is(err, ErrNoDomain) {
		t.Fatalf("an unknown domain: %v", err)
	}

	// an app change keeps it
	if err := f.d.Edit(ctx, "app.example.com", "jellyfin", "8920", nil); err != nil {
		t.Fatal(err)
	}
	if got := f.gw.last(t).Domains[0]; !got.LocalOnly || got.Target != "" || got.LocalTarget != "http://127.0.0.1:8920" {
		t.Fatalf("after an edit: %+v", got)
	}
}

func TestTheDashboardsOwnName(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	sh := New(t.TempDir())
	if err := saveState(sh.statePath(), State{Name: "box", Host: "box.recasaos.link"}); err != nil {
		t.Fatal(err)
	}
	f.d.Share = sh
	f.dns["nas.example.com"] = f.dns["app.example.com"]
	dash := DomainSwitches{Dashboard: true}

	for _, c := range []struct {
		name, host, app, port string
		want                  error
	}{
		{"with an app", "nas.example.com", "jellyfin", "", ErrDashboardNoApp},
		{"with a port", "nas.example.com", "", "8096", ErrDashboardNoApp},
		{"a name of public sharing", "box.recasaos.link", "", "", ErrDomainShared},
		{"under the name of public sharing", "admin.box.recasaos.link", "", "", ErrDomainShared},
	} {
		if err := f.d.Add(ctx, c.host, c.app, c.port, "", true, "", dash); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
	if f.gw.pushed() != 0 {
		t.Fatalf("a refused name was pushed: %+v", f.gw.last(t))
	}

	// the name the owner opens the dashboard by: it takes nothing over
	if err := f.d.Add(ctx, "NAS.example.com", "", "", "", true, "nas.example.com:443", dash); err != nil {
		t.Fatal(err)
	}
	if got := f.gw.last(t); len(got.Domains) != 1 || got.Domains[0] != (GatewayDomain{Host: "nas.example.com", Cert: CertLetsEncrypt, Dashboard: true}) || got.DashboardPublic {
		t.Fatalf("pushed %+v", got)
	}
	if err := f.d.Add(ctx, "box.example.com", "", "", "", true, "", dash); !errors.Is(err, ErrDashboardHasName) {
		t.Fatalf("a second name: %v", err)
	}
	// an app's domain on the name the dashboard is opened by is still refused
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", "", true, "app.example.com", DomainSwitches{}); !errors.Is(err, ErrDomainDashboard) {
		t.Fatalf("an app on the dashboard's name: %v", err)
	}

	// an edit changes its check only: no app, ever
	if err := f.d.Edit(ctx, "nas.example.com", "jellyfin", "", nil); !errors.Is(err, ErrDashboardNoApp) {
		t.Fatalf("an app given to the dashboard's name: %v", err)
	}
	if err := f.d.Edit(ctx, "nas.example.com", "", "", nil); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", "", true, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Edit(ctx, "app.example.com", "", "", nil); !errors.Is(err, ErrUnknownApp) {
		t.Fatalf("an app's domain given no app: %v", err)
	}

	// local-only: not from outside, where the owner may be using it; opening it again cuts nobody off
	if err := f.d.SetLocalOnly(ctx, "nas.example.com", true, false); !errors.Is(err, ErrNotLocal) {
		t.Fatalf("local-only from outside: %v", err)
	}
	if err := f.d.SetLocalOnly(ctx, "nas.example.com", true, true); err != nil {
		t.Fatal(err)
	}
	if err := f.d.SetLocalOnly(ctx, "nas.example.com", false, false); err != nil {
		t.Fatal(err)
	}

	// the pass gets its certificate as any domain's, and finds no app missing
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if dv := f.view(t, "nas.example.com"); !dv.Dashboard || dv.State != "valid" || dv.Error != "" || dv.App != "" {
		t.Fatalf("after the pass: %+v", dv)
	}
	if v, _ := f.d.View(true); v.DashboardHost != "nas.example.com" {
		t.Fatalf("the view names %q", v.DashboardHost)
	}
	f.compose.mu.Lock()
	f.compose.apps = map[string]Installed{}
	f.compose.mu.Unlock()
	f.advance(appsGoneAfter)
	for range 2 {
		if err := f.d.pass(ctx); err != nil {
			t.Fatal(err)
		}
		f.advance(appsGoneAfter)
	}
	if dv := f.view(t, "nas.example.com"); dv.Error != "" {
		t.Fatalf("the dashboard's name lost an app: %+v", dv)
	}
	if dv := f.view(t, "app.example.com"); dv.Error == "" {
		t.Fatalf("the app's domain did not say its app is gone: %+v", dv)
	}

	// removed, another name may take its place
	if err := f.d.Remove(ctx, "nas.example.com"); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Add(ctx, "box.example.com", "", "", "", true, "", dash); err != nil {
		t.Fatal(err)
	}
}

func TestANameNeverMovesBetweenTheDashboardAndAnApp(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	f.dns["nas.example.com"] = f.dns["app.example.com"]
	f.dns["box.example.com"] = f.dns["app.example.com"]
	dash := DomainSwitches{Dashboard: true}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	// the dashboard's own name, once removed, never goes to an app; it may be the dashboard's again
	must(f.d.Add(ctx, "nas.example.com", "", "", "", true, "", dash))
	must(f.d.Remove(ctx, "nas.example.com"))
	if err := f.d.Add(ctx, "nas.example.com", "jellyfin", "", "", true, ""); !errors.Is(err, ErrNameWasDashboard) {
		t.Fatalf("an app on a former dashboard name: %v", err)
	}
	must(f.d.Add(ctx, "nas.example.com", "", "", "", true, "", dash))
	must(f.d.Remove(ctx, "nas.example.com"))

	// an app's domain, once removed, never becomes the dashboard's name; it may serve an app again
	must(f.d.Add(ctx, "app.example.com", "jellyfin", "", "", true, "box.example.com:443"))
	must(f.d.Remove(ctx, "app.example.com"))
	if err := f.d.Add(ctx, "app.example.com", "", "", "", true, "", dash); !errors.Is(err, ErrNameWasApp) {
		t.Fatalf("the dashboard on a former app name: %v", err)
	}
	must(f.d.Add(ctx, "app.example.com", "jellyfin", "", "", true, ""))

	// the name the owner opened the dashboard by to add a domain never goes to an app either; an address is no name
	if err := f.d.Add(ctx, "box.example.com", "jellyfin", "", "", true, "192.168.1.5"); !errors.Is(err, ErrNameWasDashboard) {
		t.Fatalf("an app on the name the dashboard was opened by: %v", err)
	}
	st := f.saved(t)
	if !reflect.DeepEqual(st.DashboardNames, []string{"nas.example.com", "box.example.com"}) || !reflect.DeepEqual(st.AppNames, []string{"app.example.com"}) {
		t.Fatalf("saved names: dashboard %v, apps %v", st.DashboardNames, st.AppNames)
	}
	f.gw.mu.Lock()
	defer f.gw.mu.Unlock()
	for _, g := range f.gw.pushes {
		for _, d := range g.Domains {
			if d.Host == "box.example.com" || d.Host == "nas.example.com" && !d.Dashboard || d.Host == "app.example.com" && d.Dashboard {
				t.Fatalf("a name moved between the dashboard and an app: %+v", d)
			}
		}
	}
}

func TestTheDashboardsOwnNameAddedFromOutsideIsNotLocalOnly(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	withCloudflare(t, f)

	// from outside, local-only would cut the owner off a name they may be opening the dashboard by
	if err := f.d.Add(ctx, "box.example.com", "", "", ChallengeDNS, false, "box.example.com", DomainSwitches{Dashboard: true, LocalOnly: yes()}); !errors.Is(err, ErrNotLocal) {
		t.Fatalf("asked local-only from outside: %v", err)
	}
	if err := f.d.Add(ctx, "box.example.com", "", "", ChallengeDNS, false, "box.example.com", DomainSwitches{Dashboard: true}); err != nil {
		t.Fatal(err)
	}
	if got := f.gw.last(t); got.Domains[0].LocalOnly || !got.DashboardPublic {
		t.Fatalf("added from outside: %+v", got)
	}

	// an app's domain added from outside keeps the default: it cuts nobody off the dashboard
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", ChallengeDNS, false, "box.example.com"); err != nil {
		t.Fatal(err)
	}
	if got := f.gw.last(t).Domains[1]; !got.LocalOnly {
		t.Fatalf("an app's domain by DNS from outside: %+v", got)
	}
}

func TestAnOlderGatewayNeverServesALocalOnlyDomainToEveryone(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	f.ca.SetFail("Order", errors.New("not now")) // this test is about the lists
	f.dns["tv.example.com"] = f.dns["app.example.com"]
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", "", true, ""); err != nil {
		t.Fatal(err)
	}
	f.gw.mu.Lock()
	f.gw.old = true
	f.gw.mu.Unlock()

	// every list is sent so that a Gateway reading neither switch serves no app by a switched name
	noAppBehindASwitch := func() {
		t.Helper()
		f.gw.mu.Lock()
		defer f.gw.mu.Unlock()
		for _, c := range f.gw.pushes {
			for _, d := range c.Domains {
				if (d.LocalOnly || d.Dashboard) && d.Target != "" {
					t.Fatalf("an older Gateway would serve %+v", d)
				}
			}
		}
	}
	plain := GatewayDomains{Domains: []GatewayDomain{{Host: "app.example.com", Target: "http://127.0.0.1:8096", Cert: CertLetsEncrypt}}}

	// a change that sets a switch anew is refused, and the Gateway gets the saved list back
	for _, sw := range []DomainSwitches{{LocalOnly: yes()}, {Dashboard: true}} {
		app := "jellyfin"
		if sw.Dashboard {
			app = ""
		}
		if err := f.d.Add(ctx, "tv.example.com", app, "", "", true, "", sw); !errors.Is(err, ErrGatewayNoSwitches) {
			t.Fatalf("%+v: %v", sw, err)
		}
		if got := f.gw.last(t); !reflect.DeepEqual(got, plain) {
			t.Fatalf("%+v: the older Gateway kept %+v", sw, got)
		}
		if st := f.saved(t); len(st.Domains) != 1 {
			t.Fatalf("%+v saved: %+v", sw, st)
		}
	}
	if err := f.d.SetLocalOnly(ctx, "app.example.com", true, true); !errors.Is(err, ErrGatewayNoSwitches) {
		t.Fatalf("the switch on an older Gateway: %v", err)
	}
	if got := f.gw.last(t); !reflect.DeepEqual(got, plain) {
		t.Fatalf("the older Gateway kept %+v", got)
	}

	// a list saved under a newer Gateway, which was then replaced by an older one: the pass goes on, the switched
	// domain without its app, the others following their apps
	if err := f.d.save(DomainsState{Domains: []DomainEntry{
		{Host: "app.example.com", App: "jellyfin", Cert: CertLetsEncrypt, Target: "http://127.0.0.1:8096", LocalOnly: true},
		{Host: "tv.example.com", App: "jellyfin", Cert: CertLetsEncrypt, Target: "http://127.0.0.1:8096"},
	}}); err != nil {
		t.Fatal(err)
	}
	f.compose.set("jellyfin", "8097", "http")
	if err := f.d.pass(ctx); err != nil {
		t.Fatalf("the pass: %v", err)
	}
	got := f.gw.last(t).Domains
	if got[0].Target != "" || got[0].LocalTarget != "http://127.0.0.1:8097" || got[1].Target != "http://127.0.0.1:8097" {
		t.Fatalf("the older Gateway got %+v", got)
	}
	if st := f.saved(t); st.Domains[1].Target != "http://127.0.0.1:8097" || !st.Domains[0].LocalOnly {
		t.Fatalf("saved: %+v", st)
	}

	// what takes a switch off, or a switched domain away, goes through: the dashboard's own name too, which keeps
	// its other switch
	if err := f.d.save(DomainsState{Domains: append(f.saved(t).Domains,
		DomainEntry{Host: "box.example.com", Cert: CertLetsEncrypt, Dashboard: true, LocalOnly: true})}); err != nil {
		t.Fatal(err)
	}
	if err := f.d.SetLocalOnly(ctx, "box.example.com", false, true); err != nil {
		t.Fatalf("the dashboard's name made open on an older Gateway: %v", err)
	}
	if st := f.saved(t); !st.Domains[2].Dashboard || st.Domains[2].LocalOnly {
		t.Fatalf("saved: %+v", st.Domains[2])
	}
	if err := f.d.Remove(ctx, "box.example.com"); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Remove(ctx, "tv.example.com"); err != nil {
		t.Fatal(err)
	}
	if err := f.d.SetLocalOnly(ctx, "app.example.com", false, true); err != nil {
		t.Fatal(err)
	}
	if got := f.gw.last(t); !reflect.DeepEqual(got, GatewayDomains{Domains: []GatewayDomain{{Host: "app.example.com", Target: "http://127.0.0.1:8097", Cert: CertLetsEncrypt}}}) {
		t.Fatalf("switched off: %+v", got)
	}
	noAppBehindASwitch()
}

func TestANameUnderAWildcardKeepsLot3sRules(t *testing.T) {
	ctx := context.Background()
	f, _ := wildcardFixture(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	// checked by DNS, as its wildcard is: local-only by default, its app where an older Gateway does not look
	must(f.d.AddUnderWildcard(ctx, "jellyfin.home.example.com", "jellyfin", "", true, ""))
	got := f.gw.last(t).Domains[0]
	if got != (GatewayDomain{Host: "jellyfin.home.example.com", Cert: CertWildcard, Wildcard: "home.example.com", LocalOnly: true, LocalTarget: "http://127.0.0.1:8096"}) {
		t.Fatalf("pushed %+v", got)
	}
	no := false
	must(f.d.AddUnderWildcard(ctx, "nextcloud.home.example.com", "nextcloud", "", true, "", DomainSwitches{LocalOnly: &no}))
	if got := f.gw.last(t).Domains[1]; got.LocalOnly || got.Target == "" || got.Wildcard != "home.example.com" {
		t.Fatalf("pushed %+v", got)
	}

	// the dashboard's own name takes a certificate of its own
	if err := f.d.AddUnderWildcard(ctx, "box.home.example.com", "", "", true, "", DomainSwitches{Dashboard: true}); !errors.Is(err, ErrDashboardWildcard) {
		t.Fatalf("the dashboard's name under a wildcard: %v", err)
	}
	must(f.d.Add(ctx, "box.home.example.com", "", "", ChallengeDNS, true, "", DomainSwitches{Dashboard: true}))

	// a name never moves between the dashboard and an app, under a wildcard too
	must(f.d.Remove(ctx, "box.home.example.com"))
	if err := f.d.AddUnderWildcard(ctx, "box.home.example.com", "jellyfin", "", true, ""); !errors.Is(err, ErrNameWasDashboard) {
		t.Fatalf("an app under a wildcard on a former dashboard name: %v", err)
	}
	must(f.d.Remove(ctx, "nextcloud.home.example.com"))
	if err := f.d.Add(ctx, "nextcloud.home.example.com", "", "", ChallengeDNS, true, "", DomainSwitches{Dashboard: true}); !errors.Is(err, ErrNameWasApp) {
		t.Fatalf("the dashboard on a former app name under a wildcard: %v", err)
	}
	must(f.d.AddUnderWildcard(ctx, "nextcloud.home.example.com", "nextcloud", "", true, ""))
}
