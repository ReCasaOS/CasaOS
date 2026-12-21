package route

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
)

// The confirm page at a card's new address has no session: its two routes answer without a token
// (a trial that does not exist is "no trial"), and every other route of the trial wants one.
func TestNetworkTrialRoutesNeedNoSessionAndTheOthersDo(t *testing.T) {
	h := InitV1Router()
	call := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	for _, path := range []string{"/v1/sys/network/ipv4/trial/status", "/v1/sys/network/ipv4/trial/keep"} {
		rec := call(http.MethodPost, path, `{"id":"t-000000000000","code":"x"}`)
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"error_code":"no_trial"`) {
			t.Errorf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		if rec := call(http.MethodPost, path, `{"id":"t-1","code":"x","more":1}`); rec.Code != http.StatusBadRequest {
			t.Errorf("%s with a field it does not know: %d", path, rec.Code)
		}
	}
	for _, r := range [][2]string{
		{http.MethodGet, "/v1/sys/network/ipv4"},
		{http.MethodPost, "/v1/sys/network/ipv4/eth0/apply"},
		{http.MethodPost, "/v1/sys/network/ipv4/revert"},
		{http.MethodGet, "/v1/sys/network/ipv4/last"},
	} {
		if rec := call(r[0], r[1], `{"method":"dhcp"}`); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without a token: %d", r[0], r[1], rec.Code)
		}
	}
}
