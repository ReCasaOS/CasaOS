package v1

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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
	"drive":    "https://www.googleapis.com/drive/v3/about?fields=user(emailAddress)",
	"dropbox":  "https://api.dropboxapi.com/2/users/get_current_account",
	"onedrive": "https://graph.microsoft.com/v1.0/me",
}

var (
	cloudNameChars   = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
	cloudOptionValue = regexp.MustCompile(`^[A-Za-z0-9!._-]{1,200}$`) // OneDrive's drive_id ("b!…" for business) and drive_type
	cloudNow         = time.Now
)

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
		Email             string `json:"email"`             // Dropbox
		Mail              string `json:"mail"`              // Microsoft
		UserPrincipalName string `json:"userPrincipalName"` // Microsoft, when mail is empty
	}
	if err := json.Unmarshal(body, &account); err != nil {
		return "", err
	}
	for _, address := range []string{account.User.EmailAddress, account.Email, account.Mail, account.UserPrincipalName} {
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
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal([]byte(request.Token), &token); err != nil || token.AccessToken == "" {
		return bad("token is the JSON rclone authorize prints, with an access_token")
	}

	dmap := map[string]string{"token": request.Token}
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

	// the same account added twice is mounted again, not added again
	if configs, err := service.MyService.Storage().GetConfig(); err == nil {
		for _, name := range configs.Remotes {
			cf, err := service.MyService.Storage().GetConfigByName(name)
			if err == nil && cf["type"] == request.Backend && cf["username"] == account {
				if err := service.MyService.Storage().CheckAndMountByName(name); err != nil {
					logger.Error("check and mount by name error", zap.Error(err), zap.String("name", name))
				}
				return ctx.JSON(http.StatusOK, model.Result{Success: common_err.SUCCESS, Message: "this account was already added", Data: map[string]string{"name": name, "mount_point": cf["mount_point"]}})
			}
		}
	}

	// the name is a folder under /mnt and a section of rclone.conf: only plain characters of the address
	local := cloudNameChars.ReplaceAllString(strings.Split(account, "@")[0], "_")
	if local == "" || strings.Trim(local, ".") == "" {
		local = "account"
	}
	name := local + "_" + word + "_" + strconv.FormatInt(cloudNow().Unix(), 10)
	dmap["mount_point"] = "/mnt/" + name

	if err := service.MyService.Storage().CreateConfig(dmap, name, request.Backend); err != nil {
		logger.Error("the remote of a cloud sign-in was not saved", zap.Error(err), zap.String("name", name))
		return ctx.JSON(http.StatusInternalServerError, model.Result{Success: common_err.SERVICE_ERROR, Message: "could not save the remote: " + err.Error()})
	}
	if err := service.MyService.Storage().MountStorage(dmap["mount_point"], name+":"); err != nil {
		logger.Error("the storage of a cloud sign-in was not mounted", zap.Error(err), zap.String("name", name))
		// a remote that does not mount is not kept: adding the account again starts clean
		_ = service.MyService.Storage().DeleteConfigByName(name)
		return ctx.JSON(http.StatusInternalServerError, model.Result{Success: common_err.SERVICE_ERROR, Message: "could not mount the drive: " + err.Error()})
	}
	return ctx.JSON(http.StatusOK, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: map[string]string{"name": name, "mount_point": dmap["mount_point"]}})
}
