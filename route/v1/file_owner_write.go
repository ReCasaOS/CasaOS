package v1

import (
	"errors"
	"os"
	"syscall"

	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/fileroots"
	"github.com/ReCasaOS/CasaOS/pkg/utils/common_err"
	"github.com/ReCasaOS/CasaOS/pkg/utils/file"
	"github.com/labstack/echo/v4"
)

// The owner's changes in Files go through the os.Root of the folder they change, opened
// without following a link that is not declared (fileroots.OpenWrite), then through the
// same code as an account's (file_account.go).

// ownerRefused answers an owner's change whose folder could not be opened: a link not
// followed as a path outside the roots, a file on the way as a name taken, else the error.
func ownerRefused(ctx echo.Context, err error) error {
	switch {
	case linkRefused(err):
		return outsideRoots(ctx, err)
	case errors.Is(err, syscall.ENOTDIR):
		return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.FILE_OR_DIR_EXISTS, Message: common_err.GetMsg(common_err.FILE_OR_DIR_EXISTS), Data: err.Error()})
	}
	return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SERVICE_ERROR, Message: common_err.GetMsg(common_err.SERVICE_ERROR), Data: err.Error()})
}

// linkRefused: an owner's change refused for a link it does not follow.
func linkRefused(err error) bool {
	return errors.Is(err, fileroots.ErrLinkInPath) || errors.Is(err, file.ErrLinkOutOfFolder)
}

// ownerRename renames fromName in the folder of from to toName in the folder of to; a name
// taken is refused.
func ownerRename(from *os.Root, fromName string, to *os.Root, toName string) (int, error) {
	if from == to {
		return accountRename(from, fromName, toName), nil
	}
	if _, err := to.Lstat(toName); err == nil {
		return common_err.DIR_ALREADY_EXISTS, nil
	}
	if err := fileroots.RenameBetween(from, fromName, to, toName); err != nil {
		return common_err.SERVICE_ERROR, err
	}
	return common_err.SUCCESS, nil
}
