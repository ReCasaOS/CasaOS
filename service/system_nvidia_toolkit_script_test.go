package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS/pkg/nvidiatoolkit"
)

// The toolkit job's script is run as it is, by /bin/sh, against fakes of the programs it calls (curl, gpg,
// apt-get, apt-cache, docker, systemctl, nvidia-smi, sleep, date, timeout) on a PATH of their own. The files
// it writes are the keyring and the source, whose paths it takes from its environment like the Docker
// update takes apt's (CASAOS_NT_KEYRING, CASAOS_NT_SOURCE, set by nvidiaToolkitArgs to the real ones): here
// they are under the test's own root. Its temporary files go to TMPDIR, which the test points at a folder
// it looks at afterwards.

// the key file as gpg --show-keys --with-colons prints it (NVIDIA's, measured in Task 0)
const ntNvidiaColons = `pub:-:4096:1:DDCAE044F796ECB0:1506629681:::-:::escESC::::::23::0:
fpr:::::::::C95B321B61E88C1809C4F759DDCAE044F796ECB0:
uid:-::::1506629681::9BE8A38F19AEBA8F6DDE06E4BE97F2BD8F8C5AA3::NVIDIA CORPORATION (Open Source Projects) <cudatools@nvidia.com>::::::::::0:
sub:e:2048:1:6ED91CA3AC1160CD:1568837776:1623802584:::::s::::::23:
fpr:::::::::2041629BF5352FAC178A9B1F6ED91CA3AC1160CD:
`

const ntKeyFile = "-----BEGIN PGP PUBLIC KEY BLOCK-----\nfake\n-----END PGP PUBLIC KEY BLOCK-----\n"

// what apt-get -s prints for the toolkit on a box that has none of it (1.17.8, the four packages it is made of)
const ntSimulation = `NOTE: This is only a simulation!
      apt-get needs root privileges for real execution.
Inst libnvidia-container1 (1.17.8-1 https://nvidia.github.io/libnvidia-container/stable/deb/amd64  [amd64])
Inst libnvidia-container-tools (1.17.8-1 https://nvidia.github.io/libnvidia-container/stable/deb/amd64  [amd64])
Inst nvidia-container-toolkit-base (1.17.8-1 https://nvidia.github.io/libnvidia-container/stable/deb/amd64  [amd64])
Inst nvidia-container-toolkit (1.17.8-1 https://nvidia.github.io/libnvidia-container/stable/deb/amd64  [amd64])
Conf libnvidia-container1 (1.17.8-1 https://nvidia.github.io/libnvidia-container/stable/deb/amd64  [amd64])
Conf libnvidia-container-tools (1.17.8-1 https://nvidia.github.io/libnvidia-container/stable/deb/amd64  [amd64])
Conf nvidia-container-toolkit-base (1.17.8-1 https://nvidia.github.io/libnvidia-container/stable/deb/amd64  [amd64])
Conf nvidia-container-toolkit (1.17.8-1 https://nvidia.github.io/libnvidia-container/stable/deb/amd64  [amd64])
`

const ntSourceLine = "deb [signed-by=/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg] https://nvidia.github.io/libnvidia-container/stable/deb/amd64 /\n"

const fakeNTCurl = `#!/bin/sh
d=$FAKE_DIR
echo "curl $*" >> "$d/calls.log"
out=
while [ $# -gt 0 ]; do
	case $1 in -o) out=$2; shift ;; esac
	shift
done
rc=$(cat "$d/curl.rc" 2>/dev/null || echo 0)
[ "$rc" -eq 0 ] || exit "$rc"
cp "$d/key.asc" "$out"
`

// gpg shows what gpg.colons holds (keyring.colons, when it is there, for the keyring it made), and
// import-exports a key by putting a mark in front of it
const fakeNTGpg = `#!/bin/sh
d=$FAKE_DIR
echo "gpg $*" >> "$d/calls.log"
for last; do :; done
case " $* " in
*" --show-keys "*)
	case $last in
	*.casaos-new) [ ! -f "$d/keyring.colons" ] || { cat "$d/keyring.colons"; exit 0; } ;;
	esac
	cat "$d/gpg.colons" 2>/dev/null ;;
*" --import "*)
	rc=$(cat "$d/import.rc" 2>/dev/null || echo 0)
	[ "$rc" -eq 0 ] || exit "$rc"
	printf 'EXPORTED:'
	cat "$last" ;;
esac
exit 0
`

const fakeNTAptGet = `#!/bin/sh
d=$FAKE_DIR
echo "apt-get $*" >> "$d/calls.log"
case " $* " in
*" update ")
	# an update that hangs (until it is killed) when the test says so
	if [ -f "$d/update.block" ]; then : > "$d/update.started"; exec /bin/sleep 30; fi
	exit "$(cat "$d/update.rc" 2>/dev/null || echo 0)" ;;
*" -s "*)
	cat "$d/sim.txt" 2>/dev/null
	exit "$(cat "$d/sim.rc" 2>/dev/null || echo 0)" ;;
esac
# an install that hangs (until it is killed) when the test says so
if [ -f "$d/install.block" ]; then : > "$d/install.started"; exec /bin/sleep 30; fi
rc=$(cat "$d/install.rc" 2>/dev/null || echo 0)
[ "$rc" -ne 0 ] || : > "$d/installed"
exit "$rc"
`

// what apt-cache policy says of the toolkit once NVIDIA's index is there ($ARCH: the box's)
const ntPolicy = `nvidia-container-toolkit:
  Installed: (none)
  Candidate: 1.17.8-1
  Version table:
     1.17.8-1 500
        500 https://nvidia.github.io/libnvidia-container/stable/deb/$ARCH  Packages
`

// apt-cache says policy.txt, or ntPolicy for the job's architecture; it writes down the locale it ran in
const fakeNTAptCache = `#!/bin/sh
d=$FAKE_DIR
echo "apt-cache $* (LC_ALL=${LC_ALL:-})" >> "$d/calls.log"
if [ -f "$d/policy.txt" ]; then cat "$d/policy.txt"; else sed "s/[$]ARCH/$CASAOS_NT_ARCH/" "$d/policy.default"; fi
exit "$(cat "$d/policy.rc" 2>/dev/null || echo 0)"
`

// docker lists the card from its devices.after-th look on (never, without the file)
const fakeNTDocker = `#!/bin/sh
d=$FAKE_DIR
echo "docker $*" >> "$d/calls.log"
case "$*" in
info*)
	# an engine that has no such field (info.err: what it says)
	if [ -f "$d/info.err" ]; then cat "$d/info.err" >&2; exit 1; fi
	n=$(cat "$d/info.count" 2>/dev/null || echo 0)
	n=$((n + 1))
	echo "$n" > "$d/info.count"
	after=$(cat "$d/devices.after" 2>/dev/null || echo 1000000)
	# devices.json: the devices it lists then, when not the card and its "all"
	if [ "$n" -lt "$after" ]; then echo null
	elif [ -f "$d/devices.json" ]; then cat "$d/devices.json"
	else echo '[{"Source":"cdi","ID":"nvidia.com/gpu=0"},{"Source":"cdi","ID":"nvidia.com/gpu=all"}]'; fi ;;
esac
exit 0
`

const fakeNTSystemctl = `#!/bin/sh
d=$FAKE_DIR
echo "systemctl $*" >> "$d/calls.log"
case "$1" in
cat) exit "$(cat "$d/unit.rc" 2>/dev/null || echo 0)" ;;
esac
exit 0
`

// dpkg-query says dpkg.txt (its "${db:Status-Abbrev} ${Package}" lines), and 1 without it: no such package.
// printf and not echo: dash's echo turns the \n of its format into a line break.
const fakeNTDpkgQuery = `#!/bin/sh
printf '%s\n' "dpkg-query $*" >> "$FAKE_DIR/calls.log"
[ -f "$FAKE_DIR/dpkg.txt" ] || exit 1
cat "$FAKE_DIR/dpkg.txt"
`

const fakeNTNvidiaSmi = `#!/bin/sh
echo "nvidia-smi $*" >> "$FAKE_DIR/calls.log"
exit "$(cat "$FAKE_DIR/smi.rc" 2>/dev/null || echo 0)"
`

type ntBox struct {
	t   *testing.T
	dir string
	env map[string]string
}

func newNTBox(t *testing.T) *ntBox {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the job's script is for a Linux shell")
	}
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("the job's script is run by /bin/sh, which this host does not have")
	}
	dir := t.TempDir()
	b := &ntBox{t: t, dir: dir, env: map[string]string{}}
	for name, body := range map[string]string{
		"curl": fakeNTCurl, "gpg": fakeNTGpg, "apt-get": fakeNTAptGet, "apt-cache": fakeNTAptCache, "docker": fakeNTDocker,
		"systemctl": fakeNTSystemctl, "nvidia-smi": fakeNTNvidiaSmi, "sleep": fakeSleep, "date": fakeDate, "timeout": fakeTimeout,
		"dpkg-query": fakeNTDpkgQuery,
	} {
		writeFile(t, filepath.Join(dir, "bin", name), body, 0o755)
	}
	for _, sub := range []string{"tmp", "root/usr/share/keyrings", "root/etc/apt/sources.list.d"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	b.set("key.asc", ntKeyFile)
	b.set("gpg.colons", ntNvidiaColons)
	// Docker lists the card on its second look
	b.set("devices.after", "2\n")
	b.set("sim.txt", ntSimulation)
	b.set("policy.default", ntPolicy)
	return b
}

func (b *ntBox) set(name, content string) {
	b.t.Helper()
	writeFile(b.t, filepath.Join(b.dir, name), content, 0o644)
}

func (b *ntBox) path(name string) string { return filepath.Join(b.dir, name) }

func (b *ntBox) keyring() string {
	return b.path("root/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg")
}
func (b *ntBox) source() string {
	return b.path("root/etc/apt/sources.list.d/nvidia-container-toolkit.list")
}
func (b *ntBox) logPath() string { return b.path("nvidia-toolkit.log") }

// read is the content of a file, and "<none>" for a file that is not there.
func (b *ntBox) read(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return "<none>"
	}
	return string(data)
}

type ntRun struct {
	log   string
	exit  int
	calls []string
	run   nvidiatoolkit.Run
}

func (r ntRun) called(prefix string) int {
	var n int
	for _, call := range r.calls {
		if strings.HasPrefix(call, prefix) {
			n++
		}
	}
	return n
}

func (r ntRun) withPrefix(prefix string) []string {
	var calls []string
	for _, call := range r.calls {
		if strings.HasPrefix(call, prefix) {
			calls = append(calls, call)
		}
	}
	return calls
}

const ntQueued = "2026-10-09T09:59:00Z"

// run writes the line the core writes first, then runs the script as systemd-run would: with the
// argument the core gives it, after what systemd does to the words of a command.
func (b *ntBox) run() ntRun {
	b.t.Helper()
	return b.runWith(func(cmd *exec.Cmd) ([]byte, error) { return cmd.CombinedOutput() })
}

// runWith is run, with the command run by do (which may stop it on the way).
func (b *ntBox) runWith(do func(*exec.Cmd) ([]byte, error)) ntRun {
	b.t.Helper()
	writeFile(b.t, b.logPath(), nvidiatoolkit.MarkPrefix+"QUEUED "+scriptNonce+" "+ntQueued+"\n", 0o644)
	env := map[string]string{
		"PATH":                  filepath.Join(b.dir, "bin") + ":/usr/bin:/bin",
		"FAKE_DIR":              b.dir,
		"TMPDIR":                b.path("tmp"),
		"HOME":                  b.path("home"),
		"CASAOS_NT_NONCE":       scriptNonce,
		"CASAOS_NT_LOG":         b.logPath(),
		"CASAOS_NT_ARCH":        "amd64",
		"CASAOS_NT_FINGERPRINT": nvidiatoolkit.KeyFingerprint,
		"CASAOS_NT_KEYRING":     b.keyring(),
		"CASAOS_NT_SOURCE":      b.source(),
		"CASAOS_NT_ROOT":        b.path("root"),
		"CASAOS_NT_WAIT":        "10",
		"CASAOS_NT_POLL":        "2",
		"DEBIAN_FRONTEND":       "noninteractive",
	}
	for k, v := range b.env {
		if v == unsetEnv {
			delete(env, k)
		} else {
			env[k] = v
		}
	}
	var environ []string
	for k, v := range env {
		environ = append(environ, k+"="+v)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	argv := systemdExpandArgv([]string{"/bin/sh", "-c", systemdShellArg(nvidiaToolkitScript)}, env)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = environ
	cmd.Dir = b.dir
	out, err := do(cmd)
	var result ntRun
	var exitErr *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exitErr):
		result.exit = exitErr.ExitCode()
	default:
		b.t.Fatalf("the script did not run: %v", err)
	}
	if ctx.Err() != nil {
		b.t.Fatalf("the script did not end: %s", out)
	}
	if len(out) > 0 {
		b.t.Logf("the unit's own output: %s", out)
	}
	result.log = b.read(b.logPath())
	result.run = nvidiatoolkit.ParseRun(result.log, false)
	calls, _ := os.ReadFile(b.path("calls.log"))
	result.calls = strings.Split(strings.TrimSpace(string(calls)), "\n")
	return result
}

// ntMarkers are the names of the job's marker lines after QUEUED, in the order written.
func ntMarkers(log string) []string {
	var kinds []string
	for _, line := range strings.Split(log, "\n")[1:] {
		if rest, ok := strings.CutPrefix(line, nvidiatoolkit.MarkPrefix); ok {
			kind, _, _ := strings.Cut(rest, " ")
			kinds = append(kinds, kind)
		}
	}
	return kinds
}

// checkNTRun holds of every run that got past its environment: each marker carries the nonce and a time,
// there is one terminal marker and it is the last line; Docker's service and its configuration are left
// alone; no temporary file is left behind, here or next to the files the job writes.
func (b *ntBox) checkNTRun(r ntRun) {
	b.t.Helper()
	lines := strings.Split(strings.TrimRight(r.log, "\n"), "\n")
	var terminals int
	for i, line := range lines {
		rest, ok := strings.CutPrefix(line, nvidiatoolkit.MarkPrefix)
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) < 3 || fields[1] != scriptNonce {
			b.t.Errorf("a marker without the nonce: %q", line)
		} else if _, err := time.Parse(time.RFC3339, fields[2]); err != nil {
			b.t.Errorf("a marker without a time: %q", line)
		}
		if fields[0] == "SUCCESS" || fields[0] == "FAILED" {
			terminals++
			if i != len(lines)-1 {
				b.t.Errorf("the terminal marker %q is not the last line", line)
			}
		}
	}
	if terminals != 1 {
		b.t.Errorf("%d terminal markers, want one:\n%s", terminals, r.log)
	}
	// the fake docker and systemctl write down every call made to them: Docker's daemon and its
	// containerd are only looked at (the script's text holds no daemon.json either: see
	// TestNvidiaToolkitScriptIsPOSIXAndLeavesDockerAlone)
	for _, call := range r.calls {
		if strings.HasPrefix(call, "systemctl ") && (strings.Contains(call, "docker") || strings.Contains(call, "containerd")) {
			b.t.Errorf("systemctl was asked about Docker: %q", call)
		}
		if strings.HasPrefix(call, "docker ") && !strings.HasPrefix(call, "docker info ") {
			b.t.Errorf("docker was asked more than to look: %q", call)
		}
	}
	for _, dir := range []string{"tmp", "root/usr/share/keyrings", "root/etc/apt/sources.list.d"} {
		entries, _ := os.ReadDir(b.path(dir))
		for _, e := range entries {
			if strings.Contains(e.Name(), "casaos") || dir == "tmp" {
				b.t.Errorf("%s/%s was left behind", dir, e.Name())
			}
		}
	}
	if _, err := os.Stat(b.path("home")); err == nil {
		b.t.Error("the job wrote in HOME")
	}
}

func (b *ntBox) checkFailed(r ntRun, code string) {
	b.t.Helper()
	b.checkNTRun(r)
	if r.exit != 1 || r.run.State != nvidiatoolkit.StateFailed || r.run.ErrorCode != code {
		b.t.Fatalf("exit = %d, run = %#v, want failed %s\n%s", r.exit, r.run, code, r.log)
	}
}

func TestNvidiaToolkitScriptInstallsTheToolkit(t *testing.T) {
	b := newNTBox(t)
	r := b.run()
	b.checkNTRun(r)
	if r.exit != 0 || r.run.State != nvidiatoolkit.StateSucceeded || r.run.Outcome != nvidiatoolkit.OutcomeSuccess || r.run.ErrorCode != "" {
		t.Fatalf("exit = %d, run = %#v\n%s", r.exit, r.run, r.log)
	}
	if got, want := strings.Join(ntMarkers(r.log), " "), "STARTED REPOSITORY INSTALLED SUCCESS"; got != want {
		t.Errorf("markers = %s, want %s", got, want)
	}
	if got := b.read(b.source()); got != ntSourceLine {
		t.Errorf("the source = %q, want %q", got, ntSourceLine)
	}
	// the keyring is what gpg's import kept of the download, not the download
	if got := b.read(b.keyring()); got != "EXPORTED:"+ntKeyFile {
		t.Errorf("the keyring = %q", got)
	}
	for _, path := range []string{b.source(), b.keyring()} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o644 {
			t.Errorf("%s: %v %v, want mode 0644", path, info, err)
		}
	}
	// the key is downloaded and checked; only then does gpg rewrite it, and what it wrote is checked again
	gpg := r.withPrefix("gpg ")
	if len(gpg) != 3 || !strings.HasPrefix(gpg[0], "gpg --batch --show-keys --with-colons ") || !strings.HasSuffix(gpg[0], "/key") ||
		!strings.HasPrefix(gpg[1], "gpg --batch --no-autostart --import-options import-export --import ") ||
		gpg[2] != "gpg --batch --show-keys --with-colons "+b.keyring()+".casaos-new" {
		t.Errorf("gpg calls = %q", gpg)
	}
	// https only, redirects too, a key's size at most, and bounded in time
	if curl := r.withPrefix("curl "); len(curl) != 1 || !strings.HasPrefix(curl[0], "curl -fsSL --proto =https --proto-redir =https --max-filesize 65536 --connect-timeout 20 --max-time 120 -o ") || !strings.HasSuffix(curl[0], " https://nvidia.github.io/libnvidia-container/gpgkey") {
		t.Errorf("curl calls = %q", curl)
	}
	wantApt := []string{
		"apt-get -o Dir::Etc::sourcelist=" + b.source() + " -o Dir::Etc::sourceparts=- -o APT::Get::List-Cleanup=0 update",
		"apt-get -s --no-remove --no-install-recommends -o Debug::NoLocking=true install nvidia-container-toolkit",
		"apt-get -y --no-remove --no-install-recommends -o Dpkg::Use-Pty=0 -o Dpkg::Options::=--force-confold -o DPkg::Lock::Timeout=120 install nvidia-container-toolkit",
	}
	if got := r.withPrefix("apt-get "); !reflect.DeepEqual(got, wantApt) {
		t.Errorf("apt-get calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(wantApt, "\n"))
	}
	// apt is asked whether it knows the toolkit from NVIDIA's index, in the locale whose words the job reads
	if got := r.withPrefix("apt-cache "); len(got) != 1 || got[0] != "apt-cache policy nvidia-container-toolkit (LC_ALL=C)" {
		t.Errorf("apt-cache calls = %q", got)
	}
	for _, call := range r.calls {
		if strings.Contains(call, "--allow-") {
			t.Errorf("a call that lets apt past a check: %q", call)
		}
	}
	// Docker saw the card on its second look: nothing was restarted
	if n := r.called("docker info --format {{json .DiscoveredDevices}}"); n != 2 {
		t.Errorf("docker info was asked %d times, want 2: %v", n, r.calls)
	}
	if n := r.called("systemctl"); n != 0 {
		t.Errorf("systemctl was called: %v", r.withPrefix("systemctl"))
	}
	// dpkg is asked only when an install failed
	if n := r.called("dpkg-query"); n != 0 {
		t.Errorf("dpkg-query was called: %v", r.withPrefix("dpkg-query"))
	}
	// every call that can hang is bounded
	for _, call := range append(r.withPrefix("docker "), r.withPrefix("nvidia-smi ")...) {
		if !strings.Contains(strings.Join(r.calls, "\n"), "timeout 20 "+call) && !strings.Contains(strings.Join(r.calls, "\n"), "timeout 30 "+call) {
			t.Errorf("%q was not bounded", call)
		}
	}
	// the reader follows the job's phases
	cut := func(marker string) string {
		i := strings.Index(r.log, nvidiatoolkit.MarkPrefix+marker)
		end := strings.Index(r.log[i:], "\n")
		return r.log[:i+end+1]
	}
	for marker, phase := range map[string]string{"STARTED": nvidiatoolkit.PhaseRepository, "REPOSITORY": nvidiatoolkit.PhaseInstalling, "INSTALLED": nvidiatoolkit.PhaseConfiguring} {
		if got := nvidiatoolkit.ParseRun(cut(marker), true); got.State != nvidiatoolkit.StateRunning || got.Phase != phase {
			t.Errorf("after %s: %#v, want running %s", marker, got, phase)
		}
	}
}

func TestNvidiaToolkitScriptWritesTheSourceOfItsArchitecture(t *testing.T) {
	b := newNTBox(t)
	b.env["CASAOS_NT_ARCH"] = "arm64"
	r := b.run()
	b.checkNTRun(r)
	if want := strings.Replace(ntSourceLine, "/deb/amd64 ", "/deb/arm64 ", 1); b.read(b.source()) != want || r.exit != 0 {
		t.Errorf("exit = %d, source = %q, want %q", r.exit, b.read(b.source()), want)
	}
}

func TestNvidiaToolkitScriptStopsWhenNvidiaSmiFails(t *testing.T) {
	b := newNTBox(t)
	b.set("smi.rc", "9")
	r := b.run()
	b.checkFailed(r, nvidiatoolkit.FailGuard)
	if got := strings.Join(ntMarkers(r.log), " "); got != "STARTED FAILED" {
		t.Errorf("markers = %s", got)
	}
	if r.called("curl")+r.called("gpg")+r.called("apt-get")+r.called("docker")+r.called("systemctl") != 0 {
		t.Errorf("the job went on past its guard: %v", r.calls)
	}
	if b.read(b.source()) != "<none>" || b.read(b.keyring()) != "<none>" {
		t.Error("something was written")
	}
	if r.called("timeout 30 nvidia-smi -L") != 1 {
		t.Errorf("nvidia-smi was not asked, bounded: %v", r.calls)
	}
}

func TestNvidiaToolkitScriptRefusesWhatTheCoreDidNotMake(t *testing.T) {
	keyrings, lists := "root/usr/share/keyrings/", "root/etc/apt/sources.list.d/"
	for name, env := range map[string]func(b *ntBox) map[string]string{
		"another architecture":       func(*ntBox) map[string]string { return map[string]string{"CASAOS_NT_ARCH": "armhf"} },
		"an architecture and a path": func(*ntBox) map[string]string { return map[string]string{"CASAOS_NT_ARCH": "amd64 /;touch x"} },
		"a short fingerprint":        func(*ntBox) map[string]string { return map[string]string{"CASAOS_NT_FINGERPRINT": "C95B321B"} },
		"a fingerprint that is not": func(*ntBox) map[string]string {
			return map[string]string{"CASAOS_NT_FINGERPRINT": strings.Repeat("Z", 40)}
		},
		"a wait that is not": func(*ntBox) map[string]string { return map[string]string{"CASAOS_NT_WAIT": "1;reboot"} },
		"a wait of 0":        func(*ntBox) map[string]string { return map[string]string{"CASAOS_NT_WAIT": "0"} },
		"a poll of 0":        func(*ntBox) map[string]string { return map[string]string{"CASAOS_NT_POLL": "0"} },
		"a poll that is not": func(*ntBox) map[string]string { return map[string]string{"CASAOS_NT_POLL": "-1"} },
		// the two files the job writes, and takes back, as root: where apt keeps its keyrings and its lists
		"a keyring elsewhere": func(b *ntBox) map[string]string {
			return map[string]string{"CASAOS_NT_KEYRING": b.path("root/etc/shadow.gpg")}
		},
		"a keyring that climbs out": func(b *ntBox) map[string]string {
			return map[string]string{"CASAOS_NT_KEYRING": b.path(keyrings) + "../../../etc/x.gpg"}
		},
		"a keyring in a folder below": func(b *ntBox) map[string]string {
			return map[string]string{"CASAOS_NT_KEYRING": b.path(keyrings) + "sub/x.gpg"}
		},
		"a keyring that is not a .gpg": func(b *ntBox) map[string]string {
			return map[string]string{"CASAOS_NT_KEYRING": b.path(keyrings) + "x.asc"}
		},
		"a keyring out of the root": func(*ntBox) map[string]string {
			return map[string]string{"CASAOS_NT_KEYRING": "/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg"}
		},
		"a list elsewhere": func(b *ntBox) map[string]string {
			return map[string]string{"CASAOS_NT_SOURCE": b.path("root/etc/apt/x.list")}
		},
		"a list that climbs out": func(b *ntBox) map[string]string {
			return map[string]string{"CASAOS_NT_SOURCE": b.path(lists) + "../x.list"}
		},
		"a list that is not a .list": func(b *ntBox) map[string]string {
			return map[string]string{"CASAOS_NT_SOURCE": b.path(lists) + "x.sources"}
		},
		"a root that is not absolute": func(*ntBox) map[string]string { return map[string]string{"CASAOS_NT_ROOT": "root"} },
	} {
		t.Run(name, func(t *testing.T) {
			b := newNTBox(t)
			b.env = env(b)
			r := b.run()
			b.checkFailed(r, nvidiatoolkit.FailGuard)
			if r.called("nvidia-smi")+r.called("curl")+r.called("apt-get") != 0 {
				t.Errorf("the job ran something: %v", r.calls)
			}
		})
	}
}

func TestNvidiaToolkitScriptNeedsItsEnvironment(t *testing.T) {
	for _, name := range []string{"CASAOS_NT_NONCE", "CASAOS_NT_LOG", "CASAOS_NT_ARCH", "CASAOS_NT_FINGERPRINT", "CASAOS_NT_KEYRING", "CASAOS_NT_SOURCE"} {
		b := newNTBox(t)
		b.env[name] = unsetEnv
		r := b.run()
		if r.exit == 0 || strings.Contains(r.log, "_STARTED") || r.calls[0] != "" {
			t.Errorf("%s unset: exit = %d, calls = %v, log = %q", name, r.exit, r.calls, r.log)
		}
	}
}

func TestNvidiaToolkitScriptRefusesAKeyThatIsNotNvidias(t *testing.T) {
	other := strings.Replace(ntNvidiaColons, "C95B321B61E88C1809C4F759DDCAE044F796ECB0", "0000000000000000000000000000000000000000", 1)
	cases := map[string]func(b *ntBox){
		"another fingerprint": func(b *ntBox) { b.set("gpg.colons", other) },
		// the first fpr is NVIDIA's, and a second key comes with it
		"a second key after NVIDIA's": func(b *ntBox) { b.set("gpg.colons", ntNvidiaColons+other) },
		"gpg says nothing":            func(b *ntBox) { b.set("gpg.colons", "") },
		"a fingerprint in lower case, of another key": func(b *ntBox) {
			b.set("gpg.colons", strings.ToLower(other))
		},
		"an import that fails": func(b *ntBox) { b.set("import.rc", "2") },
		// what gpg wrote is checked as the download was
		"a keyring of no key":      func(b *ntBox) { b.set("keyring.colons", "") },
		"a keyring of two keys":    func(b *ntBox) { b.set("keyring.colons", ntNvidiaColons+other) },
		"a keyring of another key": func(b *ntBox) { b.set("keyring.colons", other) },
	}
	afterCheck := map[string]bool{"an import that fails": true, "a keyring of no key": true, "a keyring of two keys": true, "a keyring of another key": true}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			b := newNTBox(t)
			setup(b)
			r := b.run()
			b.checkFailed(r, nvidiatoolkit.FailKey)
			if b.read(b.source()) != "<none>" || b.read(b.keyring()) != "<none>" {
				t.Errorf("source = %q, keyring = %q: a key that failed was left", b.read(b.source()), b.read(b.keyring()))
			}
			if r.called("apt-get") != 0 {
				t.Errorf("apt-get was called: %v", r.calls)
			}
			if !afterCheck[name] && r.called("gpg --batch --no-autostart") != 0 {
				t.Error("a key that failed its check was imported")
			}
		})
	}
}

func TestNvidiaToolkitScriptTakesAFingerprintInAnyCase(t *testing.T) {
	b := newNTBox(t)
	b.set("gpg.colons", strings.ToLower(ntNvidiaColons))
	r := b.run()
	b.checkNTRun(r)
	if r.run.State != nvidiatoolkit.StateSucceeded {
		t.Fatalf("run = %#v\n%s", r.run, r.log)
	}
}

// withoutPrograms gives the script a PATH that has every program of the system but those.
func (b *ntBox) withoutPrograms(names ...string) {
	b.t.Helper()
	sys := b.path("sys")
	if err := os.MkdirAll(sys, 0o755); err != nil {
		b.t.Fatal(err)
	}
	skip := map[string]bool{}
	for _, name := range names {
		skip[name] = true
		os.Remove(b.path("bin/" + name))
	}
	for _, dir := range []string{"/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if skip[e.Name()] {
				continue
			}
			if _, err := os.Lstat(filepath.Join(sys, e.Name())); err == nil {
				continue
			}
			os.Symlink(filepath.Join(dir, e.Name()), filepath.Join(sys, e.Name()))
		}
	}
	b.env["PATH"] = b.path("bin") + ":" + sys
}

func TestNvidiaToolkitScriptSaysWhichToolIsMissing(t *testing.T) {
	for _, tool := range []string{"gpg", "curl"} {
		t.Run(tool, func(t *testing.T) {
			b := newNTBox(t)
			b.withoutPrograms(tool)
			r := b.run()
			// a box the job cannot work on: the guard's word, as for a driver that does not answer
			b.checkFailed(r, nvidiatoolkit.FailGuard)
			if !strings.Contains(r.run.Log, tool+" is not installed") {
				t.Errorf("the log does not say %s is missing:\n%s", tool, r.log)
			}
			if b.read(b.source()) != "<none>" || b.read(b.keyring()) != "<none>" || r.called("apt-get") != 0 {
				t.Errorf("the job went on without %s: %v", tool, r.calls)
			}
		})
	}
}

func TestNvidiaToolkitScriptTakesBackANewRepositoryItCouldNotUse(t *testing.T) {
	for name, c := range map[string]struct {
		setup func(b *ntBox)
		says  string
	}{
		"the index fails": {func(b *ntBox) { b.set("update.rc", "100") }, ""},
		// no Internet, a captive portal, a wrong clock: the source cannot be reached, which says nothing of the key
		"a download that fails": {func(b *ntBox) { b.set("curl.rc", "22") }, "the key could not be downloaded"},
		"no temporary folder": {func(b *ntBox) {
			writeFile(b.t, b.path("bin/mktemp"), "#!/bin/sh\nexit 1\n", 0o755)
		}, ""},
		// another source of the same repository with another key: apt then refuses every source
		"apt refuses the sources": {func(b *ntBox) { b.set("policy.rc", "100") }, "apt cannot read the box's sources"},
		// apt-get update says 0 when a download fails: what tells is that apt does not know the package
		"the index did not download": {func(b *ntBox) {
			b.set("policy.txt", "nvidia-container-toolkit:\n  Installed: (none)\n  Candidate: (none)\n  Version table:\n")
		}, "apt does not know nvidia-container-toolkit from NVIDIA's repository"},
		"apt knows it from another repository only": {func(b *ntBox) {
			b.set("policy.txt", "nvidia-container-toolkit:\n  Installed: (none)\n  Candidate: 1.17.8-1\n  Version table:\n     1.17.8-1 500\n        500 http://mirror.example/debian bookworm/main amd64 Packages\n")
		}, "apt does not know nvidia-container-toolkit from NVIDIA's repository"},
		"apt knows it from NVIDIA's repository for another architecture": {func(b *ntBox) {
			b.set("policy.txt", strings.ReplaceAll(ntPolicy, "$ARCH", "arm64"))
		}, "apt does not know nvidia-container-toolkit from NVIDIA's repository"},
	} {
		t.Run(name, func(t *testing.T) {
			b := newNTBox(t)
			c.setup(b)
			r := b.run()
			b.checkFailed(r, nvidiatoolkit.FailRepository)
			if !strings.Contains(r.run.Log, c.says) {
				t.Errorf("the log does not say %q:\n%s", c.says, r.log)
			}
			if b.read(b.source()) != "<none>" || b.read(b.keyring()) != "<none>" {
				t.Errorf("source = %q, keyring = %q: what the job wrote was left", b.read(b.source()), b.read(b.keyring()))
			}
			if r.called("apt-get -s")+r.called("apt-get -y") != 0 {
				t.Errorf("apt-get installed after a failed repository: %v", r.calls)
			}
		})
	}
}

func TestNvidiaToolkitScriptLeavesARepositoryThatWasThere(t *testing.T) {
	b := newNTBox(t)
	b.set("root/etc/apt/sources.list.d/nvidia-container-toolkit.list", "deb [signed-by=/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg] https://nvidia.github.io/libnvidia-container/experimental/deb/amd64 /\n")
	b.set("root/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg", "OLD KEY")
	b.set("update.rc", "100")
	r := b.run()
	b.checkFailed(r, nvidiatoolkit.FailRepository)
	if got := b.read(b.source()); !strings.Contains(got, "/experimental/") {
		t.Errorf("the source that was there = %q", got)
	}
	if got := b.read(b.keyring()); got != "OLD KEY" {
		t.Errorf("the keyring that was there = %q", got)
	}
}

// The simulation is read as the Docker update reads its own: the toolkit's four packages may be installed
// or upgraded, and nothing else is installed or removed.
func TestNvidiaToolkitScriptInstallsOnlyTheToolkit(t *testing.T) {
	for name, c := range map[string]struct {
		extra   string
		refused string
	}{
		"another package":                   {"Inst libfoo (1.0 Debian:12/stable [amd64])\n", "libfoo"},
		"a removal":                         {"Remv docker-ce [5:29.0.0-1]\n", "docker-ce"},
		"a purge":                           {"Purg docker-ce [5:29.0.0-1]\n", "docker-ce"},
		"a toolkit package of another arch": {"Inst libnvidia-container1:i386 (1.17.8-1 x [i386])\n", "libnvidia-container1:i386"},
		"a name that holds the toolkit's":   {"Inst nvidia-container-toolkit-extra (1.0 x [amd64])\n", "nvidia-container-toolkit-extra"},
	} {
		t.Run(name, func(t *testing.T) {
			b := newNTBox(t)
			b.set("sim.txt", ntSimulation+c.extra)
			// a refused simulation installed nothing, whatever dpkg has of the toolkit already
			b.set("dpkg.txt", "ii  nvidia-container-toolkit\n")
			r := b.run()
			b.checkFailed(r, nvidiatoolkit.FailInstall)
			if r.called("apt-get -y") != 0 {
				t.Errorf("the install ran after a simulation that does more than the toolkit: %v", r.calls)
			}
			if b.read(b.source()) != "<none>" || b.read(b.keyring()) != "<none>" {
				t.Errorf("source = %q, keyring = %q: the repository of an install that did not run was left", b.read(b.source()), b.read(b.keyring()))
			}
			if !strings.Contains(r.run.Log, c.refused) {
				t.Errorf("the log does not name %s:\n%s", c.refused, r.log)
			}
		})
	}
	// the four, upgraded in place, go through
	b := newNTBox(t)
	b.set("sim.txt", strings.ReplaceAll(ntSimulation, " (1.17.8-1", " [1.17.0-1] (1.17.8-1"))
	if r := b.run(); r.run.State != nvidiatoolkit.StateSucceeded {
		t.Errorf("an upgrade of the toolkit: run = %#v\n%s", r.run, r.log)
	}
}

// An install that fails with nothing of the toolkit on the box takes NVIDIA's source and key back, as a
// failed repository step does: a third-party source with no package is not left behind.
func TestNvidiaToolkitScriptSaysInstallWhenAptFails(t *testing.T) {
	for name, c := range map[string]struct{ rc, dpkg string }{
		"the simulation fails": {"sim.rc", ""},
		"the install fails":    {"install.rc", ""},
		// what dpkg has of a package removed, or never installed, is not the toolkit on the box
		"the install fails, dpkg knows the names": {"install.rc", "un  nvidia-container-toolkit\nrc  libnvidia-container1\n"},
	} {
		t.Run(name, func(t *testing.T) {
			b := newNTBox(t)
			b.set(c.rc, "100")
			if c.dpkg != "" {
				b.set("dpkg.txt", c.dpkg)
			}
			r := b.run()
			b.checkFailed(r, nvidiatoolkit.FailInstall)
			if got := strings.Join(ntMarkers(r.log), " "); got != "STARTED REPOSITORY FAILED" {
				t.Errorf("markers = %s", got)
			}
			if b.read(b.source()) != "<none>" || b.read(b.keyring()) != "<none>" {
				t.Errorf("source = %q, keyring = %q: the repository of a toolkit that is not there was left", b.read(b.source()), b.read(b.keyring()))
			}
			if c.rc == "sim.rc" && r.called("apt-get -y") != 0 {
				t.Error("the install ran after its simulation failed")
			}
			if c.rc == "install.rc" && r.called("dpkg-query -W -f=${db:Status-Abbrev} ${Package}\\n nvidia-container-toolkit nvidia-container-toolkit-base libnvidia-container-tools libnvidia-container1") != 1 {
				t.Errorf("dpkg was not asked about the four packages: %v", r.withPrefix("dpkg-query"))
			}
			if r.called("docker") != 0 {
				t.Error("Docker was waited for after a failed install")
			}
		})
	}
}

func TestNvidiaToolkitScriptFailedInstallPutsBackTheSourceThatWasThere(t *testing.T) {
	b := newNTBox(t)
	b.set("root/etc/apt/sources.list.d/nvidia-container-toolkit.list", "OLD LIST\n")
	b.set("root/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg", "OLD KEY")
	b.set("install.rc", "100")
	r := b.run()
	b.checkFailed(r, nvidiatoolkit.FailInstall)
	if b.read(b.source()) != "OLD LIST\n" || b.read(b.keyring()) != "OLD KEY" {
		t.Errorf("source = %q, keyring = %q: not what was there", b.read(b.source()), b.read(b.keyring()))
	}
}

// A package of the toolkit on the box, even half installed, needs its source for its updates: it stays.
func TestNvidiaToolkitScriptFailedInstallLeavesTheSourceOfAPackageThatIsThere(t *testing.T) {
	for name, dpkg := range map[string]string{
		"one package unpacked":          "un  nvidia-container-toolkit\niU  libnvidia-container1\n",
		"one package half installed":    "iHR libnvidia-container1\n",
		"one package installed":         "ii  libnvidia-container1\n",
		"one package half configured":   "iF  nvidia-container-toolkit-base\n",
		"one package awaiting triggers": "iW  libnvidia-container-tools\n",
	} {
		t.Run(name, func(t *testing.T) {
			b := newNTBox(t)
			b.set("install.rc", "100")
			b.set("dpkg.txt", dpkg)
			r := b.run()
			b.checkFailed(r, nvidiatoolkit.FailInstall)
			if b.read(b.source()) != ntSourceLine || b.read(b.keyring()) != "EXPORTED:"+ntKeyFile {
				t.Errorf("source = %q, keyring = %q: the source of a package on the box was taken", b.read(b.source()), b.read(b.keyring()))
			}
			if !strings.Contains(r.run.Log, "NVIDIA's repository and key stay") {
				t.Errorf("the log does not say the source stays:\n%s", r.log)
			}
		})
	}
}

func TestNvidiaToolkitScriptSaysConfigureWhenDockerNeverSeesTheCard(t *testing.T) {
	b := newNTBox(t)
	os.Remove(b.path("devices.after"))
	r := b.run()
	b.checkFailed(r, nvidiatoolkit.FailConfigure)
	if got := strings.Join(ntMarkers(r.log), " "); got != "STARTED REPOSITORY INSTALLED FAILED" {
		t.Errorf("markers = %s", got)
	}
	if n := r.called("systemctl restart nvidia-cdi-refresh.service"); n != 1 {
		t.Errorf("the refresh was restarted %d times, want once: %v", n, r.calls)
	}
	if got := r.withPrefix("systemctl"); len(got) != 2 || got[0] != "systemctl cat nvidia-cdi-refresh.service" {
		t.Errorf("systemctl calls = %q", got)
	}
	// the restart came half way, and the job waited the whole time
	clock := strings.TrimSpace(b.read(b.path("clock")))
	var seconds int
	if _, err := fmt.Sscan(clock, &seconds); err != nil || seconds < 10 || seconds > 12 {
		t.Errorf("the job waited %q virtual seconds, want 10", clock)
	}
	restart, looks := -1, 0
	for i, call := range r.calls {
		if strings.HasPrefix(call, "systemctl restart") {
			restart = i
		}
		if strings.HasPrefix(call, "docker info") && restart < 0 {
			looks++
		}
	}
	if looks != 4 {
		t.Errorf("%d looks before the restart, want 4 (at 0, 2, 4 and 6 s of 10): %v", looks, r.calls)
	}
	if !strings.Contains(r.run.Log, "nvidia.com/gpu") {
		t.Errorf("the log does not say what was waited for:\n%s", r.log)
	}
	// the package stays
	if _, err := os.Stat(b.path("installed")); err != nil || b.read(b.source()) != ntSourceLine {
		t.Error("the toolkit or its repository was taken back")
	}
}

// AppManagement asks Docker for nvidia.com/gpu=all: a spec that lists the card by its index alone, or an id
// that only holds those words, is not what an app gets its card from.
func TestNvidiaToolkitScriptWaitsForTheDeviceAppsAskFor(t *testing.T) {
	for name, devices := range map[string]string{
		"the card by its index":      `[{"Source":"cdi","ID":"nvidia.com/gpu=0"}]`,
		"an id that holds the words": `[{"Source":"cdi","ID":"nvidia.com/gpu=all0"},{"Source":"cdi","ID":"x/nvidia.com/gpu=all"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			b := newNTBox(t)
			b.set("devices.json", devices+"\n")
			r := b.run()
			b.checkFailed(r, nvidiatoolkit.FailConfigure)
			if !strings.Contains(r.run.Log, "nvidia.com/gpu=all") {
				t.Errorf("the log does not say what was waited for:\n%s", r.log)
			}
		})
	}
}

// An engine without the DiscoveredDevices field: docker info fails at every look, and the job says why once.
func TestNvidiaToolkitScriptSaysOnceWhyDockerInfoFails(t *testing.T) {
	b := newNTBox(t)
	b.set("info.err", "template: :1:7: executing \"\" at <.DiscoveredDevices>: can't evaluate field DiscoveredDevices in type system.Info\n")
	r := b.run()
	b.checkFailed(r, nvidiatoolkit.FailConfigure)
	if n := strings.Count(r.log, "can't evaluate field DiscoveredDevices"); n != 1 {
		t.Errorf("docker's error is in the log %d times, want once:\n%s", n, r.log)
	}
	if r.called("docker info") < 2 {
		t.Errorf("docker was not asked again: %v", r.calls)
	}
}

func TestNvidiaToolkitScriptRestartsNoRefreshThatIsNotThere(t *testing.T) {
	b := newNTBox(t)
	os.Remove(b.path("devices.after"))
	b.set("unit.rc", "1")
	r := b.run()
	b.checkFailed(r, nvidiatoolkit.FailConfigure)
	if n := r.called("systemctl restart"); n != 0 {
		t.Errorf("a unit that is not there was restarted: %v", r.calls)
	}
}

func TestNvidiaToolkitScriptGoesOnWhenTheRefreshShowsTheCard(t *testing.T) {
	b := newNTBox(t)
	// the restart comes after the fourth look (6 s of 10): the card shows on the fifth
	b.set("devices.after", "5\n")
	r := b.run()
	b.checkNTRun(r)
	if r.run.State != nvidiatoolkit.StateSucceeded || r.called("systemctl restart nvidia-cdi-refresh.service") != 1 {
		t.Fatalf("run = %#v, calls = %v\n%s", r.run, r.calls, r.log)
	}
}

func TestNvidiaToolkitScriptIsPOSIXAndLeavesDockerAlone(t *testing.T) {
	for _, bashism := range []string{"[[", "<<<", "pipefail", "local ", "eval ", "function ", "declare ", "source ", "${!", "&>", "<(", "set -e"} {
		if strings.Contains(nvidiaToolkitScript, bashism) {
			t.Errorf("the script has %q", bashism)
		}
	}
	for _, forbidden := range []string{"daemon.json", "/etc/docker", "nvidia-ctk", "--allow-", "systemctl stop", "systemctl start", "systemctl reload", "docker.service", "docker.socket", "service docker", "dockerd"} {
		if strings.Contains(nvidiaToolkitScript, forbidden) {
			t.Errorf("the script has %q", forbidden)
		}
	}
	if n := strings.Count(nvidiaToolkitScript, "systemctl "); n != 2 || !strings.Contains(nvidiaToolkitScript, "systemctl restart nvidia-cdi-refresh.service") || !strings.Contains(nvidiaToolkitScript, "systemctl cat nvidia-cdi-refresh.service") {
		t.Errorf("the script calls systemctl %d times, want only cat and restart of nvidia-cdi-refresh.service", n)
	}
	if strings.Contains(nvidiaToolkitScript, "`") || strings.Contains(nvidiaToolkitScript, "\r") {
		t.Error("the script has a backtick or a carriage return")
	}
	if !strings.Contains(nvidiaToolkitScript, "signed-by="+nvidiaToolkitKeyring+"]") {
		t.Error("the source does not name the keyring nvidiaToolkitArgs gives")
	}
	if runtime.GOOS == "linux" {
		if _, err := os.Stat("/bin/sh"); err == nil {
			if out, err := exec.Command("/bin/sh", "-n", "-c", nvidiaToolkitScript).CombinedOutput(); err != nil {
				t.Errorf("sh -n: %v: %s", err, out)
			}
		}
	}
}

// ntFirstPacket is the first OpenPGP packet of a binary key: for a key, its bare public-key packet.
func ntFirstPacket(t *testing.T, b []byte) []byte {
	t.Helper()
	if len(b) < 6 || b[0]&0x80 == 0 {
		t.Fatalf("not an OpenPGP packet: % x", b[:min(len(b), 6)])
	}
	var n int
	if b[0]&0x40 != 0 { // new format
		switch l := int(b[1]); {
		case l < 192:
			n = 2 + l
		case l < 224:
			n = 3 + (l-192)<<8 + int(b[2]) + 192
		case l == 255:
			n = 6 + int(binary.BigEndian.Uint32(b[2:6]))
		default:
			t.Fatal("a partial length")
		}
	} else {
		switch b[0] & 3 {
		case 0:
			n = 2 + int(b[1])
		case 1:
			n = 3 + int(binary.BigEndian.Uint16(b[1:3]))
		case 2:
			n = 5 + int(binary.BigEndian.Uint32(b[1:5]))
		default:
			t.Fatal("an indeterminate length")
		}
	}
	return b[:n]
}

// ntPacketOfTag is the first packet of that tag in a binary key (14: a public subkey).
func ntPacketOfTag(t *testing.T, b []byte, tag byte) []byte {
	t.Helper()
	for len(b) > 0 {
		p := ntFirstPacket(t, b)
		got := (b[0] >> 2) & 0xf
		if b[0]&0x40 != 0 {
			got = b[0] & 0x3f
		}
		if got == tag {
			return p
		}
		b = b[len(p):]
	}
	t.Fatalf("no packet of tag %d", tag)
	return nil
}

// ntArmor is data as an armored public key block, with its CRC-24.
func ntArmor(data []byte) []byte {
	crc := uint32(0xB704CE)
	for _, c := range data {
		crc ^= uint32(c) << 16
		for i := 0; i < 8; i++ {
			crc <<= 1
			if crc&0x1000000 != 0 {
				crc ^= 0x1864CFB
			}
		}
	}
	crc &= 0xFFFFFF
	body := base64.StdEncoding.EncodeToString(data)
	var out strings.Builder
	out.WriteString("-----BEGIN PGP PUBLIC KEY BLOCK-----\n\n")
	for len(body) > 64 {
		out.WriteString(body[:64] + "\n")
		body = body[64:]
	}
	out.WriteString(body + "\n=" + base64.StdEncoding.EncodeToString([]byte{byte(crc >> 16), byte(crc >> 8), byte(crc)}) + "\n-----END PGP PUBLIC KEY BLOCK-----\n")
	return []byte(out.String())
}

// With the real gpg (the golang test image has /usr/bin/gpg: this test fails rather than skips without it):
// keys made for the test, checked and installed the way the job does it, and gpg's own files kept out of HOME.
// The keyring holds the one key that was checked, whatever else the download carries.
func TestNvidiaToolkitScriptChecksAKeyWithTheRealGpg(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the job's script is for a Linux shell")
	}
	gpg, err := exec.LookPath("gpg")
	if err != nil {
		t.Fatal("no gpg on this system: the test image has one, and this test needs it")
	}
	home := t.TempDir()
	t.Cleanup(func() { exec.Command("gpgconf", "--homedir", home, "--kill", "all").Run() })
	gpgOut := func(args ...string) []byte {
		t.Helper()
		out, err := exec.Command(gpg, append([]string{"--batch", "--homedir", home}, args...)...).Output()
		if err != nil {
			t.Fatalf("gpg %v: %v", args, err)
		}
		return out
	}
	newKey := func(uid, algo string) string {
		gpgOut("--pinentry-mode", "loopback", "--passphrase", "", "--quick-gen-key", uid, algo, "default", "never")
		for _, line := range strings.Split(string(gpgOut("--with-colons", "--list-keys", uid)), "\n") {
			if f := strings.Split(line, ":"); len(f) > 9 && f[0] == "fpr" {
				return f[9]
			}
		}
		t.Fatalf("no fingerprint for %s", uid)
		return ""
	}
	a, other := newKey("A <a@example.invalid>", "ed25519"), newKey("B <b@example.invalid>", "future-default")
	armoredA, binaryA, binaryB := gpgOut("--armor", "--export", a), gpgOut("--export", a), gpgOut("--export", other)
	// the public-key packet of B alone, and B's public-subkey packet alone: neither has a signature that
	// binds it to anything
	bare, stray := ntFirstPacket(t, binaryB), ntPacketOfTag(t, binaryB, 14)
	with := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

	for _, c := range []struct {
		name, fingerprint string
		download          []byte
		failed            bool // the job refuses it; otherwise it installs a keyring of the one key a
	}{
		{"the key", strings.ToLower(a), armoredA, false},
		{"another fingerprint", strings.Repeat("0", 40), armoredA, true},
		{"a second key after it", a, with(binaryA, binaryB), true},
		// armored, as NVIDIA serves its key: the packet rides inside the one block
		{"a bare key packet after it", a, ntArmor(with(binaryA, bare)), false},
		{"a bare key packet before it", a, ntArmor(with(bare, binaryA)), false},
		{"a bare key packet after it, binary", a, with(binaryA, bare), false},
		{"a stray subkey packet after it", a, ntArmor(with(binaryA, stray)), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newNTBox(t)
			b.set("key.asc", string(c.download))
			os.Remove(b.path("bin/gpg"))
			b.env["CASAOS_NT_FINGERPRINT"] = c.fingerprint
			r := b.run()
			if c.failed {
				b.checkFailed(r, nvidiatoolkit.FailKey)
				if b.read(b.keyring()) != "<none>" {
					t.Error("a key that failed its check was installed")
				}
				return
			}
			b.checkNTRun(r)
			if r.run.State != nvidiatoolkit.StateSucceeded {
				// refusing a download that carries more than the key is as good
				if r.run.ErrorCode == nvidiatoolkit.FailKey && c.name != "the key" && b.read(b.keyring()) == "<none>" {
					t.Logf("refused:\n%s", r.run.Log)
					return
				}
				t.Fatalf("run = %#v\n%s", r.run, r.log)
			}
			shown := string(gpgOut("--show-keys", "--with-colons", b.keyring()))
			var n int
			for _, line := range strings.Split(shown, "\n") {
				if strings.HasPrefix(line, "pub:") {
					n++
				}
			}
			if n != 1 || !strings.Contains(shown, "fpr:::::::::"+a+":") || strings.Contains(shown, other) || strings.Contains(b.read(b.keyring()), string(bare)) || strings.Contains(b.read(b.keyring()), string(stray)) {
				t.Errorf("the keyring is not the one key that was checked:\n%s", shown)
			}
			if strings.HasPrefix(b.read(b.keyring()), "-----BEGIN") {
				t.Error("the keyring is not binary")
			}
		})
	}
}

func TestNvidiaToolkitArgs(t *testing.T) {
	logPath := "/var/log/casaos/nvidia-toolkit.log"
	args, err := nvidiaToolkitArgs(scriptNonce, logPath, "arm64")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"--quiet",
		"--no-block",
		"--collect",
		"--unit=casaos-nvidia-toolkit.service",
		"--property=Type=exec",
		// a hung apt does not keep the box's maintenance busy for ever: systemd stops the unit as
		// systemctl stop does (SIGTERM, whose trap undoes and writes FAILED)
		"--property=RuntimeMaxSec=900",
		"--description=CasaOS NVIDIA toolkit",
		"--setenv=DEBIAN_FRONTEND=noninteractive",
		// needrestart (Ubuntu Server) restarts no service under a job that promises none
		"--setenv=NEEDRESTART_SUSPEND=1",
		"--setenv=CASAOS_NT_NONCE=" + scriptNonce,
		"--setenv=CASAOS_NT_LOG=" + logPath,
		"--setenv=CASAOS_NT_ARCH=arm64",
		"--setenv=CASAOS_NT_FINGERPRINT=C95B321B61E88C1809C4F759DDCAE044F796ECB0",
		"--setenv=CASAOS_NT_KEYRING=/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg",
		"--setenv=CASAOS_NT_SOURCE=/etc/apt/sources.list.d/nvidia-container-toolkit.list",
		"--setenv=CASAOS_NT_WAIT=60",
		"--setenv=CASAOS_NT_POLL=2",
		"/bin/sh",
		"-c",
		strings.ReplaceAll(nvidiaToolkitScript, "$", "$$"),
	}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("args:\n%q\nwant:\n%q", args, want)
	}
	if nvidiatoolkit.KeyFingerprint != "C95B321B61E88C1809C4F759DDCAE044F796ECB0" || nvidiatoolkit.Unit != "casaos-nvidia-toolkit.service" {
		t.Errorf("fingerprint %q, unit %q", nvidiatoolkit.KeyFingerprint, nvidiatoolkit.Unit)
	}
	// the paths the job writes as root are constants, and obey the rule the script checks again (the
	// tests give the script paths of their own, under CASAOS_NT_ROOT, which the core never sets)
	for path, rule := range map[string][2]string{nvidiaToolkitKeyring: {"/usr/share/keyrings/", ".gpg"}, nvidiaToolkitSource: {"/etc/apt/sources.list.d/", ".list"}} {
		name, ok := strings.CutPrefix(path, rule[0])
		if !ok || !strings.HasSuffix(name, rule[1]) || strings.Contains(name, "/") || strings.Contains(path, "..") || filepath.Clean(path) != path {
			t.Errorf("%q is not a file of %s ending in %s", path, rule[0], rule[1])
		}
	}
	for _, arg := range args {
		if strings.HasPrefix(arg, "--setenv=CASAOS_NT_ROOT") {
			t.Error("the core sets the root that only tests use")
		}
	}
	// the shell is given the script as it is written, whatever the unit's environment holds
	env, command := systemRunCommand(t, args)
	for _, name := range []string{"work", "keyring", "source_file", "fpr", "want", "poll", "wait_s", "devices", "CASAOS_NT_NONCE", "1", "10"} {
		env[name] = "SUBSTITUTED"
	}
	if got := systemdExpandArgv(command, env); len(got) != 3 || got[2] != nvidiaToolkitScript {
		t.Errorf("the shell is given a script that is not the one written:\n%s", firstDifference(nvidiaToolkitScript, got[len(got)-1]))
	}

	for name, call := range map[string][3]string{
		"a nonce that is not":       {"xyz", logPath, "amd64"},
		"a relative log":            {scriptNonce, "nvidia-toolkit.log", "amd64"},
		"a log with a space":        {scriptNonce, "/var/log/casa os/nvidia-toolkit.log", "amd64"},
		"a log that is not clean":   {scriptNonce, "/var/log/../nvidia-toolkit.log", "amd64"},
		"another architecture":      {scriptNonce, logPath, "armhf"},
		"no architecture":           {scriptNonce, logPath, ""},
		"an architecture with more": {scriptNonce, logPath, "amd64 /"},
	} {
		if _, err := nvidiaToolkitArgs(call[0], call[1], call[2]); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
