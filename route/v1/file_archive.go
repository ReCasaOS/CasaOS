package v1

import (
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"

	"github.com/ReCasaOS/CasaOS-Common/utils/common_err"
	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/fileaccess"
	"github.com/ReCasaOS/CasaOS/service"
	"github.com/labstack/echo/v4"
)

// The archives of Files (CasaOS#335): what the box extracts and makes, an extraction as a task
// of the copy queue, always into a new folder, and an archive of a selection made in a folder.

// GetArchiveFormats says which archive formats the box extracts and makes; the dashboard
// offers its menus only when this answers.
func GetArchiveFormats(ctx echo.Context) error {
	return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: map[string][]string{
		"extract":  service.ExtractFormats,
		"compress": service.CompressFormats,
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

type compressRequest struct {
	Items  []string `json:"items"`  // what goes into the archive
	To     string   `json:"to"`     // the folder it is written in
	Format string   `json:"format"` // zip, tar or tar.gz
}

// PostCompressArchive queues the making of an archive of items the caller may read, in a
// folder it may write, and answers the task's id. Never 7z or rar.
func PostCompressArchive(ctx echo.Context) error {
	var req compressRequest
	if err := ctx.Bind(&req); err != nil || len(req.Items) == 0 || !filepath.IsAbs(req.To) || !slices.Contains(service.CompressFormats, req.Format) {
		return ctx.JSON(common_err.CLIENT_ERROR, model.Result{Success: common_err.INVALID_PARAMS, Message: common_err.GetMsg(common_err.INVALID_PARAMS)})
	}
	if err := policy(ctx, fileaccess.Write, &req.To); err != nil {
		return outsideRoots(ctx, err)
	}
	req.To = filepath.Clean(req.To)
	list := model.FileOperate{Type: "compress", To: req.To, Format: req.Format}
	firstIsDir := false
	for i := range req.Items {
		if !filepath.IsAbs(req.Items[i]) {
			return ctx.JSON(common_err.CLIENT_ERROR, model.Result{Success: common_err.INVALID_PARAMS, Message: common_err.GetMsg(common_err.INVALID_PARAMS)})
		}
		if err := policy(ctx, fileaccess.Read, &req.Items[i]); err != nil {
			return outsideRoots(ctx, err)
		}
		item := filepath.Clean(req.Items[i])
		// the size is not needed (progress counts what is written): only that it is there
		info, err := statItem(ctx, item)
		if errors.Is(err, errNotMeasured) {
			return outsideRoots(ctx, err)
		}
		if err != nil {
			return ctx.JSON(http.StatusNotFound, model.Result{Success: common_err.FILE_DOES_NOT_EXIST, Message: common_err.GetMsg(common_err.FILE_DOES_NOT_EXIST)})
		}
		if i == 0 {
			firstIsDir = info.IsDir()
		}
		list.Item = append(list.Item, model.FileItem{From: item})
	}
	// the archive is written in to: never inside what it is made of, links followed
	if service.ArchiveInside(req.To, req.Items) {
		return ctx.JSON(http.StatusConflict, model.Result{Success: common_err.SOURCE_DES_SAME, Message: common_err.GetMsg(common_err.SOURCE_DES_SAME)})
	}
	list.Name = service.ArchiveName(req.Items, firstIsDir)
	// an account's task reads its folders again when it runs, and runs inside them
	if access, err := scope(ctx); err == nil && access.User() {
		list.Account = ctx.Request().Header.Get("user_id")
	}
	id := queueFileTask(list)
	return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: id})
}

// statItem is what p is, a link followed as the archive follows a selected one: for an account
// through the root of its folder. errNotMeasured when p may not be read.
func statItem(ctx echo.Context, p string) (fs.FileInfo, error) {
	root, rel, err := rooted(ctx, fileaccess.Read, &p, false)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errNotMeasured, err)
	}
	if root == nil {
		return os.Stat(p)
	}
	defer root.Close()
	return root.Stat(rel)
}
