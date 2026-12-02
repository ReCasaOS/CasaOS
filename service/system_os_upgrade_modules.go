package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/external"
	"github.com/ReCasaOS/CasaOS-Common/model"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/ReCasaOS/CasaOS/pkg/config"
	"github.com/ReCasaOS/CasaOS/pkg/osmodule"
	"github.com/ReCasaOS/CasaOS/pkg/osreadiness"
	"go.uber.org/zap"
)

// The modules around an upgrade of the operating system. The start of a hop pauses every module that is installed, last of all its checks: it asks the module to get ready
// (prepare), waits until it says that it is (status), and stops its unit. The settling resumes them when no run holds the machine any more, however the run ended (it succeeded
// after the restart, it was undone, it was called off, it never started): it starts the unit and tells the module (resume). What is paused is written down before the first
// call, beside the run folders and in none of them, so that a core that is restarted, and a run that is forgotten, lose nothing of it.

// osUpgradeModulesFile is the record of the modules that are paused, in the folder of the runs.
const osUpgradeModulesFile = "modules-paused.json"

// OSUpgradeModulesNotReady is what a start is refused with when a module could not be paused: data.module names it, and data.reason says why (not_running, prepare_failed,
// failed, timeout, stop_failed, unreadable).
const OSUpgradeModulesNotReady = "modules_not_ready"

// osUpgradeResumeTellAfter is how many looks in a row may fail to resume the modules before the owner is told.
const osUpgradeResumeTellAfter = 10

type osUpgradePaused struct {
	Since   time.Time `json:"since"`
	Modules []string  `json:"modules"`
}

// What the pause and the resume call, as vars for a test to put its own in the place of.
var (
	// osUpgradeModulePoll is how long a module is left between two questions about its state.
	osUpgradeModulePoll = 2 * time.Second
	// osUpgradeModuleGrace is what a module is given beyond the time it says that it needs.
	osUpgradeModuleGrace = 30 * time.Second
	// osUpgradeInstalledModules are the modules of the box.
	osUpgradeInstalledModules = func(ctx context.Context, p osreadiness.Probe) ([]osmodule.Manifest, error) { return osreadiness.InstalledModules(ctx, p) }
	// osUpgradeModuleCall calls a path of a module's own API as the core reaches the other services: at the address the gateway has for the module's route, with this boot's secret.
	osUpgradeModuleCall = moduleCall
)

func osUpgradeModulesPath() string { return filepath.Join(osUpgradeRoot, osUpgradeModulesFile) }

// moduleCall is osUpgradeModuleCall: the status of the answer and at most 64 KiB of its body.
func moduleCall(ctx context.Context, route, method, path string) (int, []byte, error) {
	runtimePath := config.CommonInfo.RuntimePath
	management, err := os.ReadFile(filepath.Join(runtimePath, external.ManagementURLFilename))
	if err != nil {
		return 0, nil, err
	}
	do := func(method, address string) (int, []byte, error) {
		request, err := http.NewRequestWithContext(ctx, method, address, nil)
		if err != nil {
			return 0, nil, err
		}
		_ = external.InternalRequestEditor(runtimePath)(ctx, request) // never fails
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			return 0, nil, err
		}
		defer response.Body.Close()
		body, err := io.ReadAll(io.LimitReader(response.Body, 64<<10))
		return response.StatusCode, body, err
	}
	status, body, err := do(http.MethodGet, strings.TrimRight(strings.TrimSpace(string(management)), "/")+external.APIGatewayRoutes)
	if err != nil || status != http.StatusOK {
		return 0, nil, fmt.Errorf("the routes of the gateway could not be read (%d): %w", status, err)
	}
	var routes []model.Route
	if err := json.Unmarshal(body, &routes); err != nil {
		return 0, nil, err
	}
	for _, r := range routes {
		if r.Path == route {
			return do(method, strings.TrimRight(r.Target, "/")+path)
		}
	}
	return 0, nil, errors.New("the gateway has no route to the module")
}

// osUpgradePauseModules pauses the modules for a hop. Nothing is asked of a box that has none. A refusal leaves the record where it is: the caller's next look resumes whatever
// was paused. It takes as long as the modules say that they need (stop_timeout_seconds each), and holds no lock of the upgrade.
func (s *systemService) osUpgradePauseModules(probe osReadinessProbe) *OSUpgradeRefusal {
	e := &s.osUpgrade
	e.modulesMu.Lock()
	defer e.modulesMu.Unlock()
	u := probe.updater
	refuse := func(module, reason string) *OSUpgradeRefusal {
		return refuseUpgrade(OSUpgradeModulesNotReady, "a module of ReCasaOS could not be paused for the upgrade", map[string]any{"module": module, "reason": reason})
	}
	listCtx, cancel := context.WithTimeout(context.Background(), osPlanAskTimeout)
	manifests, err := osUpgradeInstalledModules(listCtx, probe)
	cancel()
	if err != nil {
		return refuse("", "unreadable")
	}
	if len(manifests) == 0 {
		return nil
	}
	paused := osUpgradePaused{Since: u.now().UTC()}
	for _, m := range manifests {
		if m.OSUpgrade == nil {
			return refuse(m.Name, "unreadable")
		}
		// a module that does not run cannot say what it has running (a virtualization module's machines run without it)
		if !s.osUpgradeUnitIs(u, m.Unit, "active") {
			return refuse(m.Name, "not_running")
		}
		paused.Modules = append(paused.Modules, m.Name)
	}
	data, err := json.Marshal(paused)
	if err == nil {
		if err = ensureOSUpgradeRoot(); err == nil {
			err = osUpgradeWriteFile(osUpgradeModulesPath(), data, 0o600)
		}
	}
	if err != nil {
		logger.Error("the modules that an upgrade of the operating system pauses could not be written down", zap.Error(err))
		return refuse("", "unreadable")
	}
	for _, m := range manifests {
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(m.OSUpgrade.StopTimeoutSeconds)*time.Second+osUpgradeModuleGrace)
		reason := s.osUpgradePauseModule(ctx, u, m)
		cancel()
		if reason != "" {
			logger.Error("a module could not be paused for an upgrade of the operating system", zap.String("module", m.Name), zap.String("reason", reason))
			return refuse(m.Name, reason)
		}
		logger.Info("a module was paused for an upgrade of the operating system", zap.String("module", m.Name))
	}
	return nil
}

// osUpgradePauseModule pauses one module, and says why it could not ("" when it did).
func (s *systemService) osUpgradePauseModule(ctx context.Context, u *systemPackageUpdater, m osmodule.Manifest) string {
	calls := m.OSUpgrade.Maintenance
	if status, _, err := osUpgradeModuleCall(ctx, m.GatewayRoute, http.MethodPost, calls.Prepare); err != nil || status/100 != 2 {
		return "prepare_failed"
	}
	for {
		var answer struct {
			State string `json:"state"`
		}
		status, body, err := osUpgradeModuleCall(ctx, m.GatewayRoute, http.MethodGet, calls.Status)
		if err == nil && status/100 == 2 && json.Unmarshal(body, &answer) == nil {
			if answer.State == "ready" {
				break
			}
			if answer.State == "failed" {
				return "failed"
			}
		}
		select {
		case <-ctx.Done():
			return "timeout"
		case <-time.After(osUpgradeModulePoll):
		}
	}
	for _, unit := range m.OSUpgrade.StopUnits {
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		_, err := u.command(stopCtx, "systemctl", "stop", unit)
		cancel()
		if err != nil {
			return "stop_failed"
		}
	}
	return ""
}

// osUpgradeUnitIs says whether systemd says this word of a unit (is-active).
func (s *systemService) osUpgradeUnitIs(u *systemPackageUpdater, unit, word string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), systemDockerUnitTimeout)
	defer cancel()
	out, _ := u.command(ctx, "systemctl", "is-active", unit)
	return strings.TrimSpace(string(out)) == word
}

// osUpgradeHoldsMachine says whether an upgrade holds the machine: a run that is busy or on its way, or one that cannot be read.
func (s *systemService) osUpgradeHoldsMachine() bool {
	id, current := currentOSUpgrade()
	switch current {
	case osUpgradeNoRun:
		return false
	case osUpgradeBadRun:
		return true
	}
	run, err := readOSUpgradeRun(id)
	if err != nil {
		return true
	}
	return osUpgradeHolds(osUpgradeStateOf(run, s.osUpgradeInput(run)))
}

// osUpgradeResumeModules resumes the modules that a start paused, once no upgrade holds the machine: each unit is started, and the module told. A module that does not answer stays
// in the record and is tried again at the next look; a module that is not on the box any more has nothing to resume. It is called by a look of the settling, which takes turns.
func (s *systemService) osUpgradeResumeModules(ctx context.Context) {
	e := &s.osUpgrade
	if e.pausing.Load() > 0 {
		return
	}
	data, err := readOSUpgradeFile(osUpgradeModulesPath(), 64<<10)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			e.logUnread("the modules that an upgrade of the operating system paused cannot be read", err)
		}
		return
	}
	if s.osUpgradeHoldsMachine() {
		return
	}
	e.modulesMu.Lock()
	defer e.modulesMu.Unlock()
	if e.pausing.Load() > 0 {
		return
	}
	var paused osUpgradePaused
	if err := json.Unmarshal(data, &paused); err != nil {
		e.logUnread("the modules that an upgrade of the operating system paused cannot be read", err)
		return
	}
	u := s.systemPackageUpdater()
	listCtx, cancel := context.WithTimeout(ctx, osPlanAskTimeout)
	manifests, err := osUpgradeInstalledModules(listCtx, newOSUpgradeProbe(u))
	cancel()
	if err != nil {
		e.logUnread("the modules of the box cannot be read to resume them after an upgrade of the operating system", err)
		return
	}
	var left []string
	for _, m := range manifests {
		if !slices.Contains(paused.Modules, m.Name) || m.OSUpgrade == nil {
			continue
		}
		if err := s.osUpgradeResumeModule(ctx, u, m); err != nil {
			e.logUnread("a module could not be resumed after an upgrade of the operating system", fmt.Errorf("%s: %w", m.Name, err))
			left = append(left, m.Name)
			continue
		}
		logger.Info("a module was resumed after an upgrade of the operating system", zap.String("module", m.Name))
	}
	if len(left) == 0 {
		e.resumeFailed = 0
		if err := os.Remove(osUpgradeModulesPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			logger.Error("the record of the modules that an upgrade paused could not be removed", zap.Error(err))
		}
		return
	}
	if e.resumeFailed++; e.resumeFailed == osUpgradeResumeTellAfter {
		s.osUpgradeTell("os_upgrade:modules_resume:"+paused.Since.Format(time.RFC3339), "After the upgrade of the operating system, these modules could not be started again: "+strings.Join(left, ", ")+". ReCasaOS keeps trying.")
	}
	if !slices.Equal(left, paused.Modules) {
		paused.Modules = left
		if data, err := json.Marshal(paused); err == nil {
			_ = osUpgradeWriteFile(osUpgradeModulesPath(), data, 0o600)
		}
	}
}

// osUpgradeResumeModule starts the units of a module and tells it that the upgrade is over. Both can be done again.
func (s *systemService) osUpgradeResumeModule(ctx context.Context, u *systemPackageUpdater, m osmodule.Manifest) error {
	for _, unit := range m.OSUpgrade.StopUnits {
		startCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		_, err := u.command(startCtx, "systemctl", "start", unit)
		cancel()
		if err != nil {
			return fmt.Errorf("the unit could not be started: %w", err)
		}
	}
	callCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	status, _, err := osUpgradeModuleCall(callCtx, m.GatewayRoute, http.MethodPost, m.OSUpgrade.Maintenance.Resume)
	if err != nil {
		return err
	}
	if status/100 != 2 {
		return fmt.Errorf("the module answered %d", status)
	}
	return nil
}
