package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/external"
	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/config"
	"github.com/ReCasaOS/CasaOS/pkg/osmodule"
	"github.com/ReCasaOS/CasaOS/pkg/osreadiness"
	"github.com/ReCasaOS/CasaOS/pkg/osrun"
)

const virtUnit = "casaos-virt-management.service"

// moduleStubs is a box with the virt module on it: what the module answers to each call, and the calls that were made.
type moduleStubs struct {
	states    []string // what status says, one a call; the last one is said again
	prepare   int      // the status of prepare
	resume    int      // the status of resume
	resumeErr error
	calls     []string
	// more are modules that appear on the box after the first look at it, and broken makes the module one that cannot be told
	more   []osmodule.Manifest
	broken bool
}

func (b *upgradeBox) withModule() *moduleStubs {
	b.t.Helper()
	ms := &moduleStubs{states: []string{"ready"}, prepare: http.StatusAccepted, resume: http.StatusOK}
	list, call, poll, grace := osUpgradeInstalledModules, osUpgradeModuleCall, osUpgradeModulePoll, osUpgradeModuleGrace
	b.t.Cleanup(func() {
		osUpgradeInstalledModules, osUpgradeModuleCall, osUpgradeModulePoll, osUpgradeModuleGrace = list, call, poll, grace
	})
	osUpgradeModulePoll = time.Millisecond
	osUpgradeInstalledModules = func(context.Context, osreadiness.Probe) ([]osmodule.Manifest, []string, error) {
		b.mu.Lock()
		defer b.mu.Unlock()
		if ms.broken {
			return nil, []string{"virt"}, nil
		}
		return append([]osmodule.Manifest{{Name: "virt", Unit: virtUnit, GatewayRoute: "/v2/virt_management", OSUpgrade: &osmodule.OSUpgrade{
			StopUnits: []string{virtUnit}, StopTimeoutSeconds: 1,
			Maintenance: osmodule.Maintenance{Prepare: "/v2/virt_management/maintenance/prepare", Status: "/v2/virt_management/maintenance/status", Resume: "/v2/virt_management/maintenance/resume"},
		}}}, ms.more...), nil, nil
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

// The pause takes minutes, and the module assistant is free for all of them: a module that was installed meanwhile, or a unit that was started again, is seen by the last look of
// the start, which holds the assistant's lock.
func TestAStartLooksAtTheModulesAgainUnderTheLockOfTheAssistant(t *testing.T) {
	for name, change := range map[string]func(*upgradeBox, *moduleStubs){
		"a module was installed meanwhile": func(_ *upgradeBox, ms *moduleStubs) {
			ms.more = []osmodule.Manifest{{Name: "zeta", Unit: "casaos-zeta.service", OSUpgrade: &osmodule.OSUpgrade{StopUnits: []string{"casaos-zeta.service"}, StopTimeoutSeconds: 1}}}
		},
		"the unit was started again": func(b *upgradeBox, _ *moduleStubs) { b.active[virtUnit] = "active" },
	} {
		t.Run(name, func(t *testing.T) {
			box := newUpgradeBox(t)
			_, plan := box.aMachineThatCanStart()
			ms := box.withModule()
			list, looks := osUpgradeInstalledModules, 0
			osUpgradeInstalledModules = func(ctx context.Context, p osreadiness.Probe) ([]osmodule.Manifest, []string, error) {
				// the second look at the modules is the one that is made under the lock, after the pause
				box.mu.Lock()
				if looks++; looks == 2 {
					change(box, ms)
				}
				box.mu.Unlock()
				return list(ctx, p)
			}
			_, err := box.StartSystemOSUpgrade(box.aGoodRequest(plan))
			if refusal := refusalOf(t, err); refusal.Code != OSUpgradeModulesNotReady || refusal.Data["reason"] != "changed" {
				t.Fatalf("the refusal is %+v", refusal)
			}
			if _, current := currentOSUpgrade(); current != osUpgradeNoRun {
				t.Error("a run is open")
			}
		})
	}
}

// A machine that restarted in the middle of a hop has its modules running again: they are paused again before the hop is gone on with, and only the ones of the record that run.
func TestTheModulesThatARestartBroughtBackArePausedAgain(t *testing.T) {
	box := newUpgradeBox(t)
	box.stubStart()
	ms := box.withModule()
	if refusal := box.osUpgradePauseAgain(); refusal != nil || len(ms.calls) != 0 {
		t.Fatalf("with no record: %+v, %v", refusal, ms.calls)
	}
	if err := os.MkdirAll(osUpgradeRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(osUpgradeModulesPath(), []byte(`{"since":"2026-10-13T10:00:00Z","modules":["virt"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if refusal := box.osUpgradePauseAgain(); refusal != nil {
		t.Fatalf("%+v", refusal)
	}
	if want := []string{"POST prepare", "GET status"}; !slices.Equal(ms.calls, want) || len(box.commandsWith("systemctl stop "+virtUnit)) != 1 {
		t.Errorf("the module was called %v, and stopped %d times", ms.calls, len(box.commandsWith("systemctl stop "+virtUnit)))
	}
	// its unit is stopped now: a second time asks nothing
	if refusal := box.osUpgradePauseAgain(); refusal != nil || len(ms.calls) != 2 {
		t.Errorf("a module that does not run was asked again: %+v, %v", refusal, ms.calls)
	}
	// a module that will not get ready keeps the hop from going on
	box.setActive(virtUnit, "active")
	ms.states = []string{"failed"}
	if refusal := box.osUpgradePauseAgain(); refusal == nil || refusal.Code != OSUpgradeModulesNotReady || refusal.Data["reason"] != "failed" {
		t.Errorf("the refusal is %+v", refusal)
	}
}

// A module of the record that cannot be told any more is not forgotten: the record stays, and the owner is told after ten looks.
func TestAModuleThatCannotBeToldIsNotForgottenAndTheOwnerIsTold(t *testing.T) {
	box := newUpgradeBox(t)
	_, plan := box.aMachineThatCanStart()
	ms := box.withModule()
	ms.prepare = http.StatusInternalServerError
	if _, err := box.StartSystemOSUpgrade(box.aGoodRequest(plan)); err == nil {
		t.Fatal("the start went through")
	}
	var told []string
	box.SetOSUpgradeNotifier(func(key, sentence string) { told = append(told, sentence) })
	ms.broken = true
	for range osUpgradeResumeTellAfter + 2 {
		box.osUpgradeSettleOnce(context.Background())
	}
	if !box.pausedRecord() || len(told) != 1 || !strings.Contains(told[0], "virt") {
		t.Fatalf("the record is there: %v; the owner was told %q", box.pausedRecord(), told)
	}
	ms.broken = false
	box.osUpgradeSettleOnce(context.Background())
	if box.pausedRecord() {
		t.Error("the record is still there")
	}
}

// A power cut in the middle of a hop, after its point of no return: the machine comes back with the modules running. The looks that follow resume nothing and keep the record,
// since the run holds the machine, and the owner's click on going on pauses the modules again before the repair is started.
func TestAHopThatAPowerCutStoppedPausesItsModulesAgainBeforeItGoesOn(t *testing.T) {
	box := newUpgradeBox(t)
	box.readyToResume()
	box.stubStart()
	ms := box.withModule()
	run := box.aHopThatStoppedHalfWay(osrun.ClassNetwork)
	box.own(run, osrun.StateStoppedAtWaypoint)
	if err := os.WriteFile(osUpgradeModulesPath(), []byte(`{"since":"2026-10-13T10:00:00Z","modules":["virt"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	box.setBoot(boxBoot2)

	for range 3 {
		box.tick()
	}
	if len(ms.calls) != 0 || !box.pausedRecord() {
		t.Fatalf("the looks after the restart called the module %v, and the record is there: %v", ms.calls, box.pausedRecord())
	}

	if _, err := box.ResumeSystemOSUpgrade(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"POST prepare", "GET status"}; !slices.Equal(ms.calls, want) {
		t.Errorf("the module was called %v, want %v", ms.calls, want)
	}
	all := strings.Join(box.commandsWith(""), "\n")
	stop, launch := strings.Index(all, "systemctl stop "+virtUnit), strings.LastIndex(all, "systemd-run ")
	if stop < 0 || launch < 0 || stop > launch {
		t.Errorf("the module was not stopped before the repair was started:\n%s", all)
	}
	if !box.pausedRecord() {
		t.Error("the record went with the repair")
	}

	// a module that will not get ready keeps the hop from going on, and no unit is started for it
	box2 := newUpgradeBox(t)
	box2.readyToResume()
	box2.stubStart()
	ms2 := box2.withModule()
	ms2.states = []string{"failed"}
	run2 := box2.aHopThatStoppedHalfWay(osrun.ClassNetwork)
	box2.own(run2, osrun.StateStoppedAtWaypoint)
	if err := os.WriteFile(osUpgradeModulesPath(), []byte(`{"since":"2026-10-13T10:00:00Z","modules":["virt"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := box2.ResumeSystemOSUpgrade()
	if refusal := refusalOf(t, err); refusal.Code != OSUpgradeModulesNotReady || len(box2.startedUnits()) != 0 {
		t.Errorf("the refusal is %+v, and %d units were started", refusal, len(box2.startedUnits()))
	}
}

// The call of a module, as it is really made: the address is the one the gateway has for the module's route, the path is the manifest's, and the request carries the secret of
// the boot.
func TestAModuleIsCalledWhereTheGatewayRoutesItWithTheSecretOfTheBoot(t *testing.T) {
	var got []string
	module := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{"state":"ready","detail":""}`))
	}))
	defer module.Close()
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != external.APIGatewayRoutes || r.Header.Get("Authorization") == "" {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]string{{"path": "/v1/sys", "target": "http://127.0.0.1:1"}, {"path": "/v2/virt_management", "target": module.URL + "/"}})
	}))
	defer gateway.Close()

	runtime := t.TempDir()
	previous := config.CommonInfo
	config.CommonInfo = &model.CommonModel{RuntimePath: runtime}
	t.Cleanup(func() { config.CommonInfo = previous })
	for name, text := range map[string]string{external.ManagementURLFilename: gateway.URL + "\n", external.InternalSecretFilename: "s3cret"} {
		if err := os.WriteFile(filepath.Join(runtime, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	status, body, err := moduleCall(context.Background(), "/v2/virt_management", http.MethodGet, "/v2/virt_management/maintenance/status")
	if err != nil || status != http.StatusOK || !strings.Contains(string(body), "ready") {
		t.Fatalf("the call gave %d, %q, %v", status, body, err)
	}
	if len(got) != 1 || !strings.HasPrefix(got[0], "GET /v2/virt_management/maintenance/status ") || !strings.Contains(got[0], "s3cret") {
		t.Errorf("the module was asked %q", got)
	}
	if _, _, err := moduleCall(context.Background(), "/v2/none", http.MethodPost, "/v2/none/maintenance/prepare"); err == nil {
		t.Error("a module that the gateway has no route to was called")
	}
}
