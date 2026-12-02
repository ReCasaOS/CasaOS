package service

import (
	"context"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS/pkg/osmodule"
	"github.com/ReCasaOS/CasaOS/pkg/osreadiness"
)

const virtUnit = "casaos-virt-management.service"

// moduleStubs is a box with the virt module on it: what the module answers to each call, and the calls that were made.
type moduleStubs struct {
	states    []string // what status says, one a call; the last one is said again
	prepare   int      // the status of prepare
	resume    int      // the status of resume
	resumeErr error
	calls     []string
}

func (b *upgradeBox) withModule() *moduleStubs {
	b.t.Helper()
	ms := &moduleStubs{states: []string{"ready"}, prepare: http.StatusAccepted, resume: http.StatusOK}
	list, call, poll, grace := osUpgradeInstalledModules, osUpgradeModuleCall, osUpgradeModulePoll, osUpgradeModuleGrace
	b.t.Cleanup(func() {
		osUpgradeInstalledModules, osUpgradeModuleCall, osUpgradeModulePoll, osUpgradeModuleGrace = list, call, poll, grace
	})
	osUpgradeModulePoll = time.Millisecond
	osUpgradeInstalledModules = func(context.Context, osreadiness.Probe) ([]osmodule.Manifest, error) {
		return []osmodule.Manifest{{Name: "virt", Unit: virtUnit, GatewayRoute: "/v2/virt_management", OSUpgrade: &osmodule.OSUpgrade{
			StopUnits: []string{virtUnit}, StopTimeoutSeconds: 1,
			Maintenance: osmodule.Maintenance{Prepare: "/v2/virt_management/maintenance/prepare", Status: "/v2/virt_management/maintenance/status", Resume: "/v2/virt_management/maintenance/resume"},
		}}}, nil
	}
	osUpgradeModuleCall = func(_ context.Context, route, method, path string) (int, []byte, error) {
		b.mu.Lock()
		defer b.mu.Unlock()
		verb := path[strings.LastIndex(path, "/")+1:]
		ms.calls = append(ms.calls, method+" "+verb)
		switch verb {
		case "prepare":
			return ms.prepare, nil, nil
		case "status":
			state := ms.states[0]
			if len(ms.states) > 1 {
				ms.states = ms.states[1:]
			}
			return http.StatusOK, []byte(`{"state":"` + state + `"}`), nil
		}
		return ms.resume, nil, ms.resumeErr
	}
	b.setActive(virtUnit, "active")
	return ms
}

func (b *upgradeBox) pausedRecord() bool {
	_, err := os.Stat(osUpgradeModulesPath())
	return err == nil
}

func TestAStartPausesTheModulesAndTheLookResumesThemWhenNoRunHoldsTheMachine(t *testing.T) {
	box := newUpgradeBox(t)
	_, plan := box.aMachineThatCanStart()
	ms := box.withModule()
	ms.states = []string{"preparing", "preparing", "ready"}

	if _, err := box.StartSystemOSUpgrade(box.aGoodRequest(plan)); err != nil {
		t.Fatal(err)
	}
	if want := []string{"POST prepare", "GET status", "GET status", "GET status"}; !slices.Equal(ms.calls, want) {
		t.Fatalf("the module was called %v, want %v", ms.calls, want)
	}
	stops := box.commandsWith("systemctl stop " + virtUnit)
	if len(stops) != 1 || !box.pausedRecord() {
		t.Fatalf("the unit was stopped %d times, and the record is there: %v", len(stops), box.pausedRecord())
	}
	// the unit of the module was stopped before the unit of the upgrade was started
	if all := strings.Join(box.commandsWith(""), "\n"); strings.Index(all, "systemctl stop "+virtUnit) > strings.Index(all, "systemd-run ") {
		t.Errorf("the module was stopped after the upgrade began:\n%s", all)
	}

	// while the run holds the machine, nothing is resumed
	box.setUnit("active")
	box.osUpgradeSettleOnce(context.Background())
	if len(ms.calls) != 4 || !box.pausedRecord() {
		t.Fatalf("a look resumed the modules under a run that holds the machine: %v", ms.calls)
	}

	// the run is gone (closed, forgotten): the next look starts the unit and tells the module, once
	box.setUnit("inactive")
	if err := errors.Join(clearOSUpgradeCurrent(), clearOSUpgradeBusy()); err != nil {
		t.Fatal(err)
	}
	box.osUpgradeSettleOnce(context.Background())
	box.osUpgradeSettleOnce(context.Background())
	if got := ms.calls[4:]; !slices.Equal(got, []string{"POST resume"}) {
		t.Errorf("the resume made the calls %v", got)
	}
	if starts := box.commandsWith("systemctl start " + virtUnit); len(starts) != 1 || box.pausedRecord() {
		t.Errorf("the unit was started %d times, and the record is still there: %v", len(starts), box.pausedRecord())
	}
}

func TestAModuleThatCannotBePausedRefusesTheStartAndIsResumed(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		set          func(*upgradeBox, *moduleStubs)
		calls        int
	}{
		{"the unit of the module does not run", "not_running", func(b *upgradeBox, _ *moduleStubs) { b.setActive(virtUnit, "inactive") }, 0},
		{"prepare is refused", "prepare_failed", func(_ *upgradeBox, ms *moduleStubs) { ms.prepare = http.StatusInternalServerError }, 1},
		{"the module says that it failed", "failed", func(_ *upgradeBox, ms *moduleStubs) { ms.states = []string{"preparing", "failed"} }, 3},
		{"the module is not ready in its time", "timeout", func(_ *upgradeBox, ms *moduleStubs) {
			ms.states = []string{"preparing"}
			osUpgradeModuleGrace = -990 * time.Millisecond
		}, -1},
		{"the unit cannot be stopped", "stop_failed", func(b *upgradeBox, _ *moduleStubs) { b.stopErr = errors.New("no") }, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			box := newUpgradeBox(t)
			_, plan := box.aMachineThatCanStart()
			ms := box.withModule()
			tc.set(box, ms)
			before := box.runFolders()

			_, err := box.StartSystemOSUpgrade(box.aGoodRequest(plan))
			refusal := refusalOf(t, err)
			if refusal.Code != OSUpgradeModulesNotReady || refusal.Data["module"] != "virt" || refusal.Data["reason"] != tc.reason {
				t.Fatalf("the refusal is %+v", refusal)
			}
			if tc.calls >= 0 && len(ms.calls) != tc.calls {
				t.Errorf("the module was called %v", ms.calls)
			}
			if after := box.runFolders(); !slices.Equal(before, after) {
				t.Errorf("a run was written: %v", after)
			}
			if _, current := currentOSUpgrade(); current != osUpgradeNoRun {
				t.Error("a run is open")
			}
			// what was asked to get ready is told that the upgrade is off, by the next look
			box.stopErr = nil
			called := len(ms.calls)
			box.osUpgradeSettleOnce(context.Background())
			resumed := slices.Contains(ms.calls[called:], "POST resume")
			if want := tc.reason != "not_running"; resumed != want || box.pausedRecord() {
				t.Errorf("resumed: %v, want %v; the record is there: %v", resumed, want, box.pausedRecord())
			}
		})
	}
}

func TestAModuleThatDoesNotAnswerTheResumeIsTriedAgain(t *testing.T) {
	box := newUpgradeBox(t)
	_, plan := box.aMachineThatCanStart()
	ms := box.withModule()
	ms.prepare = http.StatusInternalServerError
	if _, err := box.StartSystemOSUpgrade(box.aGoodRequest(plan)); err == nil {
		t.Fatal("the start went through")
	}
	ms.resume = http.StatusBadGateway
	box.osUpgradeSettleOnce(context.Background())
	if !box.pausedRecord() {
		t.Fatal("the record went although the module did not answer")
	}
	ms.resume = http.StatusOK
	box.osUpgradeSettleOnce(context.Background())
	if box.pausedRecord() {
		t.Error("the record is still there")
	}
}

func TestARehearsalPausesNoModule(t *testing.T) {
	box := newUpgradeBox(t)
	_, plan := box.aMachineThatCanStart()
	ms := box.withModule()
	req := box.aGoodRequest(plan)
	req.Rehearsal, req.Acks = true, []string{"no_interruption"}
	if _, err := box.StartSystemOSUpgrade(req); err != nil {
		t.Fatal(err)
	}
	if len(ms.calls) != 0 || box.pausedRecord() {
		t.Errorf("a rehearsal paused the modules: %v", ms.calls)
	}
}
