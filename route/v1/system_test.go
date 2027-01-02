package v1

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS/common"
	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/service"
	model2 "github.com/ReCasaOS/CasaOS/service/model"
	"github.com/labstack/echo/v4"
	"github.com/patrickmn/go-cache"
)

// newerRelease is version.json advertising a release far ahead of anything installed.
type newerRelease struct{ fetched *int }

func (newerRelease) GetCasaosVersion() model.Version { return model.Version{Version: "v999.0.0"} }
func (r newerRelease) FetchCasaosVersion() model.Version {
	if r.fetched != nil {
		*r.fetched++
	}
	return model.Version{Version: "v999.0.0"}
}

type countingNotify struct {
	service.NotifyServer
	added int
}

func (c *countingNotify) AddLog(model2.AppNotify) { c.added++ }

type versionCheckRepository struct {
	service.Repository
	notify  *countingNotify
	fetched *int
}

func (r versionCheckRepository) Casa() service.CasaService    { return newerRelease{fetched: r.fetched} }
func (r versionCheckRepository) Notify() service.NotifyServer { return r.notify }

// releaseList puts the distribution's release list in a fresh cache: the notes of an update read it, not the network.
func releaseList(t *testing.T, list string) {
	t.Helper()
	previous := service.Cache
	service.Cache = cache.New(time.Minute, time.Minute)
	service.Cache.Set("casa_releases:"+common.FORK_RELEASES_API, list, time.Minute)
	t.Cleanup(func() { service.Cache = previous })
}

// The check is open to anyone on the network, so it must not write: one row per call filled the disk.
func TestTheVersionCheckAnswersAndWritesNothing(t *testing.T) {
	notify := &countingNotify{}
	previous := service.MyService
	service.MyService = versionCheckRepository{notify: notify}
	t.Cleanup(func() { service.MyService = previous })
	releaseList(t, "[]")

	for i := 0; i < 3; i++ {
		recorder := httptest.NewRecorder()
		ctx := echo.New().NewContext(httptest.NewRequest(http.MethodGet, "/v1/sys/version/check", nil), recorder)
		if err := GetSystemCheckVersion(ctx); err != nil {
			t.Fatal(err)
		}
		var answer struct {
			Data struct {
				NeedUpdate bool `json:"need_update"`
			} `json:"data"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &answer); err != nil || recorder.Code != http.StatusOK || !answer.Data.NeedUpdate {
			t.Fatalf("status = %d, body = %s, err = %v", recorder.Code, recorder.Body, err)
		}
	}
	if notify.added != 0 {
		t.Errorf("the check added %d notifications", notify.added)
	}
}

// "Check for updates" looks past the cache, but the route is open: once per half minute, not per call.
func TestTheVersionCheckRefreshesOnRequestAndNotOnEveryCall(t *testing.T) {
	fetched := 0
	previous := service.MyService
	service.MyService = versionCheckRepository{notify: &countingNotify{}, fetched: &fetched}
	lastVersionRefresh.Store(0)
	t.Cleanup(func() { service.MyService = previous; lastVersionRefresh.Store(0) })
	releaseList(t, "[]")

	check := func(target string) {
		t.Helper()
		ctx := echo.New().NewContext(httptest.NewRequest(http.MethodGet, target, nil), httptest.NewRecorder())
		if err := GetSystemCheckVersion(ctx); err != nil {
			t.Fatal(err)
		}
	}
	check("/v1/sys/version")
	if fetched != 0 {
		t.Fatalf("a plain check went past the cache %d times", fetched)
	}
	check("/v1/sys/version?refresh=1")
	check("/v1/sys/version?refresh=1")
	check("/v1/sys/version?refresh=1")
	if fetched != 1 {
		t.Fatalf("three refreshes in a row looked %d times, want 1", fetched)
	}
}

// A box that skipped releases reads the notes of each one, not the last one's only.
func TestTheVersionCheckGivesTheNotesOfEverySkippedRelease(t *testing.T) {
	previous := service.MyService
	service.MyService = versionCheckRepository{notify: &countingNotify{}}
	t.Cleanup(func() { service.MyService = previous })
	releaseList(t, `[{"tag_name":"v999.0.0","body":"## [999.0.0] - offered"},{"tag_name":"v998.0.0","published_at":"2026-12-28T10:00:00Z","body":"## [998.0.0] - skipped"}]`)

	recorder := httptest.NewRecorder()
	ctx := echo.New().NewContext(httptest.NewRequest(http.MethodGet, "/v1/sys/version", nil), recorder)
	if err := GetSystemCheckVersion(ctx); err != nil {
		t.Fatal(err)
	}
	var answer struct {
		Data struct {
			Version  model.Version   `json:"version"`
			Releases []model.Release `json:"releases"`
		} `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	if notes := answer.Data.Version.ChangeLog; !strings.Contains(notes, "999.0.0] - offered") || !strings.Contains(notes, "998.0.0] - skipped") {
		t.Fatalf("change_log = %q", notes)
	}
	if got := answer.Data.Releases; len(got) != 2 || got[1] != (model.Release{Version: "v998.0.0", PublishedAt: "2026-12-28T10:00:00Z"}) {
		t.Fatalf("releases = %+v", got)
	}
}
