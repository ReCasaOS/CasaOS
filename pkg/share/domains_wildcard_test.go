package share

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// wildcardFixture is the domains fixture with Cloudflare holding example.com, and two apps.
func wildcardFixture(t *testing.T) (*domainsFixture, *fakeCloudflare) {
	t.Helper()
	f := newDomainsFixture(t)
	cf := withCloudflare(t, f)
	f.compose.set("nextcloud", "8080", "http")
	return f, cf
}

func (f *domainsFixture) wildcardView(t *testing.T, parent string) DomainView {
	t.Helper()
	v, err := f.d.View(true)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range v.Wildcards {
		if w.Host == "*."+parent {
			return w
		}
	}
	t.Fatalf("*.%s is not in the view: %+v", parent, v.Wildcards)
	return DomainView{}
}

func TestDomainsUnderAWildcardShareOneCertificate(t *testing.T) {
	ctx := context.Background()
	f, cf := wildcardFixture(t)

	if err := f.d.AddUnderWildcard(ctx, "Jellyfin.Home.Example.com.", "jellyfin", "", true, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.d.AddUnderWildcard(ctx, "nextcloud.home.example.com", "nextcloud", "", true, ""); err != nil {
		t.Fatal(err)
	}
	st := f.saved(t)
	if len(st.Wildcards) != 1 || st.Wildcards[0] != "home.example.com" {
		t.Fatalf("wildcards saved: %v", st.Wildcards)
	}
	for _, e := range st.Domains {
		if e.Wildcard != "home.example.com" || e.Challenge != ChallengeDNS || e.Cert != CertLetsEncrypt {
			t.Fatalf("saved: %+v", e)
		}
	}
	for _, g := range f.gw.last(t).Domains {
		if g.Cert != CertWildcard || g.Wildcard != "home.example.com" {
			t.Fatalf("pushed: %+v", g)
		}
	}

	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	want := `Order:*.home.example.com DNS01:authz-1 cf:add _acme-challenge.home.example.com "txt-value-1" Accept cf:delete _acme-challenge.home.example.com Finalize csr:*.home.example.com`
	if got := f.log.joined(); !strings.Contains(got, want) || strings.Count(got, "Order:") != 1 {
		t.Fatalf("calls:\n got %s\nwant once %s", got, want)
	}
	if cf.left() != 0 {
		t.Fatalf("records left at Cloudflare: %v", cf.records)
	}
	file := filepath.Join(f.d.Root, "var/lib/casaos/tls/domains", "_wildcard.home.example.com.acme.pem")
	if leaf := readLeaf(file); leaf == nil || len(leaf.DNSNames) != 1 || leaf.DNSNames[0] != "*.home.example.com" {
		t.Fatalf("the wildcard's file: %v", leaf)
	}

	// the next passes keep it: no second order
	for range 2 {
		if err := f.d.pass(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(f.log.joined(), "Order:"); n != 1 {
		t.Fatalf("%d orders for one wildcard: %s", n, f.log.joined())
	}

	for _, host := range []string{"jellyfin.home.example.com", "nextcloud.home.example.com"} {
		if dv := f.view(t, host); dv.State != "valid" || dv.Wildcard != "home.example.com" || dv.Error != "" {
			t.Fatalf("%s: %+v", host, dv)
		}
	}
	if w := f.wildcardView(t, "home.example.com"); w.State != "valid" || w.Challenge != ChallengeDNS {
		t.Fatalf("the wildcard: %+v", w)
	}

	// renewed once, for both, within 30 days of the end
	f.advance(61 * 24 * time.Hour)
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(f.log.joined(), "Order:*.home.example.com"); n != 2 || strings.Contains(f.log.joined(), "Order:jellyfin") {
		t.Fatalf("renewal: %s", f.log.joined())
	}
}

func TestAWildcardNeedsAParentOfItsOwn(t *testing.T) {
	ctx := context.Background()
	f, _ := wildcardFixture(t)
	if err := f.d.AddUnderWildcard(ctx, "example.com", "jellyfin", "", true, ""); !errors.Is(err, ErrBadWildcard) {
		t.Fatalf("*.com: %v", err)
	}
	l := strings.Repeat("a", 63)
	long := l + "." + l + "." + l + "." + strings.Repeat("b", 45) // _wildcard.<it>.acme.pem would be 256 bytes
	if err := f.d.AddUnderWildcard(ctx, "x."+long, "jellyfin", "", true, ""); !errors.Is(err, ErrBadWildcard) {
		t.Fatalf("a parent of %d characters: %v", len(long), err)
	}
	if err := f.d.AddUnderWildcard(ctx, "app.example.net", "jellyfin", "", true, ""); err == nil || !strings.Contains(err.Error(), "sees no zone") {
		t.Fatalf("a zone the token does not see: %v", err)
	}
	if st := f.saved(t); len(st.Domains) != 0 || len(st.Wildcards) != 0 {
		t.Fatalf("saved: %+v", st)
	}

	// no token at all
	if err := f.d.RemoveCloudflareToken(); err != nil {
		t.Fatal(err)
	}
	if err := f.d.AddUnderWildcard(ctx, "app.example.com", "jellyfin", "", true, ""); !errors.Is(err, ErrNoDNSToken) {
		t.Fatalf("without a token: %v", err)
	}
}

func TestAWildcardStaysAfterItsLastDomainUntilTheOwnerRemovesIt(t *testing.T) {
	ctx := context.Background()
	f, cf := wildcardFixture(t)
	if err := f.d.AddUnderWildcard(ctx, "jellyfin.home.example.com", "jellyfin", "", true, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	file := f.d.certPath("*.home.example.com", false)

	if err := f.d.RemoveWildcard(ctx, "home.example.com"); !errors.Is(err, ErrWildcardInUse) {
		t.Fatalf("removing a wildcard in use: %v", err)
	}
	if err := f.d.Remove(ctx, "jellyfin.home.example.com"); err != nil {
		t.Fatal(err)
	}
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("the wildcard's file went with its last domain: %v", err)
	}
	if w := f.wildcardView(t, "home.example.com"); w.State != "valid" {
		t.Fatalf("kept: %+v", w)
	}

	// the token stays while the wildcard needs it; a new one must see its zone
	if err := f.d.RemoveCloudflareToken(); !errors.Is(err, ErrDNSInUse) {
		t.Fatalf("removing the token a wildcard renews with: %v", err)
	}
	cf.mu.Lock()
	zones := cf.zones
	cf.token, cf.zones = "other-token-0123456789", zones[1:] // example.org only
	cf.mu.Unlock()
	if err := f.d.SetCloudflareToken(ctx, "other-token-0123456789"); err == nil || !strings.Contains(err.Error(), "*.home.example.com") {
		t.Fatalf("a token that does not see the wildcard's zone: %v", err)
	}
	cf.mu.Lock()
	cf.token, cf.zones = testToken, zones
	cf.mu.Unlock()

	// kept means renewed
	f.advance(61 * 24 * time.Hour)
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(f.log.joined(), "Order:*.home.example.com"); n != 2 {
		t.Fatalf("a kept wildcard was not renewed: %s", f.log.joined())
	}

	if err := f.d.RemoveWildcard(ctx, "*.Home.example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the wildcard's file after its removal: %v", err)
	}
	if st := f.saved(t); len(st.Wildcards) != 0 {
		t.Fatalf("saved: %+v", st)
	}
	if err := f.d.RemoveWildcard(ctx, "home.example.com"); !errors.Is(err, ErrNoWildcard) {
		t.Fatalf("removing it twice: %v", err)
	}
	if err := f.d.RemoveCloudflareToken(); err != nil {
		t.Fatalf("no domain, no wildcard: %v", err)
	}
}

func TestADomainUnderAWildcardKeepsItThroughAnImportAndAnEdit(t *testing.T) {
	ctx := context.Background()
	f, _ := wildcardFixture(t)
	if err := f.d.AddUnderWildcard(ctx, "app.home.example.com", "jellyfin", "", true, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Import(ctx, "app.home.example.com", "CERT", "KEY"); err != nil {
		t.Fatal(err)
	}
	if g := f.gw.last(t).Domains[0]; g.Cert != CertImported || g.Wildcard != "" {
		t.Fatalf("an import is the domain's own: %+v", g)
	}
	if dv := f.view(t, "app.home.example.com"); dv.Wildcard != "home.example.com" || dv.Cert != CertImported {
		t.Fatalf("an import keeps its wildcard, which Back to Let's Encrypt returns it to: %+v", dv)
	}
	if err := f.d.UseLetsEncrypt(ctx, "app.home.example.com"); err != nil {
		t.Fatal(err)
	}
	if g := f.gw.last(t).Domains[0]; g.Cert != CertWildcard || g.Wildcard != "home.example.com" {
		t.Fatalf("back from the import: %+v", g)
	}
	if err := f.d.Edit(ctx, "app.home.example.com", "nextcloud", "", nil); err != nil {
		t.Fatal(err)
	}
	// checked by DNS, a name under a wildcard is local-only by default: its app travels in local_target
	if g := f.gw.last(t).Domains[0]; g.Cert != CertWildcard || !g.LocalOnly || g.LocalTarget != "http://127.0.0.1:8080" {
		t.Fatalf("after an edit: %+v", g)
	}
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.log.joined(); strings.Contains(got, "Order:app.") || !strings.Contains(got, "Order:*.home.example.com") {
		t.Fatalf("a domain under a wildcard asked for its own: %s", got)
	}
}

func TestRetryOfADomainUnderAWildcardRetriesTheWildcard(t *testing.T) {
	ctx := context.Background()
	f, _ := wildcardFixture(t)
	if err := f.d.AddUnderWildcard(ctx, "app.home.example.com", "jellyfin", "", true, ""); err != nil {
		t.Fatal(err)
	}
	f.ca.SetFail("Accept", errors.New("the CA said no"))
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	dv := f.view(t, "app.home.example.com")
	if dv.Error == "" || dv.NextTry == nil || !dv.NextTry.Equal(*f.wildcardView(t, "home.example.com").NextTry) {
		t.Fatalf("the domain says what its wildcard says: %+v", dv)
	}
	if want := f.clock().Add(retryMin); !dv.NextTry.Equal(want) {
		t.Fatalf("next try %v, want %v", dv.NextTry, want)
	}

	if err := f.d.Retry("app.home.example.com"); err != nil {
		t.Fatal(err)
	}
	if got, want := *f.wildcardView(t, "home.example.com").NextTry, f.clock().Add(retryFloor); !got.Equal(want) {
		t.Fatalf("after a retry: %v, want %v", got, want)
	}
	if err := f.d.Retry("*.home.example.com"); err != nil {
		t.Fatalf("the wildcard itself: %v", err)
	}
	if err := f.d.Retry("*.other.example.com"); !errors.Is(err, ErrNoDomain) {
		t.Fatalf("an unknown wildcard: %v", err)
	}
}

func TestAnOlderGatewayRefusingAWildcardSaysUpdate(t *testing.T) {
	ctx := context.Background()
	f, _ := wildcardFixture(t)
	// the words of the Gateway released before wildcards (CasaOS-Gateway service/domains.go)
	f.gw.status = http.StatusBadRequest
	f.gw.message = `invalid domains: app.home.example.com: cert is "wildcard", not letsencrypt or imported`
	if err := f.d.AddUnderWildcard(ctx, "app.home.example.com", "jellyfin", "", true, ""); !errors.Is(err, ErrGatewayNoWildcard) {
		t.Fatalf("an older Gateway: %v", err)
	}
	if st := f.saved(t); len(st.Domains) != 0 || len(st.Wildcards) != 0 {
		t.Fatalf("saved on an older Gateway: %+v", st)
	}
}

func TestADomainUnderAWildcardSaysItsOwnAppIsGone(t *testing.T) {
	ctx := context.Background()
	f, _ := wildcardFixture(t)
	for _, d := range [][2]string{{"jellyfin.home.example.com", "jellyfin"}, {"nextcloud.home.example.com", "nextcloud"}} {
		if err := f.d.AddUnderWildcard(ctx, d[0], d[1], "", true, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	f.compose.remove("jellyfin") // nextcloud is still listed
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if dv := f.view(t, "jellyfin.home.example.com"); dv.Error != "the app jellyfin is not installed" || dv.State != "valid" {
		t.Fatalf("the domain whose app is gone: %+v", dv)
	}
	if dv := f.view(t, "nextcloud.home.example.com"); dv.Error != "" || dv.State != "valid" {
		t.Fatalf("its sibling: %+v", dv)
	}
	if w := f.wildcardView(t, "home.example.com"); w.Error != "" {
		t.Fatalf("the wildcard took the app's error: %+v", w)
	}
}

func TestADomainUnderAWildcardStaysCheckedByDNS(t *testing.T) {
	ctx := context.Background()
	f, _ := wildcardFixture(t)
	if err := f.d.AddUnderWildcard(ctx, "jellyfin.home.example.com", "jellyfin", "", true, ""); err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"", "http"} {
		if err := f.d.Edit(ctx, "jellyfin.home.example.com", "nextcloud", "", &c); !errors.Is(err, ErrWildcardByDNS) {
			t.Fatalf("challenge %q: %v", c, err)
		}
	}
	if e := f.saved(t).Domains[0]; e.App != "jellyfin" || e.Challenge != ChallengeDNS || e.Wildcard != "home.example.com" {
		t.Fatalf("saved after the refusals: %+v", e)
	}
	dns := ChallengeDNS
	if err := f.d.Edit(ctx, "jellyfin.home.example.com", "nextcloud", "", &dns); err != nil {
		t.Fatal(err)
	}
	if e := f.saved(t).Domains[0]; e.App != "nextcloud" || e.Wildcard != "home.example.com" {
		t.Fatalf("saved after the edit: %+v", e)
	}
}

func TestRemovingAWildcardLetsAnImportedDomainGo(t *testing.T) {
	ctx := context.Background()
	f, _ := wildcardFixture(t)
	if err := f.d.AddUnderWildcard(ctx, "app.home.example.com", "jellyfin", "", true, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.d.RemoveWildcard(ctx, "home.example.com"); !errors.Is(err, ErrWildcardInUse) {
		t.Fatalf("a wildcard that serves a domain: %v", err)
	}
	if err := f.d.Import(ctx, "app.home.example.com", "CERT", "KEY"); err != nil {
		t.Fatal(err)
	}
	if err := f.d.RemoveWildcard(ctx, "home.example.com"); err != nil {
		t.Fatalf("a wildcard that serves no domain: %v", err)
	}
	if st := f.saved(t); len(st.Wildcards) != 0 || st.Domains[0].Wildcard != "" || st.Domains[0].Cert != CertImported || st.Domains[0].Challenge != ChallengeDNS {
		t.Fatalf("saved: %+v", st)
	}
	if dv := f.view(t, "app.home.example.com"); dv.Wildcard != "" {
		t.Fatalf("the view still says a wildcard takes it back: %+v", dv)
	}
	if err := f.d.UseLetsEncrypt(ctx, "app.home.example.com"); err != nil {
		t.Fatal(err)
	}
	if g := f.gw.last(t).Domains[0]; g.Cert != CertLetsEncrypt || g.Wildcard != "" {
		t.Fatalf("back from the import: %+v", g)
	}
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.log.joined(); !strings.Contains(got, "Order:app.home.example.com") || strings.Contains(got, "Order:*.") {
		t.Fatalf("calls: %s", got)
	}
}

func TestAnOlderGatewayDoesNotStopTheRenewals(t *testing.T) {
	ctx := context.Background()
	f, _ := wildcardFixture(t)
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", ChallengeDNS, true, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.d.AddUnderWildcard(ctx, "tv.home.example.com", "nextcloud", "", true, ""); err != nil {
		t.Fatal(err)
	}
	// the Gateway is replaced by one released before wildcards: it keeps the list it took before
	f.gw.status = http.StatusBadRequest
	f.gw.message = `invalid domains: tv.home.example.com: cert is "wildcard", not letsencrypt or imported`
	if err := f.d.pass(ctx); !errors.Is(err, ErrGatewayNoWildcard) {
		t.Fatalf("the pass says: %v", err)
	}
	if got := f.log.joined(); !strings.Contains(got, "Order:app.example.com") {
		t.Fatalf("a domain of its own was not renewed behind an older Gateway: %s", got)
	}
}

func TestAParentItsDomainsNameIsKept(t *testing.T) {
	ctx := context.Background()
	f, _ := wildcardFixture(t)
	if err := f.d.AddUnderWildcard(ctx, "app.home.example.com", "jellyfin", "", true, ""); err != nil {
		t.Fatal(err)
	}
	// a file edited by hand, or partly restored: the domain names its parent, the list of wildcards does not
	st := f.saved(t)
	st.Wildcards = nil
	data, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.d.path(), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.log.joined(); !strings.Contains(got, "Order:*.home.example.com") {
		t.Fatalf("the parent a domain names was not issued: %s", got)
	}
	if w := f.wildcardView(t, "home.example.com"); w.State != "valid" {
		t.Fatalf("its card: %+v", w)
	}
}

func TestASavedTokenEndsTheBackoffOfAWildcard(t *testing.T) {
	ctx := context.Background()
	f, cf := wildcardFixture(t)
	if err := f.d.AddUnderWildcard(ctx, "app.home.example.com", "jellyfin", "", true, ""); err != nil {
		t.Fatal(err)
	}
	cf.mu.Lock()
	cf.denyEdit = true
	cf.mu.Unlock()
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if w := f.wildcardView(t, "home.example.com"); w.NextTry == nil || !w.NextTry.Equal(f.clock().Add(time.Hour)) || !strings.Contains(w.Error, "the token cannot edit the DNS of example.com") {
		t.Fatalf("after a token without DNS Edit: %+v", w)
	}
	cf.mu.Lock()
	cf.denyEdit = false
	cf.mu.Unlock()
	if err := f.d.SetCloudflareToken(ctx, testToken); err != nil {
		t.Fatal(err)
	}
	if w := f.wildcardView(t, "home.example.com"); w.NextTry == nil || !w.NextTry.Equal(f.clock().Add(retryFloor)) {
		t.Fatalf("after the token was saved again: %+v", w)
	}
}

func TestAWildcardClearsTheBoxsLeftRecordsAtItsParent(t *testing.T) {
	ctx := context.Background()
	f, cf := wildcardFixture(t)
	if err := f.d.AddUnderWildcard(ctx, "app.home.example.com", "jellyfin", "", true, ""); err != nil {
		t.Fatal(err)
	}
	cf.mu.Lock()
	cf.records["left"] = cfRecord{ID: "left", Type: "TXT", Name: "_acme-challenge.home.example.com", Content: `"old"`, Comment: cfMark}
	cf.records["owner"] = cfRecord{ID: "owner", Type: "TXT", Name: "_acme-challenge.home.example.com", Content: `"theirs"`}
	cf.mu.Unlock()
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if w := f.wildcardView(t, "home.example.com"); w.State != "valid" {
		t.Fatalf("the wildcard: %+v", w)
	}
	cf.mu.Lock()
	defer cf.mu.Unlock()
	if _, ok := cf.records["owner"]; !ok || len(cf.records) != 1 {
		t.Fatalf("records after the wildcard's attempt: %+v", cf.records)
	}
}

func TestAnEditSendingDNSChecksTheWildcardsParent(t *testing.T) {
	ctx := context.Background()
	f, cf := wildcardFixture(t)
	cf.mu.Lock() // a zone of the domain's own name, not active: the parent's zone is the one Let's Encrypt checks
	cf.zones = append(cf.zones, cfZone{ID: "zone-own", Name: "app.home.example.com", NameServers: []string{"ada.ns.cloudflare.com"}, Status: "pending"})
	cf.mu.Unlock()
	if err := f.d.AddUnderWildcard(ctx, "app.home.example.com", "jellyfin", "", true, ""); err != nil {
		t.Fatal(err)
	}
	dns := ChallengeDNS
	if err := f.d.Edit(ctx, "app.home.example.com", "nextcloud", "", &dns); err != nil {
		t.Fatalf("an edit sending DNS: %v", err)
	}
	if e := f.saved(t).Domains[0]; e.App != "nextcloud" || e.Wildcard != "home.example.com" {
		t.Fatalf("saved: %+v", e)
	}
}

func TestAnEditCheckedAtAParentRemovedMeanwhileSaysTryAgain(t *testing.T) {
	ctx := context.Background()
	f, cf := wildcardFixture(t)
	if err := f.d.AddUnderWildcard(ctx, "app.home.example.com", "jellyfin", "", true, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Import(ctx, "app.home.example.com", "CERT", "KEY"); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	cf.mu.Lock() // another window removes the unused wildcard while the edit is checked at its parent
	cf.onName = func() {
		once.Do(func() {
			if err := f.d.RemoveWildcard(ctx, "home.example.com"); err != nil {
				t.Error(err)
			}
		})
	}
	cf.mu.Unlock()
	dns := ChallengeDNS
	err := f.d.Edit(ctx, "app.home.example.com", "nextcloud", "", &dns)
	if err == nil || !strings.Contains(err.Error(), "changed while it was checked: try again") {
		t.Fatalf("an edit checked at a parent removed meanwhile: %v", err)
	}
	if e := f.saved(t).Domains[0]; e.App != "jellyfin" || e.Wildcard != "" {
		t.Fatalf("saved: %+v", e)
	}
	cf.mu.Lock()
	cf.onName = nil
	cf.mu.Unlock()
	if err := f.d.Edit(ctx, "app.home.example.com", "nextcloud", "", &dns); err != nil {
		t.Fatalf("tried again, at its own name: %v", err)
	}
}
