package v1

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/utils/common_err"
	"github.com/ReCasaOS/CasaOS/service"
	"github.com/labstack/echo/v4"
	"go.uber.org/zap"
)

// Adding a cloud drive to Files with the sign-in the backups use (CasaOS#176).
//
// The old way (drivers/*, GET /v1/recover) needs the OAuth apps of the original
// CasaOS: their ids are "private build" in the open source, and their way back is a
// site of theirs, so Google answers "OAuth client was not found". The dashboard now
// signs in through AppManagement's backup sign-in, which runs `rclone authorize` with
// rclone's own public apps, and hands the token here: the box asks the provider which
// account it is, saves the rclone remote without a client_id (rclone then uses its own,
// the one the token was made for) and mounts it under /mnt.

// cloudBackends are the rclone backends a token can be added for, with the word the
// names of their remotes carry, as the old way named them.
var cloudBackends = map[string]string{"drive": "google_drive", "dropbox": "dropbox", "onedrive": "onedrive"}

// cloudAccountURLs are where each provider says whose account a token is for; a var for the tests.
var cloudAccountURLs = map[string]string{
	"drive":   "https://www.googleapis.com/drive/v3/about?fields=user(emailAddress)",
	"dropbox": "https://api.dropboxapi.com/2/users/get_current_account",
	// not /me, which needs User.Read: rclone's OneDrive sign-in asks for files and sites only
	"onedrive": "https://graph.microsoft.com/v1.0/me/drive",
}

var (
	cloudNameChars   = regexp.MustCompile(`[^A-Za-z0-9._-]+|\.{2,}`)
	cloudOptionValue = regexp.MustCompile(`^[A-Za-z0-9!._-]{1,200}$`)             // OneDrive's drive_id ("b!…" for business) and drive_type
	cloudClientValue = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._~-]{0,199}$`) // an OAuth client id or secret, as AppManagement takes them
	cloudNow         = time.Now
)

// cloudMountPoint is the folder under /mnt a remote is mounted at: its name must be one plain path element.
func cloudMountPoint(name string) (string, error) {
	if name == "" || name == "." || strings.Contains(name, "..") || strings.ContainsAny(name, `/\`) {
		return "", fmt.Errorf("%q is not a plain name", name)
	}
	mountPoint := filepath.Clean("/mnt/" + name)
	if !strings.HasPrefix(mountPoint, "/mnt/") || filepath.Dir(mountPoint) != "/mnt" {
		return "", fmt.Errorf("%q is not a plain name", name)
	}
	return mountPoint, nil
}

// cloudAccount asks the provider which account accessToken belongs to and answers its address.
func cloudAccount(backend, accessToken string) (string, error) {
	method := http.MethodGet
	if backend == "dropbox" {
		method = http.MethodPost // Dropbox's API takes POST, with no body
	}
	request, err := http.NewRequest(method, cloudAccountURLs[backend], nil) //nolint:noctx // bounded by the client's timeout
	if err != nil {
		return "", err
	}
	request.Header.Set("Authorization", "Bearer "+accessToken)
	response, err := (&http.Client{Timeout: 15 * time.Second}).Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the provider answered %s", response.Status)
	}
	var account struct {
		User struct {
			EmailAddress string `json:"emailAddress"`
		} `json:"user"` // Google
		Email string `json:"email"` // Dropbox
		Owner struct {
			User struct {
				Email       string `json:"email"`
				DisplayName string `json:"displayName"`
			} `json:"user"`
		} `json:"owner"` // Microsoft's drive
	}
	if err := json.Unmarshal(body, &account); err != nil {
		return "", err
	}
	for _, address := range []string{account.User.EmailAddress, account.Email, account.Owner.User.Email, account.Owner.User.DisplayName} {
		if address != "" {
			return address, nil
		}
	}
	return "", errors.New("the provider did not say whose account it is")
}

// PostCloudDrive adds a cloud drive: {"backend": "drive", "token": "<what rclone authorize gave>", "parameters": {"drive_id": "…", "drive_type": "…"}}
// (parameters for OneDrive only).
func PostCloudDrive(ctx echo.Context) error {
	var request struct {
		Backend    string            `json:"backend"`
		Token      string            `json:"token"`
		Parameters map[string]string `json:"parameters"`
		// the app of the person's own the sign-in used, if any: the token works only with it (CasaOS#176)
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	bad := func(message string) error {
		return ctx.JSON(http.StatusBadRequest, model.Result{Success: common_err.CLIENT_ERROR, Message: message, Data: message})
	}
	if err := ctx.Bind(&request); err != nil {
		return bad(err.Error())
	}
	word, ok := cloudBackends[request.Backend]
	if !ok {
		return bad("backend is drive, dropbox or onedrive")
	}
	var token struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		Expiry       string `json:"expiry"`
	}
	// without a refresh token the drive mounts, then dies within the hour
	if err := json.Unmarshal([]byte(request.Token), &token); err != nil || token.AccessToken == "" || token.RefreshToken == "" || token.Expiry == "" {
		return bad("token is the JSON rclone authorize prints, with an access_token, a refresh_token and an expiry")
	}
	// on one line: rclone refuses a value with a line break
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(request.Token)); err != nil {
		return bad(err.Error())
	}

	dmap := map[string]string{"token": compact.String()}
	switch {
	case request.ClientID == "" && request.ClientSecret == "":
	case cloudClientValue.MatchString(request.ClientID) && cloudClientValue.MatchString(request.ClientSecret):
		dmap["client_id"], dmap["client_secret"] = request.ClientID, request.ClientSecret
	default:
		return bad("an app of your own needs both its client ID and its client secret")
	}
	switch request.Backend {
	case "drive":
		dmap["scope"] = "drive"
	case "onedrive":
		for _, key := range []string{"drive_id", "drive_type"} {
			if !cloudOptionValue.MatchString(request.Parameters[key]) {
				return bad("OneDrive needs the drive_id and drive_type the sign-in gave")
			}
			dmap[key] = request.Parameters[key]
		}
	}

	account, err := cloudAccount(request.Backend, token.AccessToken)
	if err != nil {
		logger.Error("the provider of a cloud sign-in did not say whose account it is", zap.Error(err), zap.String("backend", request.Backend))
		return ctx.JSON(http.StatusBadGateway, model.Result{Success: common_err.SERVICE_ERROR, Message: "could not ask the provider which account this is: " + err.Error()})
	}
	dmap["username"] = account

	configs, err := service.MyService.Storage().GetConfig()
	if err != nil {
		return ctx.JSON(http.StatusInternalServerError, model.Result{Success: common_err.SERVICE_ERROR, Message: "could not read the remotes: " + err.Error()})
	}
	// the copy of the "Shared with me" key below is not undone by a hide or a removal meanwhile
	cloudSharedMu.Lock()
	defer cloudSharedMu.Unlock()
	// the same account added again keeps its remote, with the new token (the old one may be revoked: that is often why it is added again)
	for _, name := range configs.Remotes {
		cf, err := service.MyService.Storage().GetConfigByName(name)
		if err != nil || cf["type"] != request.Backend || cf["username"] != account {
			continue
		}
		mountPoint, err := cloudMountPoint(name)
		if err != nil {
			continue
		}
		dmap["mount_point"] = mountPoint
		// the section is written again: its "Shared with me" stays shown (CasaOS#372)
		if shared := cf[service.SharedMountPointKey]; shared != "" {
			dmap[service.SharedMountPointKey] = shared
		}
		if err := service.MyService.Storage().CreateConfig(dmap, name, request.Backend); err != nil {
			logger.Error("the remote of a cloud sign-in was not updated", zap.Error(err), zap.String("name", name))
			return ctx.JSON(http.StatusInternalServerError, model.Result{Success: common_err.SERVICE_ERROR, Message: "could not save the new token: " + err.Error()})
		}
		if err := service.MyService.Storage().CheckAndMountByName(name); err != nil {
			logger.Error("check and mount by name error", zap.Error(err), zap.String("name", name))
			return ctx.JSON(http.StatusInternalServerError, model.Result{Success: common_err.SERVICE_ERROR, Message: "could not mount the drive: " + err.Error()})
		}
		return ctx.JSON(http.StatusOK, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: map[string]any{"name": name, "mount_point": mountPoint, "again": true}})
	}

	// the name is a folder under /mnt and a section of rclone.conf: only plain characters of the address
	// rclone refuses a remote whose name starts with "-"
	local := strings.TrimLeft(cloudNameChars.ReplaceAllString(strings.Split(account, "@")[0], "_"), "-")
	if local == "" || strings.Trim(local, ".") == "" {
		local = "account"
	}
	name := local + "_" + word + "_" + strconv.FormatInt(cloudNow().Unix(), 10)
	mountPoint, err := cloudMountPoint(name)
	if err != nil {
		return bad(err.Error())
	}
	dmap["mount_point"] = mountPoint

	if err := service.MyService.Storage().CreateConfig(dmap, name, request.Backend); err != nil {
		logger.Error("the remote of a cloud sign-in was not saved", zap.Error(err), zap.String("name", name))
		// rclone writes the section before it finishes: a refused one would be mounted at the next start
		_ = service.MyService.Storage().DeleteConfigByName(name)
		return ctx.JSON(http.StatusInternalServerError, model.Result{Success: common_err.SERVICE_ERROR, Message: "could not save the remote: " + err.Error()})
	}
	if err := service.MyService.Storage().MountStorage(dmap["mount_point"], name+":"); err != nil {
		logger.Error("the storage of a cloud sign-in was not mounted", zap.Error(err), zap.String("name", name))
		// a remote that does not mount is not kept: adding the account again starts clean
		_ = service.MyService.Storage().DeleteConfigByName(name)
		return ctx.JSON(http.StatusInternalServerError, model.Result{Success: common_err.SERVICE_ERROR, Message: "could not mount the drive: " + err.Error()})
	}
	return ctx.JSON(http.StatusOK, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: map[string]any{"name": name, "mount_point": dmap["mount_point"], "again": false}})
}
