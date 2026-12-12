package share

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeCloudflare is the part of Cloudflare's API the box calls, in the shapes of its reference
// (developers.cloudflare.com/api/resources/zones/methods/list/ and
// .../dns/subresources/records/methods/{create,list,delete}/): the envelope {success, errors, messages, result},
// zones listed or found by exact name, TXT records made, listed and deleted. It logs what it makes and deletes in
// log, beside the CA's calls.
type fakeCloudflare struct {
	mu        sync.Mutex
	token     string
	zones     []cfZone
	records   map[string]cfRecord
	made      int
	log       *callLog
	denyEdit  bool     // making a record answers 403, code 10000
	denyDrop  bool     // deleting a record answers 403, code 10000
	echo      bool     // a refused token is quoted back in the error, as a careless API might
	asked     []string // the names asked of /zones?name=
	lastToken string   // the token of the last call
	onName    func()   // runs when a zone is asked by name, before the answer
}

func newFakeCloudflare(t *testing.T, log *callLog, token string, zones ...string) *fakeCloudflare {
	c := &fakeCloudflare{token: token, records: map[string]cfRecord{}, log: log}
	for i, z := range zones {
		c.zones = append(c.zones, cfZone{ID: fmt.Sprintf("zone-%d", i+1), Name: z, NameServers: []string{"ada.ns.cloudflare.com", "bob.ns.cloudflare.com"}, Status: "active"})
	}
	server := httptest.NewServer(c)
	t.Cleanup(server.Close)
	t.Setenv("CASAOS_CLOUDFLARE_API", server.URL+"/client/v4")
	return c
}

func (c *fakeCloudflare) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	answer := func(status int, result any, code int, message string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		body := map[string]any{"success": status < 300, "errors": []any{}, "messages": []any{}, "result": result}
		if status >= 300 {
			body["errors"] = []any{map[string]any{"code": code, "message": message}}
		}
		json.NewEncoder(w).Encode(body)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	sent := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	c.lastToken = sent
	if sent != c.token {
		message := "Invalid API Token"
		if c.echo {
			message += " " + sent
		}
		answer(http.StatusBadRequest, nil, 6003, message)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/client/v4")
	switch {
	case r.Method == http.MethodGet && path == "/zones":
		q := r.URL.Query()
		name := q.Get("name")
		if name != "" {
			c.asked = append(c.asked, name)
			if c.onName != nil {
				c.onName()
			}
		}
		found := []cfZone{}
		for _, z := range c.zones {
			if name == "" || z.Name == name {
				found = append(found, z)
			}
		}
		if per, _ := strconv.Atoi(q.Get("per_page")); per > 0 { // the API's pages, the first one when none is named
			page, _ := strconv.Atoi(q.Get("page"))
			lo := min(max(page-1, 0)*per, len(found))
			found = found[lo:min(lo+per, len(found))]
		}
		answer(http.StatusOK, found, 0, "")
	case strings.HasSuffix(path, "/dns_records") && r.Method == http.MethodPost:
		if c.denyEdit {
			answer(http.StatusForbidden, nil, 10000, "Authentication error")
			return
		}
		var rec cfRecord
		json.NewDecoder(r.Body).Decode(&rec)
		for _, old := range c.records {
			if old.Name == rec.Name && old.Content == rec.Content {
				answer(http.StatusBadRequest, nil, 81058, "An identical record already exists.")
				return
			}
		}
		c.made++
		rec.ID = fmt.Sprintf("rec-%d", c.made)
		c.records[rec.ID] = rec
		c.log.add("cf:add " + rec.Name + " " + rec.Content)
		answer(http.StatusOK, rec, 0, "")
	case strings.HasSuffix(path, "/dns_records") && r.Method == http.MethodGet:
		found := []cfRecord{}
		for _, rec := range c.records {
			if rec.Type == r.URL.Query().Get("type") && rec.Name == r.URL.Query().Get("name") {
				found = append(found, rec)
			}
		}
		answer(http.StatusOK, found, 0, "")
	case strings.Contains(path, "/dns_records/") && r.Method == http.MethodDelete:
		if c.denyDrop {
			answer(http.StatusForbidden, nil, 10000, "Authentication error")
			return
		}
		id := path[strings.LastIndex(path, "/")+1:]
		rec, ok := c.records[id]
		if !ok {
			answer(http.StatusNotFound, nil, 81044, "Record does not exist.")
			return
		}
		delete(c.records, id)
		c.log.add("cf:delete " + rec.Name)
		answer(http.StatusOK, map[string]string{"id": id}, 0, "")
	default:
		answer(http.StatusBadRequest, nil, 7003, "No route for the URI")
	}
}

// txt is what the zone's servers answer for name: the records made, unquoted, or NXDOMAIN.
func (c *fakeCloudflare) txt(_ context.Context, _ string, name string) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	name = strings.TrimSuffix(name, ".")
	var values []string
	for _, rec := range c.records {
		if rec.Name == name {
			values = append(values, strings.Trim(rec.Content, `"`))
		}
	}
	if len(values) == 0 {
		return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
	}
	return values, nil
}

func (c *fakeCloudflare) left() int { c.mu.Lock(); defer c.mu.Unlock(); return len(c.records) }

const testToken = "cf-token-Sentinel-0123456789abcdefghij"

// withCloudflare gives the fixture a Cloudflare that holds example.com, whose token the box saved.
func withCloudflare(t *testing.T, f *domainsFixture) *fakeCloudflare {
	t.Helper()
	cf := newFakeCloudflare(t, f.log, testToken, "example.com", "example.org")
	f.d.lookupTXT = cf.txt
	if err := f.d.SetCloudflareToken(context.Background(), " "+testToken+"\n"); err != nil {
		t.Fatal(err)
	}
	return cf
}

func TestADomainGetsItsCertificateByDNS01(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	cf := withCloudflare(t, f)
	// a name on the local network only, port 80 never asked
	f.dns["app.example.com"] = []net.IP{net.ParseIP("192.168.1.50")}
	f.d.Fetch = func(context.Context, string, []net.IP) (string, error) {
		t.Error("port 80 was probed for a domain checked by DNS")
		return "", errors.New("closed")
	}

	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", ChallengeDNS, true, ""); err != nil {
		t.Fatal(err)
	}
	if st := f.saved(t); st.Domains[0].Challenge != ChallengeDNS {
		t.Fatalf("saved: %+v", st.Domains[0])
	}
	if c := f.gw.last(t).Domains[0]; c.Cert != CertLetsEncrypt { // the Gateway gets what it always got
		t.Fatalf("pushed: %+v", c)
	}
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}

	want := `Order:app.example.com DNS01:authz-1 cf:add _acme-challenge.app.example.com "txt-value-1" Accept cf:delete _acme-challenge.app.example.com Finalize csr:app.example.com`
	if got := f.log.joined(); !strings.Contains(got, want) {
		t.Fatalf("calls:\n got %s\nwant ... %s", got, want)
	}
	if calls := strings.Join(f.gw.seen(), " "); strings.Contains(calls, "/challenges/") {
		t.Fatalf("the Gateway was asked to serve a challenge: %s", calls)
	}
	if cf.left() != 0 {
		t.Fatalf("records left at Cloudflare: %v", cf.records)
	}
	dv := f.view(t, "app.example.com")
	if dv.State != "valid" || dv.Challenge != ChallengeDNS || dv.Error != "" {
		t.Fatalf("after the pass: %+v", dv)
	}

	// renewed the same way within 30 days of the end
	f.advance(61 * 24 * time.Hour)
	before := strings.Count(f.log.joined(), "cf:add")
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if strings.Count(f.log.joined(), "cf:add") != before+1 || cf.left() != 0 {
		t.Fatalf("renewal: %s", f.log.joined())
	}
}

func TestTheTXTRecordIsDeletedWhateverHappens(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	cf := withCloudflare(t, f)
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", ChallengeDNS, true, ""); err != nil {
		t.Fatal(err)
	}
	f.ca.SetFail("Accept", errors.New("the CA said no"))
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.log.joined(); !strings.Contains(got, "Accept cf:delete _acme-challenge.app.example.com") || cf.left() != 0 {
		t.Fatalf("calls: %s, left %d", got, cf.left())
	}
	if dv := f.view(t, "app.example.com"); dv.Error == "" || dv.NextTry == nil {
		t.Fatalf("after a refusal: %+v", dv)
	}
}

func TestATokenThatCannotEditTheZoneIsSaidSo(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	cf := withCloudflare(t, f)
	cf.denyEdit = true
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", ChallengeDNS, true, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	dv := f.view(t, "app.example.com")
	if dv.Error != "the token cannot edit the DNS of example.com: it needs Zone Read and DNS Edit on that zone" {
		t.Fatalf("error: %q", dv.Error)
	}
	if strings.Contains(f.log.joined(), "Accept") {
		t.Fatalf("the CA was asked to validate a record never made: %s", f.log.joined())
	}
}

func TestARecordLeftByAnEarlierAttemptIsTakenAndDeleted(t *testing.T) {
	ctx := context.Background()
	log := newCallLog()
	cf := newFakeCloudflare(t, log, testToken, "example.com")
	cf.records["rec-old"] = cfRecord{ID: "rec-old", Type: "TXT", Name: "_acme-challenge.app.example.com", Content: `"v1"`, Comment: cfMark}
	txt := &cloudflareTXT{cf: &Cloudflare{Token: testToken}, zone: cf.zones[0], name: "_acme-challenge.app.example.com", lookup: cf.txt}
	if err := txt.SetTXT(ctx, "v1"); err != nil {
		t.Fatal(err)
	}
	if err := txt.ClearTXT(ctx); err != nil {
		t.Fatal(err)
	}
	if cf.left() != 0 {
		t.Fatalf("left: %v", cf.records)
	}
}

// An identical record of the owner's serves the challenge, but stays: only the box's own are deleted.
func TestAnIdenticalRecordOfTheOwnersIsUsedButKept(t *testing.T) {
	ctx := context.Background()
	cf := newFakeCloudflare(t, newCallLog(), testToken, "example.com")
	cf.records["owner"] = cfRecord{ID: "owner", Type: "TXT", Name: "_acme-challenge.app.example.com", Content: `"v1"`}
	txt := &cloudflareTXT{cf: &Cloudflare{Token: testToken}, zone: cf.zones[0], name: "_acme-challenge.app.example.com", lookup: cf.txt}
	if err := txt.SetTXT(ctx, "v1"); err != nil {
		t.Fatal(err)
	}
	if err := txt.ClearTXT(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := cf.records["owner"]; !ok || cf.left() != 1 {
		t.Fatalf("records: %v", cf.records)
	}
}

func TestTheZoneIsFoundFromTheLongestName(t *testing.T) {
	log := newCallLog()
	cf := newFakeCloudflare(t, log, testToken, "example.com")
	zone, err := (&Cloudflare{Token: testToken}).zoneOf(context.Background(), "app.home.example.com")
	if err != nil || zone.ID != "zone-1" {
		t.Fatalf("zone %+v, %v", zone, err)
	}
	if got := strings.Join(cf.asked, " "); got != "app.home.example.com home.example.com example.com" {
		t.Fatalf("asked: %s", got)
	}
	if _, err := (&Cloudflare{Token: testToken}).zoneOf(context.Background(), "app.example.net"); err == nil ||
		err.Error() != "the Cloudflare token sees no zone that holds app.example.net: give it Zone Read and DNS Edit on that zone" {
		t.Fatalf("a zone it does not see: %v", err)
	}
}

func TestPrecheckByDNSAcceptsALocalNameAndRefusesAZoneNotSeen(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	withCloudflare(t, f)
	f.dns["nas.example.com"] = nil // no A record at all

	if err := f.d.Add(ctx, "nas.example.com", "jellyfin", "", ChallengeDNS, true, ""); err != nil {
		t.Fatalf("a name with no address: %v", err)
	}
	if err := f.d.Add(ctx, "app.example.net", "jellyfin", "", ChallengeDNS, true, ""); err == nil || !strings.Contains(err.Error(), "sees no zone") {
		t.Fatalf("a zone the token does not see: %v", err)
	}
	if err := f.d.Add(ctx, "app.example.net", "jellyfin", "", "ftp", true, ""); !errors.Is(err, ErrBadChallenge) {
		t.Fatalf("an unknown check: %v", err)
	}
	if len(f.saved(t).Domains) != 1 {
		t.Fatalf("saved: %+v", f.saved(t))
	}
}

func TestTheTokenIsSavedForRootOnlyAndNeverAnswered(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	var logged []string
	f.d.Log = func(msg string, err error) { logged = append(logged, fmt.Sprint(msg, err)) }
	cf := withCloudflare(t, f)
	if cf.lastToken != testToken {
		t.Fatalf("Cloudflare got %q: the token is not trimmed", cf.lastToken)
	}

	data, err := os.ReadFile(f.d.dnsPath())
	if err != nil || !strings.Contains(string(data), testToken) {
		t.Fatalf("dns.json: %s, %v", data, err)
	}
	if fi, _ := os.Stat(f.d.dnsPath()); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("dns.json is %v", fi.Mode().Perm())
	}

	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", ChallengeDNS, true, ""); err != nil {
		t.Fatal(err)
	}
	cf.denyEdit = true
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	v, err := f.d.View(true)
	if err != nil {
		t.Fatal(err)
	}
	shown, _ := json.Marshal(v)
	if !v.DNS.Cloudflare.Set || strings.Join(v.DNS.Cloudflare.Zones, ",") != "example.com,example.org" {
		t.Fatalf("view: %s", shown)
	}

	// a token Cloudflare refuses, quoting it back: refused, never quoted, the saved one kept
	cf.echo = true
	errs := []error{f.d.SetCloudflareToken(ctx, "other-token-Sentinel-abcdef")}
	cf.token = "nothing-matches"
	_, zerr := (&Cloudflare{Token: testToken}).zoneOf(ctx, "app.example.com")
	errs = append(errs, zerr)
	for _, e := range errs {
		if e == nil || strings.Contains(e.Error(), "Sentinel") {
			t.Fatalf("error: %v", e)
		}
	}
	if !strings.Contains(errs[0].Error(), "Cloudflare refused this token") {
		t.Fatalf("refusal: %v", errs[0])
	}
	cf.token = testToken
	if d := f.d.readDNS(); d.Cloudflare == nil || d.Cloudflare.Token != testToken {
		t.Fatal("a refused token replaced the saved one")
	}
	for _, s := range append(logged, string(shown), f.view(t, "app.example.com").Error) {
		if strings.Contains(s, "Sentinel") {
			t.Fatalf("the token shows in %q", s)
		}
	}
}

func TestATokenThatSeesNoZoneIsNotSaved(t *testing.T) {
	f := newDomainsFixture(t)
	newFakeCloudflare(t, f.log, testToken)
	if err := f.d.SetCloudflareToken(context.Background(), testToken); err == nil || !strings.Contains(err.Error(), "sees no zone") {
		t.Fatalf("no zone: %v", err)
	}
	if err := f.d.SetCloudflareToken(context.Background(), "has space"); err == nil {
		t.Fatal("a token with a space was taken")
	}
	if _, err := os.Stat(f.d.dnsPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dns.json: %v", err)
	}
}

func TestTheTokenStaysWhileADomainUsesIt(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	withCloudflare(t, f)
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", ChallengeDNS, true, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.d.RemoveCloudflareToken(); !errors.Is(err, ErrDNSInUse) {
		t.Fatalf("remove while used: %v", err)
	}
	// no check named: the one it has stays
	if err := f.d.Edit(ctx, "app.example.com", "jellyfin", "8920", nil); err != nil || f.saved(t).Domains[0].Challenge != ChallengeDNS {
		t.Fatalf("edit: %v %+v", err, f.saved(t).Domains)
	}
	http01 := "http"
	if err := f.d.Edit(ctx, "app.example.com", "jellyfin", "", &http01); err != nil || f.saved(t).Domains[0].Challenge != "" {
		t.Fatalf("back to port 80: %v %+v", err, f.saved(t).Domains)
	}
	if err := f.d.RemoveCloudflareToken(); err != nil || f.d.CloudflareView().Set {
		t.Fatalf("remove: %v", err)
	}
	dns := ChallengeDNS
	if err := f.d.Edit(ctx, "app.example.com", "jellyfin", "", &dns); !errors.Is(err, ErrNoDNSToken) {
		t.Fatalf("to DNS with no token: %v", err)
	}
	if err := f.d.Add(ctx, "tv.example.com", "jellyfin", "", ChallengeDNS, true, ""); !errors.Is(err, ErrNoDNSToken) {
		t.Fatalf("add by DNS with no token: %v", err)
	}
}

func TestAfterARestoreTheMissingTokenIsSaidAndTheCertificateServed(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	withCloudflare(t, f)
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", ChallengeDNS, true, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	// the backup has no dns.json
	if err := os.Remove(f.d.dnsPath()); err != nil {
		t.Fatal(err)
	}
	f.advance(61 * 24 * time.Hour)
	before := len(f.log.all())
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.log.all()) != before {
		t.Fatalf("asked without a token: %s", f.log.joined())
	}
	v, _ := f.d.View(true)
	dv := f.view(t, "app.example.com")
	if v.DNS.Cloudflare.Set || dv.State != "valid" || !strings.Contains(dv.Error, "no Cloudflare token on this box") {
		t.Fatalf("view: %+v %+v", v.DNS, dv)
	}
}

func TestWaitTXTAsksTheZoneServers(t *testing.T) {
	ctx := context.Background()
	nx := &net.DNSError{Err: "no such host", IsNotFound: true}
	down := &net.DNSError{Err: "i/o timeout", IsTimeout: true}
	servers := []string{"a:53", "b:53"}

	t.Run("published after a while", func(t *testing.T) {
		calls := 0
		lookup := func(_ context.Context, server, name string) ([]string, error) {
			calls++
			if name != "_acme-challenge.app.example.com." {
				t.Errorf("asked %q", name)
			}
			if calls <= 2 { // b has it before a
				if server == "b:53" {
					return []string{"v1"}, nil
				}
				return nil, nx
			}
			return []string{"stale", "v1"}, nil
		}
		if err := waitTXT(ctx, servers, "_acme-challenge.app.example.com.", "v1", lookup, time.Millisecond, time.Second, time.Hour); err != nil {
			t.Fatal(err)
		}
		if calls != 4 {
			t.Fatalf("asked %d times", calls)
		}
	})
	t.Run("a stale value is not the one", func(t *testing.T) {
		lookup := func(context.Context, string, string) ([]string, error) { return []string{"stale"}, nil }
		err := waitTXT(ctx, servers, "x.", "v1", lookup, time.Millisecond, 20*time.Millisecond, time.Hour)
		var cf ErrCloudflare
		if !errors.As(err, &cf) || !strings.Contains(err.Error(), "did not answer the TXT record of x") {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("a server down is left out", func(t *testing.T) {
		lookup := func(_ context.Context, server, _ string) ([]string, error) {
			if server == "a:53" {
				return nil, down
			}
			return []string{"v1"}, nil
		}
		if err := waitTXT(ctx, servers, "x.", "v1", lookup, time.Millisecond, time.Second, time.Hour); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("port 53 closed: a blind wait", func(t *testing.T) {
		calls := 0
		lookup := func(context.Context, string, string) ([]string, error) { calls++; return nil, down }
		start := time.Now()
		if err := waitTXT(ctx, servers, "x.", "v1", lookup, time.Millisecond, time.Second, 30*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		if calls != 2 || time.Since(start) < 30*time.Millisecond {
			t.Fatalf("calls %d in %s", calls, time.Since(start))
		}
	})
}

func TestEveryPageOfZonesIsListed(t *testing.T) {
	f := newDomainsFixture(t)
	var zones []string
	for i := range 1001 {
		zones = append(zones, fmt.Sprintf("zone%04d.example", i))
	}
	newFakeCloudflare(t, f.log, testToken, zones...)
	if err := f.d.SetCloudflareToken(context.Background(), testToken); err != nil {
		t.Fatal(err)
	}
	if got := f.d.CloudflareView().Zones; len(got) != 1001 || got[1000] != "zone1000.example" {
		t.Fatalf("zones listed: %d %v", len(got), got)
	}
}

// A token is saved only when it sees the zone of every domain checked through Cloudflare; the one before stays.
func TestANewTokenMustSeeTheZonesOfTheDomainsCheckedByDNS(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	withCloudflare(t, f)
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", ChallengeDNS, true, ""); err != nil {
		t.Fatal(err)
	}
	newFakeCloudflare(t, f.log, "cfut_other-token-0123456789", "example.org")
	err := f.d.SetCloudflareToken(ctx, "cfut_other-token-0123456789")
	if err == nil || !strings.Contains(err.Error(), "does not see the zone of app.example.com") {
		t.Fatalf("a token without the zone in use: %v", err)
	}
	if cf := f.d.cloudflare(); cf == nil || cf.Token != testToken {
		t.Fatalf("the token before was not kept: %+v", cf)
	}
	newFakeCloudflare(t, f.log, "cfut_other-token-0123456789", "example.org", "example.com")
	if err := f.d.SetCloudflareToken(ctx, "cfut_other-token-0123456789"); err != nil {
		t.Fatalf("a token with the zone in use: %v", err)
	}
}

// The token that saw the zone is the one saved when the domain is: replaced meanwhile, the domain is not added.
func TestADomainIsNotAddedWhenTheTokenChangedWhileItWasChecked(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	cf := withCloudflare(t, f)
	cf.onName = func() {
		cf.onName = nil
		if err := os.WriteFile(f.d.dnsPath(), []byte(`{"cloudflare":{"token":"cfut_another","zones":["example.org"]}}`), 0o600); err != nil {
			t.Error(err)
		}
	}
	err := f.d.Add(ctx, "app.example.com", "jellyfin", "", ChallengeDNS, true, "")
	if err == nil || !strings.Contains(err.Error(), "token changed") {
		t.Fatalf("added with another token: %v", err)
	}
	if n := len(f.saved(t).Domains); n != 0 {
		t.Fatalf("%d domains saved", n)
	}
}

// A check changed while an attempt is under way is tried as the edit asked, not after that attempt's backoff.
func TestACheckChangedDuringAnAttemptIsNotKeptWaiting(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	withCloudflare(t, f)
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", "", true, ""); err != nil {
		t.Fatal(err)
	}
	f.ca.SetFail("Accept", errors.New("acme: urn:ietf:params:acme:error:connection: Timeout"))
	dns := ChallengeDNS
	f.ca.OnStep = func(name string) {
		if name == "Accept" {
			f.ca.OnStep = nil
			if err := f.d.Edit(ctx, "app.example.com", "jellyfin", "", &dns); err != nil {
				t.Error(err)
			}
		}
	}
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if dv := f.view(t, "app.example.com"); dv.Challenge != "dns" || dv.NextTry == nil || !dv.NextTry.Equal(f.clock().Add(retryFloor)) {
		t.Fatalf("after a port-80 attempt refused while the check became DNS: %+v", dv)
	}
}

func TestAZoneNotActiveAtCloudflareIsRefused(t *testing.T) {
	f := newDomainsFixture(t)
	cf := withCloudflare(t, f)
	cf.mu.Lock()
	cf.zones[0].Status = "pending"
	cf.mu.Unlock()
	err := f.d.Add(context.Background(), "app.example.com", "jellyfin", "", ChallengeDNS, true, "")
	if err == nil || !strings.Contains(err.Error(), "the zone example.com is not active at Cloudflare yet (pending)") {
		t.Fatalf("a pending zone: %v", err)
	}
}

// Before an attempt, the TXT records an earlier one left are deleted: the box's own, marked by their comment, and
// never one of the owner's. A delete that fails is logged, without the token, and the next attempt deletes it.
func TestTXTRecordsLeftAreDeletedAndAFailedDeleteIsLogged(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	cf := withCloudflare(t, f)
	var logged []string
	f.d.Log = func(msg string, err error) { logged = append(logged, fmt.Sprint(msg, ": ", err)) }
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", ChallengeDNS, true, ""); err != nil {
		t.Fatal(err)
	}
	cf.mu.Lock()
	cf.records["left"] = cfRecord{ID: "left", Type: "TXT", Name: "_acme-challenge.app.example.com", Content: `"old"`, Comment: cfMark}
	cf.records["owner"] = cfRecord{ID: "owner", Type: "TXT", Name: "_acme-challenge.app.example.com", Content: `"theirs"`}
	cf.denyDrop = true // the left one cannot go yet, nor the record this attempt makes
	cf.mu.Unlock()
	f.ca.SetFail("Accept", errors.New("acme: urn:ietf:params:acme:error:connection: Timeout"))
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(logged, "\n")
	if !strings.Contains(all, "left at Cloudflare by an earlier attempt could not be deleted") || !strings.Contains(all, "_acme-challenge.app.example.com could not be deleted at Cloudflare") {
		t.Fatalf("logged: %s", all)
	}
	if strings.Contains(all, testToken) {
		t.Fatal("the token was logged")
	}

	cf.mu.Lock()
	cf.denyDrop = false
	cf.mu.Unlock()
	f.ca.SetFail("Accept", nil)
	if err := f.d.Retry("app.example.com"); err != nil {
		t.Fatal(err)
	}
	f.advance(retryFloor)
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	cf.mu.Lock()
	defer cf.mu.Unlock()
	if _, ok := cf.records["owner"]; !ok || len(cf.records) != 1 {
		t.Fatalf("records after the next attempt: %+v", cf.records)
	}
}

// A token saved again, with the rights it lacked, is tried at once, not after the backoff of the refusals before.
func TestASavedTokenEndsTheBackoffOfTheDomainsCheckedByDNS(t *testing.T) {
	ctx := context.Background()
	f := newDomainsFixture(t)
	cf := withCloudflare(t, f)
	if err := f.d.Add(ctx, "app.example.com", "jellyfin", "", ChallengeDNS, true, ""); err != nil {
		t.Fatal(err)
	}
	cf.mu.Lock()
	cf.denyEdit = true
	cf.mu.Unlock()
	if err := f.d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if dv := f.view(t, "app.example.com"); dv.NextTry == nil || !dv.NextTry.Equal(f.clock().Add(time.Hour)) {
		t.Fatalf("after a token without DNS Edit: %+v", dv)
	}
	cf.mu.Lock()
	cf.denyEdit = false
	cf.mu.Unlock()
	if err := f.d.SetCloudflareToken(ctx, testToken); err != nil {
		t.Fatal(err)
	}
	if dv := f.view(t, "app.example.com"); dv.NextTry == nil || !dv.NextTry.Equal(f.clock().Add(retryFloor)) {
		t.Fatalf("after the token was saved again: %+v", dv)
	}
}
