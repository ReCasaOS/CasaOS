package podmancmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
)

// box is a Debian 13 with Docker, as the commands of the job see it.
type box struct {
	*job
	out     bytes.Buffer
	answers map[string]string // by the start of the command line
	fails   map[string]bool
	calls   []string
	podman  bool
}

func newBox(t *testing.T) *box {
	t.Helper()
	b := &box{answers: map[string]string{
		"docker version --format {{json": `[{"Name":"Engine"}]`,
		"systemctl is-enabled":           "disabled",
		"apt-get -s remove":              "Remv podman [5.4.2]",
		"podman --url":                   "5.4.2",
	}, fails: map[string]bool{"ufw": true}}
	b.job = &job{ctx: context.Background(), root: t.TempDir(), out: &b.out}
	b.run = func(_ context.Context, name string, args ...string) (string, error) {
		call := strings.Join(append([]string{name}, args...), " ")
		b.calls = append(b.calls, call)
		if strings.HasPrefix(call, "dpkg-query") {
			if strings.HasSuffix(call, " podman") && b.podman {
				return "installed", nil
			}
			return "no packages found", errors.New("exit 1")
		}
		for prefix := range b.fails {
			if strings.HasPrefix(call, prefix) {
				return "it failed", errors.New("exit 1")
			}
		}
		switch {
		case strings.Contains(call, "install podman"):
			b.podman = true
		case strings.HasPrefix(call, "apt-get -y") && strings.HasSuffix(call, "remove podman"):
			b.podman = false
		}
		for prefix, answer := range b.answers {
			if strings.HasPrefix(call, prefix) {
				return answer, nil
			}
		}
		return "", nil
	}
	if err := os.MkdirAll(b.path("/etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	b.write(t, "/etc/os-release", "ID=debian\nVERSION_ID=\"13\"\n")
	return b
}

func (b *box) write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(b.path(path), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (b *box) saved() state {
	s, _ := b.load()
	return s
}

func (b *box) has(path string) bool {
	_, err := os.Stat(b.path(path))
	return err == nil
}

func (b *box) called(prefix string) bool {
	return slices.ContainsFunc(b.calls, func(call string) bool { return strings.HasPrefix(call, prefix) })
}

func codeOf(err error) string {
	var f *failure
	if errors.As(err, &f) {
		return f.code
	}
	return ""
}

func TestAddThenRemoveLeavesNothing(t *testing.T) {
	b := newBox(t)
	if err := b.add(); err != nil {
		t.Fatal(err)
	}
	for _, call := range []string{"systemctl enable " + firewallUnit, "systemctl restart " + firewallUnit, "systemctl enable podman.socket podman-restart.service", "systemctl start podman.socket"} {
		if !b.called(call) {
			t.Errorf("not called: %s", call)
		}
	}
	if b.called("systemctl restart docker") || !b.saved().Done || !b.has(scriptPath) || !b.has(unitPath) || !b.has(orderPath) {
		t.Errorf("calls = %v", b.calls)
	}
	if err := b.remove(); err != nil {
		t.Fatal(err)
	}
	if b.podman || b.has(scriptPath) || b.has(unitPath) || b.has(orderPath) || b.has(statePath) {
		t.Error("something of the add stays")
	}
	if !b.called("systemctl disable --now podman.socket podman-restart.service") || !b.called("/bin/sh "+b.path(scriptPath)+" off") {
		t.Errorf("calls = %v", b.calls)
	}
}

func TestAddAgainChangesNothing(t *testing.T) {
	b := newBox(t)
	if err := b.add(); err != nil {
		t.Fatal(err)
	}
	b.calls = nil
	b.answers["systemctl is-enabled"] = "enabled"
	if err := b.add(); err != nil {
		t.Fatal(err)
	}
	if b.called("apt-get") {
		t.Errorf("a second add changed the box: %v", b.calls)
	}
	if s := b.saved(); !s.Installed || len(s.Units) != 2 {
		t.Errorf("a second add forgot what the first did: %+v", s)
	}
}

func TestAddRefusesBeforeItChangesAnything(t *testing.T) {
	for name, c := range map[string]struct {
		code string
		set  func(t *testing.T, b *box)
	}{
		"Debian 12":          {FailUnsupported, func(t *testing.T, b *box) { b.write(t, "/etc/os-release", "ID=debian\nVERSION_ID=\"12\"\n") }},
		"Podman as Docker":   {FailPodmanDocker, func(_ *testing.T, b *box) { b.answers["docker version --format {{json"] = `[{"Name":"Podman Engine"}]` }},
		"Docker down":        {FailDocker, func(_ *testing.T, b *box) { b.fails["docker version"] = true }},
		"no chain of Docker": {FailFirewall, func(_ *testing.T, b *box) { b.fails["iptables"] = true }},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBox(t)
			c.set(t, b)
			if code := codeOf(b.add()); code != c.code {
				t.Errorf("code = %q, want %q", code, c.code)
			}
			if b.has(unitPath) || b.called("apt-get") || b.called("systemctl") {
				t.Errorf("the box was changed: %v", b.calls)
			}
		})
	}
}

func TestSupported(t *testing.T) {
	for release, want := range map[string]bool{
		"debian 12": false, "debian 13": true, "debian 14": true,
		"ubuntu 22.04": false, "ubuntu 24.04": true, "ubuntu 24.10": false, "ubuntu 25.10": false, "ubuntu 26.04": true, "ubuntu 26.10": true,
		"raspbian 13": false, "ubuntu ": false,
	} {
		id, version, _ := strings.Cut(release, " ")
		if got := Supported(map[string]string{"ID": id, "VERSION_ID": version}); got != want {
			t.Errorf("Supported(%s) = %v, want %v", release, got, want)
		}
	}
}

func TestRemoveUndoesAnAddThatFailed(t *testing.T) {
	// Podman was there, and the rules are refused
	b := newBox(t)
	b.podman = true
	b.fails["systemctl restart"] = true
	if code := codeOf(b.add()); code != FailFirewall {
		t.Errorf("code = %q", code)
	}
	if err := b.remove(); err != nil || b.has(unitPath) || b.has(scriptPath) || !b.podman {
		t.Errorf("err = %v, calls = %v", err, b.calls)
	}

	// apt failed, then the person installed Podman
	b = newBox(t)
	b.fails["apt-get -y"] = true
	if code := codeOf(b.add()); code != FailInstall || b.saved().Installed {
		t.Errorf("code = %q, state = %+v", code, b.saved())
	}
	b.podman = true
	if err := b.remove(); err != nil || !b.podman {
		t.Errorf("err = %v, or the person's Podman is gone", err)
	}
}

func TestRemoveKeepsTheRecordWhenItCannotFinish(t *testing.T) {
	b := newBox(t)
	if err := b.add(); err != nil {
		t.Fatal(err)
	}
	b.fails["/bin/sh"] = true
	if code := codeOf(b.remove()); code != FailFirewall || !b.has(statePath) || !b.has(scriptPath) {
		t.Errorf("code = %q, or a retry has nothing to go by", code)
	}

	b.write(t, statePath, "{")
	delete(b.fails, "/bin/sh")
	if b.add() == nil {
		t.Error("add took a record it cannot read for an empty one")
	}
	calls := len(b.calls)
	if b.remove() == nil || len(b.calls) != calls {
		t.Errorf("remove took a record it cannot read for an empty one: %v", b.calls[calls:])
	}
}

func TestRemoveKeepsWhatIsThePersons(t *testing.T) {
	t.Run("containers", func(t *testing.T) {
		b := newBox(t)
		if err := b.add(); err != nil {
			t.Fatal(err)
		}
		b.answers["podman ps -aq"] = "ccc"
		if code := codeOf(b.remove()); code != FailContainers || !b.has(unitPath) {
			t.Errorf("code = %q, or the rules are gone", code)
		}
	})
	t.Run("a Podman that was there, and packages that need it", func(t *testing.T) {
		b := newBox(t)
		b.podman = true
		if err := b.add(); err != nil {
			t.Fatal(err)
		}
		if err := b.remove(); err != nil {
			t.Fatal(err)
		}
		if !b.podman {
			t.Errorf("took away what it did not add: %v", b.calls)
		}

		b = newBox(t)
		b.answers["apt-get -s remove"] = "Remv cockpit-podman [1]\nRemv podman [5.4.2]"
		if err := errors.Join(b.add(), b.remove()); err != nil {
			t.Fatal(err)
		}
		if !b.podman {
			t.Error("removed Podman from under another package")
		}
	})
	t.Run("never added", func(t *testing.T) {
		b := newBox(t)
		if err := b.remove(); err != nil || len(b.calls) != 0 {
			t.Errorf("err = %v, calls = %v", err, b.calls)
		}
	})
}

func TestResult(t *testing.T) {
	for log, want := range map[string][3]string{
		"a\n" + ResultPrefix + "ok\n":             {"ok", "", "a\n"},
		"a\n" + ResultPrefix + "failed install\n": {"", "install", "a\n"},
		"a\nb\n":                        {"", "", "a\nb\n"},
		ResultPrefix + "failed start\n": {"", "start", ""},
		"said " + ResultPrefix + "ok, in the middle\nb\n": {"", "", "said " + ResultPrefix + "ok, in the middle\nb\n"},
	} {
		ok, code, rest := Result(log)
		if ok != (want[0] == "ok") || code != want[1] || rest != want[2] {
			t.Errorf("Result(%q) = %v, %q, %q", log, ok, code, rest)
		}
	}
}

func TestDispatchIsThatWordOnly(t *testing.T) {
	if rest, ok := Dispatch([]string{"casaos", "podman", "add"}); !ok || len(rest) != 1 {
		t.Error("casaos podman add is not the command")
	}
	for _, args := range [][]string{{"casaos"}, {"casaos", "-c", "podman"}, {"casaos", "Podman"}} {
		if _, ok := Dispatch(args); ok {
			t.Errorf("%v is taken", args)
		}
	}
	if Run([]string{"purge"}) != 2 {
		t.Error("an unknown word is not refused")
	}
}
