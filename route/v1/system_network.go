package v1

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/ipv4conf"
	"github.com/labstack/echo/v4"
)

// networkIPv4 is the manager the routes use; the tests put their own.
var networkIPv4 = ipv4conf.Default

func networkResult(ctx echo.Context, status int, data any) error {
	return ctx.JSON(status, model.Result{Success: status, Message: http.StatusText(status), Data: data})
}

func networkRefusal(ctx echo.Context, err error) error {
	var refusal *ipv4conf.Refusal
	if errors.As(err, &refusal) {
		return ctx.JSON(refusal.Status, model.Result{Success: refusal.Status, Message: refusal.Error(), Data: refusal})
	}
	return ctx.JSON(http.StatusInternalServerError, model.Result{Success: http.StatusInternalServerError, Message: err.Error(), Data: map[string]string{"error_code": "internal"}})
}

// GetNetworkIPv4 godoc
//
// @Summary the wired cards: who manages each, its IPv4 setting, whether the dashboard can change it, and the trial that is open
// @Produce application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /sys/network/ipv4 [get]
func GetNetworkIPv4(ctx echo.Context) error {
	list, trial := networkIPv4.List(ctx.Request().Context())
	if list == nil {
		list = []ipv4conf.Iface{}
	}
	return networkResult(ctx, http.StatusOK, map[string]any{"interfaces": list, "trial": trial, "mdns": networkIPv4.MDNS(ctx.Request().Context())})
}

// PostNetworkIPv4Apply godoc
//
// @Summary start a trial of a new IPv4 setting on a card: the old one comes back by itself unless the trial is kept within 120 seconds
// @Description The body is strict JSON: {"method":"static","address":"192.168.1.50","prefix":24 or "255.255.255.0","gateway":"192.168.1.1","dns":["192.168.1.1"]} or {"method":"dhcp"}. 202 with the trial's id and its code, given once; the change is applied a second after the answer. 400 bad_request (data.field), 404 no_such_interface, 409 with data.error_code: trial_open, busy (data.reason), not_editable (data.reason), dhcp_not_possible, address_in_use, overlaps (data.network), merge_mismatch, apply_failed (data.detail). The token goes in the Authorization header, and is not the refresh token.
// @Accept application/json
// @Produce application/json
// @Tags sys
// @Security ApiKeyAuth
// @Param iface path string true "the card"
// @Success 202 {object} model.Result
// @Router /sys/network/ipv4/{iface}/apply [post]
func PostNetworkIPv4Apply(ctx echo.Context) error {
	iface := ctx.Param("iface")
	if !ipv4conf.ValidIfaceName(iface) {
		return networkRefusal(ctx, &ipv4conf.Refusal{Status: http.StatusNotFound, Code: "no_such_interface"})
	}
	body, err := io.ReadAll(io.LimitReader(ctx.Request().Body, 4096))
	if err != nil {
		return networkRefusal(ctx, &ipv4conf.Refusal{Status: http.StatusBadRequest, Code: "bad_request", Field: "body"})
	}
	started, err := networkIPv4.Apply(context.Background(), iface, body, true)
	if err != nil {
		return networkRefusal(ctx, err)
	}
	return networkResult(ctx, http.StatusAccepted, started)
}

// PostNetworkIPv4Revert godoc
//
// @Summary go back to the old setting now, during a trial
// @Produce application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /sys/network/ipv4/revert [post]
func PostNetworkIPv4Revert(ctx echo.Context) error {
	if err := networkIPv4.Revert(context.Background(), "", ipv4conf.EndAsked, nil); err != nil {
		return networkRefusal(ctx, err)
	}
	return networkResult(ctx, http.StatusOK, map[string]string{"state": "reverted"})
}

// GetNetworkIPv4Last godoc
//
// @Summary how the last trial ended (kept, or reverted and why), or null
// @Produce application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /sys/network/ipv4/last [get]
func GetNetworkIPv4Last(ctx echo.Context) error {
	last := networkIPv4.LastTrial()
	if last == nil {
		return networkResult(ctx, http.StatusOK, nil)
	}
	view := *last
	view.CodeHash = ""
	return networkResult(ctx, http.StatusOK, view)
}

type trialRequest struct {
	ID   string `json:"id"`
	Code string `json:"code"`
}

// trialLimit counts the requests of the two public trial routes that name no trial (a wrong id or code, or a body
// that is not one): past ten a second, those are answered 429. A request with the trial's id and code is never
// counted nor answered 429, whatever its answer, so a flood of wrong ones cannot keep the confirm page from keeping
// the new address. The code is 32 random bytes: the limit is about load, not guessing.
var trialLimit = struct {
	sync.Mutex
	window time.Time
	count  int
}{}

func trialRefusalAllowed() bool {
	trialLimit.Lock()
	defer trialLimit.Unlock()
	now := time.Now()
	if now.Sub(trialLimit.window) >= time.Second {
		trialLimit.window, trialLimit.count = now, 0
	}
	trialLimit.count++
	return trialLimit.count <= 10
}

// trialAnswer reads the body, runs do, and answers; a refusal counts toward the limit.
func trialAnswer(ctx echo.Context, do func(trialRequest) (*ipv4conf.Status, error)) error {
	req, err := readTrialRequest(ctx)
	if err == nil {
		var status *ipv4conf.Status
		if status, err = do(req); err == nil {
			return networkResult(ctx, http.StatusOK, status)
		}
	}
	var refusal *ipv4conf.Refusal
	if errors.As(err, &refusal) && (refusal.Code == "no_trial" || refusal.Code == "bad_request") && !trialRefusalAllowed() {
		return networkRefusal(ctx, &ipv4conf.Refusal{Status: http.StatusTooManyRequests, Code: "too_many"})
	}
	return networkRefusal(ctx, err)
}

func readTrialRequest(ctx echo.Context) (trialRequest, error) {
	var req trialRequest
	dec := json.NewDecoder(io.LimitReader(ctx.Request().Body, 1024))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || !ipv4conf.AtEOF(dec) {
		return req, &ipv4conf.Refusal{Status: http.StatusBadRequest, Code: "bad_request", Field: "body"}
	}
	return req, nil
}

// PostNetworkIPv4TrialStatus godoc
//
// @Summary what the confirm page at the new address reads: the seconds left of the trial, or how it ended. It needs no session: the trial's id and code are the proof, and a wrong one is answered as no trial at all.
// @Accept application/json
// @Produce application/json
// @Tags sys
// @Success 200 {object} model.Result
// @Router /sys/network/ipv4/trial/status [post]
func PostNetworkIPv4TrialStatus(ctx echo.Context) error {
	return trialAnswer(ctx, func(req trialRequest) (*ipv4conf.Status, error) {
		return networkIPv4.TrialStatus(req.ID, req.Code)
	})
}

// PostNetworkIPv4TrialKeep godoc
//
// @Summary keep the new setting, from the confirm page at the new address: the trial's id and code are the proof. 409 reverted when the old setting already came back.
// @Accept application/json
// @Produce application/json
// @Tags sys
// @Success 200 {object} model.Result
// @Router /sys/network/ipv4/trial/keep [post]
func PostNetworkIPv4TrialKeep(ctx echo.Context) error {
	return trialAnswer(ctx, func(req trialRequest) (*ipv4conf.Status, error) {
		return networkIPv4.Keep(context.Background(), req.ID, req.Code)
	})
}
