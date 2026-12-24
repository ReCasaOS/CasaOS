// Package netcheck says, before an update of ReCasaOS, whether the addresses that update downloads
// from answer, and how fast (CasaOS#317). It reads the first 64 KiB of two of the release's own
// files: its installer, and one of the packages the installer downloads, found in the release's
// components.lock. Nothing else is sent: no header but Range, no cookie, nothing of the box.
package netcheck

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// The verdicts, of one probe and of the whole check.
const (
	OK          = "ok"
	Slow        = "slow"
	Unreachable = "unreachable"
)

// Seams for the tests: how long one probe may take, how much it reads, and below what it is slow.
var (
	ProbeTimeout = 10 * time.Second
	// SlowHeaders is a wait for the answer past which the address is slow.
	SlowHeaders = 5 * time.Second
	// MinRate is the rate, in bytes a second, below which downloads are slow: at 50 KiB/s the
	// packages of an update (about 100 MB) take more than half an hour.
	MinRate int64 = 50 << 10
	// MinRateBytes is how much must have come in for the rate to be judged at all.
	MinRateBytes int64 = 16 << 10
	sample       int64 = 64 << 10
)

// Probe is what one address did.
type Probe struct {
	Name   string `json:"name"`   // installer or packages
	Host   string `json:"host"`   // the host asked
	Final  string `json:"final"`  // the host that answered, after redirects
	Status string `json:"status"` // ok, slow or unreachable
	Millis int64  `json:"ms"`     // until the answer's headers
	KBps   int64  `json:"kbps"`   // KiB a second of the body, 0 when not measured
	Reason string `json:"reason"` // in plain words, "" when ok
}

// Result is the whole check: the worst of its probes, and that probe's reason.
type Result struct {
	Status string  `json:"status"`
	Reason string  `json:"reason"`
	Probes []Probe `json:"probes"`
}

// Sources are where the release's files are: its installer (the update's own address, config
// included), its components.lock, and the base under which the dashboard's package is released.
type Sources struct {
	Installer   string
	Lock        string
	PackageBase string // e.g. https://github.com/ReCasaOS/CasaOS-UI/releases/download/
}

// tag is a component's release tag: it goes into a URL.
var tag = regexp.MustCompile(`^v\d+\.\d+\.\d+$`)

// Check probes the installer, then one package; with no Lock, the installer alone. It takes
// at most three times ProbeTimeout.
func Check(ctx context.Context, client *http.Client, src Sources) Result {
	probes := []Probe{probe(ctx, client, "installer", src.Installer)}
	if src.Lock != "" {
		packageURL, err := packageAddress(ctx, client, src)
		if err != nil {
			probes = append(probes, Probe{Name: "packages", Host: host(src.Lock), Status: Unreachable, Reason: err.Error()})
		} else {
			probes = append(probes, probe(ctx, client, "packages", packageURL))
		}
	}
	result := Result{Status: OK, Probes: probes}
	for _, p := range probes {
		if rank(p.Status) > rank(result.Status) {
			result.Status, result.Reason = p.Status, p.Reason
		}
	}
	return result
}

func rank(status string) int {
	return map[string]int{OK: 0, Slow: 1, Unreachable: 2}[status]
}

// packageAddress is the dashboard's package of the release, by the tag components.lock names:
// the one package every box downloads, whatever its architecture.
func packageAddress(ctx context.Context, client *http.Client, src Sources) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, ProbeTimeout)
	defer cancel()
	response, err := get(ctx, client, src.Lock, false)
	if err != nil {
		return "", fmt.Errorf("%s does not answer: %s", host(src.Lock), plain(err))
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s answered %d for the release's list of packages", host(src.Lock), response.StatusCode)
	}
	scanner := bufio.NewScanner(io.LimitReader(response.Body, sample))
	for scanner.Scan() {
		if value, found := strings.CutPrefix(strings.TrimSpace(scanner.Text()), "CASAOS_UI_TAG="); found && tag.MatchString(value) {
			return src.PackageBase + value + "/linux-all-casaos-" + value + ".tar.gz", nil
		}
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("%s stopped answering: %s", host(src.Lock), plain(err))
	}
	return "", errors.New("the release's list of packages names no dashboard package")
}

// probe reads the first 64 KiB of address, following redirects, within ProbeTimeout.
func probe(ctx context.Context, client *http.Client, name, address string) Probe {
	p := Probe{Name: name, Host: host(address), Final: host(address)}
	ctx, cancel := context.WithTimeout(ctx, ProbeTimeout)
	defer cancel()
	start := time.Now()
	response, err := get(ctx, client, address, true)
	p.Millis = time.Since(start).Milliseconds()
	if err != nil {
		p.Status, p.Reason = Unreachable, fmt.Sprintf("%s does not answer: %s", p.Host, plain(err))
		return p
	}
	defer response.Body.Close()
	p.Final = response.Request.URL.Hostname()
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusPartialContent {
		p.Status, p.Reason = Unreachable, fmt.Sprintf("%s answered %d", p.Final, response.StatusCode)
		return p
	}
	// a server that ignores Range sends the whole file: only the sample is read
	bodyStart := time.Now()
	n, err := io.Copy(io.Discard, io.LimitReader(response.Body, sample))
	elapsed := time.Since(bodyStart)
	// a sample that came in too fast to be timed is fast
	measured := elapsed >= time.Millisecond && n >= MinRateBytes
	if measured {
		p.KBps = int64(float64(n) / elapsed.Seconds() / 1024)
	}
	switch {
	case err != nil && n == 0:
		p.Status, p.Reason = Unreachable, fmt.Sprintf("%s answered, then sent nothing: %s", p.Final, plain(err))
	case err != nil:
		p.Status, p.Reason = Slow, fmt.Sprintf("%s sent only %d KB in %s", p.Final, n>>10, ProbeTimeout)
	case measured && p.KBps*1024 < MinRate:
		p.Status, p.Reason = Slow, fmt.Sprintf("%s sends %d KB/s: the update's downloads would take a long time", p.Final, p.KBps)
	case time.Duration(p.Millis)*time.Millisecond > SlowHeaders:
		p.Status, p.Reason = Slow, fmt.Sprintf("%s took %s to answer", p.Final, (time.Duration(p.Millis)*time.Millisecond).Round(100*time.Millisecond))
	default:
		p.Status = OK
	}
	return p
}

func get(ctx context.Context, client *http.Client, address string, ranged bool) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	if ranged {
		request.Header.Set("Range", fmt.Sprintf("bytes=0-%d", sample-1))
	}
	return client.Do(request)
}

func host(address string) string {
	u, err := url.Parse(address)
	if err != nil || u.Hostname() == "" {
		return address
	}
	return u.Hostname()
}

// plain is an error in a few words, without the URL Go puts in front.
func plain(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
		return fmt.Sprintf("no answer in %s", ProbeTimeout)
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	return err.Error()
}
