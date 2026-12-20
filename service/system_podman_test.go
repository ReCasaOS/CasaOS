package service

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS/pkg/podmancmd"
)

// podmanBox is a Debian 13 whose log and unit the test holds.
type podmanBox struct {
	*systemPackageUpdater
	log     string
	active  string // the unit that runs
	startEr error
	args    []string
}

func newPodmanBox(t *testing.T) *podmanBox {
	t.Helper()
	b := &podmanBox{systemPackageUpdater: newTestSystemPackageUpdater(t)}
	b.readOSRelease = func() (map[string]string, error) {
		return map[string]string{"ID": "debian", "VERSION_ID": "13"}, nil
	}
	b.command = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "systemctl" && len(args) > 1 && args[0] == "show" && args[1] == b.active {
			return []byte("active\n"), nil
		}
		return []byte("inactive\n"), nil
	}
	b.lookPath = func(name string) (string, error) { return "/usr/bin/" + name, nil }
	b.mkdirAll = func(string, os.FileMode) error { return nil }
	b.writeFile = func(_ string, data []byte, _ os.FileMode) error { b.log = string(data); return nil }
	b.readLog = func(string, int64) (string, error) { return b.log, nil }
	b.start = func(_, unit string, args ...string) ([]byte, error) {
		b.args = args
		if b.startEr == nil {
			b.active = unit
		}
		return nil, b.startEr
	}
	return b
}

func TestStartPodmanRunsTheCommandInItsUnit(t *testing.T) {
	b := newPodmanBox(t)
	status, refusal, err := b.StartPodman(context.Background())
	if err != nil || refusal != "" || status.State != "running" || !status.Supported {
		t.Fatalf("status = %+v, refusal = %q, err = %v", status, refusal, err)
	}
	if !slices.Equal(b.args[len(b.args)-3:], []string{"/usr/bin/casaos", "podman", "add"}) {
		t.Errorf("args = %v", b.args)
	}

	// a second one, while it runs
	b.args = nil
	if _, refusal, _ := b.StartPodman(context.Background()); refusal != PodmanRefusalMaintenance || b.args != nil {
		t.Errorf("refusal = %q, args = %v", refusal, b.args)
	}
}

func TestStartPodmanRefuses(t *testing.T) {
	for want, set := range map[string]func(b *podmanBox){
		PodmanRefusalUnsupported: func(b *podmanBox) {
			b.readOSRelease = func() (map[string]string, error) {
				return map[string]string{"ID": "debian", "VERSION_ID": "12"}, nil
			}
		},
		PodmanRefusalMaintenance: func(b *podmanBox) { b.active = systemDockerUpdateUnit },
	} {
		b := newPodmanBox(t)
		set(b)
		status, refusal, err := b.StartPodman(context.Background())
		if refusal != want || status.ErrorCode != want || err != nil || b.args != nil {
			t.Errorf("%s: refusal = %q, status = %+v, err = %v", want, refusal, status, err)
		}
	}
}

func TestPodmanStatusReadsTheLog(t *testing.T) {
	for log, want := range map[string][2]string{
		"":                                      {"idle", ""},
		"a\n" + podmancmd.ResultPrefix + "ok\n": {"succeeded", ""},
		"a\n" + podmancmd.ResultPrefix + "failed install\n": {"failed", "install"},
		"a\n": {"failed", "no_result"},
	} {
		b := newPodmanBox(t)
		b.log = log
		if got := b.PodmanStatus(); got.State != want[0] || got.ErrorCode != want[1] || strings.Contains(got.Log, "RESULT") {
			t.Errorf("%q: %+v", log, got)
		}
	}

	added := podmanAdded
	t.Cleanup(func() { podmanAdded = added })
	podmanAdded = func() bool { return true }
	late := newPodmanBox(t)
	late.log = "a\n" + podmancmd.ResultPrefix + "failed install\n"
	if got := late.PodmanStatus(); got.State != "succeeded" || got.ErrorCode != "" {
		t.Errorf("added from a terminal after a failure: %+v", got)
	}
	podmanAdded = added

	b := newPodmanBox(t)
	b.startEr = errors.New("no bus")
	if status, _, err := b.StartPodman(context.Background()); err == nil || status.State != "failed" || status.ErrorCode != "start" {
		t.Errorf("status = %+v, err = %v", status, err)
	}
}
