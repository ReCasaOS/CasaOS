package v1

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS/pkg/nvidiatoolkit"
	"github.com/ReCasaOS/CasaOS/service"
	"github.com/labstack/echo/v4"
)

type fakeNvidiaToolkitService struct {
	service.SystemService
	started int
	status  service.NvidiaToolkitStatus
	refusal *service.NvidiaToolkitRefusal
	err     error
}

func (f *fakeNvidiaToolkitService) StartNvidiaToolkit(context.Context) (service.NvidiaToolkitStatus, *service.NvidiaToolkitRefusal, error) {
	f.started++
	return f.status, f.refusal, f.err
}

func (f *fakeNvidiaToolkitService) NvidiaToolkitStatus(context.Context) service.NvidiaToolkitStatus {
	return f.status
}

func postNvidiaToolkit(t *testing.T, fake *fakeNvidiaToolkitService, body string) *httptest.ResponseRecorder {
	t.Helper()
	original := service.MyService
	t.Cleanup(func() { service.MyService = original })
	service.MyService = fakeSystemPackageRepository{system: fake}
	request := httptest.NewRequest(http.MethodPost, "/v1/sys/nvidia-toolkit/install", strings.NewReader(body))
	recorder := httptest.NewRecorder()
	if err := StartNvidiaToolkit(echo.New().NewContext(request, recorder)); err != nil {
		t.Fatalf("StartNvidiaToolkit() error = %v", err)
	}
	return recorder
}

func TestStartNvidiaToolkitAnswersWithTheStatus(t *testing.T) {
	fake := &fakeNvidiaToolkitService{status: service.NvidiaToolkitStatus{Run: nvidiatoolkit.Run{State: "running", Phase: "preparing"}}}
	recorder := postNvidiaToolkit(t, fake, "")
	want := `{"success":200,"message":"ok","data":{"state":"running","phase":"preparing","outcome":"","error_code":"","log":""}}`
	if got := strings.TrimSpace(recorder.Body.String()); recorder.Code != http.StatusOK || got != want || fake.started != 1 {
		t.Errorf("status = %d, started %d\nbody = %s\nwant   %s", recorder.Code, fake.started, got, want)
	}
}

func TestStartNvidiaToolkitTakesNoBody(t *testing.T) {
	for name, body := range map[string]string{"an object": `{}`, "a space": " ", "a new line": "\n", "JSON": `{"force":true}`} {
		fake := &fakeNvidiaToolkitService{}
		recorder := postNvidiaToolkit(t, fake, body)
		if recorder.Code != http.StatusBadRequest || fake.started != 0 {
			t.Errorf("%s: status = %d, started %d", name, recorder.Code, fake.started)
		}
	}
}

func TestStartNvidiaToolkitRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		refusal service.NvidiaToolkitRefusal
		status  service.NvidiaToolkitStatus
		code    int
		want    string
	}{
		"apps": {service.NvidiaToolkitRefusal{Code: "apps", Detail: []string{"immich", "jellyfin"}}, service.NvidiaToolkitStatus{Run: nvidiatoolkit.Run{State: "idle", ErrorCode: "apps"}}, http.StatusConflict,
			`{"state":"idle","phase":"","outcome":"","error_code":"apps","log":"","refusal_detail":["immich","jellyfin"]}`},
		"no detail": {service.NvidiaToolkitRefusal{Code: "no_driver"}, service.NvidiaToolkitStatus{Run: nvidiatoolkit.Run{State: "idle", ErrorCode: "no_driver"}}, http.StatusConflict,
			`{"state":"idle","phase":"","outcome":"","error_code":"no_driver","log":"","refusal_detail":[]}`},
		"running": {service.NvidiaToolkitRefusal{Code: "running"}, service.NvidiaToolkitStatus{Run: nvidiatoolkit.Run{State: "running", Phase: "installing", ErrorCode: "running", Log: "Unpacking\n"}}, http.StatusConflict,
			`{"state":"running","phase":"installing","outcome":"","error_code":"running","log":"Unpacking\n","refusal_detail":[]}`},
		"unsupported": {service.NvidiaToolkitRefusal{Code: "unsupported"}, service.NvidiaToolkitStatus{Run: nvidiatoolkit.Run{State: "idle", ErrorCode: "unsupported"}}, http.StatusNotImplemented,
			`{"state":"idle","phase":"","outcome":"","error_code":"unsupported","log":"","refusal_detail":[]}`},
	} {
		refusal := c.refusal
		recorder := postNvidiaToolkit(t, &fakeNvidiaToolkitService{refusal: &refusal, status: c.status}, "")
		result, _ := decodeResult(t, recorder)
		if recorder.Code != c.code || result.Success != c.code || !strings.Contains(recorder.Body.String(), `"data":`+c.want+`}`) {
			t.Errorf("%s: status = %d\nbody = %s\nwant data %s", name, recorder.Code, recorder.Body, c.want)
		}
	}
}

func TestStartNvidiaToolkitFailuresOnTheBoxAreServerErrors(t *testing.T) {
	fake := &fakeNvidiaToolkitService{
		status: service.NvidiaToolkitStatus{Run: nvidiatoolkit.Run{State: "failed", ErrorCode: "start", Log: "Access denied\n"}},
		err:    errors.New("start the NVIDIA toolkit job: Access denied"),
	}
	recorder := postNvidiaToolkit(t, fake, "")
	result, data := decodeResult(t, recorder)
	if recorder.Code != http.StatusInternalServerError || !strings.Contains(result.Message, "Access denied") || data["state"] != "failed" || data["error_code"] != "start" {
		t.Errorf("status = %d, body = %s", recorder.Code, recorder.Body)
	}
}

func TestGetNvidiaToolkitStatusAnswersWithTheStatus(t *testing.T) {
	fake := &fakeNvidiaToolkitService{status: service.NvidiaToolkitStatus{Run: nvidiatoolkit.Run{State: "succeeded", Outcome: "success", Log: "Setting up\n"}}}
	original := service.MyService
	t.Cleanup(func() { service.MyService = original })
	service.MyService = fakeSystemPackageRepository{system: fake}
	recorder := httptest.NewRecorder()
	if err := GetNvidiaToolkitStatus(echo.New().NewContext(httptest.NewRequest(http.MethodGet, "/v1/sys/nvidia-toolkit/status", nil), recorder)); err != nil {
		t.Fatal(err)
	}
	want := `{"success":200,"message":"ok","data":{"state":"succeeded","phase":"","outcome":"success","error_code":"","log":"Setting up\n"}}`
	if got := strings.TrimSpace(recorder.Body.String()); recorder.Code != http.StatusOK || got != want {
		t.Errorf("status = %d\nbody = %s\nwant   %s", recorder.Code, got, want)
	}
}
