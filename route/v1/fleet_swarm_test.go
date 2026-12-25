package v1

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS/pkg/fleet"
	"github.com/labstack/echo/v4"
)

func swarmCall(t *testing.T, h echo.HandlerFunc, method, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "/v1/fleet/swarm", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	if err := h(echo.New().NewContext(req, rec)); err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestTheClusterRoutesAnswerTheirRefusals(t *testing.T) {
	useFleetFixture(t)
	if rec := swarmCall(t, GetFleetSwarm, http.MethodGet, ""); rec.Code != http.StatusConflict {
		t.Fatalf("no master: %d %s", rec.Code, rec.Body)
	}
	if rec := swarmCall(t, PutFleetSwarm, http.MethodPut, `{}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("no enabled: %d", rec.Code)
	}
	if rec := swarmCall(t, PutFleetSwarm, http.MethodPut, `{"enabled":true,"forget":true}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("forget with enabled true: %d", rec.Code)
	}
	if rec := swarmCall(t, PutFleetMemberSwarm, http.MethodPut, `{"accept":false}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("accept false: %d", rec.Code)
	}
	if rec := swarmCall(t, PutFleetMemberSwarm, http.MethodPut, `{"accept":true}`); rec.Code != http.StatusConflict {
		t.Fatalf("accept on a box with no master: %d %s", rec.Code, rec.Body)
	}
	if rec := swarmCall(t, GetFleetMemberSwarm, http.MethodGet, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), fleet.SwarmNotAMember) {
		t.Fatalf("member view of no member: %d %s", rec.Code, rec.Body)
	}
}

func TestARefusalCarriesItsReason(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	for err, want := range map[error]int{
		&fleet.SwarmRefusal{Reason: fleet.SwarmPodman}: http.StatusConflict,
		fleet.ErrNoBox:         http.StatusNotFound,
		fleet.ErrSwarmOff:      http.StatusConflict,
		fleet.ErrDockerAnswers: http.StatusConflict,
		fleet.ErrNoDocker:      http.StatusServiceUnavailable,
		fleet.ErrTimeout:       http.StatusGatewayTimeout,
		errors.New("else"):     http.StatusBadRequest,
	} {
		rec := httptest.NewRecorder()
		swarmFail(echo.New().NewContext(req, rec), err) //nolint:errcheck // the recorder holds the answer
		if rec.Code != want {
			t.Errorf("%v: %d, want %d", err, rec.Code, want)
		}
		if _, ok := err.(*fleet.SwarmRefusal); ok && !strings.Contains(rec.Body.String(), `"reason":"podman"`) {
			t.Errorf("no reason in %s", rec.Body)
		}
	}
}
