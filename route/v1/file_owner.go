package v1

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strconv"
	"strings"

	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/utils/common_err"
	"github.com/ReCasaOS/CasaOS/pkg/utils/file"
	"github.com/labstack/echo/v4"
)

// The owner given to what Files writes: none by default (root's, as before), or a uid and gid
// set by the owner account. Other accounts follow it and cannot change it.

// errOwnerOnly: the setting is the owner account's.
var errOwnerOnly = errors.New("only the owner account can set this")

// ownerOnly answers the refusal unless the caller is the owner account (or the box itself).
func ownerOnly(ctx echo.Context) (bool, error) {
	s, err := scope(ctx)
	if err != nil {
		return false, outsideRoots(ctx, err)
	}
	if s.User() {
		return false, outsideRoots(ctx, errOwnerOnly)
	}
	return true, nil
}

// GetFilesOwner answers the uid and gid given to Files' new files, null when none is set.
//
// @Summary owner of what Files writes
// @Produce application/json
// @Tags file
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /file/owner [get]
func GetFilesOwner(ctx echo.Context) error {
	return ctx.JSON(http.StatusOK, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: file.LoadOwner()})
}

// PutFilesOwner sets the uid and gid given to Files' new files ({"uid": 1000, "gid": 1000}), or
// removes the setting ({} or null: they stay root's). Owner account only; the ids go from 0 to
// file.MaxOwnerID.
//
// @Summary set the owner of what Files writes
// @Accept application/json
// @Produce application/json
// @Tags file
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /file/owner [put]
func PutFilesOwner(ctx echo.Context) error {
	if ok, err := ownerOnly(ctx); !ok {
		return err
	}
	owner, err := parseFilesOwner(ctx.Request().Body)
	if err != nil {
		return ctx.JSON(http.StatusBadRequest, model.Result{Success: common_err.INVALID_PARAMS, Message: err.Error()})
	}
	if err := file.SaveOwner(owner); err != nil {
		return ctx.JSON(http.StatusInternalServerError, model.Result{Success: common_err.SERVICE_ERROR, Message: err.Error()})
	}
	return ctx.JSON(http.StatusOK, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: file.LoadOwner()})
}

// parseFilesOwner reads the body of the PUT: both ids, whole numbers in chown's range, or
// neither (nil: no setting).
func parseFilesOwner(body io.Reader) (*file.Owner, error) {
	var raw map[string]json.RawMessage
	decoder := json.NewDecoder(body)
	if err := decoder.Decode(&raw); err != nil {
		return nil, errors.New("the body is not a JSON object")
	}
	uid, hasUID := raw["uid"]
	gid, hasGID := raw["gid"]
	if (!hasUID || string(uid) == "null") && (!hasGID || string(gid) == "null") {
		return nil, nil
	}
	if !hasUID || !hasGID {
		return nil, errors.New("give both uid and gid, or neither")
	}
	u, err := ownerID(uid)
	if err != nil {
		return nil, fmt.Errorf("uid: %w", err)
	}
	g, err := ownerID(gid)
	if err != nil {
		return nil, fmt.Errorf("gid: %w", err)
	}
	return &file.Owner{UID: u, GID: g}, nil
}

// ownerID is a JSON whole number from 0 to file.MaxOwnerID; a string, a fraction or an
// exponent is refused.
func ownerID(raw json.RawMessage) (int64, error) {
	n, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil || n < 0 || n > file.MaxOwnerID {
		return 0, fmt.Errorf("a whole number from 0 to %d", file.MaxOwnerID)
	}
	return n, nil
}

// BoxAccount is an account of the box a file may be given to.
type BoxAccount struct {
	Name string `json:"name"`
	UID  int64  `json:"uid"`
	GID  int64  `json:"gid"`
}

// passwd is the box's account list (a var for the tests).
var passwd = func() ([]byte, error) { return exec.Command("getent", "passwd").Output() }

// GetFilesOwnerUsers lists root and the people's accounts of the box (uid 1000 and over, not
// nobody), each with its main group. Owner account only.
//
// @Summary accounts of the box Files' new files may be given to
// @Produce application/json
// @Tags file
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /file/owner/users [get]
func GetFilesOwnerUsers(ctx echo.Context) error {
	if ok, err := ownerOnly(ctx); !ok {
		return err
	}
	out, err := passwd()
	if err != nil {
		return ctx.JSON(http.StatusInternalServerError, model.Result{Success: common_err.SERVICE_ERROR, Message: err.Error()})
	}
	return ctx.JSON(http.StatusOK, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: boxAccounts(out)})
}

// boxAccounts reads getent passwd: uid 0 and uid 1000 and over, nobody (65534) left out.
func boxAccounts(out []byte) []BoxAccount {
	accounts := []BoxAccount{}
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		fields := strings.Split(strings.TrimSpace(scanner.Text()), ":")
		if len(fields) < 4 {
			continue
		}
		uid, err1 := strconv.ParseInt(fields[2], 10, 64)
		gid, err2 := strconv.ParseInt(fields[3], 10, 64)
		if err1 != nil || err2 != nil || uid == 65534 || (uid != 0 && uid < 1000) || uid > file.MaxOwnerID || gid < 0 || gid > file.MaxOwnerID {
			continue
		}
		accounts = append(accounts, BoxAccount{Name: fields[0], UID: uid, GID: gid})
	}
	return accounts
}
