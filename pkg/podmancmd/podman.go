// Package podmancmd adds Podman beside Docker, and takes it away: `casaos podman add` and `casaos podman
// remove`. The installer, the uninstaller and the dashboard's job all run these two.
package podmancmd

import (
	"bytes"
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
	"time"
)

const (
	// Unit is the transient unit the dashboard's job runs in.
	Unit = "casaos-podman.service"
	// ResultPrefix starts the last line a run prints: "ok", or "failed" and a code.
	ResultPrefix = "CASAOS_PODMAN_RESULT "

	FailUnsupported  = "unsupported"
	FailPodmanDocker = "podman_docker"  // podman-docker takes the place of Docker's command and socket
	FailDocker       = "docker"         // Docker does not answer
	FailDockerConfig = "docker_config"  // daemon.json cannot be read, or this Docker refuses the setting
	FailInstall      = "install"        // apt
	FailRestart      = "docker_restart" // Docker did not come back: its old configuration is put back
	FailSocket       = "socket"         // Podman's socket does not answer
	FailContainers   = "containers"     // Podman still has containers
	FailState        = "state"          // a file of ours cannot be written

	statePath  = "/var/lib/casaos/podman.json"
	daemonPath = "/etc/docker/daemon.json"
	// noDrop makes Docker leave the FORWARD policy alone when it turns routing on. With the DROP it sets
	// otherwise, nothing outside the box reaches a port Podman publishes.
	noDrop = "ip-forward-no-drop"
)

// state is what add changed on the box, so that remove undoes that and nothing else.
type state struct {
	Done          bool     `json:"done"`
	Installed     bool     `json:"installed"`      // the podman package
	DaemonKey     bool     `json:"daemon_key"`     // noDrop, in daemon.json
	DaemonCreated bool     `json:"daemon_created"` // daemon.json itself
	Units         []string `json:"units"`          // enabled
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
	ctx   context.Context
	root  string // "" but in the tests
	out   io.Writer
	run   func(ctx context.Context, name string, args ...string) (string, error) // LC_ALL=C, stdout and stderr together
	sleep func(time.Duration)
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
	j := &job{ctx: context.Background(), out: os.Stdout, run: command, sleep: time.Sleep}
	return j.finish(map[string]func() error{"add": j.add, "remove": j.remove}[args[0]]())
}

func command(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C", "DEBIAN_FRONTEND=noninteractive", "NEEDRESTART_SUSPEND=1")
	out, err := cmd.CombinedOutput()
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

// Supported says whether the distribution's own Podman is one that was measured beside Docker.
func Supported(release map[string]string) bool {
	version, err := strconv.ParseFloat(release["VERSION_ID"], 64)
	return err == nil && (release["ID"] == "debian" && version >= 13 || release["ID"] == "ubuntu" && version >= 26.04)
}

// Added says whether add went to its end on this box.
func Added() bool { return (&job{}).load().Done }

func (j *job) path(p string) string { return filepath.Join(j.root, p) }

func (j *job) say(format string, args ...any) { fmt.Fprintf(j.out, format+"\n", args...) }

func (j *job) load() (s state) {
	raw, err := os.ReadFile(j.path(statePath))
	if err == nil {
		_ = json.Unmarshal(raw, &s)
	}
	return s
}

func (j *job) save(s state) error {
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

func (j *job) add() error {
	release, err := osRelease(j.path("/etc/os-release"))
	if err != nil || !Supported(release) {
		return fail(FailUnsupported, "Podman is added on Debian 13 and later and Ubuntu 26.04 and later only")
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

	// asked before anything changes: a Docker that does not know the setting would not start again
	daemon, err := j.planDaemon()
	if err != nil {
		return err
	}

	s := j.load()
	s.Done = false
	if !j.installed("podman") {
		s.Installed = true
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
				return fail(FailInstall, "apt-get could not install Podman: %v", err)
			}
		}
	}

	if daemon.change {
		s.DaemonKey, s.DaemonCreated = true, s.DaemonCreated || daemon.old == nil
		if err := j.save(s); err != nil {
			return err
		}
		if err := j.applyDaemon(daemon); err != nil {
			// the file is as it was: there is nothing of ours in it to take away
			s.DaemonKey, s.DaemonCreated = false, false
			return errors.Join(err, j.save(s))
		}
	}
	j.openForward()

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

type daemonPlan struct {
	path     string
	old, new []byte // old is nil when there is no file
	perm     os.FileMode
	change   bool
}

// planDaemon is daemon.json with the setting, every other key as it is, once this Docker accepted it.
func (j *job) planDaemon() (daemonPlan, error) {
	p := daemonPlan{path: j.path(daemonPath), perm: 0o644}
	if real, err := filepath.EvalSymlinks(p.path); err == nil {
		p.path = real
	}
	keys := map[string]json.RawMessage{}
	old, err := os.ReadFile(p.path)
	switch {
	case err == nil:
		p.old = old
		if info, err := os.Stat(p.path); err == nil {
			p.perm = info.Mode().Perm()
		}
		if len(bytes.TrimSpace(old)) > 0 && (json.Unmarshal(old, &keys) != nil || keys == nil) {
			return p, fail(FailDockerConfig, "%s is not a JSON object: it is left alone", daemonPath)
		}
	case !errors.Is(err, os.ErrNotExist):
		return p, fail(FailDockerConfig, "%s cannot be read: %v", daemonPath, err)
	}
	if string(keys[noDrop]) == "true" {
		return p, nil
	}
	keys[noDrop] = json.RawMessage("true")
	p.change = true
	p.new = encode(keys)

	try, err := os.CreateTemp("", "casaos-daemon-*.json")
	if err != nil {
		return p, err
	}
	defer os.Remove(try.Name())
	_, err = try.Write(p.new)
	if err := errors.Join(err, try.Close()); err != nil {
		return p, err
	}
	if out, err := j.run(j.ctx, "dockerd", "--validate", "--config-file", try.Name()); err != nil {
		return p, fail(FailDockerConfig, "this Docker does not accept %q in its configuration (Docker 28 or later does): %s", noDrop, out)
	}
	return p, nil
}

func encode(keys map[string]json.RawMessage) []byte {
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	_ = enc.Encode(keys)
	return out.Bytes()
}

// applyDaemon writes daemon.json and restarts Docker; when Docker does not come back, the old file does.
func (j *job) applyDaemon(p daemonPlan) error {
	running, err := j.run(j.ctx, "docker", "ps", "-q", "--no-trunc")
	if err != nil {
		return fail(FailDocker, "Docker does not say which containers run: %s", running)
	}
	if err := os.MkdirAll(filepath.Dir(p.path), 0o755); err != nil {
		return err
	}
	if err := writeFile(p.path, p.new, p.perm); err != nil {
		return err
	}
	j.say("Restarting Docker: the apps stop for a moment...")
	restartErr := j.restartDocker()
	if restartErr != nil {
		j.say("Docker did not come back: its old configuration is put back")
		if p.old == nil {
			err = os.Remove(p.path)
		} else {
			err = writeFile(p.path, p.old, p.perm)
		}
		_, _ = j.run(j.ctx, "systemctl", "reset-failed", "docker.service", "docker.socket")
		if err = errors.Join(err, j.restartDocker()); err != nil {
			return fail(FailRestart, "Docker does not start, also with its old configuration: %v", err)
		}
	}
	// a container without a restart policy does not come back by itself
	if ids := strings.Fields(running); len(ids) > 0 {
		if out, err := j.run(j.ctx, "docker", append([]string{"start"}, ids...)...); err != nil {
			j.say("Some containers did not start again: %s", out)
		}
	}
	if restartErr != nil {
		return fail(FailRestart, "%v", restartErr)
	}
	return nil
}

func (j *job) restartDocker() error {
	if out, err := j.run(j.ctx, "systemctl", "restart", "docker.service"); err != nil {
		return fmt.Errorf("systemctl restart docker: %s", out)
	}
	var out string
	var err error
	for range 30 {
		if out, err = j.run(j.ctx, "docker", "version", "--format", "{{.Server.Version}}"); err == nil {
			return nil
		}
		j.sleep(2 * time.Second)
	}
	return fmt.Errorf("docker does not answer: %s", out)
}

// openForward takes back the DROP Docker put on FORWARD before it had the setting, which would stay until
// the next boot. A firewall that keeps that policy itself is left alone.
func (j *job) openForward() {
	if out, err := j.run(j.ctx, "ufw", "status"); err == nil && strings.Contains(out, "Status: active") {
		j.say("ufw is on and blocks forwarded traffic: open a port of a Podman container with `ufw route allow`")
		return
	}
	if out, _ := j.run(j.ctx, "systemctl", "is-enabled", "netfilter-persistent.service"); out == "enabled" {
		j.say("This box loads its own firewall rules at boot: they are left alone, and must let Podman's network through")
		return
	}
	for _, tool := range []string{"iptables", "ip6tables"} {
		if out, err := j.run(j.ctx, tool, "-S", "FORWARD"); err == nil && strings.Contains(out, "-P FORWARD DROP") && strings.Contains(out, "DOCKER") {
			if out, err := j.run(j.ctx, tool, "-P", "FORWARD", "ACCEPT"); err != nil {
				j.say("%s: %s", tool, out)
			}
		}
	}
}

func (j *job) remove() error {
	if _, err := os.Stat(j.path(statePath)); errors.Is(err, os.ErrNotExist) {
		j.say("ReCasaOS did not add Podman to this box: nothing to take away.")
		return nil
	}
	s := j.load()
	if j.installed("podman") {
		ids, err := j.run(j.ctx, "podman", "ps", "-aq")
		if err != nil {
			return fail(FailContainers, "Podman does not say which containers it has: %s", ids)
		}
		if ids != "" {
			return fail(FailContainers, "Podman still has containers: delete them first (podman ps -a). Nothing was changed.")
		}
	}
	if s.DaemonKey {
		if err := j.dropDaemonKey(s.DaemonCreated); err != nil {
			return err
		}
	}
	if len(s.Units) > 0 {
		if out, err := j.run(j.ctx, "systemctl", append([]string{"disable", "--now"}, s.Units...)...); err != nil {
			j.say("%s", out)
		}
	}
	if s.Installed && j.installed("podman") {
		// what else apt would take away belongs to the person
		sim, err := j.run(j.ctx, "apt-get", "-s", "remove", "podman")
		if err != nil || strings.Count("\n"+sim, "\nRemv ") != 1 {
			j.say("Other packages need Podman: it stays installed.")
		} else if out, err := j.run(j.ctx, "apt-get", "-y", "-o", "DPkg::Lock::Timeout=120", "-o", "Dpkg::Use-Pty=0", "remove", "podman"); err != nil {
			return fail(FailInstall, "apt-get could not remove Podman: %s", out)
		}
	}
	if err := os.Remove(j.path(statePath)); err != nil {
		return err
	}
	j.say("Podman is taken away. Its images, if any, stay in /var/lib/containers. Docker takes its own setting back the next time it starts.")
	return nil
}

func (j *job) dropDaemonKey(created bool) error {
	path := j.path(daemonPath)
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	keys := map[string]json.RawMessage{}
	if err != nil || json.Unmarshal(raw, &keys) != nil {
		return fail(FailDockerConfig, "%s cannot be read: take %q out of it by hand, then try again", daemonPath, noDrop)
	}
	delete(keys, noDrop)
	if created && len(keys) == 0 {
		return os.Remove(path)
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	return writeFile(path, encode(keys), info.Mode().Perm())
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
