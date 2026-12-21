// Package podmancmd adds Podman beside Docker, and takes it away: `casaos podman add` and `casaos podman
// remove`. The installer, the uninstaller and the dashboard's job all run these two.
package podmancmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const (
	// Unit is the transient unit the dashboard's job runs in.
	Unit = "casaos-podman.service"
	// ResultPrefix starts the last line a run prints: "ok", or "failed" and a code.
	ResultPrefix = "CASAOS_PODMAN_RESULT "

	FailUnsupported  = "unsupported"
	FailPodmanDocker = "podman_docker" // podman-docker takes the place of Docker's command and socket
	FailDocker       = "docker"        // Docker does not answer
	FailFirewall     = "firewall"      // Docker keeps no DOCKER-USER chain, or the rules are refused
	FailInstall      = "install"       // apt
	FailSocket       = "socket"        // Podman's socket does not answer
	FailContainers   = "containers"    // Podman still has containers
	FailState        = "state"         // a file of ours cannot be written

	// not in /var/lib/casaos, which a backup of the box takes to another machine
	lockPath     = "/run/casaos-podman.lock"
	statePath    = "/var/lib/casaos-podman/state.json"
	scriptPath   = "/var/lib/casaos-podman/firewall.sh"
	firewallUnit = "casaos-podman-firewall.service"
	unitPath     = "/etc/systemd/system/" + firewallUnit
	orderPath    = "/etc/systemd/system/podman-restart.service.d/casaos.conf"
)

// firewallScript opens the ports Podman publishes, and those only, in the chain Docker leaves to the person.
// Docker closes forwarding, so nothing outside the box would reach them; the last rule keeps the others closed
// whatever the policy is. It is a file and not a command of the core: an older core, put back, would take the
// command for a start. The jump goes after the person's own rules, and before the RETURN of older Dockers.
// What goes to a network of Docker or of the virtual machines is left to their own rules: the
// bridges with a name of their own are read in Docker's rules, each time it starts.
const firewallScript = `#!/bin/sh
# Written by ReCasaOS (casaos podman add): the ports of Podman beside Docker.
PATH=/usr/sbin:/usr/bin:/sbin:/bin
for t in iptables ip6tables; do
	$t -w -S DOCKER-USER >/dev/null 2>&1 || continue
	while $t -w -D DOCKER-USER -j CASAOS-PODMAN 2>/dev/null; do :; done
	$t -w -F CASAOS-PODMAN 2>/dev/null
	if [ "$1" = off ]; then
		! $t -w -S CASAOS-PODMAN >/dev/null 2>&1 || $t -w -X CASAOS-PODMAN || exit 1
		continue
	fi
	$t -w -N CASAOS-PODMAN 2>/dev/null
	for bridge in docker0 br-+ virbr+ $($t -w -S | sed -n 's/^-A [^ ]* -o \([^ ]*\) -j DOCKER$/\1/p' | sort -u); do
		$t -w -A CASAOS-PODMAN -i podman+ -o "$bridge" -j RETURN || exit 1
	done
	$t -w -A CASAOS-PODMAN -i podman+ -j ACCEPT || exit 1
	$t -w -A CASAOS-PODMAN -o podman+ -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT || exit 1
	$t -w -A CASAOS-PODMAN -o podman+ -m conntrack --ctstate DNAT -j ACCEPT || exit 1
	$t -w -A CASAOS-PODMAN -o podman+ -j DROP || exit 1
	n=$($t -w -S DOCKER-USER | grep '^-A' | grep -nx -e '-A DOCKER-USER -j RETURN' | head -n 1 | cut -d: -f1)
	if [ -n "$n" ]; then
		$t -w -I DOCKER-USER "$n" -j CASAOS-PODMAN || exit 1
	else
		$t -w -A DOCKER-USER -j CASAOS-PODMAN || exit 1
	fi
done
exit 0
`

// the rules are set again each time Docker starts
const firewallUnitText = `[Unit]
Description=ReCasaOS: the ports of Podman beside Docker
After=docker.service
PartOf=docker.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/sh ` + scriptPath + `

[Install]
WantedBy=docker.service
`

// Docker closes forwarding only when it is the one that turns it on: Podman's containers start after it
const orderText = `[Unit]
After=docker.service ` + firewallUnit + `
`

// state is what add changed on the box, so that remove undoes that and nothing else.
type state struct {
	Done      bool     `json:"done"`
	Installed bool     `json:"installed"` // the podman package
	Units     []string `json:"units"`     // of Podman, enabled
}

type failure struct {
	code string
	err  error
}

func (f *failure) Error() string { return f.err.Error() }

func fail(code, format string, args ...any) error {
	return &failure{code, fmt.Errorf(format, args...)}
}

type job struct {
	ctx  context.Context
	root string // "" but in the tests
	out  io.Writer
	run  func(ctx context.Context, name string, args ...string) (string, error) // LC_ALL=C; stderr with it when it fails
}

// Dispatch says whether a command line is `casaos podman ...`, and gives what follows.
func Dispatch(args []string) (rest []string, ok bool) {
	if len(args) >= 2 && args[1] == "podman" {
		return args[2:], true
	}
	return nil, false
}

// Run runs the command and returns its exit status.
func Run(args []string) int {
	if len(args) != 1 || (args[0] != "add" && args[0] != "remove") {
		fmt.Fprintln(os.Stderr, "usage: casaos podman add|remove")
		return 2
	}
	if os.Geteuid() != 0 {
		fmt.Fprintln(os.Stderr, "run this as root")
		return 2
	}
	// a root shell opened with su may not have them
	os.Setenv("PATH", os.Getenv("PATH")+":/usr/sbin:/sbin")
	j := &job{ctx: context.Background(), out: os.Stdout, run: command}
	unlock, err := lock(lockPath)
	if err != nil {
		return j.finish(fail(FailState, "another casaos podman command is running: %v", err))
	}
	defer unlock()
	return j.finish(map[string]func() error{"add": j.add, "remove": j.remove}[args[0]]())
}

func command(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C", "DEBIAN_FRONTEND=noninteractive", "NEEDRESTART_SUSPEND=1")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		out = append(out, stderr.String()...)
	}
	return strings.TrimSpace(string(out)), err
}

func (j *job) finish(err error) int {
	if err == nil {
		fmt.Fprintln(j.out, ResultPrefix+"ok")
		return 0
	}
	code := FailState
	var f *failure
	if errors.As(err, &f) {
		code = f.code
	}
	fmt.Fprintln(j.out, err)
	fmt.Fprintln(j.out, ResultPrefix+"failed "+code)
	return 1
}

// Supported says whether the distribution's own Podman is one that was measured beside Docker:
// Ubuntu's interim releases between the two LTS were not.
func Supported(release map[string]string) bool {
	version, err := strconv.ParseFloat(release["VERSION_ID"], 64)
	return err == nil && (release["ID"] == "debian" && version >= 13 || release["ID"] == "ubuntu" && (version == 24.04 || version >= 26.04))
}

// Added says whether add went to its end on this box.
func Added() bool {
	s, _ := (&job{}).load()
	return s.Done
}

func (j *job) path(p string) string { return filepath.Join(j.root, p) }

func (j *job) say(format string, args ...any) { fmt.Fprintf(j.out, format+"\n", args...) }

func (j *job) load() (s state, err error) {
	raw, err := os.ReadFile(j.path(statePath))
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err == nil {
		err = json.Unmarshal(raw, &s)
	}
	return s, err
}

func (j *job) save(s state) error {
	if err := os.MkdirAll(filepath.Dir(j.path(statePath)), 0o755); err != nil {
		return err
	}
	raw, _ := json.Marshal(s)
	return writeFile(j.path(statePath), raw, 0o600)
}

// writeFile replaces a file in one step, so that no reader and no power cut meets half of it.
func writeFile(path string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".casaos-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	err = errors.Join(err, f.Chmod(perm), f.Sync(), f.Close())
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (j *job) installed(pkg string) bool {
	out, err := j.run(j.ctx, "dpkg-query", "-W", "-f=${db:Status-Status}", pkg)
	return err == nil && out == "installed"
}

// onBox also counts a package that apt left half installed.
func (j *job) onBox(pkg string) bool {
	out, err := j.run(j.ctx, "dpkg-query", "-W", "-f=${db:Status-Status}", pkg)
	return err == nil && out != "not-installed" && out != "config-files"
}

func (j *job) add() error {
	release, err := osRelease(j.path("/etc/os-release"))
	if err != nil || !Supported(release) {
		return fail(FailUnsupported, "Podman is added on Debian 13 and later, Ubuntu 24.04, and Ubuntu 26.04 and later only")
	}
	if j.installed("podman-docker") {
		return fail(FailPodmanDocker, "the package podman-docker takes the place of Docker's command: remove it first")
	}
	components, err := j.run(j.ctx, "docker", "version", "--format", "{{json .Server.Components}}")
	if err != nil {
		return fail(FailDocker, "Docker does not answer: %s", components)
	}
	if strings.Contains(components, "Podman Engine") {
		return fail(FailPodmanDocker, "Docker's address is answered by Podman, not by Docker")
	}

	// asked before anything changes
	if out, err := j.run(j.ctx, "iptables", "-w", "-S", "DOCKER-USER"); err != nil {
		return fail(FailFirewall, "Docker does not keep its iptables chain DOCKER-USER here, which Podman's ports need: %s", out)
	}

	s, err := j.load()
	if err != nil {
		return err
	}
	s.Done = false
	if !j.installed("podman") {
		s.Installed = s.Installed || !j.onBox("podman") // half installed before: the person's
		if err := j.save(s); err != nil {
			return err
		}
		j.say("Installing Podman...")
		for _, args := range [][]string{
			{"-o", "DPkg::Lock::Timeout=120", "update"},
			{"-y", "--no-remove", "-o", "DPkg::Lock::Timeout=120", "-o", "Dpkg::Use-Pty=0", "-o", "Dpkg::Options::=--force-confold", "install", "podman"},
		} {
			out, err := j.run(j.ctx, "apt-get", args...)
			j.say("%s", out)
			if err != nil {
				if !j.onBox("podman") {
					s.Installed = false // one the person installs later is theirs
					err = errors.Join(err, j.save(s))
				}
				return fail(FailInstall, "apt-get could not install Podman: %v", err)
			}
		}
	}

	// written first: remove undoes what is written here, also after an add that failed
	if err := j.save(s); err != nil {
		return err
	}
	if err := j.installFirewall(); err != nil {
		return err
	}

	for _, unit := range []string{"podman.socket", "podman-restart.service"} {
		if out, _ := j.run(j.ctx, "systemctl", "is-enabled", unit); out != "enabled" && !slices.Contains(s.Units, unit) {
			s.Units = append(s.Units, unit)
		}
	}
	if err := j.save(s); err != nil {
		return err
	}
	// podman-restart is not started: it would start containers the person left stopped
	for _, args := range [][]string{{"enable", "podman.socket", "podman-restart.service"}, {"start", "podman.socket"}} {
		if out, err := j.run(j.ctx, "systemctl", args...); err != nil {
			return fail(FailSocket, "systemctl %s: %s", strings.Join(args, " "), out)
		}
	}
	version, err := j.run(j.ctx, "podman", "--url", "unix:///run/podman/podman.sock", "version", "--format", "{{.Server.Version}}")
	if err != nil {
		return fail(FailSocket, "Podman's socket does not answer: %s", version)
	}
	s.Done = true
	if err := j.save(s); err != nil {
		return err
	}
	j.say("Podman %s runs beside Docker.", version)
	return nil
}

func (j *job) installFirewall() error {
	if err := os.MkdirAll(filepath.Dir(j.path(orderPath)), 0o755); err != nil {
		return err
	}
	for path, text := range map[string]string{scriptPath: firewallScript, unitPath: firewallUnitText, orderPath: orderText} {
		if err := writeFile(j.path(path), []byte(text), 0o644); err != nil {
			return err
		}
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", firewallUnit}, {"restart", firewallUnit}} {
		if out, err := j.run(j.ctx, "systemctl", args...); err != nil {
			return fail(FailFirewall, "systemctl %s: %s", strings.Join(args, " "), out)
		}
	}
	if out, err := j.run(j.ctx, "ufw", "status"); err == nil && strings.Contains(out, "Status: active") {
		j.say("ufw is on: containers on a Podman network you create find names once ufw lets port 53 in from that network")
	}
	return nil
}

func (j *job) removeFirewall() error {
	_, _ = j.run(j.ctx, "systemctl", "disable", "--now", firewallUnit)
	if _, err := os.Stat(j.path(scriptPath)); err == nil {
		if out, err := j.run(j.ctx, "/bin/sh", j.path(scriptPath), "off"); err != nil {
			return fail(FailFirewall, "the rules of Podman's ports could not be taken away: %s", out)
		}
	}
	for _, path := range []string{scriptPath, unitPath, orderPath} {
		if err := os.Remove(j.path(path)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	_ = os.Remove(filepath.Dir(j.path(orderPath))) // only when nothing of the person's is in it
	_, _ = j.run(j.ctx, "systemctl", "daemon-reload")
	return nil
}

func (j *job) remove() error {
	if _, err := os.Stat(j.path(statePath)); errors.Is(err, os.ErrNotExist) {
		j.say("ReCasaOS did not add Podman to this box: nothing to take away.")
		return nil
	}
	s, err := j.load()
	if err != nil {
		return err
	}
	if s.Installed && j.installed("podman") {
		ids, err := j.run(j.ctx, "podman", "ps", "-aq")
		if err != nil {
			return fail(FailContainers, "Podman does not say which containers it has: %s", ids)
		}
		if ids != "" {
			return fail(FailContainers, "Podman still has containers: delete them first (podman ps -a). Nothing was changed.")
		}
	}
	if len(s.Units) > 0 {
		if out, err := j.run(j.ctx, "systemctl", append([]string{"disable", "--now"}, s.Units...)...); err != nil {
			j.say("%s", out)
		}
	}
	if s.Installed && j.onBox("podman") {
		// what else apt would take away belongs to the person
		sim, err := j.run(j.ctx, "apt-get", "-s", "remove", "podman")
		rootless, _ := filepath.Glob(j.path("/home/*/.local/share/containers/storage"))
		if err != nil || strings.Count("\n"+sim, "\nRemv ") != 1 || len(rootless) > 0 {
			j.say("Other packages or other users need Podman: it stays installed.")
		} else if out, err := j.run(j.ctx, "apt-get", "-y", "-o", "DPkg::Lock::Timeout=120", "-o", "Dpkg::Use-Pty=0", "remove", "podman"); err != nil {
			return fail(FailInstall, "apt-get could not remove Podman: %s", out)
		}
	}
	// last: until here Podman may still have a network
	if err := j.removeFirewall(); err != nil {
		return err
	}
	if err := os.RemoveAll(filepath.Dir(j.path(statePath))); err != nil {
		return err
	}
	j.say("Podman is taken away. Its images, if any, stay in /var/lib/containers.")
	return nil
}

func osRelease(path string) (map[string]string, error) {
	raw, err := os.ReadFile(path)
	release := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		if key, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			release[key] = strings.Trim(value, `"'`)
		}
	}
	return release, err
}

// Result reads the last result line of a run's log: ok, a failure's code, or neither when the run has not
// ended; and the log without it.
func Result(log string) (ok bool, code, rest string) {
	i := strings.LastIndex("\n"+log, "\n"+ResultPrefix)
	if i < 0 {
		return false, "", log
	}
	line, _, _ := strings.Cut(log[i+len(ResultPrefix):], "\n")
	return line == "ok", strings.TrimPrefix(strings.TrimPrefix(line, "ok"), "failed "), log[:i]
}
