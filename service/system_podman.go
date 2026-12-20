package service

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/ReCasaOS/CasaOS/pkg/podmancmd"
)

// The dashboard's job that adds Podman beside Docker: `casaos podman add` in a systemd unit, whose output is
// the log. Nothing is kept in memory: systemd says whether it runs, the log's last line how it ended.

const (
	systemPodmanLog        = "podman.log"
	systemPodmanBinary     = "/usr/bin/casaos"
	systemPodmanMaxSeconds = 1800

	PodmanRefusalUnsupported = "unsupported"
	PodmanRefusalMaintenance = "maintenance" // this job, another update or a package manager runs
	PodmanRefusalApps        = "apps"        // an app operation is in progress, or AppManagement cannot say
)

// PodmanStatus is whether Podman can be added here, whether it was, and how the last run went.
type PodmanStatus struct {
	Supported bool   `json:"supported"`
	Added     bool   `json:"added"`
	State     string `json:"state"`      // idle | running | succeeded | failed
	ErrorCode string `json:"error_code"` // a refusal, a podmancmd code, or no_result
	Log       string `json:"log"`
}

func (s *systemService) StartPodman(ctx context.Context) (PodmanStatus, string, error) {
	return s.systemPackageUpdater().StartPodman(ctx)
}

func (s *systemService) PodmanStatus(context.Context) PodmanStatus {
	return s.systemPackageUpdater().PodmanStatus()
}

func (u *systemPackageUpdater) podmanLogPath() string {
	return filepath.Join(filepath.Dir(u.logPath()), systemPodmanLog)
}

func (u *systemPackageUpdater) podmanSupported() bool {
	release, err := u.readOSRelease()
	return u.support().supported && err == nil && podmancmd.Supported(release)
}

func (u *systemPackageUpdater) podmanRefused(code string) (PodmanStatus, string, error) {
	status := u.PodmanStatus()
	status.ErrorCode = code
	return status, code, nil
}

// StartPodman starts the unit. It returns why it did not, or "" and what systemd said when it could not.
func (u *systemPackageUpdater) StartPodman(ctx context.Context) (PodmanStatus, string, error) {
	if !u.podmanSupported() {
		return u.podmanRefused(PodmanRefusalUnsupported)
	}
	// Docker is restarted: not in the middle of an app's install. Asked without the lock, AppManagement is slow.
	ask, cancel := context.WithTimeout(ctx, systemDockerStartTimeout)
	apps, err := appOperationNames(ask, u.appOperations)
	cancel()
	if err != nil || len(apps) > 0 {
		return u.podmanRefused(PodmanRefusalApps)
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	if _, busy := u.maintenanceBusy(ctx, ""); busy {
		return u.podmanRefused(PodmanRefusalMaintenance)
	}
	logPath := u.podmanLogPath()
	if err := u.mkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return u.PodmanStatus(), "", fmt.Errorf("prepare the Podman job's log: %w", err)
	}
	started := fmt.Sprintf("Started %s\n", u.now().UTC().Format(time.RFC3339))
	if err := u.writeFile(logPath, []byte(started), 0o644); err != nil {
		return u.PodmanStatus(), "", fmt.Errorf("prepare the Podman job's log: %w", err)
	}
	output, err := u.start(u.support().systemdPath, podmancmd.Unit,
		"--quiet", "--collect", "--unit="+podmancmd.Unit,
		"--property=Type=exec", // systemd-run returns once the program runs
		fmt.Sprintf("--property=RuntimeMaxSec=%d", systemPodmanMaxSeconds),
		"--property=StandardOutput=append:"+logPath,
		"--property=StandardError=inherit",
		"--description=ReCasaOS: add Podman beside Docker",
		systemPodmanBinary, "podman", "add")
	if err != nil {
		said := trimSystemPackageOutput(output)
		_ = u.writeFile(logPath, []byte(started+said+"\n"+podmancmd.ResultPrefix+"failed start\n"), 0o644)
		return u.PodmanStatus(), "", fmt.Errorf("start the Podman job: %s: %w", said, err)
	}
	return u.PodmanStatus(), "", nil
}

func (u *systemPackageUpdater) PodmanStatus() PodmanStatus {
	status := PodmanStatus{Supported: u.podmanSupported(), Added: podmancmd.Added(), State: "idle"}
	log, err := u.readLog(u.podmanLogPath(), systemPackageLogMaxBytes)
	if err != nil || strings.TrimSpace(log) == "" {
		return status
	}
	ok, code, rest := podmancmd.Result(log)
	status.Log = rest
	active, answered := u.unitState(podmancmd.Unit)
	switch {
	case ok:
		status.State = "succeeded"
	case code != "":
		status.State, status.ErrorCode = "failed", code
	case active || !answered:
		status.State = "running"
	default:
		status.State, status.ErrorCode = "failed", "no_result"
	}
	return status
}
