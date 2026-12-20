package v1

import (
	"net/http"
	"strings"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/utils/common_err"
	"github.com/ReCasaOS/CasaOS/service"
	"github.com/labstack/echo/v4"
	"go.uber.org/zap"
)

// A Google Drive in Files shows My Drive only. Its "Shared with me" is a second entry,
// mounted from the same remote and token with rclone's shared_with_me (CasaOS#372),
// read only: its files belong to other people. The remote keeps where it is mounted
// (service.SharedMountPointKey), so it is mounted again at start and after a sign-in.

// cloudSharedMu is the lock of the "Shared with me" views, shared with the start.
var cloudSharedMu = &service.CloudSharedMu

// checkAndMountLocked mounts the remote name and its "Shared with me" again, as the start does.
func checkAndMountLocked(name string) error {
	cloudSharedMu.Lock()
	defer cloudSharedMu.Unlock()
	return service.MyService.Storage().CheckAndMountByName(name)
}

// leftOverView says whether the view of the remote name is mounted at sharedMountPoint while its key is
// empty: a show that could neither save the key nor unmount. rclone names a remote changed on the fly
// "<name>{…}", so another remote's mount of that folder is not taken for it.
func leftOverView(name, sharedMountPoint string) (bool, error) {
	mounts, err := service.MyService.Storage().GetStorages()
	if err != nil {
		return false, err
	}
	for _, m := range mounts.MountPoints {
		if m.MountPoint == sharedMountPoint && strings.HasPrefix(m.Fs, name+"{") {
			return true, nil
		}
	}
	return false, nil
}

// sharedMountPoints are the folders the "Shared with me" of the Google Drives are mounted at, with their remote;
// an error when a remote cannot be read, so which folders are views is not known.
func sharedMountPoints() (map[string]map[string]string, error) {
	shared := map[string]map[string]string{}
	remotes, err := service.MyService.Storage().GetConfig()
	if err != nil {
		return shared, err
	}
	for _, name := range remotes.Remotes {
		remote, err := service.MyService.Storage().GetConfigByName(name)
		if err != nil {
			return shared, err
		}
		if mountPoint := service.SharedMountPointOf(name, remote); mountPoint != "" {
			shared[mountPoint] = remote
		}
	}
	return shared, nil
}

// PutCloudShared shows or hides the "Shared with me" of a Google Drive of Files:
// {"mount_point": "/mnt/<the drive's remote>", "shown": true}.
func PutCloudShared(ctx echo.Context) error {
	var request struct {
		MountPoint string `json:"mount_point"`
		Shown      bool   `json:"shown"`
	}
	bad := func(message string) error {
		return ctx.JSON(http.StatusBadRequest, model.Result{Success: common_err.CLIENT_ERROR, Message: message, Data: message})
	}
	failed := func(message string, err error) error {
		return ctx.JSON(http.StatusInternalServerError, model.Result{Success: common_err.SERVICE_ERROR, Message: message + ": " + err.Error()})
	}
	if err := ctx.Bind(&request); err != nil {
		return bad(err.Error())
	}
	name := strings.TrimPrefix(request.MountPoint, "/mnt/")
	if mountPoint, err := cloudMountPoint(name); err != nil || mountPoint != request.MountPoint {
		return bad("mount_point is the folder of a drive of Files, under /mnt")
	}
	cloudSharedMu.Lock()
	defer cloudSharedMu.Unlock()
	storage := service.MyService.Storage()
	remote, err := storage.GetConfigByName(name)
	if err != nil || remote["type"] != "drive" || remote["mount_point"] != request.MountPoint {
		return bad("only a Google Drive of Files has a \"Shared with me\"")
	}
	// one plain name under /mnt, made here, never given by the caller
	sharedMountPoint, err := cloudMountPoint(name + "_shared")
	if err != nil {
		return bad(err.Error())
	}
	done := func() error {
		return ctx.JSON(http.StatusOK, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: map[string]any{"mount_point": sharedMountPoint, "shown": request.Shown}})
	}

	if !request.Shown {
		if remote[service.SharedMountPointKey] == "" {
			// not asked for, but maybe left mounted by a show that could not save nor undo: taken down here
			leftOver, err := leftOverView(name, sharedMountPoint)
			if err != nil {
				return failed("could not list the mounts", err)
			}
			if !leftOver {
				return done()
			}
		}
		if err := storage.UnmountStorage(sharedMountPoint); err != nil {
			if mounted, listErr := service.IsCloudMounted(sharedMountPoint); mounted || listErr != nil {
				// still mounted (a file open in it), or not known: the key stays, so it is still known and can be hidden again
				return failed("could not hide \"Shared with me\"", err)
			}
			// not mounted (a failed start): the key still goes, so it is not mounted again
			logger.Info("the \"Shared with me\" of a drive was not mounted", zap.String("name", name), zap.Error(err))
		}
		if err := storage.UpdateConfig(name, map[string]string{service.SharedMountPointKey: ""}); err != nil {
			return failed("could not save the drive", err)
		}
		return done()
	}

	if remote[service.SharedMountPointKey] == sharedMountPoint {
		// asked again: mount it if it is not (a failed start), as at start
		if err := storage.CheckAndMountByName(name); err != nil {
			return failed("could not mount \"Shared with me\"", err)
		}
		return done()
	}
	// this drive's view, left mounted by a show that could not save nor undo, only needs its key
	leftOver, err := leftOverView(name, sharedMountPoint)
	if err != nil {
		return failed("could not list the mounts", err)
	}
	if !leftOver {
		// a folder of another remote at that place is not taken over
		mounted, err := service.IsCloudMounted(sharedMountPoint)
		if err != nil {
			return failed("could not list the mounts", err)
		}
		if mounted {
			return bad(sharedMountPoint + " is already in use")
		}
		// mounted first, saved after: a view that did not mount is never asked for at the next start
		if err := storage.MountSharedWithMe(sharedMountPoint, name); err != nil {
			logger.Error("the \"Shared with me\" of a drive was not mounted", zap.String("name", name), zap.Error(err))
			return failed("could not mount \"Shared with me\"", err)
		}
	}
	if err := storage.UpdateConfig(name, map[string]string{service.SharedMountPointKey: sharedMountPoint}); err != nil {
		// not saved: unknown to the list and to the next start, so not left mounted
		if undo := storage.UnmountStorage(sharedMountPoint); undo != nil {
			logger.Error("a \"Shared with me\" that was not saved is still mounted", zap.String("name", name), zap.Error(undo))
		}
		return failed("could not save the drive", err)
	}
	return done()
}
