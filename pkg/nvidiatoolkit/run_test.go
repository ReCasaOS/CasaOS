package nvidiatoolkit

import (
	"strings"
	"testing"
)

const (
	nonce = "0123456789abcdef0123456789abcdef"
	other = "fedcba9876543210fedcba9876543210"
	at    = "2026-12-04T10:00:00Z"
)

func mk(name, n string, detail ...string) string {
	return strings.TrimSpace(MarkPrefix + name + " " + n + " " + at + " " + strings.Join(detail, " "))
}

func logOf(lines ...string) string { return strings.Join(lines, "\n") + "\n" }

func TestParseRun(t *testing.T) {
	q, s := mk("QUEUED", nonce), mk("STARTED", nonce)
	cases := []struct {
		name   string
		log    string
		active bool
		want   Run
	}{
		{"empty", "", false, Run{State: "idle"}},
		{"started", logOf(q, s), true, Run{State: "running", Phase: "repository"}},
		{"repository done", logOf(q, s, mk("REPOSITORY", nonce)), true, Run{State: "running", Phase: "installing"}},
		{"installed", logOf(q, s, mk("REPOSITORY", nonce), mk("INSTALLED", nonce)), true, Run{State: "running", Phase: "configuring"}},
		{"configured", logOf(q, s, mk("INSTALLED", nonce), mk("CONFIGURED", nonce)), true, Run{State: "running", Phase: "reloading"}},
		{"reloaded, active", logOf(q, s, mk("INSTALLED", nonce), mk("CONFIGURED", nonce), mk("RELOADED", nonce)), true, Run{State: "running", Phase: "reloading"}},
		{"success", logOf(q, s, mk("RELOADED", nonce), mk("SUCCESS", nonce)), false, Run{State: "succeeded", Outcome: "success"}},
		{"restart needed", logOf(q, s, mk("RESTART_NEEDED", nonce)), false, Run{State: "succeeded", Outcome: "restart_needed"}},
		{"finalizing", logOf(q, s, mk("SUCCESS", nonce)), true, Run{State: "finalizing", Outcome: "success"}},
		{"failed key", logOf(q, s, mk("FAILED", nonce, "key")), false, Run{State: "failed", ErrorCode: "key"}},
		{"unknown code ignored", logOf(q, s, mk("FAILED", nonce, "bogus")), false, Run{State: "failed", ErrorCode: "no_result"}},
		{"other nonce ignored", logOf(q, s, mk("SUCCESS", other)), false, Run{State: "failed", ErrorCode: "no_result"}},
		{"no terminal", logOf(q, s), false, Run{State: "failed", ErrorCode: "no_result"}},
		{"queued only", logOf(q), false, Run{State: "failed", ErrorCode: "start"}},
		{"queued only, active", logOf(q), true, Run{State: "running", Phase: "preparing"}},
		{"no queued line", logOf(s, mk("SUCCESS", nonce)), false, Run{State: "idle"}},
		{"bad nonce on line 1", logOf(mk("QUEUED", "xyz"), s), true, Run{State: "idle"}},
	}
	for _, c := range cases {
		got := ParseRun(c.log, c.active)
		got.Log = ""
		if got != c.want {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestParseRunLog(t *testing.T) {
	apt := MarkPrefix + "SUCCESS 1 of apt's lines"
	forged := mk("SUCCESS", other)
	got := ParseRun(logOf(mk("QUEUED", nonce), mk("STARTED", nonce), "Reading package lists...", apt, forged, mk("SUCCESS", nonce)), false)
	if got.State != "succeeded" {
		t.Fatalf("state = %q", got.State)
	}
	if want := "Reading package lists...\n" + apt + "\n" + forged + "\n"; got.Log != want {
		t.Errorf("Log = %q, want %q", got.Log, want)
	}
}

func TestNewNonce(t *testing.T) {
	n, err := NewNonce()
	if err != nil || len(n) != 32 {
		t.Fatalf("NewNonce() = %q, %v", n, err)
	}
}
