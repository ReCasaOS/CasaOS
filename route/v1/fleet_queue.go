package v1

import (
	"errors"
	"net/http"

	"github.com/ReCasaOS/CasaOS/pkg/fleet"
	"github.com/labstack/echo/v4"
)

// GetFleetQueue lists the actions that wait for a box to come back, oldest first.
//
// @Summary fleet: the actions that wait for a box to come back
// @Produce application/json
// @Tags fleet
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Failure 409 {object} model.Result "this box is not a master"
// @Router /fleet/queue [get]
func GetFleetQueue(ctx echo.Context) error {
	waiting, on := fleet.Default.Waitings()
	if !on {
		return boxResult(ctx, fleet.ErrMasterOff)
	}
	return ok(ctx, map[string]any{"waiting": waiting})
}

// PostFleetBoxQueue makes one of a box's own routes wait until the box is back.
// Only an update may wait, and only for a box that is offline: an online box is
// sent the action through the relay route. It is sent once, when the box's
// tunnel comes back, and dropped unsent after seven days.
//
// @Summary fleet: make an update wait for an offline box
// @Accept application/json
// @Produce application/json
// @Tags fleet
// @Security ApiKeyAuth
// @Param method body string true "the method of the route, POST"
// @Param path body string true "the box's route, /v1/sys/update"
// @Success 200 {object} model.Result
// @Failure 400 {object} model.Result "this action cannot wait for a box"
// @Failure 404 {object} model.Result "no such box"
// @Failure 409 {object} model.Result "the box is online, or this box is not a master"
// @Router /fleet/boxes/{id}/queue [post]
func PostFleetBoxQueue(ctx echo.Context) error {
	var body struct {
		Method string `json:"method"`
		Path   string `json:"path"`
	}
	if err := ctx.Bind(&body); err != nil {
		return bad(ctx, errors.New("the body must be {method, path}"))
	}
	w, err := fleet.Default.Enqueue(ctx.Param("id"), body.Method, body.Path)
	switch {
	case errors.Is(err, fleet.ErrBoxOnline):
		return fail(ctx, http.StatusConflict, err)
	case errors.Is(err, fleet.ErrNoBox), errors.Is(err, fleet.ErrMasterOff):
		return boxResult(ctx, err)
	case errors.Is(err, fleet.ErrNotQueueable):
		return bad(ctx, err)
	case err != nil:
		return oops(ctx, err)
	}
	return ok(ctx, w)
}

// DeleteFleetQueue cancels a waiting action. One that already left or expired answers 404.
//
// @Summary fleet: cancel an action that waits for a box
// @Produce application/json
// @Tags fleet
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Failure 404 {object} model.Result "no such waiting action: it left, expired or was cancelled"
// @Router /fleet/queue/{id} [delete]
func DeleteFleetQueue(ctx echo.Context) error {
	err := fleet.Default.CancelWaiting(ctx.Param("id"))
	switch {
	case errors.Is(err, fleet.ErrNoWaiting):
		return fail(ctx, http.StatusNotFound, err)
	case err != nil:
		return oops(ctx, err)
	}
	return ok(ctx, nil)
}
