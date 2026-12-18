package v1

import (
	"strings"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/ReCasaOS/CasaOS/drivers/dropbox"
	"github.com/ReCasaOS/CasaOS/drivers/google_drive"
	"github.com/ReCasaOS/CasaOS/drivers/onedrive"
	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/utils/common_err"
	"github.com/ReCasaOS/CasaOS/pkg/utils/httper"
	"github.com/ReCasaOS/CasaOS/service"
	"github.com/labstack/echo/v4"
	"go.uber.org/zap"
)

func ListStorages(ctx echo.Context) error {
	r, err := service.MyService.Storage().GetStorages()
	if err != nil {
		return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SERVICE_ERROR, Message: common_err.GetMsg(common_err.SERVICE_ERROR), Data: err.Error()})
	}
	// the "Shared with me" of a Google Drive (CasaOS#372) is found by its folder, not by what
	// rclone says it mounted there: a remote changed on the fly may carry another name
	sharedOf, _ := sharedMountPoints() // what could be read: the list is only shown

	for i := 0; i < len(r.MountPoints); i++ {
		if remote, ok := sharedOf[r.MountPoints[i].MountPoint]; ok {
			r.MountPoints[i].Icon, r.MountPoints[i].Name, r.MountPoints[i].Backend, r.MountPoints[i].Shared = google_drive.ICONURL, remote["username"], "drive", true
			continue
		}
		dataMap, err := service.MyService.Storage().GetConfigByName(r.MountPoints[i].Fs)
		if err != nil {
			logger.Error("GetConfigByName", zap.Any("err", err))
			continue
		}
		if dataMap["type"] == "drive" {
			r.MountPoints[i].Icon = google_drive.ICONURL
		}
		if dataMap["type"] == "dropbox" {
			r.MountPoints[i].Icon = dropbox.ICONURL
		}
		if dataMap["type"] == "onedrive" {
			r.MountPoints[i].Icon = onedrive.ICONURL
		}
		r.MountPoints[i].Name = dataMap["username"]
		r.MountPoints[i].Backend = dataMap["type"]
	}
	list := []httper.MountPoint{}

	for _, v := range r.MountPoints {
		list = append(list, httper.MountPoint(v))
	}

	return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: list})
}

func UmountStorage(ctx echo.Context) error {
	json := make(map[string]string)
	ctx.Bind(&json)
	mountPoint := json["mount_point"]
	if mountPoint == "" {
		return ctx.JSON(common_err.CLIENT_ERROR, model.Result{Success: common_err.CLIENT_ERROR, Message: common_err.GetMsg(common_err.CLIENT_ERROR), Data: "mount_point is empty"})
	}
	name := strings.ReplaceAll(mountPoint, "/mnt/", "")
	cloudSharedMu.Lock()
	defer cloudSharedMu.Unlock()
	// a "Shared with me" is hidden, not ejected: its drive would mount it again at the next start
	sharedOf, err := sharedMountPoints()
	if err != nil {
		return ctx.JSON(common_err.SERVICE_ERROR, model.Result{Success: common_err.SERVICE_ERROR, Message: common_err.GetMsg(common_err.SERVICE_ERROR), Data: "could not read the drives: " + err.Error()})
	}
	if _, ok := sharedOf[mountPoint]; ok {
		return ctx.JSON(common_err.CLIENT_ERROR, model.Result{Success: common_err.CLIENT_ERROR, Message: common_err.GetMsg(common_err.CLIENT_ERROR), Data: "this is the \"Shared with me\" of a drive: hide it with PUT /v1/cloud/shared"})
	}
	// the "Shared with me" of the drive goes with it: without its remote, nothing could mount it again
	// unread, the drive may have a view that would be left mounted without its remote
	remote, err := service.MyService.Storage().GetConfigByName(name)
	if err != nil {
		return ctx.JSON(common_err.SERVICE_ERROR, model.Result{Success: common_err.SERVICE_ERROR, Message: common_err.GetMsg(common_err.SERVICE_ERROR), Data: "could not read the drive: " + err.Error()})
	}
	shared := service.SharedMountPointOf(name, remote)
	if shared == "" && remote["type"] == "drive" {
		// a view left mounted without its key goes with its drive too
		leftOver, err := leftOverView(name, "/mnt/"+name+"_shared")
		if err != nil {
			return ctx.JSON(common_err.SERVICE_ERROR, model.Result{Success: common_err.SERVICE_ERROR, Message: common_err.GetMsg(common_err.SERVICE_ERROR), Data: "could not list the mounts: " + err.Error()})
		}
		if leftOver {
			shared = "/mnt/" + name + "_shared"
		}
	}
	sharedUnmounted := false
	if shared != "" {
		if err := service.MyService.Storage().UnmountStorage(shared); err != nil {
			if mounted, listErr := service.IsCloudMounted(shared); mounted || listErr != nil {
				// kept whole: a section taken away under a mount left in place is not mounted again, nor removed
				return ctx.JSON(common_err.SERVICE_ERROR, model.Result{Success: common_err.SERVICE_ERROR, Message: common_err.GetMsg(common_err.SERVICE_ERROR), Data: "\"Shared with me\" is in use: " + err.Error()})
			}
		} else {
			sharedUnmounted = true
		}
	}
	err = service.MyService.Storage().UnmountStorage(mountPoint)
	if err != nil {
		// the drive stays: so does its "Shared with me"
		if sharedUnmounted {
			if remountErr := service.MyService.Storage().MountSharedWithMe(shared, name); remountErr != nil {
				logger.Error("the \"Shared with me\" of a drive still in use was not mounted again", zap.String("name", name), zap.Error(remountErr))
				return ctx.JSON(common_err.SERVICE_ERROR, model.Result{Success: common_err.SERVICE_ERROR, Message: common_err.GetMsg(common_err.SERVICE_ERROR),
					Data: err.Error() + `; its "Shared with me" was taken down and not mounted again (` + remountErr.Error() + `): show it again`})
			}
		}
		return ctx.JSON(common_err.SERVICE_ERROR, model.Result{Success: common_err.SERVICE_ERROR, Message: common_err.GetMsg(common_err.SERVICE_ERROR), Data: err.Error()})
	}
	service.MyService.Storage().DeleteConfigByName(name)
	return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: "success"})
}

func GetStorage(ctx echo.Context) error {
	// idStr := ctx.QueryParam("id")
	// id, err := strconv.Atoi(idStr)
	// if err != nil {
	// 	return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.CLIENT_ERROR, Message: common_err.GetMsg(common_err.CLIENT_ERROR), Data: err.Error()})
	// 	return
	// }
	// storage, err := service.MyService.Storage().GetStorageById(uint(id))
	// if err != nil {
	// 	return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SERVICE_ERROR, Message: common_err.GetMsg(common_err.SERVICE_ERROR), Data: err.Error()})
	// 	return
	// }
	// return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: storage})
	return nil
}
