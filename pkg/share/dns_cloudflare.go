package share

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
)

// DNS-01 through Cloudflare (CasaOS#294): a TXT record in the owner's zone, made with an API token of theirs,
// so Let's Encrypt never needs to reach this box. Stdlib only. Shapes from the API reference
// (developers.cloudflare.com/api/resources/zones/methods/list/ and
// .../dns/subresources/records/methods/{create,list,delete}/), the quoting of TXT content from lego's provider.

const (
	cloudflareAPI = "https://api.cloudflare.com/client/v4"
	cloudflareTTL = 120 // seconds; the API takes 60 and up, 120 is lego's floor for every plan

	txtPoll   = 5 * time.Second
	txtWithin = 2 * time.Minute
	txtBlind  = 30 * time.Second // when the zone's servers cannot be asked
)

// ErrCloudflare is what Cloudflare refused, or why it could not be asked, in the owner's words. It never quotes
// the token.
type ErrCloudflare struct{ Message string }

func (e ErrCloudflare) Error() string { return e.Message }

// Cloudflare is the API, called with one token.
type Cloudflare struct {
	Token string
}

// cfZone is a zone as the API answers it.
type cfZone struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	NameServers []string `json:"name_servers"`
	Status      string   `json:"status"` // "active" once Cloudflare answers for it
}

// cfFailure is an answer that is not a success: its status and Cloudflare's own codes and words.
type cfFailure struct {
	status  int
	codes   []int
	message string
}

func (e *cfFailure) Error() string { return e.message }

// denied is an answer that says the token may not do this.
func denied(err error) bool {
	var f *cfFailure
	return errors.As(err, &f) && (f.status == http.StatusUnauthorized || f.status == http.StatusForbidden ||
		f.status == http.StatusBadRequest && slices.ContainsFunc(f.codes, func(c int) bool { return c == 6003 || c == 6111 || c == 9109 || c == 10000 }))
}

func cloudflareBase() string {
	if base := os.Getenv("CASAOS_CLOUDFLARE_API"); base != "" { // tests and the end to end run
		return strings.TrimSuffix(base, "/")
	}
	return cloudflareAPI
}

var cloudflareClient = &http.Client{Timeout: 30 * time.Second}

// call sends body (nil: none) and decodes the result into out (nil: ignored). A failure of the network is an
// ErrCloudflare; one of Cloudflare a *cfFailure, its words with the token taken out.
func (c *Cloudflare) call(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, cloudflareBase()+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := cloudflareClient.Do(req)
	if err != nil {
		return ErrCloudflare{Message: "Cloudflare cannot be reached: " + c.scrub(err.Error())}
	}
	defer resp.Body.Close()
	var answer struct {
		Success bool `json:"success"`
		Errors  []struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
		Result json.RawMessage `json:"result"`
	}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if json.Unmarshal(data, &answer) != nil || !answer.Success || resp.StatusCode >= 300 {
		f := &cfFailure{status: resp.StatusCode, message: fmt.Sprintf("Cloudflare answered %d", resp.StatusCode)}
		var words []string
		for _, e := range answer.Errors {
			f.codes = append(f.codes, e.Code)
			words = append(words, e.Message)
		}
		if len(words) > 0 {
			f.message += ": " + c.scrub(strings.Join(words, "; "))
		}
		return f
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(answer.Result, out)
}

// scrub takes the token out of a text that is to be shown, whatever put it there.
func (c *Cloudflare) scrub(s string) string {
	if c.Token != "" {
		s = strings.ReplaceAll(s, c.Token, "[token]")
	}
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

// Zones are the names of the zones the token sees, every page of them: ctx bounds how long that takes.
func (c *Cloudflare) Zones(ctx context.Context) ([]string, error) {
	const perPage = 50
	var names []string
	for page := 1; ; page++ {
		var zones []cfZone
		err := c.call(ctx, http.MethodGet, fmt.Sprintf("/zones?per_page=%d&page=%d", perPage, page), nil, &zones)
		if denied(err) {
			return nil, ErrCloudflare{Message: "Cloudflare refused this token: " + err.Error()}
		}
		if err != nil {
			return nil, wordCloudflare(err)
		}
		for _, z := range zones {
			names = append(names, z.Name)
		}
		if len(zones) < perPage {
			break
		}
	}
	return names, nil
}

// zoneOf is the zone host is in: host itself, else its parents, the longest first.
func (c *Cloudflare) zoneOf(ctx context.Context, host string) (cfZone, error) {
	labels := strings.Split(host, ".")
	for i := 0; i < len(labels)-1; i++ {
		var zones []cfZone
		err := c.call(ctx, http.MethodGet, "/zones?name="+url.QueryEscape(strings.Join(labels[i:], ".")), nil, &zones)
		if denied(err) {
			return cfZone{}, ErrCloudflare{Message: "Cloudflare refused the token: " + err.Error() + ". Save a token that works in Domains"}
		}
		if err != nil {
			return cfZone{}, wordCloudflare(err)
		}
		if len(zones) > 0 {
			if z := zones[0]; z.Status != "active" { // Cloudflare does not answer for it yet: Let's Encrypt would not see the TXT
				return cfZone{}, ErrCloudflare{Message: "the zone " + z.Name + " is not active at Cloudflare yet (" + z.Status + "): finish its setup at Cloudflare, then try again"}
			}
			return zones[0], nil
		}
	}
	return cfZone{}, ErrCloudflare{Message: "the Cloudflare token sees no zone that holds " + host + ": give it Zone Read and DNS Edit on that zone"}
}

func wordCloudflare(err error) error {
	var f *cfFailure
	if errors.As(err, &f) {
		return ErrCloudflare{Message: f.message}
	}
	return err
}

type cfRecord struct {
	ID      string `json:"id,omitempty"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	TTL     int    `json:"ttl,omitempty"`
	Comment string `json:"comment,omitempty"`
}

// cfMark is the comment of the records the box makes: only those are deleted when an attempt finds them left.
const cfMark = "ReCasaOS: Let's Encrypt DNS-01, deleted after use"

// addTXT makes the TXT record name = value in zone and answers its id, to delete after use. A record left by an
// attempt that did not get to delete it, with the same value, is taken as this one: the CA reuses a pending
// authorization, and its value. An identical record of the owner's (no mark) serves as well, but is not the box's
// to delete: its id is "".
func (c *Cloudflare) addTXT(ctx context.Context, zone cfZone, name, value string) (string, error) {
	var made cfRecord
	err := c.call(ctx, http.MethodPost, "/zones/"+url.PathEscape(zone.ID)+"/dns_records",
		cfRecord{Type: "TXT", Name: name, Content: `"` + value + `"`, TTL: cloudflareTTL, Comment: cfMark}, &made)
	if err == nil {
		return made.ID, nil
	}
	if denied(err) {
		return "", ErrCloudflare{Message: "the token cannot edit the DNS of " + zone.Name + ": it needs Zone Read and DNS Edit on that zone"}
	}
	var f *cfFailure
	if errors.As(err, &f) && f.status == http.StatusBadRequest && slices.Contains(f.codes, 81058) { // an identical record already exists
		var found []cfRecord
		if c.call(ctx, http.MethodGet, "/zones/"+url.PathEscape(zone.ID)+"/dns_records?type=TXT&name="+url.QueryEscape(name), nil, &found) == nil {
			for _, r := range found {
				if strings.Trim(r.Content, `"`) == value {
					if r.Comment != cfMark {
						return "", nil
					}
					return r.ID, nil
				}
			}
		}
	}
	return "", wordCloudflare(err)
}

func (c *Cloudflare) deleteRecord(ctx context.Context, zone cfZone, id string) error {
	return c.call(ctx, http.MethodDelete, "/zones/"+url.PathEscape(zone.ID)+"/dns_records/"+url.PathEscape(id), nil, nil)
}

// clearLeft deletes the TXT records of name that the box made and an earlier attempt could not delete: those
// with its comment, never a record of the owner's own.
func (c *Cloudflare) clearLeft(ctx context.Context, zone cfZone, name string) error {
	var found []cfRecord
	if err := c.call(ctx, http.MethodGet, "/zones/"+url.PathEscape(zone.ID)+"/dns_records?type=TXT&name="+url.QueryEscape(name), nil, &found); err != nil {
		return wordCloudflare(err)
	}
	var errs []error
	for _, r := range found {
		if r.Comment == cfMark {
			errs = append(errs, c.deleteRecord(ctx, zone, r.ID))
		}
	}
	return wordCloudflare(errors.Join(errs...))
}

// lookupTXTAt asks server (host:port) for the TXT records of name.
func lookupTXTAt(ctx context.Context, server, name string) ([]string, error) {
	r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, server)
	}}
	return r.LookupTXT(ctx, name)
}

// cloudflareTXT is the DNS-01 record of one name: made in its zone at Cloudflare, waited for on the zone's own
// servers, and deleted afterwards. A TXT bound to its name, for ACME.solve.
type cloudflareTXT struct {
	cf     *Cloudflare
	zone   cfZone
	name   string                                                           // _acme-challenge.<host>
	lookup func(ctx context.Context, server, name string) ([]string, error) // nil: lookupTXTAt
	ids    []string
	log    func(msg string, err error) // nil: not logged
}

// SetTXT makes the record, then waits until the zone's servers answer it, as the CA asks them. Their names are
// looked up through the box's resolver; the TXT itself is asked of them, never of that resolver, which an AdGuard
// or a Pi-hole may answer for.
func (t *cloudflareTXT) SetTXT(ctx context.Context, value string) error {
	id, err := t.cf.addTXT(ctx, t.zone, t.name, value)
	if err != nil {
		return err
	}
	if id != "" {
		t.ids = append(t.ids, id)
	}
	lookup := t.lookup
	if lookup == nil {
		lookup = lookupTXTAt
	}
	return waitTXT(ctx, authoritative(t.zone), t.name+".", value, lookup, txtPoll, txtWithin, txtBlind)
}

// ClearTXT deletes the records SetTXT made, and logs one it could not: the next attempt deletes it.
func (t *cloudflareTXT) ClearTXT(ctx context.Context) error {
	var errs []error
	for _, id := range t.ids {
		errs = append(errs, t.cf.deleteRecord(ctx, t.zone, id))
	}
	t.ids = nil
	err := wordCloudflare(errors.Join(errs...))
	if err != nil && t.log != nil {
		t.log("domains: the TXT record "+t.name+" could not be deleted at Cloudflare; the next attempt deletes it", err)
	}
	return err
}

// authoritative are the servers that answer for zone, host:port: CASAOS_DNS_AUTHORITATIVE (tests, the end to
// end run), else the zone's Cloudflare name servers on port 53.
func authoritative(zone cfZone) []string {
	if env := os.Getenv("CASAOS_DNS_AUTHORITATIVE"); env != "" {
		return strings.Split(env, ",")
	}
	servers := make([]string, 0, len(zone.NameServers))
	for _, ns := range zone.NameServers {
		servers = append(servers, net.JoinHostPort(ns, "53"))
	}
	return servers
}

// waitTXT asks each server every poll until every one that answers has value, and one at least does; within
// that, or it fails. A server that does not answer at all is left out. When none answers the first time, port 53
// out is likely closed: it waits blind instead.
// shortcut: fixed wait when port 53 out is blocked, query over DoH if it fails in the field
func waitTXT(ctx context.Context, servers []string, name, value string, lookup func(ctx context.Context, server, name string) ([]string, error),
	poll, within, blind time.Duration) error {
	deadline := time.Now().Add(within)
	for first := true; ; first = false {
		answered, seen := 0, 0
		for _, s := range servers {
			qctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			values, err := lookup(qctx, s, name)
			cancel()
			var de *net.DNSError
			switch {
			case err == nil:
				answered++
				if slices.Contains(values, value) {
					seen++
				}
			case errors.As(err, &de) && de.IsNotFound:
				answered++
			}
		}
		if answered > 0 && seen == answered {
			return nil
		}
		wait := poll
		if first && answered == 0 {
			wait = blind
		}
		if !first && time.Now().Add(wait).After(deadline) {
			return ErrCloudflare{Message: fmt.Sprintf("the zone's servers did not answer the TXT record of %s within %s: try again later", strings.TrimSuffix(name, "."), within)}
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
		if first && answered == 0 {
			return nil
		}
	}
}
