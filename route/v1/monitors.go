package v1

import (
	"errors"
	"net/http"

	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/monitors"
	"github.com/ReCasaOS/CasaOS/pkg/utils/common_err"
	"github.com/labstack/echo/v4"
)

// a name of 60 characters and an address of 2048 bytes
const maxMonitorBody = 8 << 10

// monitorAnswer answers data, or what err is: the package's errors are written to be shown,
// and any other may name a file, so its text stays here.
func monitorAnswer(ctx echo.Context, data any, err error) error {
	switch {
	case err == nil:
		return ctx.JSON(http.StatusOK, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: data})
	case errors.Is(err, monitors.ErrNotFound):
		return ctx.JSON(http.StatusNotFound, model.Result{Success: http.StatusNotFound, Message: err.Error()})
	case errors.Is(err, monitors.ErrInvalid):
		return ctx.JSON(http.StatusBadRequest, model.Result{Success: common_err.CLIENT_ERROR, Message: err.Error()})
	case errors.Is(err, monitors.ErrFile):
		return ctx.JSON(http.StatusInternalServerError, model.Result{Success: common_err.SERVICE_ERROR, Message: err.Error()})
	}
	return ctx.JSON(http.StatusInternalServerError, model.Result{Success: common_err.SERVICE_ERROR, Message: "the addresses could not be read or written"})
}

// GetMonitors answers the addresses the box watches, each with its state (pending, up or
// down), the status and the time of its last read, or why that read failed.
//
// @Summary Watched addresses: the list
// @Produce application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /sys/monitors [get]
func GetMonitors(ctx echo.Context) error {
	list, err := monitors.Default.List()
	return monitorAnswer(ctx, map[string][]monitors.View{"monitors": list}, err)
}

// PostMonitor adds an address from {name, url, insecure_tls}, twenty at most, and reads it at once.
//
// @Summary Watched addresses: add one
// @Accept application/json
// @Produce application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /sys/monitors [post]
func PostMonitor(ctx echo.Context) error {
	var m monitors.Monitor
	if !widgetBody(ctx, maxMonitorBody, &m) {
		return nil
	}
	view, err := monitors.Default.Create(m)
	return monitorAnswer(ctx, view, err)
}

// PutMonitor replaces an address. When what is read changes, its state starts anew.
//
// @Summary Watched addresses: change one
// @Accept application/json
// @Produce application/json
// @Tags sys
// @Security ApiKeyAuth
// @Param id path string true "the id of the address"
// @Success 200 {object} model.Result
// @Router /sys/monitors/{id} [put]
func PutMonitor(ctx echo.Context) error {
	var m monitors.Monitor
	if !widgetBody(ctx, maxMonitorBody, &m) {
		return nil
	}
	view, err := monitors.Default.Update(ctx.Param("id"), m)
	return monitorAnswer(ctx, view, err)
}

// DeleteMonitor removes an address.
//
// @Summary Watched addresses: remove one
// @Produce application/json
// @Tags sys
// @Security ApiKeyAuth
// @Param id path string true "the id of the address"
// @Success 200 {object} model.Result
// @Router /sys/monitors/{id} [delete]
func DeleteMonitor(ctx echo.Context) error {
	return monitorAnswer(ctx, nil, monitors.Default.Delete(ctx.Param("id")))
}
