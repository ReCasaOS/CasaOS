package service

import (
	"context"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS/pkg/nvidiatoolkit"
)

// ntStart is a box where the toolkit job may start: a Debian on amd64 with curl, gpg, a driver that
// answers, a Docker that discovers devices and lists no card yet, no toolkit, nothing running and no
// app busy. The fields are what a test changes; calls are the commands asked, in order.
type ntStart struct {
	updater  *systemPackageUpdater
	active   map[string]bool
	silent   bool // systemctl does not answer
	arch     string
	missing  map[string]bool
	smiErr   error
	smiLeft  time.Duration // what was left of the context nvidia-smi was given
	archLeft time.Duration // and dpkg --print-architecture
	cdi      string
	cdiErr   error
	devices  string
	runtimes string
	calls    []string
	asked    int // AppManagement
	apps     []string
	appsErr  error
	count    int // units started
	unit     string
	args     []string
}

func newNTStart(t *testing.T) *ntStart {
	t.Helper()
	b := &ntStart{
		active:   map[string]bool{},
		arch:     "amd64",
		missing:  map[string]bool{"nvidia-ctk": true},
		cdi:      `["/etc/cdi","/var/run/cdi"]`,
		devices:  `null`,
		runtimes: `{"io.containerd.runc.v2":{"path":"runc"},"runc":{"path":"runc"}}`,
	}
	u := newTestSystemPackageUpdater(t)
	u.command = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		call := strings.Join(append([]string{name}, args...), " ")
		b.calls = append(b.calls, call)
		switch {
		case name == "systemctl" && len(args) > 1 && args[0] == "show":
			if b.silent {
				return nil, errors.New("Failed to connect to bus")
			}
			if b.active[args[1]] {
				return []byte("active\n"), nil
			}
			return []byte("inactive\n"), nil
		case call == "dpkg --print-architecture":
			if deadline, ok := ctx.Deadline(); ok {
				b.archLeft = time.Until(deadline)
			}
			return []byte(b.arch + "\n"), nil
		case call == "nvidia-smi -L":
			if deadline, ok := ctx.Deadline(); ok {
				b.smiLeft = time.Until(deadline)
			}
			return []byte("GPU 0: NVIDIA GeForce RTX 3060 (UUID: GPU-x)\n"), b.smiErr
		case call == "docker info --format {{json .CDISpecDirs}}":
			return []byte(b.cdi + "\n"), b.cdiErr
		case call == "docker info --format {{json .DiscoveredDevices}}":
			return []byte(b.devices + "\n"), nil
		case call == "docker info --format {{json .Runtimes}}":
			return []byte(b.runtimes + "\n"), nil
		}
		t.Errorf("unexpected command %q", call)
		return nil, errors.New("unexpected")
	}
	u.lookPath = func(name string) (string, error) {
		if b.missing[name] {
			return "", errors.New("not found")
		}
		return "/usr/bin/" + name, nil
	}
	u.appOperations = func(context.Context) ([]string, error) { b.asked++; return b.apps, b.appsErr }
	u.start = func(_ string, unit string, args ...string) ([]byte, error) {
		b.count++
		b.unit, b.args = unit, args
		return nil, nil
	}
	b.updater = u
	return b
}

func (b *ntStart) asks(prefix string) bool {
	for _, call := range b.calls {
		if strings.HasPrefix(call, prefix) {
			return true
		}
	}
	return false
}

func (b *ntStart) log(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(b.updater.nvidiaToolkitLogPath())
	if err != nil {
		return "<none>"
	}
	return string(data)
}

const ntNonce = "0123456789abcdef0123456789abcdef"

// ntLog is a log of the job: the core's QUEUED line, then lines.
func ntLog(lines ...string) string {
	log := nvidiatoolkit.MarkPrefix + "QUEUED " + ntNonce + " 2026-08-13T01:00:00Z\n"
	for _, line := range lines {
		log += line + "\n"
	}
	return log
}

func ntMark(name string, fields ...string) string {
	return strings.Join(append([]string{nvidiatoolkit.MarkPrefix + name, ntNonce, "2026-08-13T01:01:00Z"}, fields...), " ")
}

// a run that ended a while ago, which a refusal leaves as it is
var ntOldRun = ntLog(ntMark("STARTED"), "apt says things", ntMark("FAILED", "install"))

func TestStartNvidiaToolkitStartsTheUnit(t *testing.T) {
	b := newNTStart(t)
	status, refusal, err := b.updater.StartNvidiaToolkit(context.Background())
	if err != nil || refusal != nil {
		t.Fatalf("error = %v, refusal = %#v", err, refusal)
	}
	if status.Run != (nvidiatoolkit.Run{State: "running", Phase: "preparing"}) {
		t.Errorf("status = %#v", status)
	}
	// the log is the core's QUEUED line alone, with a nonce of its own
	log := b.log(t)
	fields := strings.Fields(log)
	if len(fields) != 3 || fields[0] != nvidiatoolkit.MarkPrefix+"QUEUED" || fields[2] != "2026-08-13T01:02:03Z" || log != strings.Join(fields, " ")+"\n" {
		t.Fatalf("log = %q", log)
	}
	if got, want := b.updater.nvidiaToolkitLogPath(), strings.TrimSuffix(b.updater.logPath(), "package-update.log")+"nvidia-toolkit.log"; got != want {
		t.Errorf("log path = %q, want %q", got, want)
	}
	// systemd-run is given the unit and the arguments of nvidiaToolkitArgs, with that nonce and log
	want, err := nvidiaToolkitArgs(fields[1], b.updater.nvidiaToolkitLogPath(), "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if b.count != 1 || b.unit != nvidiatoolkit.Unit || !reflect.DeepEqual(b.args, want) {
		t.Errorf("started %d %q with\n%s", b.count, b.unit, strings.Join(b.args, "\n"))
	}
	if b.asked != 1 {
		t.Errorf("AppManagement asked %d times", b.asked)
	}
	// the status that follows is the same run
	b.active[nvidiatoolkit.Unit] = true
	if got := b.updater.NvidiaToolkitStatus(context.Background()); got.State != "running" || got.Phase != "preparing" {
		t.Errorf("status after the start = %#v", got)
	}
}

func TestStartNvidiaToolkitOnArm64(t *testing.T) {
	b := newNTStart(t)
	b.arch = "arm64"
	if _, refusal, err := b.updater.StartNvidiaToolkit(context.Background()); err != nil || refusal != nil {
		t.Fatalf("error = %v, refusal = %#v", err, refusal)
	}
	if !slices.Contains(b.args, "--setenv=CASAOS_NT_ARCH=arm64") {
		t.Errorf("args = %v", b.args)
	}
}

// One case per refusal, in the order the guards are looked at: each passes the guards before it, and
// the guards after it are not asked.
func TestStartNvidiaToolkitRefuses(t *testing.T) {
	cases := []struct {
		name   string
		tweak  func(*ntStart)
		code   string
		detail []string
		// not are the commands that must not have been asked; apps whether AppManagement was
		not  []string
		apps bool
	}{
		{"not a Debian", func(b *ntStart) {
			b.updater.readOSRelease = func() (map[string]string, error) { return map[string]string{"ID": "fedora"}, nil }
		}, "unsupported", nil, []string{"dpkg", "systemctl", "nvidia-smi", "docker"}, false},
		{"not root", func(b *ntStart) { b.updater.getEUID = func() int { return 1000 } }, "unsupported", nil, []string{"dpkg", "systemctl", "nvidia-smi", "docker"}, false},
		{"an architecture NVIDIA does not serve", func(b *ntStart) { b.arch = "armhf" }, "unsupported", nil, []string{"systemctl", "nvidia-smi", "docker"}, false},
		{"the job runs", func(b *ntStart) { b.active[nvidiatoolkit.Unit] = true }, "running", nil, []string{"nvidia-smi", "docker"}, false},
		{"the update of Docker runs", func(b *ntStart) { b.active[systemDockerUpdateUnit] = true }, "maintenance", nil, []string{"nvidia-smi", "docker"}, false},
		{"a package update runs", func(b *ntStart) { b.active[systemPackageUpdateUnit] = true }, "maintenance", nil, []string{"nvidia-smi", "docker"}, false},
		{"no curl nor gpg", func(b *ntStart) { b.missing["curl"], b.missing["gpg"] = true, true }, "tools", []string{"curl", "gpg"}, []string{"nvidia-smi", "docker"}, false},
		{"no gpg", func(b *ntStart) { b.missing["gpg"] = true }, "tools", []string{"gpg"}, []string{"nvidia-smi", "docker"}, false},
		{"no nvidia-smi", func(b *ntStart) { b.missing["nvidia-smi"] = true }, "no_driver", nil, []string{"nvidia-smi", "docker"}, false},
		{"nvidia-smi fails", func(b *ntStart) { b.smiErr = errors.New("exit status 9") }, "no_driver", nil, []string{"docker"}, false},
		{"docker info fails", func(b *ntStart) { b.cdi, b.cdiErr = "", errors.New("Cannot connect to the Docker daemon") }, "docker", nil, []string{"docker info --format {{json .DiscoveredDevices}}"}, false},
		{"no CDI spec dirs", func(b *ntStart) { b.cdi = "[]" }, "docker", nil, []string{"docker info --format {{json .DiscoveredDevices}}"}, false},
		{"CDI spec dirs null", func(b *ntStart) { b.cdi = "null" }, "docker", nil, []string{"docker info --format {{json .DiscoveredDevices}}"}, false},
		{"docker info says nothing", func(b *ntStart) { b.cdi = "" }, "docker", nil, []string{"docker info --format {{json .DiscoveredDevices}}"}, false},
		{"the toolkit is there and Docker lists the card", func(b *ntStart) {
			delete(b.missing, "nvidia-ctk")
			b.devices = `[{"Source":"cdi","ID":"nvidia.com/gpu=0"},{"Source":"cdi","ID":"nvidia.com/gpu=all"}]`
		}, "nothing", nil, nil, false},
		{"the toolkit is there and Docker has its runtime", func(b *ntStart) {
			delete(b.missing, "nvidia-ctk")
			b.runtimes = `{"nvidia":{"path":"nvidia-container-runtime"},"runc":{"path":"runc"}}`
		}, "nothing", nil, nil, false},
		{"apps are busy", func(b *ntStart) { b.apps = []string{"jellyfin", "immich", "jellyfin"} }, "apps", []string{"immich", "jellyfin"}, nil, true},
		{"AppManagement does not answer", func(b *ntStart) { b.appsErr = errors.New("connection refused") }, "apps", nil, nil, true},
		{"nobody to ask", func(b *ntStart) { b.updater.appOperations = nil }, "apps", nil, nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := newNTStart(t)
			writeFile(t, b.updater.nvidiaToolkitLogPath(), ntOldRun, 0o644)
			c.tweak(b)
			status, refusal, err := b.updater.StartNvidiaToolkit(context.Background())
			if err != nil || refusal == nil || refusal.Code != c.code || !reflect.DeepEqual(refusal.Detail, c.detail) {
				t.Fatalf("error = %v, refusal = %#v, want %s %v", err, refusal, c.code, c.detail)
			}
			if status.ErrorCode != c.code {
				t.Errorf("status = %#v", status)
			}
			// the refusal running answers with the run as the status says it (here the last one's log
			// with a unit that runs: its verdict); the others with nothing running
			if c.code != "running" && status.State != "idle" {
				t.Errorf("status = %#v", status)
			}
			for _, not := range c.not {
				if b.asks(not) {
					t.Errorf("%q was asked: %v", not, b.calls)
				}
			}
			if c.apps != (b.asked > 0) {
				t.Errorf("AppManagement asked %d times", b.asked)
			}
			if b.count != 0 {
				t.Error("a unit was started")
			}
			if got := b.log(t); got != ntOldRun {
				t.Errorf("the log of the last run was changed: %q", got)
			}
		})
	}
}

// The toolkit without the card, or the card without the toolkit, is not done: the job starts.
func TestStartNvidiaToolkitWhenItIsHalfThere(t *testing.T) {
	for name, tweak := range map[string]func(*ntStart){
		"nvidia-ctk, and Docker lists no card":    func(b *ntStart) { delete(b.missing, "nvidia-ctk") },
		"nvidia-ctk, and an engine older than 28": func(b *ntStart) { delete(b.missing, "nvidia-ctk"); b.devices = "" },
		"Docker lists another vendor's card": func(b *ntStart) {
			delete(b.missing, "nvidia-ctk")
			b.devices = `[{"Source":"cdi","ID":"amd.com/gpu=all"}]`
		},
		"Docker lists the card, and no nvidia-ctk": func(b *ntStart) { b.devices = `[{"Source":"cdi","ID":"nvidia.com/gpu=all"}]` },
		// a run that ended FAILED configure on such a spec may be retried: apps ask for nvidia.com/gpu=all
		"nvidia-ctk, and Docker lists the card by its index alone": func(b *ntStart) {
			delete(b.missing, "nvidia-ctk")
			b.devices = `[{"Source":"cdi","ID":"nvidia.com/gpu=0"}]`
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newNTStart(t)
			tweak(b)
			if _, refusal, err := b.updater.StartNvidiaToolkit(context.Background()); err != nil || refusal != nil || b.count != 1 {
				t.Errorf("error = %v, refusal = %#v, started %d", err, refusal, b.count)
			}
		})
	}
}

func TestStartNvidiaToolkitGivesNvidiaSmiThreeSeconds(t *testing.T) {
	b := newNTStart(t)
	if _, _, err := b.updater.StartNvidiaToolkit(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b.smiLeft <= 2*time.Second || b.smiLeft > 3*time.Second {
		t.Errorf("nvidia-smi had %v", b.smiLeft)
	}
	if b.archLeft <= 4*time.Second || b.archLeft > 5*time.Second {
		t.Errorf("dpkg --print-architecture had %v", b.archLeft)
	}
}

// A second start right after the first, before systemd has taken the unit up: the log says a run is
// there, and the second is refused.
func TestStartNvidiaToolkitTwiceInARow(t *testing.T) {
	b := newNTStart(t)
	if _, refusal, err := b.updater.StartNvidiaToolkit(context.Background()); err != nil || refusal != nil {
		t.Fatalf("error = %v, refusal = %#v", err, refusal)
	}
	first := b.log(t)
	logAgeOfPath(b.updater, b.updater.nvidiaToolkitLogPath(), time.Second)
	status, refusal, err := b.updater.StartNvidiaToolkit(context.Background())
	if err != nil || refusal == nil || refusal.Code != "running" || b.count != 1 || b.log(t) != first {
		t.Fatalf("error = %v, refusal = %#v, started %d", err, refusal, b.count)
	}
	if status.State != "finalizing" && status.State != "running" {
		t.Errorf("status = %#v", status)
	}
}

// Something starts while the slow guards run: the start looks again once it has the lock.
func TestStartNvidiaToolkitLooksAgainAfterTheSlowPart(t *testing.T) {
	for name, c := range map[string]struct{ unit, code string }{
		"the job":              {nvidiatoolkit.Unit, "running"},
		"the update of Docker": {systemDockerUpdateUnit, "maintenance"},
	} {
		t.Run(name, func(t *testing.T) {
			b := newNTStart(t)
			b.updater.appOperations = func(context.Context) ([]string, error) { b.active[c.unit] = true; return nil, nil }
			_, refusal, err := b.updater.StartNvidiaToolkit(context.Background())
			if err != nil || refusal == nil || refusal.Code != c.code || b.count != 0 || b.log(t) != "<none>" {
				t.Fatalf("error = %v, refusal = %#v, started %d, want %s", err, refusal, b.count, c.code)
			}
		})
	}
}

// The update of Docker and this job exclude each other.
func TestTheDockerUpdateWaitsForTheToolkitJob(t *testing.T) {
	s := newStartBox(t, func(b *aptBox) { b.activeUnits = map[string]bool{nvidiatoolkit.Unit: true} })
	_, err := s.updater.startDockerUpdate(s.planID, false)
	var refusal *DockerUpdateRefusal
	if !errors.As(err, &refusal) || refusal.Code != "maintenance" || s.started.count != 0 {
		t.Fatalf("error = %v, started %d, want the refusal maintenance", err, s.started.count)
	}
	if _, busy := s.updater.maintenanceBusy(context.Background(), ""); !busy {
		t.Error("the toolkit job does not make the box busy")
	}
}

func TestStartNvidiaToolkitWritesAWholeRunWhenSystemdRunFails(t *testing.T) {
	b := newNTStart(t)
	b.updater.start = func(string, string, ...string) ([]byte, error) {
		b.count++
		return []byte("Failed to start transient service unit: Access denied\n"), errors.New("exit status 1")
	}
	status, refusal, err := b.updater.StartNvidiaToolkit(context.Background())
	if err == nil || refusal != nil || !strings.Contains(err.Error(), "Access denied") {
		t.Fatalf("error = %v, refusal = %#v", err, refusal)
	}
	if status.State != "failed" || status.ErrorCode != "start" || !strings.Contains(status.Log, "Access denied") {
		t.Errorf("status = %#v", status)
	}
	lines := strings.Split(strings.TrimSpace(b.log(t)), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[2], nvidiatoolkit.MarkPrefix+"FAILED ") || !strings.HasSuffix(lines[2], " start") {
		t.Errorf("log = %q", lines)
	}
	if got := b.updater.NvidiaToolkitStatus(context.Background()); got.State != "failed" || got.ErrorCode != "start" {
		t.Errorf("the status that follows = %#v", got)
	}
}

func TestStartNvidiaToolkitDoesNotStartWhenTheLogCannotBeWritten(t *testing.T) {
	b := newNTStart(t)
	b.updater.writeFile = func(string, []byte, os.FileMode) error { return errors.New("read-only file system") }
	status, refusal, err := b.updater.StartNvidiaToolkit(context.Background())
	if err == nil || refusal != nil || b.count != 0 || status.State != "failed" {
		t.Fatalf("error = %v, refusal = %#v, started %d, status = %#v", err, refusal, b.count, status)
	}
}

// logAgeOfPath makes the updater see the file at path written age ago.
func logAgeOfPath(u *systemPackageUpdater, path string, age time.Duration) {
	now := u.now()
	u.stat = func(p string) (os.FileInfo, error) {
		if p == path {
			return &testFileInfo{modTime: now.Add(-age)}, nil
		}
		if p == "/var/run/reboot-required" {
			return nil, os.ErrNotExist
		}
		return os.Stat(p)
	}
}

func TestNvidiaToolkitStatus(t *testing.T) {
	succeeded := ntLog(ntMark("STARTED"), "Setting up nvidia-container-toolkit (1.17.8-1) ...", ntMark("REPOSITORY"), ntMark("INSTALLED"), ntMark("SUCCESS"))
	failed := ntLog(ntMark("STARTED"), "E: Unable to locate package", ntMark("FAILED", "install"))
	installing := ntLog(ntMark("STARTED"), ntMark("REPOSITORY"), "Unpacking libnvidia-container1 ...")
	cases := []struct {
		name   string
		log    string // "" for none
		active bool
		silent bool
		age    time.Duration
		want   nvidiatoolkit.Run
	}{
		{"no run", "", false, false, time.Hour, nvidiatoolkit.Run{State: "idle"}},
		{"a unit that is not in the log", "", true, false, time.Hour, nvidiatoolkit.Run{State: "running"}},
		{"installing", installing, true, false, time.Hour, nvidiatoolkit.Run{State: "running", Phase: "installing", Log: "Unpacking libnvidia-container1 ...\n"}},
		{"succeeded", succeeded, false, false, time.Hour, nvidiatoolkit.Run{State: "succeeded", Outcome: "success", Log: "Setting up nvidia-container-toolkit (1.17.8-1) ...\n"}},
		{"failed", failed, false, false, time.Hour, nvidiatoolkit.Run{State: "failed", ErrorCode: "install", Log: "E: Unable to locate package\n"}},
		// the last line is there and the unit has not ended yet: the verdict
		{"a verdict while the unit ends", succeeded, true, false, 0, nvidiatoolkit.Run{State: "succeeded", Outcome: "success", Log: "Setting up nvidia-container-toolkit (1.17.8-1) ...\n"}},
		// the unit is gone and its last line may not be in the log yet
		{"gone just now", installing, false, false, 5 * time.Second, nvidiatoolkit.Run{State: "finalizing", Phase: "installing", Log: "Unpacking libnvidia-container1 ...\n"}},
		{"gone a while ago", installing, false, false, time.Minute, nvidiatoolkit.Run{State: "failed", ErrorCode: "no_result", Log: "Unpacking libnvidia-container1 ...\n"}},
		{"never started", ntLog(), false, false, time.Minute, nvidiatoolkit.Run{State: "failed", ErrorCode: "start"}},
		// systemd does not answer: a log written a little while ago is a run that goes on
		{"systemd silent, the log recent", installing, false, true, 10 * time.Minute, nvidiatoolkit.Run{State: "running", Phase: "installing", Log: "Unpacking libnvidia-container1 ...\n"}},
		{"systemd silent, the log old", installing, false, true, time.Hour, nvidiatoolkit.Run{State: "failed", ErrorCode: "no_result", Log: "Unpacking libnvidia-container1 ...\n"}},
		{"systemd silent, a verdict", failed, false, true, 0, nvidiatoolkit.Run{State: "failed", ErrorCode: "install", Log: "E: Unable to locate package\n"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := newNTStart(t)
			if c.log != "" {
				writeFile(t, b.updater.nvidiaToolkitLogPath(), c.log, 0o644)
			}
			logAgeOfPath(b.updater, b.updater.nvidiaToolkitLogPath(), c.age)
			b.active[nvidiatoolkit.Unit], b.silent = c.active, c.silent
			if got := b.updater.NvidiaToolkitStatus(context.Background()); got.Run != c.want {
				t.Errorf("status = %#v\nwant     %#v", got.Run, c.want)
			}
			// the page polls the status every 2 s: it asks systemd about the unit and nothing else
			for _, call := range b.calls {
				if call != "systemctl show "+nvidiatoolkit.Unit+" --property=ActiveState --value" {
					t.Errorf("the status ran %q", call)
				}
			}
		})
	}
}

// A first line that is not the core's QUEUED is no run: idle, and a start goes ahead. A valid QUEUED
// followed by lines that are no markers is a run that said nothing.
func TestNvidiaToolkitStatusOfALogThatIsNotARun(t *testing.T) {
	for name, log := range map[string]string{
		"garbage":            "garbage\n" + ntMark("SUCCESS") + "\n",
		"a QUEUED, no nonce": nvidiatoolkit.MarkPrefix + "QUEUED 2026-08-13T01:00:00Z\n",
		"a QUEUED, bad time": nvidiatoolkit.MarkPrefix + "QUEUED " + ntNonce + " yesterday\n",
		"another job's":      "CASAOS_DOCKER_UPDATE_QUEUED " + ntNonce + " 2026-08-13T01:00:00Z\n",
	} {
		t.Run(name, func(t *testing.T) {
			b := newNTStart(t)
			writeFile(t, b.updater.nvidiaToolkitLogPath(), log, 0o644)
			logAgeOfPath(b.updater, b.updater.nvidiaToolkitLogPath(), time.Second)
			if got := b.updater.NvidiaToolkitStatus(context.Background()); got.Run != (nvidiatoolkit.Run{State: "idle"}) {
				t.Errorf("status = %#v", got)
			}
			if _, refusal, err := b.updater.StartNvidiaToolkit(context.Background()); err != nil || refusal != nil || b.count != 1 {
				t.Errorf("error = %v, refusal = %#v, started %d", err, refusal, b.count)
			}
		})
	}
	// the core's line, then garbage and markers of another nonce: a run that never started, once quiet
	b := newNTStart(t)
	garbage := ntLog("\x00\x01 not a marker", nvidiatoolkit.MarkPrefix+"SUCCESS ffffffffffffffffffffffffffffffff 2026-08-13T01:01:00Z", nvidiatoolkit.MarkPrefix+"STARTED")
	writeFile(t, b.updater.nvidiaToolkitLogPath(), garbage, 0o644)
	logAgeOfPath(b.updater, b.updater.nvidiaToolkitLogPath(), time.Minute)
	if got := b.updater.NvidiaToolkitStatus(context.Background()); got.State != "failed" || got.ErrorCode != "start" || !strings.Contains(got.Log, "not a marker") {
		t.Errorf("status = %#v", got)
	}
}

// The packages update and this job exclude each other too.
func TestThePackagesUpdateWaitsForTheToolkitJob(t *testing.T) {
	updater := newTestSystemPackageUpdater(t)
	box := &aptBox{upgradeSimulation: simLibc, installSimulation: simLibc, activeUnits: map[string]bool{nvidiatoolkit.Unit: true}}
	updater.command = box.command
	var started bool
	updater.start = func(string, string, ...string) ([]byte, error) { started = true; return nil, nil }
	if _, err := updater.startUpdate(); !errors.Is(err, ErrSystemMaintenanceBusy) || started {
		t.Fatalf("startUpdate() error = %v, started = %v", err, started)
	}
}

func TestNvidiaToolkitStatusOnAHostThatCannotRunTheJob(t *testing.T) {
	b := newNTStart(t)
	writeFile(t, b.updater.nvidiaToolkitLogPath(), ntOldRun, 0o644)
	b.updater.getEUID = func() int { return 1000 }
	if got := b.updater.NvidiaToolkitStatus(context.Background()); got.Run != (nvidiatoolkit.Run{State: "idle"}) {
		t.Errorf("status = %#v", got)
	}
}

// The log shown is the end of a long one, as the Docker update's; the markers are read from all of it.
func TestNvidiaToolkitStatusShowsTheEndOfALongLog(t *testing.T) {
	b := newNTStart(t)
	filler := strings.Repeat("Get:1 https://nvidia.github.io/libnvidia-container/stable/deb/amd64 Packages\n", 4000) // ~300 KiB
	log := ntLog(ntMark("STARTED"), ntMark("REPOSITORY")) + filler + "the last line\n" + ntMark("INSTALLED") + "\n" + ntMark("SUCCESS") + "\n"
	writeFile(t, b.updater.nvidiaToolkitLogPath(), log, 0o644)
	got := b.updater.NvidiaToolkitStatus(context.Background())
	if got.State != "succeeded" || got.Outcome != "success" {
		t.Fatalf("status = %s %s", got.State, got.Outcome)
	}
	if len(got.Log) != systemPackageLogMaxBytes || !strings.HasPrefix(got.Log, "[Earlier log output omitted]\n") || !strings.HasSuffix(got.Log, "Packages\nthe last line\n") {
		t.Errorf("log of %d bytes: %q ... %q", len(got.Log), got.Log[:60], got.Log[len(got.Log)-40:])
	}
}

func TestNvidiaToolkitIsTheSameThroughTheService(t *testing.T) {
	b := newNTStart(t)
	system := &systemService{packageUpdates: b.updater}
	if _, refusal, err := system.StartNvidiaToolkit(context.Background()); err != nil || refusal != nil || b.count != 1 {
		t.Fatalf("error = %v, refusal = %#v, started %d", err, refusal, b.count)
	}
	b.active[nvidiatoolkit.Unit] = true
	if got := system.NvidiaToolkitStatus(context.Background()); got.State != "running" {
		t.Errorf("status = %#v", got)
	}
}

// The toolkit job is maintenance as the Docker update is: every job of the box waits for both.
func TestTheMaintenanceUnitsNameTheToolkitJob(t *testing.T) {
	if slices.Contains(systemMaintenanceUnits, systemDockerUpdateUnit) && !slices.Contains(systemMaintenanceUnits, nvidiatoolkit.Unit) {
		t.Errorf("systemMaintenanceUnits names the Docker update and not the toolkit job: %v", systemMaintenanceUnits)
	}
}
