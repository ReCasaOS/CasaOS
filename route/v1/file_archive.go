package v1

import (
	"errors"
	"net/http"
	"path/filepath"

	"github.com/ReCasaOS/CasaOS-Common/utils/common_err"
	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/fileaccess"
	"github.com/ReCasaOS/CasaOS/service"
	"github.com/labstack/echo/v4"
)

// The archives of Files (CasaOS#335): what the box extracts, and an extraction as a task of
// the copy queue, always into a new folder.

// GetArchiveFormats says which archive formats the box extracts; the dashboard offers its menu
// only when this answers.
func GetArchiveFormats(ctx echo.Context) error {
	return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: map[string][]string{
		"extract": service.ExtractFormats,
	}})
}

type extractRequest struct {
	Path string `json:"path"` // the archive
	To   string `json:"to"`   // the folder its new folder is made in
}

// PostExtractArchive queues the extraction of an archive the caller may read into a new
// folder of a folder it may write, and answers the task's id.
func PostExtractArchive(ctx echo.Context) error {
	var req extractRequest
	if err := ctx.Bind(&req); err != nil || !filepath.IsAbs(req.Path) || !filepath.IsAbs(req.To) {
		return ctx.JSON(common_err.CLIENT_ERROR, model.Result{Success: common_err.INVALID_PARAMS, Message: common_err.GetMsg(common_err.INVALID_PARAMS)})
	}
	if err := policy(ctx, fileaccess.Read, &req.Path); err != nil {
		return outsideRoots(ctx, err)
	}
	if err := policy(ctx, fileaccess.Write, &req.To); err != nil {
		return outsideRoots(ctx, err)
	}
	size, err := measured(ctx, req.Path)
	if errors.Is(err, errNotMeasured) {
		return outsideRoots(ctx, err)
	}
	if err != nil {
		return ctx.JSON(http.StatusNotFound, model.Result{Success: common_err.FILE_DOES_NOT_EXIST, Message: common_err.GetMsg(common_err.FILE_DOES_NOT_EXIST)})
	}
	list := model.FileOperate{
		Type:      "extract",
		Item:      []model.FileItem{{From: filepath.Clean(req.Path), Size: size}},
		To:        filepath.Clean(req.To),
		TotalSize: size,
	}
	// an account's task reads its folders again when it runs, and runs inside them
	if access, err := scope(ctx); err == nil && access.User() {
		list.Account = ctx.Request().Header.Get("user_id")
	}
	id := queueFileTask(list)
	return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: id})
}
