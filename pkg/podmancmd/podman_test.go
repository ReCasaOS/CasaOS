package podmancmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

const ownConfig = `{"data-root": "/mnt/docker", "log-opts": {"max-size": "10m"}}`

// box is a Debian 13 with Docker, as the commands of the job see it.
type box struct {
	*job
	out     bytes.Buffer
	answers map[string]string // by the start of the command line
	fails   map[string]bool
	calls   []string
	podman  bool
}

func newBox(t *testing.T, config string) *box {
	t.Helper()
	b := &box{answers: map[string]string{
		"docker version --format {{json": `[{"Name":"Engine"}]`,
		"docker ps":                      "aaa\nbbb",
		"iptables -S":                    "-P FORWARD DROP\n-A FORWARD -j DOCKER-USER",
		"ip6tables -S":                   "-P FORWARD ACCEPT",
		"systemctl is-enabled":           "disabled",
		"apt-get -s remove":              "Remv podman [5.4.2]",
		"podman --url":                   "5.4.2",
	}, fails: map[string]bool{"ufw": true}}
	b.job = &job{ctx: context.Background(), root: t.TempDir(), out: &b.out, sleep: func(time.Duration) {}}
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
	for _, dir := range []string{"/etc/docker", "/var/lib/casaos"} {
		if err := os.MkdirAll(b.path(dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	b.write(t, "/etc/os-release", "ID=debian\nVERSION_ID=\"13\"\n")
	if config != "" {
		b.write(t, daemonPath, config)
	}
	return b
}

func (b *box) write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(b.path(path), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (b *box) config(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(b.path(daemonPath))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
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

func sameJSON(t *testing.T, got, want string) {
	t.Helper()
	var a, b any
	if json.Unmarshal([]byte(got), &a) != nil || json.Unmarshal([]byte(want), &b) != nil {
		t.Fatalf("not JSON: %q / %q", got, want)
	}
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	if string(x) != string(y) {
		t.Errorf("daemon.json = %s, want %s", x, y)
	}
}

func TestAddThenRemoveLeavesDockersConfigurationAsItWas(t *testing.T) {
	for name, config := range map[string]string{"a configuration of the person": ownConfig, "no file": ""} {
		t.Run(name, func(t *testing.T) {
			b := newBox(t, config)
			if err := b.add(); err != nil {
				t.Fatal(err)
			}
			want := `{"ip-forward-no-drop": true}`
			if config != "" {
				want = `{"data-root": "/mnt/docker", "log-opts": {"max-size": "10m"}, "ip-forward-no-drop": true}`
			}
			sameJSON(t, b.config(t), want)
			for _, call := range []string{"systemctl restart docker.service", "docker start aaa bbb", "iptables -P FORWARD ACCEPT", "systemctl enable podman.socket podman-restart.service", "systemctl start podman.socket"} {
				if !b.called(call) {
					t.Errorf("not called: %s", call)
				}
			}
			if b.called("ip6tables -P") {
				t.Error("a policy that was not DROP was set")
			}
			if !b.load().Done {
				t.Error("not written as done")
			}

			if err := b.remove(); err != nil {
				t.Fatal(err)
			}
			if config == "" {
				if b.config(t) != "" {
					t.Errorf("the file made by add stays: %s", b.config(t))
				}
			} else {
				sameJSON(t, b.config(t), config)
			}
			if b.podman || !b.called("systemctl disable --now podman.socket podman-restart.service") {
				t.Error("Podman, or its units, stay")
			}
		})
	}
}

func TestAddAgainChangesNothing(t *testing.T) {
	b := newBox(t, ownConfig)
	if err := b.add(); err != nil {
		t.Fatal(err)
	}
	b.calls = nil
	b.answers["systemctl is-enabled"] = "enabled"
	if err := b.add(); err != nil {
		t.Fatal(err)
	}
	if b.called("systemctl restart") || b.called("apt-get") {
		t.Errorf("a second add changed the box: %v", b.calls)
	}
	if s := b.load(); !s.Installed || !s.DaemonKey || len(s.Units) != 2 {
		t.Errorf("a second add forgot what the first did: %+v", s)
	}
}

func TestAddRefusesBeforeItChangesAnything(t *testing.T) {
	for name, c := range map[string]struct {
		code string
		set  func(t *testing.T, b *box)
	}{
		"Debian 12":            {FailUnsupported, func(t *testing.T, b *box) { b.write(t, "/etc/os-release", "ID=debian\nVERSION_ID=\"12\"\n") }},
		"Podman as Docker":     {FailPodmanDocker, func(_ *testing.T, b *box) { b.answers["docker version --format {{json"] = `[{"Name":"Podman Engine"}]` }},
		"Docker down":          {FailDocker, func(_ *testing.T, b *box) { b.fails["docker version"] = true }},
		"an old Docker":        {FailDockerConfig, func(_ *testing.T, b *box) { b.fails["dockerd --validate"] = true }},
		"a broken daemon.json": {FailDockerConfig, func(t *testing.T, b *box) { b.write(t, daemonPath, "{ not json") }},
		"a daemon.json null":   {FailDockerConfig, func(t *testing.T, b *box) { b.write(t, daemonPath, "null") }},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBox(t, ownConfig)
			c.set(t, b)
			before := b.config(t)
			if code := codeOf(b.add()); code != c.code {
				t.Errorf("code = %q, want %q", code, c.code)
			}
			if b.config(t) != before || b.called("apt-get") || b.called("systemctl") {
				t.Errorf("the box was changed: %v", b.calls)
			}
		})
	}
}

func TestADockerThatDoesNotComeBackGetsItsOldConfiguration(t *testing.T) {
	b := newBox(t, ownConfig)
	inner := b.run
	b.run = func(ctx context.Context, name string, args ...string) (string, error) {
		out, err := inner(ctx, name, args...)
		if name == "systemctl" && args[0] == "restart" && strings.Contains(b.config(t), noDrop) {
			return "Job for docker.service failed", errors.New("exit 1")
		}
		return out, err
	}
	if code := codeOf(b.add()); code != FailRestart {
		t.Errorf("code = %q", code)
	}
	if b.config(t) != ownConfig {
		t.Errorf("daemon.json = %s", b.config(t))
	}
	if !b.called("docker start aaa bbb") {
		t.Error("the apps were not started again")
	}
	if s := b.load(); s.Done || s.DaemonKey || !s.Installed {
		t.Errorf("state = %+v", s)
	}
}

func TestAFirewallOfThePersonIsLeftAlone(t *testing.T) {
	b := newBox(t, "")
	delete(b.fails, "ufw")
	b.answers["ufw status"] = "Status: active"
	if err := b.add(); err != nil {
		t.Fatal(err)
	}
	if b.called("iptables -P") || !strings.Contains(b.out.String(), "ufw route allow") {
		t.Errorf("out = %s", b.out.String())
	}
}

func TestRemoveKeepsWhatIsThePersons(t *testing.T) {
	t.Run("containers", func(t *testing.T) {
		b := newBox(t, "")
		if err := b.add(); err != nil {
			t.Fatal(err)
		}
		b.answers["podman ps -aq"] = "ccc"
		if code := codeOf(b.remove()); code != FailContainers || !strings.Contains(b.config(t), noDrop) {
			t.Errorf("code = %q, daemon.json = %s", code, b.config(t))
		}
	})
	t.Run("a Podman that was there, and packages that need it", func(t *testing.T) {
		b := newBox(t, `{"ip-forward-no-drop": true}`)
		b.podman = true
		if err := b.add(); err != nil {
			t.Fatal(err)
		}
		if err := b.remove(); err != nil {
			t.Fatal(err)
		}
		if !b.podman || !strings.Contains(b.config(t), noDrop) || b.called("systemctl restart") {
			t.Errorf("took away what it did not add: %v", b.calls)
		}

		b = newBox(t, "")
		b.answers["apt-get -s remove"] = "Remv cockpit-podman [1]\nRemv podman [5.4.2]"
		if err := errors.Join(b.add(), b.remove()); err != nil {
			t.Fatal(err)
		}
		if !b.podman {
			t.Error("removed Podman from under another package")
		}
	})
	t.Run("never added", func(t *testing.T) {
		b := newBox(t, ownConfig)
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
