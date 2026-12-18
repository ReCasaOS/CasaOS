package httper

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/go-resty/resty/v2"
	"go.uber.org/zap"
)

type MountList struct {
	MountPoints []MountPoints `json:"mountPoints"`
}
type MountPoints struct {
	MountPoint string `json:"MountPoint"`
	Fs         string `json:"Fs"`
	Icon       string `json:"Icon"`
	Name       string `json:"Name"`
	Backend    string `json:"Backend"`
	Shared     bool   `json:"Shared"`
}
type MountPoint struct {
	MountPoint string `json:"mount_point"`
	Fs         string `json:"fs"`
	Icon       string `json:"icon"`
	Name       string `json:"name"`
	// the rclone backend: drive, dropbox or onedrive
	Backend string `json:"backend,omitempty"`
	// the "Shared with me" view of a Google Drive (CasaOS#372), read only
	Shared bool `json:"shared,omitempty"`
}
type MountResult struct {
	Error string `json:"error"`
	Input struct {
		Fs         string `json:"fs"`
		MountPoint string `json:"mountPoint"`
	} `json:"input"`
	Path   string `json:"path"`
	Status int    `json:"status"`
}

type RemotesResult struct {
	Remotes []string `json:"remotes"`
}

var UserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/87.0.4280.88 Safari/537.36"
var DefaultTimeout = time.Second * 30

// rcloneSocket is rclone's remote control; a test points it elsewhere.
var rcloneSocket = "/var/run/rclone/rclone.sock"

// UseRcloneSocketFromEnv points rclone's remote control at
// CASAOS_RCLONE_SOCKET when that env is set and non-empty.
func UseRcloneSocketFromEnv() {
	if p, ok := os.LookupEnv("CASAOS_RCLONE_SOCKET"); ok && p != "" {
		rcloneSocket = p
	}
}

func NewRestyClient() *resty.Client {
	transport := http.Transport{
		Dial: func(_, _ string) (net.Conn, error) {
			return net.Dial("unix", rcloneSocket)
		},
	}

	client := resty.New()

	client.SetTransport(&transport).SetBaseURL("http://localhost")
	client.SetRetryCount(3).SetRetryWaitTime(5*time.Second).SetTimeout(DefaultTimeout).SetHeader("User-Agent", UserAgent)
	return client
}

func GetMountList() (MountList, error) {
	var result MountList
	res, err := NewRestyClient().R().Post("/mount/listmounts")
	if err != nil {
		return result, err
	}
	if res.StatusCode() != 200 {
		return result, fmt.Errorf("get mount list failed")
	}
	json.Unmarshal(res.Body(), &result)
	for i := 0; i < len(result.MountPoints); i++ {
		result.MountPoints[i].Fs = result.MountPoints[i].Fs[:len(result.MountPoints[i].Fs)-1]
	}
	return result, err
}

func Mount(mountPoint string, fs string) error {
	// a folder's listing is kept 72 hours, not rclone's 5 minutes: past those, every opening asked the provider again, slow on a big folder
	// (CasaOS#176). Google Drive, Dropbox and OneDrive tell rclone of changes (it polls them each minute), so the listing stays up to date.
	return mount(mountPoint, fs, `{"CacheMode": 3, "DirCacheTime": "72h"}`)
}

// SharedWithMe is the remote of a Google Drive's "Shared with me" (CasaOS#372): the same
// section and token, with rclone's shared_with_me set for this mount only.
func SharedWithMe(name string) string {
	return name + ",shared_with_me:"
}

// MountSharedWithMe mounts the "Shared with me" of the Google Drive remote name, read only:
// its files belong to other people.
func MountSharedWithMe(mountPoint, name string) error {
	return mount(mountPoint, SharedWithMe(name), `{"CacheMode": 3, "DirCacheTime": "72h", "ReadOnly": true}`)
}

func mount(mountPoint, fs, vfsOpt string) error {
	res, err := NewRestyClient().R().SetFormData(map[string]string{
		"mountPoint": mountPoint,
		"fs":         fs,
		"mountOpt":   `{"AllowOther": true}`,
		"vfsOpt":     vfsOpt,
	}).Post("/mount/mount")
	if err != nil {
		return err
	}
	if res.StatusCode() != 200 {
		return fmt.Errorf("mount failed")
	}
	logger.Info("mount then", zap.Int("status", res.StatusCode()))
	return nil
}
func Unmount(mountPoint string) error {
	res, err := NewRestyClient().R().SetFormData(map[string]string{
		"mountPoint": mountPoint,
	}).Post("/mount/unmount")
	if err != nil {
		logger.Error("when unmount", zap.Error(err))
		return err
	}
	if res.StatusCode() != 200 {
		logger.Error("then unmount failed", zap.Int("status", res.StatusCode()))
		return fmt.Errorf("unmount failed")
	}

	logger.Info("unmount then", zap.Int("status", res.StatusCode()))
	return nil
}

// CreateConfig saves the remote name (it replaces one of that name).
func CreateConfig(data map[string]string, name, t string) error {
	data["config_is_local"] = "false"
	// Given a token made elsewhere (rclone authorize), rclone would refresh it by
	// starting its own sign-in and waiting for a browser the box does not have: keep it
	// as it is given, as AppManagement does for the backup destinations.
	if data["token"] != "" {
		if _, set := data["config_refresh_token"]; !set {
			data["config_refresh_token"] = "false"
		}
	}
	dataStr, _ := json.Marshal(data)
	form := map[string]string{
		"name":       name,
		"parameters": string(dataStr),
		"type":       t,
	}
	// OneDrive's configuration goes on to ask which drive, on the daemon's terminal,
	// and loops on Microsoft's answers until the daemon restarts (CasaOS#176's review):
	// the drive_id and drive_type are given, so rclone keeps them and asks nothing.
	if t == "onedrive" {
		form["opt"] = `{"nonInteractive": true}`
	}
	res, err := NewRestyClient().R().SetFormData(form).Post("/config/create")
	if err != nil {
		return err
	}
	// rclone answers with the parameters, the cloud token among them, when it refuses them
	logger.Info("when create config then", zap.Int("status", res.StatusCode()))
	if res.StatusCode() != 200 {
		return fmt.Errorf("create config failed")
	}

	return nil
}

// UpdateConfig sets keys of the remote name and keeps the others, its token among them.
// An empty value is how a key of ours is taken away.
func UpdateConfig(name string, parameters map[string]string) error {
	// as AppManagement does for the destinations: never a question, never a token refresh
	parameters["config_refresh_token"] = "false"
	dataStr, _ := json.Marshal(parameters)
	res, err := NewRestyClient().R().SetFormData(map[string]string{
		"name":       name,
		"parameters": string(dataStr),
		"opt":        `{"nonInteractive": true}`,
	}).Post("/config/update")
	if err != nil {
		return err
	}
	if res.StatusCode() != 200 {
		logger.Info("when update config then", zap.Int("status", res.StatusCode()))
		return fmt.Errorf("update config failed")
	}
	return nil
}

func GetConfigByName(name string) (map[string]string, error) {

	res, err := NewRestyClient().R().SetFormData(map[string]string{
		"name": name,
	}).Post("/config/get")
	if err != nil {
		return nil, err
	}
	if res.StatusCode() != 200 {
		return nil, fmt.Errorf("create config failed")
	}
	var result map[string]string
	json.Unmarshal(res.Body(), &result)
	return result, nil
}
func GetAllConfigName() (RemotesResult, error) {
	var result RemotesResult
	res, err := NewRestyClient().R().SetFormData(map[string]string{}).Post("/config/listremotes")
	if err != nil {
		return result, err
	}
	if res.StatusCode() != 200 {
		return result, fmt.Errorf("get config failed")
	}

	json.Unmarshal(res.Body(), &result)
	return result, nil
}
func DeleteConfigByName(name string) error {
	res, err := NewRestyClient().R().SetFormData(map[string]string{
		"name": name,
	}).Post("/config/delete")
	if err != nil {
		return err
	}
	if res.StatusCode() != 200 {
		return fmt.Errorf("delete config failed")
	}
	return nil
}
