package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/ReCasaOS/CasaOS/pkg/nvidiatoolkit"
)

// The job that installs the NVIDIA Container Toolkit, on the model of the update of Docker: the start
// looks at the box, writes the first line of the log and hands the unit to systemd; the status is read
// back from the log and from systemd each time, nothing is kept in memory. It shares the System packages
// updater's lock and seams.

const systemNvidiaToolkitLog = "nvidia-toolkit.log"

// The reasons the job does not start for, in the order they are looked at.
const (
	// NvidiaRefusalUnsupported is a box that cannot run the job (not root, not a Debian, no apt-get or
	// systemd-run), or an architecture NVIDIA's repository does not serve.
	NvidiaRefusalUnsupported = "unsupported"
	// NvidiaRefusalRunning is the job already running.
	NvidiaRefusalRunning = "running"
	// NvidiaRefusalMaintenance is another update or a package manager busy on the box.
	NvidiaRefusalMaintenance = "maintenance"
	// NvidiaRefusalTools is curl or gpg missing, which the job checks NVIDIA's key with: Detail names them.
	NvidiaRefusalTools = "tools"
	// NvidiaRefusalNoDriver is nvidia-smi missing, or not answering.
	NvidiaRefusalNoDriver = "no_driver"
	// NvidiaRefusalDocker is a Docker that cannot discover devices (no CDI spec directories): too old.
	NvidiaRefusalDocker = "docker"
	// NvidiaRefusalNothing is the toolkit there and Docker seeing the card already.
	NvidiaRefusalNothing = "nothing"
	// NvidiaRefusalApps is an app operation in progress, or AppManagement that cannot say: Detail names
	// the apps, and is empty when AppManagement did not answer.
	NvidiaRefusalApps = "apps"
)

// nvidiaSmiTimeout bounds nvidia-smi -L, which answers in a tenth of a second when the driver works.
const nvidiaSmiTimeout = 3 * time.Second

// nvidiaArchTimeout bounds dpkg --print-architecture, which reads a file.
const nvidiaArchTimeout = 5 * time.Second

// NvidiaToolkitStatus is how the job is going, or how it went. JSON: state, phase, outcome, error_code, log.
// For a refusal, error_code is the refusal's code.
type NvidiaToolkitStatus struct {
	nvidiatoolkit.Run
}

// NvidiaToolkitRefusal is why the job did not start: a code above, and the names it is about.
type NvidiaToolkitRefusal struct {
	Code   string
	Detail []string
}

func (s *systemService) StartNvidiaToolkit(ctx context.Context) (NvidiaToolkitStatus, *NvidiaToolkitRefusal, error) {
	return s.systemPackageUpdater().StartNvidiaToolkit(ctx)
}

func (s *systemService) NvidiaToolkitStatus(ctx context.Context) NvidiaToolkitStatus {
	return s.systemPackageUpdater().NvidiaToolkitStatus(ctx)
}

func (u *systemPackageUpdater) nvidiaToolkitLogPath() string {
	return filepath.Join(filepath.Dir(u.logPath()), systemNvidiaToolkitLog)
}

// nvidiaRefused is the answer to a start that did not happen: nothing running, with the code, or for
// running the run as the status says it.
func (u *systemPackageUpdater) nvidiaRefused(code string, detail []string) (NvidiaToolkitStatus, *NvidiaToolkitRefusal, error) {
	status := NvidiaToolkitStatus{Run: nvidiatoolkit.Run{State: nvidiatoolkit.StateIdle}}
	if code == NvidiaRefusalRunning {
		status = u.NvidiaToolkitStatus(context.Background())
	}
	status.ErrorCode = code
	return status, &NvidiaToolkitRefusal{Code: code, Detail: detail}, nil
}

// nvidiaBlocked is the refusal when something runs that the job must not start beside: itself (its unit,
// or a log whose run has not ended: systemd reads a queued unit inactive until it takes it up), or any
// other maintenance. "" when nothing does.
func (u *systemPackageUpdater) nvidiaBlocked() string {
	if state := u.NvidiaToolkitStatus(context.Background()).State; state == nvidiatoolkit.StateRunning || state == nvidiatoolkit.StateFinalizing || u.unitActive(nvidiatoolkit.Unit) {
		return NvidiaRefusalRunning
	}
	if _, busy := u.maintenanceBusy(context.Background(), nvidiatoolkit.Unit); busy {
		return NvidiaRefusalMaintenance
	}
	return ""
}

// StartNvidiaToolkit starts the unit that installs the toolkit, after the guards, in the order of the
// refusals above; it returns as soon as systemd has the unit.
func (u *systemPackageUpdater) StartNvidiaToolkit(ctx context.Context) (NvidiaToolkitStatus, *NvidiaToolkitRefusal, error) {
	support := u.support()
	if !support.supported {
		return u.nvidiaRefused(NvidiaRefusalUnsupported, nil)
	}
	// dpkg's architecture: the one apt installs for, and that NVIDIA's source names
	archCtx, cancelArch := context.WithTimeout(ctx, nvidiaArchTimeout)
	output, _ := u.command(archCtx, "dpkg", "--print-architecture")
	cancelArch()
	arch := strings.TrimSpace(string(output))
	if arch != "amd64" && arch != "arm64" {
		return u.nvidiaRefused(NvidiaRefusalUnsupported, nil)
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	if code := u.nvidiaBlocked(); code != "" {
		return u.nvidiaRefused(code, nil)
	}
	// the questions to the driver, Docker and AppManagement take a while: not with the lock held, and the
	// box is looked at again afterwards
	u.mu.Unlock()
	probe, cancel := context.WithTimeout(ctx, systemDockerStartTimeout)
	code, detail := u.nvidiaPreflight(probe)
	cancel()
	u.mu.Lock()
	if blocked := u.nvidiaBlocked(); blocked != "" {
		return u.nvidiaRefused(blocked, nil)
	}
	if code != "" {
		return u.nvidiaRefused(code, detail)
	}

	failed := NvidiaToolkitStatus{Run: nvidiatoolkit.Run{State: nvidiatoolkit.StateFailed, ErrorCode: nvidiatoolkit.FailStart}}
	nonce, err := nvidiatoolkit.NewNonce()
	if err != nil {
		return failed, nil, fmt.Errorf("prepare the NVIDIA toolkit job: %w", err)
	}
	logPath := u.nvidiaToolkitLogPath()
	args, err := nvidiaToolkitArgs(nonce, logPath, arch)
	if err != nil {
		return failed, nil, err
	}
	if err := u.mkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return failed, nil, fmt.Errorf("prepare the NVIDIA toolkit job's log: %w", err)
	}
	// the log is the run's from its first line, written in one go before the unit starts
	queued := fmt.Sprintf("%sQUEUED %s %s\n", nvidiatoolkit.MarkPrefix, nonce, u.now().UTC().Format(time.RFC3339))
	if err := u.writeFile(logPath, []byte(queued), 0o644); err != nil {
		return failed, nil, fmt.Errorf("prepare the NVIDIA toolkit job's log: %w", err)
	}
	if output, err := u.start(support.systemdPath, nvidiatoolkit.Unit, args...); err != nil {
		// a whole run all the same: the first line, what systemd said, a last line
		said := trimSystemPackageOutput(output)
		_ = u.writeFile(logPath, []byte(fmt.Sprintf("%s%s\n%sFAILED %s %s %s\n", queued, said, nvidiatoolkit.MarkPrefix, nonce, u.now().UTC().Format(time.RFC3339), nvidiatoolkit.FailStart)), 0o644)
		return u.NvidiaToolkitStatus(ctx), nil, fmt.Errorf("start the NVIDIA toolkit job: %s: %w", said, err)
	}
	return NvidiaToolkitStatus{Run: nvidiatoolkit.Run{State: nvidiatoolkit.StateRunning, Phase: nvidiatoolkit.PhasePreparing}}, nil, nil
}

// nvidiaPreflight is the refusal of the guards that ask the box, from tools to apps, or "".
func (u *systemPackageUpdater) nvidiaPreflight(ctx context.Context) (string, []string) {
	var missing []string
	for _, tool := range []string{"curl", "gpg"} {
		if _, err := u.lookPath(tool); err != nil {
			missing = append(missing, tool)
		}
	}
	if len(missing) > 0 {
		return NvidiaRefusalTools, missing
	}
	if _, err := u.lookPath("nvidia-smi"); err != nil {
		return NvidiaRefusalNoDriver, nil
	}
	smi, cancel := context.WithTimeout(ctx, nvidiaSmiTimeout)
	_, err := u.command(smi, "nvidia-smi", "-L")
	cancel()
	if err != nil {
		return NvidiaRefusalNoDriver, nil
	}
	var dirs []string
	if output, err := u.command(ctx, "docker", "info", "--format", "{{json .CDISpecDirs}}"); err != nil || json.Unmarshal(bytes.TrimSpace(output), &dirs) != nil || len(dirs) == 0 {
		return NvidiaRefusalDocker, nil
	}
	if _, err := u.lookPath("nvidia-ctk"); err == nil && u.dockerSeesNvidia(ctx) {
		return NvidiaRefusalNothing, nil
	}
	apps, err := appOperationNames(ctx, u.appOperations)
	if err != nil {
		return NvidiaRefusalApps, nil
	}
	if len(apps) > 0 {
		return NvidiaRefusalApps, apps
	}
	return "", nil
}

// dockerSeesNvidia says whether Docker discovered the device AppManagement asks for (nvidia.com/gpu=all, what
// the job waits for: a spec that lists only a card's index ends the job FAILED configure, and a retry may
// fix it) or lists the nvidia runtime. An engine older than 28 has no DiscoveredDevices and fails that
// question: no device.
func (u *systemPackageUpdater) dockerSeesNvidia(ctx context.Context) bool {
	var devices []struct{ ID string }
	if output, err := u.command(ctx, "docker", "info", "--format", "{{json .DiscoveredDevices}}"); err == nil && json.Unmarshal(bytes.TrimSpace(output), &devices) == nil {
		for _, device := range devices {
			if device.ID == "nvidia.com/gpu=all" {
				return true
			}
		}
	}
	var runtimes map[string]json.RawMessage
	if output, err := u.command(ctx, "docker", "info", "--format", "{{json .Runtimes}}"); err == nil && json.Unmarshal(bytes.TrimSpace(output), &runtimes) == nil {
		_, ok := runtimes["nvidia"]
		return ok
	}
	return false
}

// NvidiaToolkitStatus says how the job is going: its log, whose first line holds the run's nonce, and
// systemd are all it reads. It takes no lock.
func (u *systemPackageUpdater) NvidiaToolkitStatus(context.Context) NvidiaToolkitStatus {
	if !u.support().supported {
		return NvidiaToolkitStatus{Run: nvidiatoolkit.Run{State: nvidiatoolkit.StateIdle}}
	}
	logPath := u.nvidiaToolkitLogPath()
	// shortcut: the whole log is read, up to the Docker update's scan bound (16 MiB), for the markers and the
	// end that is shown; a log past that loses its first line and reads idle. It is apt's output for four
	// packages, kilobytes: stream it as readDockerMarkers does if that ever changes.
	log, _ := u.readLog(logPath, systemDockerMarkerScanBytes)
	active, answered := u.unitState(nvidiatoolkit.Unit)
	// live is the run as if the unit ran: running (and its phase) when no terminal marker is there yet
	live := nvidiatoolkit.ParseRun(log, true)
	run := nvidiatoolkit.ParseRun(log, false)
	switch {
	case live.State == nvidiatoolkit.StateIdle:
		if active {
			// no run of ours in the log: the unit is not ours to describe
			run.State = nvidiatoolkit.StateRunning
		}
	case live.State != nvidiatoolkit.StateRunning:
		// a terminal marker: the verdict, also while the unit ends
	case active || (!answered && u.logWrittenWithin(logPath, systemDockerSilenceLimit)):
		// systemd did not say the unit is gone, and the log is not quiet for long: not a verdict
		run = live
	case u.isWithinResultGrace(logPath):
		// systemd can say the unit is gone just before the last line reached the log
		run = live
		run.State = nvidiatoolkit.StateFinalizing
	}
	// the end of the log is shown, at most what the Docker update shows (readBoundedSystemPackageLog's words)
	if len(run.Log) > systemPackageLogMaxBytes {
		const omitted = "[Earlier log output omitted]\n"
		run.Log = omitted + run.Log[len(run.Log)-(systemPackageLogMaxBytes-len(omitted)):]
	}
	return NvidiaToolkitStatus{Run: run}
}
