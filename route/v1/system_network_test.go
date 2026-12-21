package v1

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS/pkg/ipv4conf"
	"github.com/labstack/echo/v4"
)

// A flood of wrong codes gets 429 past the limit, but the right code still keeps the new address.
func TestTrialRefusalsAreLimitedNotTheRightCode(t *testing.T) {
	trialLimit.Lock()
	saved := trialLimit.window
	trialLimit.window, trialLimit.count = time.Time{}, 0
	trialLimit.Unlock()
	t.Cleanup(func() {
		trialLimit.Lock()
		trialLimit.window, trialLimit.count = saved, 0
		trialLimit.Unlock()
	})
	e := echo.New()
	call := func(do func(trialRequest) (*ipv4conf.Status, error)) int {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"id":"t-1","code":"c"}`))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		if err := trialAnswer(e.NewContext(req, rec), do); err != nil {
			t.Fatal(err)
		}
		return rec.Code
	}
	wrong := func(trialRequest) (*ipv4conf.Status, error) {
		return nil, &ipv4conf.Refusal{Status: http.StatusNotFound, Code: "no_trial"}
	}
	right := func(r trialRequest) (*ipv4conf.Status, error) {
		if r.ID != "t-1" || r.Code != "c" {
			t.Errorf("the request reached do as %+v", r)
		}
		return &ipv4conf.Status{State: "kept"}, nil
	}

	codes := map[int]int{}
	for i := 0; i < 30; i++ {
		codes[call(wrong)]++
	}
	if codes[http.StatusTooManyRequests] == 0 || codes[http.StatusNotFound] == 0 {
		t.Fatalf("thirty wrong codes in a row: %v", codes)
	}
	if got := call(right); got != http.StatusOK {
		t.Fatalf("the right code during the flood: %d", got)
	}
	reverted := func(trialRequest) (*ipv4conf.Status, error) {
		return nil, &ipv4conf.Refusal{Status: http.StatusConflict, Code: "reverted"}
	}
	if got := call(reverted); got != http.StatusConflict {
		t.Fatalf("the right code of a trial that went back, during the flood: %d", got)
	}
}
