package v1

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"sync"

	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/utils/common_err"
	"github.com/labstack/echo/v4"
)

// checksumBusy: the accounts (by user_id) with a checksum running. One at a time each, so a
// very large file does not hold every core and disk of the box (CasaOS#325).
var checksumBusy sync.Map

// ctxReader stops a copy once the request is gone (the dashboard closed the window).
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// GetFileChecksum answers the SHA-256 of one file, read as a stream. The path goes through
// pinned, as a download does: the same roots and the same account folders.
func GetFileChecksum(ctx echo.Context) error {
	filePath := ctx.QueryParam("path")
	if len(filePath) == 0 {
		return ctx.JSON(http.StatusBadRequest, model.Result{
			Success: common_err.INVALID_PARAMS,
			Message: common_err.GetMsg(common_err.INVALID_PARAMS),
		})
	}
	done, err := pinned(ctx, &filePath)
	defer done()
	if err != nil {
		return outsideRoots(ctx, err)
	}

	f, err := os.Open(filePath)
	if err != nil {
		return ctx.JSON(http.StatusNotFound, model.Result{
			Success: common_err.FILE_DOES_NOT_EXIST,
			Message: common_err.GetMsg(common_err.FILE_DOES_NOT_EXIST),
		})
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return ctx.JSON(http.StatusBadRequest, model.Result{
			Success: common_err.INVALID_PARAMS,
			Message: "not a regular file",
		})
	}

	user := ctx.Request().Header.Get("user_id")
	if _, running := checksumBusy.LoadOrStore(user, struct{}{}); running {
		return ctx.JSON(http.StatusTooManyRequests, model.Result{
			Success: common_err.SERVICE_ERROR,
			Message: "a checksum is already running",
		})
	}
	defer checksumBusy.Delete(user)

	h := sha256.New()
	if _, err := io.Copy(h, ctxReader{ctx.Request().Context(), f}); err != nil {
		if ctx.Request().Context().Err() != nil {
			return nil // the client left: nobody to answer
		}
		return ctx.JSON(http.StatusInternalServerError, model.Result{
			Success: common_err.SERVICE_ERROR,
			Message: common_err.GetMsg(common_err.SERVICE_ERROR),
		})
	}
	return ctx.JSON(http.StatusOK, model.Result{
		Success: common_err.SUCCESS,
		Message: common_err.GetMsg(common_err.SUCCESS),
		Data:    map[string]any{"algorithm": "sha256", "checksum": hex.EncodeToString(h.Sum(nil)), "size": info.Size()},
	})
}
