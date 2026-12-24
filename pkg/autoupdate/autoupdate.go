// Package autoupdate installs new ReCasaOS releases by itself, for an owner who
// turned it on: at night, inside a window of the box's local time, once a
// release is 24 hours old, and never while an update, a backup or an app
// operation runs. When the latest release is younger than that, it installs the
// newest one that is old enough, so a box is not kept back by releases that come
// out more than once in 24 hours. It starts the update the dashboard's button
// starts, for that release, and keeps its choice and its last attempt in autoupdate.json for the
// dashboard. An attempt that fails is tried once more the next night; after a
// second failure that release is paused until the owner resumes it or a newer
// one comes out.
//
// Five environment variables are for the install check only, never for a box:
// CASAOS_AUTOUPDATE_START_DELAY and CASAOS_AUTOUPDATE_INTERVAL (Go durations,
// e.g. 0s) replace the random start delay and the hour between checks, and
// CASAOS_AUTOUPDATE_VERSION_URL and CASAOS_AUTOUPDATE_INSTALLER_URL, read by
// the update button's own code in service, replace version.json and install.sh;
// with the latter set, CASAOS_INSTALLER_TEST_PUBKEY adds a key that the
// installer's signature may be made with.
package autoupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/external"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/ReCasaOS/CasaOS/common"
	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/config"
	"github.com/ReCasaOS/CasaOS/pkg/utils/version"
	"go.uber.org/zap"
)

const (
	// StateFile holds the choice, the window and the last attempt (root, 0600).
	StateFile = "/var/lib/casaos/autoupdate.json"

	startDelayEnv = "CASAOS_AUTOUPDATE_START_DELAY"
	intervalEnv   = "CASAOS_AUTOUPDATE_INTERVAL"

	// operationsPath is AppManagement's list of the app operations in progress.
	operationsPath = "/v2/app_management/operations"
)

// Releases reads version.json the way the update button does: service's
// CasaService, through its 20-minute cache or past it.
type Releases interface {
	GetCasaosVersion() model.Version
	FetchCasaosVersion() model.Version
}

// ErrBusy is what Start returns, wrapped, when something else is changing the box, or the
// release's installer could not be downloaded, and the update was not started: that is not a
// failed attempt, and the next check tries again.
var ErrBusy = errors.New("the box is being changed by something else")

// ErrRefused is what Start returns, wrapped, when the release's installer failed its signature or
// release check: a failed attempt, told to the owner as such (result "refused").
var ErrRefused = errors.New("the release's installer was refused")

// AutoUpdate is the automatic updates of one box.
type AutoUpdate struct {
	// Root is where autoupdate.json is kept: "/" on a box, a temporary
	// directory in tests.
	Root string
	Now  func() time.Time
	// Current is the installed release, read as the update button reads it.
	Current func() string
	// Releases and Start are the update button's: main sets them to
	// service.MyService.Casa() and System().UpdateSystemVersion, the detached
	// casaos-update unit, its installer and its log.
	Releases Releases
	Start    func(version string) error
	// Settled, when set, returns the newest release published before the given
	// time: what to install while the latest is under 24 hours old. main sets it
	// to service.SettledCasaosVersion, and Start to the update of that release.
	Settled func(before time.Time) model.Version
	// Command runs a program and returns its standard output: systemctl.
	Command func(name string, args ...string) ([]byte, error)
	// AppsBusy reports whether AppManagement lists an operation in progress,
	// or did not answer.
	AppsBusy func(ctx context.Context) bool
	// Busy, when set, reports whether something else is changing the box: a
	// package update, an update of Docker, a package manager holding dpkg's lock.
	// Nothing starts while it does.
	Busy func() bool
	// NetworkCheck, when set, says why the addresses the update of release downloads from are not
	// fit, nil when they are (CasaOS#317). A night it holds back is not an attempt: logged and
	// counted, the next night tries again, and the third night in a row is told (result "network").
	NetworkCheck func(ctx context.Context, release string) error
	// Notify, when set, hears how an attempt ended: succeeded, failed, or
	// paused on its second failure. main sets it to the push alerts' hook.
	Notify func(result, version string)
	// Modules, when set, are updated by the night after ReCasaOS, and
	// NotifyModules hears one sentence for each round that attempted one.
	Modules       Modules
	NotifyModules func(sentence string)
	// NotifyWithdrawn, when set, hears of an installed module at a version its catalogue withdrew, and
	// answers whether a channel was told: a withdrawal told is not told again, one not told is next hour.
	NotifyWithdrawn func(name, tag, reason string) bool

	mu sync.Mutex // serialises the read-modify-writes of autoupdate.json
}

// Default is the box's own: the API answers from it and main runs its checks.
var Default = New("/")

// New keeps autoupdate.json under root. Releases and Start are left to the caller.
func New(root string) *AutoUpdate {
	return &AutoUpdate{
		Root:    root,
		Now:     time.Now,
		Current: version.CurrentVersion,
		Command: func(name string, args ...string) ([]byte, error) {
			return exec.Command(name, args...).Output()
		},
		AppsBusy: func(ctx context.Context) bool {
			return appsBusy(ctx, config.CommonInfo.RuntimePath)
		},
	}
}

func (a *AutoUpdate) path() string {
	return filepath.Join(a.Root, StateFile)
}

// Run settles the last attempt at once, since an update restarts the core, then
// checks after a random delay of up to ten minutes, which spreads the boxes a
// power cut restarted together, and every hour until ctx is done.
func (a *AutoUpdate) Run(ctx context.Context) {
	a.settle()
	delay := time.NewTimer(fromEnv(startDelayEnv, rand.N(10*time.Minute)))
	defer delay.Stop()
	select {
	case <-delay.C:
	case <-ctx.Done():
		return
	}
	ticker := time.NewTicker(max(fromEnv(intervalEnv, time.Hour), time.Millisecond))
	defer ticker.Stop()
	for {
		a.Check(ctx)
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

// fromEnv is the Go duration the install check sets in env, or fallback.
func fromEnv(env string, fallback time.Duration) time.Duration {
	if d, err := time.ParseDuration(os.Getenv(env)); err == nil && d >= 0 {
		return d
	}
	return fallback
}

// Check is one hourly pass: it settles the last attempt, then starts the
// latest release when every condition of decide holds. Nothing is read or
// asked when off or outside the window, and systemd and AppManagement only
// once everything else holds. A release held is not logged: the next check
// tries again while the window lasts. The modules come after, in a round that
// started no release. Before all of it, on or off, the installed modules at a
// version their catalogue withdrew are told (checkWithdrawn): that list is read
// every hour, off or not.
func (a *AutoUpdate) Check(ctx context.Context) {
	a.checkWithdrawn(ctx)
	if !a.checkRelease(ctx) {
		a.checkModules(ctx)
	}
}

// checkRelease is the release's part of Check; true when it started one.
func (a *AutoUpdate) checkRelease(ctx context.Context) bool {
	a.settle()
	now := a.Now()
	s := a.load()
	if !s.Enabled || s.window().earliest(now, s.attempted()).After(now) {
		return false
	}
	f := facts{now: now, state: s, current: a.Current(), latest: a.Releases.FetchCasaosVersion()}
	f.settled = a.settled(f)
	if !decide(f).start {
		return false
	}
	f.unitActive, f.appsBusy = a.unitActive(), a.AppsBusy(ctx) || (a.Busy != nil && a.Busy())
	v := decide(f)
	if v.start && a.NetworkCheck != nil {
		if !a.networkFit(ctx, v.next.Version, now) {
			return false
		}
		// the probes take up to half a minute: the switch, the window and the box are read again
		f.now, f.state = a.Now(), a.load()
		f.unitActive, f.appsBusy = a.unitActive(), a.AppsBusy(ctx) || (a.Busy != nil && a.Busy())
		v = decide(f)
	}
	if v.start {
		a.start(v.next.Version, f.now)
	}
	return v.start
}

// networkSkipsTold is the night in a row held back by the network that is told.
const networkSkipsTold = 3

// networkFit runs NetworkCheck before an update of release. A night it holds back is kept in
// NetworkSkips, which also keeps the rest of that night from trying again; a night it lets through,
// or a night skipped, starts the count anew.
func (a *AutoUpdate) networkFit(ctx context.Context, release string, now time.Time) bool {
	if a.NetworkCheck == nil {
		return true
	}
	err := a.NetworkCheck(ctx, release)
	if saveErr := a.modify(func(s *State) bool {
		if err == nil {
			changed := s.NetworkSkips != nil
			s.NetworkSkips = nil
			return changed
		}
		// in a row: a night between that did not get here (the box off, something else held it) starts the count anew
		if s.NetworkSkips == nil || !s.window().previousNight(now, s.NetworkSkips.Last) {
			s.NetworkSkips = &NetworkSkips{}
		}
		s.NetworkSkips.Count++
		s.NetworkSkips.Last = now.UTC().Truncate(time.Second)
		logger.Info("automatic update: the network is not fit, not starting tonight", zap.String("version", release), zap.Int("nights", s.NetworkSkips.Count), zap.Error(err))
		if s.NetworkSkips.Count == networkSkipsTold {
			a.notify(resultNetwork, release)
		}
		return true
	}); saveErr != nil {
		logger.Info("automatic update: cannot save autoupdate.json", zap.Error(saveErr))
	}
	return err == nil
}

// settled asks for the newest release old enough, only when the latest is too
// young to install and a newer one than the installed could still be aimed at.
func (a *AutoUpdate) settled(f facts) model.Version {
	if a.Settled == nil || !tooYoung(f.latest, f.now) {
		return model.Version{}
	}
	return a.Settled(f.now.Add(-minAge))
}

// start records the attempt, then starts the button's update. The attempt is
// saved first: a core stopped in between still finds it and settles it. A start
// that fails is failed at once.
func (a *AutoUpdate) start(release string, now time.Time) {
	last := Last{Version: release, StartedAt: now.UTC().Truncate(time.Second), Result: resultRunning}
	var before *Last
	if err := a.modify(func(s *State) bool { before = s.Last; s.Last = &last; return true }); err != nil {
		logger.Info("automatic update: cannot save autoupdate.json, not starting", zap.String("version", release), zap.Error(err))
		return
	}
	logger.Info("automatic update: starting", zap.String("version", release))
	if err := a.Start(release); err != nil {
		if errors.Is(err, ErrBusy) {
			// nothing was started: the attempt is taken back, not counted
			logger.Info("automatic update: the box is busy, not starting", zap.String("version", release), zap.Error(err))
			if err := a.modify(func(s *State) bool {
				if s.Last == nil || s.Last.Result != resultRunning || s.Last.Version != release {
					return false
				}
				s.Last = before
				return true
			}); err != nil {
				logger.Info("automatic update: cannot save autoupdate.json", zap.Error(err))
			}
			return
		}
		logger.Info("automatic update: cannot start", zap.String("version", release), zap.Error(err))
		result := resultFailed
		if errors.Is(err, ErrRefused) {
			result = resultRefused
		}
		if err := a.modify(func(s *State) bool {
			if s.Last == nil || s.Last.Result != resultRunning {
				return false
			}
			a.fail(s, result)
			return true
		}); err != nil {
			logger.Info("automatic update: cannot save autoupdate.json", zap.Error(err))
		}
	}
}

// settle concludes the last attempt while it runs: succeeded once fork-release
// is its release, failed once casaos-update no longer runs without it.
func (a *AutoUpdate) settle() {
	if err := a.modify(func(s *State) bool {
		if s.Last == nil || s.Last.Result != resultRunning {
			return false
		}
		// The unit first: while the installer runs, fork-release may still be
		// put back by a run that fails after its copy. Once it is over, the
		// release it attempted, or a newer one it found at download time, counts
		// as installed.
		if a.unitActive() {
			return false // still running
		}
		installed, attempted := strings.TrimPrefix(a.Current(), "v"), strings.TrimPrefix(s.Last.Version, "v")
		if installed == attempted || version.IsVersionNewer(installed, attempted) {
			s.Last.Result, s.Failures = resultSucceeded, nil
			logger.Info("automatic update: succeeded", zap.String("version", s.Last.Version), zap.String("installed", installed))
			a.notify(resultSucceeded, s.Last.Version)
		} else {
			a.fail(s, resultFailed)
		}
		return true
	}); err != nil {
		logger.Info("automatic update: cannot save autoupdate.json", zap.Error(err))
	}
}

// fail marks the last attempt failed and counts it against its release, whose
// second failure pauses it; a failure of another release starts a new count. told is what the
// owner hears of a first failure: failed, or refused for an installer that failed its check.
func (a *AutoUpdate) fail(s *State, told string) {
	s.Last.Result = resultFailed
	if s.Failures == nil || s.Failures.Version != s.Last.Version {
		s.Failures = &Failures{Version: s.Last.Version}
	}
	s.Failures.Count++
	logger.Info("automatic update: failed", zap.String("version", s.Last.Version), zap.Int("failures", s.Failures.Count))
	if s.Failures.Count >= 2 {
		logger.Info("automatic update: paused until resumed or a newer release", zap.String("version", s.Last.Version))
		a.notify(statePaused, s.Last.Version)
	} else {
		a.notify(told, s.Last.Version)
	}
}

// notify tells Notify, when set, how an attempt ended.
func (a *AutoUpdate) notify(result, version string) {
	if a.Notify != nil {
		a.Notify(result, version)
	}
}

// unitActive reports whether casaos-update runs. systemctl is-active prints the
// state and exits non-zero unless active, so the output is the answer; no
// answer counts as active: when in doubt, nothing starts.
func (a *AutoUpdate) unitActive() bool {
	output, _ := a.Command("systemctl", "is-active", common.UPDATE_UNIT)
	switch strings.TrimSpace(string(output)) {
	case "inactive", "failed", "unknown":
		return false
	}
	return true
}

// Operation is an app operation in progress, as AppManagement lists it. Both fields are
// AppManagement's text: for the caller to validate before it shows or logs them.
type Operation struct {
	App  string `json:"app"`
	Kind string `json:"kind"`
}

// AppOperations asks AppManagement which app operations are in progress, the way the core
// reaches the other services: at the address it leaves in the runtime path, with this boot's
// secret. The list is empty (not nil) when nothing runs. An error is no answer: it could not
// be asked, or what it said is not the list, and a caller that must not act on a guess treats
// it as an operation in progress.
func AppOperations(ctx context.Context, runtimePath string) ([]Operation, error) {
	address, err := os.ReadFile(filepath.Join(runtimePath, external.AppManageURLFilename))
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(strings.TrimSpace(string(address)), "/")+operationsPath, nil)
	if err != nil {
		return nil, err
	}
	_ = external.InternalRequestEditor(runtimePath)(ctx, request) // never fails
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("AppManagement answered %d", response.StatusCode)
	}
	var body struct {
		Operations *[]Operation `json:"operations"`
	}
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
		return nil, err
	}
	if body.Operations == nil {
		return nil, errors.New("AppManagement's answer has no list of operations")
	}
	return *body.Operations, nil
}

// FolderSync is the name a folder sync in progress is listed under: AppManagement names it
// after its task, free text that is no app name and would be shown as an invalid one.
const FolderSync = "folder-sync"

// OperationNames is what each operation is named after for the owner: its app, or FolderSync.
func OperationNames(operations []Operation) []string {
	names := make([]string, 0, len(operations))
	for _, operation := range operations {
		if operation.Kind == "sync" {
			names = append(names, FolderSync)
			continue
		}
		names = append(names, operation.App)
	}
	return names
}

// appsBusy is AppOperations for a caller that only needs to know whether to wait. No answer,
// or any operation listed, is busy.
func appsBusy(ctx context.Context, runtimePath string) bool {
	operations, err := AppOperations(ctx, runtimePath)
	return err != nil || len(operations) > 0
}
