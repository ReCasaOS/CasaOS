package route

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/ReCasaOS/CasaOS-Common/external"
	"github.com/ReCasaOS/CasaOS-Common/utils/jwt"
	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/config"
	"github.com/ReCasaOS/CasaOS/pkg/nvidiatoolkit"
	"github.com/ReCasaOS/CasaOS/service"
)

type fakeNvidiaSystem struct {
	service.SystemService
	started int
}

func (f *fakeNvidiaSystem) StartNvidiaToolkit(context.Context) (service.NvidiaToolkitStatus, *service.NvidiaToolkitRefusal, error) {
	f.started++
	return service.NvidiaToolkitStatus{Run: nvidiatoolkit.Run{State: "running", Phase: "preparing"}}, nil, nil
}

func (f *fakeNvidiaSystem) NvidiaToolkitStatus(context.Context) service.NvidiaToolkitStatus {
	return service.NvidiaToolkitStatus{Run: nvidiatoolkit.Run{State: "idle"}}
}

func (f *fakeNvidiaSystem) StartPodman(context.Context) (service.PodmanStatus, string, error) {
	f.started++
	return service.PodmanStatus{State: "running"}, "", nil
}

func (f *fakeNvidiaSystem) PodmanStatus(context.Context) service.PodmanStatus {
	return service.PodmanStatus{State: "idle"}
}

// The install starts only for the access token in the header, as the update of Docker; the status asks
// what the rest of the group asks.
func TestTheNvidiaToolkitRoutesAreSysRoutesAndTheInstallTakesTheHeaderToken(t *testing.T) {
	runtimePath := t.TempDir()
	private, public := signingKeys(t)
	jwks, err := jwt.GenerateJwksJSON(public)
	if err != nil {
		t.Fatal(err)
	}
	userService := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(jwks) }))
	t.Cleanup(userService.Close)
	if err := os.WriteFile(filepath.Join(runtimePath, external.UserServiceAddressFilename), []byte(userService.URL), 0o600); err != nil {
		t.Fatal(err)
	}
	previousConfig, previousService := config.CommonInfo, service.MyService
	config.CommonInfo = &model.CommonModel{RuntimePath: runtimePath}
	system := &fakeNvidiaSystem{}
	service.MyService = fakeUpdateRepository{system: system}
	t.Cleanup(func() { config.CommonInfo, service.MyService = previousConfig, previousService })
	access, err := jwt.GetAccessToken("owner", private, 1)
	if err != nil {
		t.Fatal(err)
	}
	refresh, err := jwt.GetRefreshToken("owner", private, 1)
	if err != nil {
		t.Fatal(err)
	}
	e := InitV1Router()
	call := func(method, target, authorization string) int {
		request := httptest.NewRequest(method, target, nil)
		if authorization != "" {
			request.Header.Set("Authorization", authorization)
		}
		recorder := httptest.NewRecorder()
		e.ServeHTTP(recorder, request)
		return recorder.Code
	}
	const install, status = "/v1/sys/nvidia-toolkit/install", "/v1/sys/nvidia-toolkit/status"
	for _, c := range []struct {
		name, method, target, auth string
		want, started              int
	}{
		{"install, the access token in the header", http.MethodPost, install, access, http.StatusOK, 1},
		{"install, the refresh token", http.MethodPost, install, refresh, http.StatusUnauthorized, 0},
		{"install, the access token in the query", http.MethodPost, install + "?token=" + access, "", http.StatusUnauthorized, 0},
		{"install, nothing", http.MethodPost, install, "", http.StatusUnauthorized, 0},
		{"status, the access token", http.MethodGet, status, access, http.StatusOK, 0},
		{"status, nothing", http.MethodGet, status, "", http.StatusUnauthorized, 0},
		{"Podman, the access token in the header", http.MethodPost, "/v1/sys/podman/add", access, http.StatusOK, 1},
		{"Podman, the refresh token", http.MethodPost, "/v1/sys/podman/add", refresh, http.StatusUnauthorized, 0},
		{"Podman, the access token in the query", http.MethodPost, "/v1/sys/podman/add?token=" + access, "", http.StatusUnauthorized, 0},
		{"Podman's status, the access token", http.MethodGet, "/v1/sys/podman/status", access, http.StatusOK, 0},
		{"Podman's status, nothing", http.MethodGet, "/v1/sys/podman/status", "", http.StatusUnauthorized, 0},
	} {
		system.started = 0
		if got := call(c.method, c.target, c.auth); got != c.want || system.started != c.started {
			t.Errorf("%s: status = %d, started %d; want %d and %d", c.name, got, system.started, c.want, c.started)
		}
	}
}
