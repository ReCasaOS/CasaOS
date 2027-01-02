package v1

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/port"
	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/config"
	"github.com/ReCasaOS/CasaOS/pkg/gpustats"
	"github.com/ReCasaOS/CasaOS/pkg/utils"
	"github.com/ReCasaOS/CasaOS/pkg/utils/common_err"
	"github.com/ReCasaOS/CasaOS/pkg/utils/version"
	"github.com/ReCasaOS/CasaOS/service"
	"github.com/labstack/echo/v4"
	"github.com/tidwall/gjson"
)

// @Summary check version
// @Produce  application/json
// @Accept application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {string} string "ok"
// @Router /sys/version/check [get]
func GetSystemCheckVersion(ctx echo.Context) error {
	data := make(map[string]interface{}, 4)
	data["current_version"] = version.CurrentVersion()
	// image-managed: updated with the image, nothing to look up on the network (the field only then: the default answer is as it was)
	if config.ServerInfo.ImageManaged {
		data["image_managed"] = true
		data["need_update"] = false
		data["version"] = map[string]interface{}{}
		return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: data})
	}
	fresh := false
	// ?refresh=1 looks now, past the 20-minute cache ("check for updates"). The check is open to
	// anyone on the network: one look per half minute for the whole box, the cache otherwise.
	if ctx.QueryParam("refresh") != "" {
		now, last := time.Now().Unix(), lastVersionRefresh.Load()
		if now-last >= 30 && lastVersionRefresh.CompareAndSwap(last, now) {
			fresh = true
		}
	}
	// the last release, or on the pre-release channel a newer pre-release (version.prerelease)
	need, latestVersion := version.IsNeedUpdate(service.OfferedCasaosVersion(service.MyService.Casa(), fresh))
	if need {
		latestVersion.ChangeLog = service.ReleaseNotesSince(version.CurrentVersion(), latestVersion)
		// every release after the installed one up to the one offered, newest first; absent when the release list cannot say
		if releases := service.ReleasesSince(version.CurrentVersion(), latestVersion); len(releases) > 0 {
			data["releases"] = releases
		}
	}
	data["need_update"] = need
	data["version"] = latestVersion
	data["channel"] = service.UpdateChannel()
	return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: data})
}

// lastVersionRefresh is when a ?refresh=1 last went past the cache, in Unix seconds.
var lastVersionRefresh atomic.Int64

// @Summary 系统信息
// @Produce  application/json
// @Accept application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {string} string "ok"
// @Router /sys/update [post]
func SystemUpdate(ctx echo.Context) error {
	need, latestVersion := version.IsNeedUpdate(service.OfferedCasaosVersion(service.MyService.Casa(), false))
	if need {
		// a pre-release is installed by its own tag: the latest installer is the last release's
		update := service.MyService.System().UpdateSystemVersion
		if latestVersion.Prerelease {
			update = service.MyService.System().UpdateSystemRelease
		}
		if err := update(latestVersion.Version); err != nil {
			if errors.Is(err, service.ErrSystemMaintenanceBusy) {
				return ctx.JSON(http.StatusConflict, model.Result{Success: http.StatusConflict, Message: err.Error()})
			}
			return ctx.JSON(common_err.SERVICE_ERROR, model.Result{Success: common_err.SERVICE_ERROR, Message: err.Error()})
		}
	}
	return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS)})
}

// SystemUpdateCheck says whether the addresses the update on offer downloads from answer, and how
// fast (CasaOS#317): what the update window shows before Upgrade Now, which it never holds back.
//
// @Summary check the network before an update
// @Produce application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /sys/update/check [post]
func SystemUpdateCheck(ctx echo.Context) error {
	offered := service.OfferedCasaosVersion(service.MyService.Casa(), false)
	result := service.CheckUpdateNetwork(ctx.Request().Context(), offered.Version)
	return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: result})
}

// @Summary check for operating system package updates
// @Produce application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /sys/packages [get]
func GetSystemPackageUpdates(ctx echo.Context) error {
	updates, err := service.MyService.System().GetSystemPackageUpdates()
	if err != nil {
		if errors.Is(err, service.ErrSystemPackageUpdateRunning) {
			return ctx.JSON(http.StatusConflict, model.Result{
				Success: http.StatusConflict,
				Message: err.Error(),
				Data:    updates,
			})
		}
		return ctx.JSON(http.StatusInternalServerError, model.Result{
			Success: http.StatusInternalServerError,
			Message: err.Error(),
		})
	}
	return ctx.JSON(http.StatusOK, model.Result{
		Success: common_err.SUCCESS,
		Message: common_err.GetMsg(common_err.SUCCESS),
		Data:    updates,
	})
}

// @Summary start operating system package updates
// @Produce application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /sys/packages/update [post]
func StartSystemPackageUpdate(ctx echo.Context) error {
	status, err := service.MyService.System().StartSystemPackageUpdate()
	if err != nil {
		if errors.Is(err, service.ErrSystemPackageUpdateRunning) ||
			errors.Is(err, service.ErrSystemMaintenanceBusy) ||
			errors.Is(err, service.ErrSystemPackageNothingToUpdate) ||
			errors.Is(err, service.ErrSystemPackageTouchesDocker) ||
			errors.Is(err, service.ErrSystemPackageListChanged) {
			return ctx.JSON(http.StatusConflict, model.Result{
				Success: http.StatusConflict,
				Message: err.Error(),
				Data:    status,
			})
		}
		if errors.Is(err, service.ErrSystemPackageUpdatesUnsupported) {
			return ctx.JSON(http.StatusNotImplemented, model.Result{
				Success: http.StatusNotImplemented,
				Message: err.Error(),
				Data:    status,
			})
		}
		return ctx.JSON(http.StatusInternalServerError, model.Result{
			Success: http.StatusInternalServerError,
			Message: err.Error(),
			Data:    status,
		})
	}
	return ctx.JSON(http.StatusOK, model.Result{
		Success: common_err.SUCCESS,
		Message: common_err.GetMsg(common_err.SUCCESS),
		Data:    status,
	})
}

// @Summary get operating system package update status
// @Produce application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /sys/packages/update/status [get]
func GetSystemPackageUpdateStatus(ctx echo.Context) error {
	status := service.MyService.System().GetSystemPackageUpdateStatus()
	return ctx.JSON(http.StatusOK, model.Result{
		Success: common_err.SUCCESS,
		Message: common_err.GetMsg(common_err.SUCCESS),
		Data:    status,
	})
}

// @Summary list the running Docker containers, which an update of Docker stops
// @Produce application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /sys/docker/containers [get]
func GetSystemDockerContainers(ctx echo.Context) error {
	return ctx.JSON(http.StatusOK, model.Result{
		Success: common_err.SUCCESS,
		Message: common_err.GetMsg(common_err.SUCCESS),
		Data:    service.MyService.System().GetSystemDockerContainers(),
	})
}

// dockerUpdateRequest is the body of the start of an update of Docker: the id of the plan that
// the owner confirmed (see the check's docker.update.plan_id), and whether the owner said that the
// update may go ahead of a hold on Docker's packages (the check's docker.update.held), which is false
// when it is left out; and nothing else.
type dockerUpdateRequest struct {
	PlanID    string `json:"plan_id"`
	AllowHeld bool   `json:"allow_held"`
}

// @Summary update the Docker engine, to the plan the check offered
// @Produce application/json
// @Accept application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Failure 400 {object} model.Result "the body is not a plan_id"
// @Failure 409 {object} model.Result "refused: data.error_code says why"
// @Failure 501 {object} model.Result "this host cannot update packages"
// @Router /sys/docker/update [post]
func StartDockerUpdate(ctx echo.Context) error {
	var request dockerUpdateRequest
	decoder := json.NewDecoder(io.LimitReader(ctx.Request().Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || decoder.More() {
		return ctx.JSON(http.StatusBadRequest, model.Result{Success: http.StatusBadRequest, Message: `the body must be {"plan_id": "<64 hex digits>", "allow_held": true or false} and nothing else`})
	}

	status, err := service.MyService.System().StartDockerUpdate(request.PlanID, request.AllowHeld)
	if err != nil {
		var refusal *service.DockerUpdateRefusal
		switch {
		case errors.As(err, &refusal):
			// the reason is in the data as well as in the message: the page clears its own error
			// when it asks again
			if status.Error == "" {
				status.Error = refusal.Error()
			}
			if status.ErrorCode == "" {
				status.ErrorCode = refusal.Code
			}
			return ctx.JSON(http.StatusConflict, model.Result{Success: http.StatusConflict, Message: status.Error, Data: status})
		case errors.Is(err, service.ErrSystemPackageUpdatesUnsupported):
			if status.Error == "" {
				status.Error = err.Error()
			}
			if status.ErrorCode == "" {
				status.ErrorCode = service.DockerRefusalUnsupported
			}
			return ctx.JSON(http.StatusNotImplemented, model.Result{Success: http.StatusNotImplemented, Message: status.Error, Data: status})
		case errors.Is(err, service.ErrDockerUpdateBadPlanID):
			return ctx.JSON(http.StatusBadRequest, model.Result{Success: http.StatusBadRequest, Message: err.Error()})
		}
		return ctx.JSON(http.StatusInternalServerError, model.Result{Success: http.StatusInternalServerError, Message: err.Error(), Data: status})
	}
	return ctx.JSON(http.StatusOK, model.Result{
		Success: common_err.SUCCESS,
		Message: common_err.GetMsg(common_err.SUCCESS),
		Data:    status,
	})
}

// @Summary how the update of Docker is going, or how it went
// @Produce application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /sys/docker/update/status [get]
func GetDockerUpdateStatus(ctx echo.Context) error {
	return ctx.JSON(http.StatusOK, model.Result{
		Success: common_err.SUCCESS,
		Message: common_err.GetMsg(common_err.SUCCESS),
		Data:    service.MyService.System().DockerUpdateStatus(),
	})
}

// nvidiaToolkitRefused is the data of a refusal: the status, whose error_code is the refusal's code, and
// the names the refusal is about (the missing tools, the busy apps), never null.
type nvidiaToolkitRefused struct {
	service.NvidiaToolkitStatus
	RefusalDetail []string `json:"refusal_detail"`
}

// @Summary install the NVIDIA Container Toolkit, so that Docker can give the card to apps
// @Produce application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Failure 400 {object} model.Result "the body is not empty"
// @Failure 409 {object} model.Result "refused: data.error_code says why, data.refusal_detail what it is about"
// @Failure 501 {object} model.Result "this box cannot run the job"
// @Router /sys/nvidia-toolkit/install [post]
func StartNvidiaToolkit(ctx echo.Context) error {
	if n, _ := io.ReadFull(ctx.Request().Body, make([]byte, 1)); n > 0 {
		return ctx.JSON(http.StatusBadRequest, model.Result{Success: http.StatusBadRequest, Message: "the body must be empty"})
	}
	status, refusal, err := service.MyService.System().StartNvidiaToolkit(ctx.Request().Context())
	switch {
	case refusal != nil:
		code := http.StatusConflict
		if refusal.Code == service.NvidiaRefusalUnsupported {
			code = http.StatusNotImplemented
		}
		detail := refusal.Detail
		if detail == nil {
			detail = []string{}
		}
		return ctx.JSON(code, model.Result{Success: code, Message: "the NVIDIA toolkit job did not start: " + refusal.Code, Data: nvidiaToolkitRefused{status, detail}})
	case err != nil:
		return ctx.JSON(http.StatusInternalServerError, model.Result{Success: http.StatusInternalServerError, Message: err.Error(), Data: status})
	}
	return ctx.JSON(http.StatusOK, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: status})
}

// @Summary how the job that installs the NVIDIA Container Toolkit is going, or how it went
// @Produce application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /sys/nvidia-toolkit/status [get]
func GetNvidiaToolkitStatus(ctx echo.Context) error {
	return ctx.JSON(http.StatusOK, model.Result{
		Success: common_err.SUCCESS,
		Message: common_err.GetMsg(common_err.SUCCESS),
		Data:    service.MyService.System().NvidiaToolkitStatus(ctx.Request().Context()),
	})
}

// @Summary add Podman beside Docker
// @Produce application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Failure 409 {object} model.Result "refused: data.error_code says why"
// @Failure 501 {object} model.Result "not on this system"
// @Router /sys/podman/add [post]
func StartPodman(ctx echo.Context) error {
	status, refusal, err := service.MyService.System().StartPodman(ctx.Request().Context())
	switch {
	case refusal != "":
		code := http.StatusConflict
		if refusal == service.PodmanRefusalUnsupported {
			code = http.StatusNotImplemented
		}
		return ctx.JSON(code, model.Result{Success: code, Message: "the Podman job did not start: " + refusal, Data: status})
	case err != nil:
		return ctx.JSON(http.StatusInternalServerError, model.Result{Success: http.StatusInternalServerError, Message: err.Error(), Data: status})
	}
	return ctx.JSON(http.StatusOK, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: status})
}

// @Summary whether Podman can be added beside Docker, whether it was, and how the last run went
// @Produce application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /sys/podman/status [get]
func GetPodmanStatus(ctx echo.Context) error {
	return ctx.JSON(http.StatusOK, model.Result{
		Success: common_err.SUCCESS,
		Message: common_err.GetMsg(common_err.SUCCESS),
		Data:    service.MyService.System().PodmanStatus(ctx.Request().Context()),
	})
}

// @Summary the operating system, and how long its security updates last
// @Produce application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /sys/os [get]
func GetSystemOS(ctx echo.Context) error {
	return ctx.JSON(http.StatusOK, model.Result{
		Success: common_err.SUCCESS,
		Message: common_err.GetMsg(common_err.SUCCESS),
		Data:    service.MyService.System().GetSystemOS(),
	})
}

// @Summary  whether this machine could be upgraded to the next release of its operating system
// @Description A report that only reads the machine: the state (ready, attention, blocked, latest, unsupported), the checks by code with their severity, and the same as plain text. It takes up to twenty seconds.
// @Produce  application/json
// @Accept application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /sys/os/readiness [get]
func GetSystemOSReadiness(ctx echo.Context) error {
	// the answer is about the box as it is now: nothing is kept
	ctx.Response().Header().Set(echo.HeaderCacheControl, "no-store")
	return ctx.JSON(http.StatusOK, model.Result{
		Success: common_err.SUCCESS,
		Message: common_err.GetMsg(common_err.SUCCESS),
		Data:    service.MyService.System().GetSystemOSReadiness(),
	})
}

// @Summary  get logs
// @Produce  application/json
// @Accept application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {string} string "ok"
// @Router /sys/error/logs [get]
func GetCasaOSErrorLogs(ctx echo.Context) error {
	line, _ := strconv.Atoi(utils.DefaultQuery(ctx, "line", "100"))
	return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: service.MyService.System().GetCasaOSLogs(line)})
}

// 系统配置
func GetSystemConfigDebug(ctx echo.Context) error {
	array := service.MyService.System().GetSystemConfigDebug()
	disk := service.MyService.System().GetDiskInfo()
	sys := service.MyService.System().GetSysInfo()
	latestVersion := service.MyService.Casa().GetCasaosVersion()
	var bugContent string = fmt.Sprintf(`
	 - OS: %s
	 - CasaOS Version: %s
	 - Disk Total: %v 
	 - Disk Used: %v 
	 - System Info: %s
	 - Remote Version: %s
	 - Browser: $Browser$ 
	 - Version: $Version$
`, sys.OS, version.CurrentVersion(), disk.Total>>20, disk.Used>>20, array, latestVersion.Version)

	//	array = append(array, fmt.Sprintf("disk,total:%v,used:%v,UsedPercent:%v", disk.Total>>20, disk.Used>>20, disk.UsedPercent))

	return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: bugContent})
}

// @Summary get casaos server port
// @Produce  application/json
// @Accept application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {string} string "ok"
// @Router /sys/port [get]
func GetCasaOSPort(ctx echo.Context) error {
	return ctx.JSON(common_err.SUCCESS,
		model.Result{
			Success: common_err.SUCCESS,
			Message: common_err.GetMsg(common_err.SUCCESS),
			Data:    config.ServerInfo.HttpPort,
		})
}

// exitCore ends the core: os.Exit, and a test's own in its place.
var exitCore = os.Exit

// stopFileOperations stops the running copy before the core ends, and a test's own in its place.
var stopFileOperations = service.StopFileOperations

// @Summary active killing casaos
// @Produce  application/json
// @Accept application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {string} string "ok"
// @Router /sys/stop [post]
func PostKillCasaOS(ctx echo.Context) error {
	// os.Exit does not go through the handler of main.go that ends the plan of the upgrade of the operating system that is being
	// made (it cancels the job, and waits for it to remove the directory it made in /var/tmp), and the loop that looks at an
	// upgrade that is open (it waits for the look that is being made, so that no unit is started by a core that is going): this
	// does the same first, so that a restart asked for here ends them as a signal does; and so for the copy that runs, whose
	// temporary file would stay on the disk (CasaOS#364)
	service.MyService.System().StopSystemOSUpgradeSettle(service.OSPlanStopWait)
	service.MyService.System().StopSystemOSPlan(service.OSPlanStopWait)
	stopFileOperations(service.FileOperationsStopWait)
	exitCore(0)
	return nil
}

// @Summary get system hardware info
// @Produce  application/json
// @Accept application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {string} string "ok"
// @Router /sys/hardware/info [get]
func GetSystemHardwareInfo(ctx echo.Context) error {
	data := make(map[string]string, 1)
	data["drive_model"] = service.MyService.System().GetDeviceTree()
	data["arch"] = runtime.GOARCH

	if cpu := service.MyService.System().GetCpuInfo(); len(cpu) > 0 {
		return ctx.JSON(common_err.SUCCESS,
			model.Result{
				Success: common_err.SUCCESS,
				Message: common_err.GetMsg(common_err.SUCCESS),
				Data:    data,
			})
	}
	return nil
}

// @Summary system utilization
// @Produce  application/json
// @Accept application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {string} string "ok"
// @Router /sys/utilization [get]
func GetSystemUtilization(ctx echo.Context) error {
	data := make(map[string]interface{})
	cpu := service.MyService.System().GetCpuPercent()
	num := service.MyService.System().GetCpuCoreNum()
	cpuModel := "arm"
	if cpu := service.MyService.System().GetCpuInfo(); len(cpu) > 0 {
		if strings.Count(strings.ToLower(strings.TrimSpace(cpu[0].ModelName)), "intel") > 0 {
			cpuModel = "intel"
		} else if strings.Count(strings.ToLower(strings.TrimSpace(cpu[0].ModelName)), "amd") > 0 {
			cpuModel = "amd"
		}
	}
	cpuData := CPUPayload(cpu, service.MyService.System().GetCpuPercentPerCore(), num,
		service.MyService.System().GetCPUTemperature(), service.MyService.System().GetCPUPower(),
		service.MyService.System().GetCPUFrequency(), cpuModel)

	data["cpu"] = cpuData
	data["mem"] = service.MyService.System().GetMemInfo()
	AddGPU(data, "gpu")

	// 拼装网络信息
	netList := service.MyService.System().GetNetInfo()
	newNet := []model.IOCountersStat{}
	nets := service.MyService.System().GetNet(true)
	for _, n := range netList {
		for _, netCardName := range nets {
			if n.Name == netCardName {
				item := model.IOCountersFrom(n)
				item.State = strings.TrimSpace(service.MyService.System().GetNetState(n.Name))
				item.Time = time.Now().Unix()
				newNet = append(newNet, item)
				break
			}
		}
	}
	service.MarkDefaultRoute(newNet)

	data["net"] = newNet
	systemMap := service.MyService.Notify().GetSystemTempMap()
	systemMap.Range(func(key, value interface{}) bool {
		data[key.(string)] = value
		return true
	})
	return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: data})
}

// @Summary get cpu info
// @Produce  application/json
// @Accept application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {string} string "ok"
// @Router /sys/cpu [get]
func GetSystemCupInfo(ctx echo.Context) error {
	cpu := service.MyService.System().GetCpuPercent()
	num := service.MyService.System().GetCpuCoreNum()
	data := make(map[string]interface{})
	data["percent"] = cpu
	data["num"] = num
	return ctx.JSON(http.StatusOK, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: data})
}

// @Summary get mem info
// @Produce  application/json
// @Accept application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {string} string "ok"
// @Router /sys/mem [get]
func GetSystemMemInfo(ctx echo.Context) error {
	mem := service.MyService.System().GetMemInfo()
	return ctx.JSON(http.StatusOK, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: mem})
}

// @Summary get disk info
// @Produce  application/json
// @Accept application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {string} string "ok"
// @Router /sys/disk [get]
func GetSystemDiskInfo(ctx echo.Context) error {
	disk := service.MyService.System().GetDiskInfo()
	return ctx.JSON(http.StatusOK, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: disk})
}

// @Summary get Net info
// @Produce  application/json
// @Accept application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {string} string "ok"
// @Router /sys/net [get]
func GetSystemNetInfo(ctx echo.Context) error {
	netList := service.MyService.System().GetNetInfo()
	newNet := []model.IOCountersStat{}
	for _, n := range netList {
		for _, netCardName := range service.MyService.System().GetNet(true) {
			if n.Name == netCardName {
				item := model.IOCountersFrom(n)
				item.State = strings.TrimSpace(service.MyService.System().GetNetState(n.Name))
				item.Time = time.Now().Unix()
				newNet = append(newNet, item)
				break
			}
		}
	}
	service.MarkDefaultRoute(newNet)

	return ctx.JSON(http.StatusOK, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: newNet})
}

// GetSystemProxy answers the dashboard's "add a link" panel: does the address
// the owner typed answer? It says the status the address answered with and
// nothing else. It used to relay the whole response, through CasaOS-Common's
// HTTP helpers, which add the internal secret to a request aimed at loopback: any
// signed-in account could read a service's private routes as the box itself. The
// request goes out on a plain client, without the secret, and the body stays here.
func GetSystemProxy(ctx echo.Context) error {
	target, err := url.Parse(ctx.QueryParam("url"))
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Hostname() == "" {
		return ctx.JSON(http.StatusBadRequest, model.Result{Success: common_err.INVALID_PARAMS, Message: common_err.GetMsg(common_err.INVALID_PARAMS)})
	}

	request, err := http.NewRequestWithContext(ctx.Request().Context(), http.MethodGet, target.String(), nil)
	if err != nil {
		return ctx.JSON(http.StatusBadRequest, model.Result{Success: common_err.INVALID_PARAMS, Message: err.Error()})
	}

	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(request)
	if err != nil {
		return ctx.JSON(http.StatusInternalServerError, model.Result{Success: common_err.SERVICE_ERROR, Message: err.Error()})
	}
	defer resp.Body.Close()

	return ctx.NoContent(resp.StatusCode)
}

func PutSystemState(ctx echo.Context) error {
	state := ctx.Param("state")
	var err error
	if strings.ToLower(state) == "off" {
		err = service.MyService.System().SystemShutdown()
	} else if strings.ToLower(state) == "restart" {
		err = service.MyService.System().SystemReboot()
	}
	if err != nil {
		// an upgrade of the operating system that works on the machine keeps the owner's restart and shutdown away: a refusal, with its code
		var refusal *service.OSUpgradeRefusal
		if errors.As(err, &refusal) {
			return osUpgradeFailed(ctx, err)
		}
		return ctx.JSON(http.StatusInternalServerError, model.Result{
			Success: common_err.SERVICE_ERROR,
			Message: err.Error(),
		})
	}
	return ctx.JSON(http.StatusOK, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: "The operation will be completed shortly."})
}

// @Summary 获取一个可用端口
// @Produce  application/json
// @Accept application/json
// @Tags app
// @Param  type query string true "端口类型 udp/tcp"
// @Security ApiKeyAuth
// @Success 200 {string} string "ok"
// @Router /app/getport [get]
func GetPort(ctx echo.Context) error {
	t := utils.DefaultQuery(ctx, "type", "tcp")
	// any other type is never available, and the loop below never ended
	if t != "tcp" && t != "udp" {
		return ctx.JSON(http.StatusBadRequest, &model.Result{Success: common_err.INVALID_PARAMS, Message: "type must be tcp or udp"})
	}
	var p int
	ok := true
	for ok {
		p, _ = port.GetAvailablePort(t)
		ok = !port.IsPortAvailable(p, t)
	}
	// @tiger 这里最好封装成 {'port': ...} 的形式，来体现出参的上下文
	return ctx.JSON(common_err.SUCCESS, &model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: p})
}

// @Summary 检查端口是否可用
// @Produce  application/json
// @Accept application/json
// @Tags app
// @Param  port path int true "端口号"
// @Param  type query string true "端口类型 udp/tcp"
// @Security ApiKeyAuth
// @Success 200 {string} string "ok"
// @Router /app/check/{port} [get]
func PortCheck(ctx echo.Context) error {
	p, _ := strconv.Atoi(ctx.Param("port"))
	t := utils.DefaultQuery(ctx, "type", "tcp")
	return ctx.JSON(common_err.SUCCESS, &model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: port.IsPortAvailable(p, t)})
}

func GetSystemEntry(ctx echo.Context) error {
	entry := service.MyService.System().GetSystemEntry()
	str := json.RawMessage(entry)
	if !gjson.ValidBytes(str) {
		return ctx.JSON(http.StatusInternalServerError, model.Result{Success: common_err.SERVICE_ERROR, Message: entry, Data: json.RawMessage("[]")})
	}
	return ctx.JSON(http.StatusOK, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: str})
}

// GetUpdateChannel answers the update channel of the box: release or prerelease.
//
// @Summary update channel
// @Produce application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /sys/update-channel [get]
func GetUpdateChannel(ctx echo.Context) error {
	return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: map[string]string{"channel": service.UpdateChannel()}})
}

// PutUpdateChannel sets {channel}: "release", or "prerelease" to be offered a pre-release
// newer than the last release when updating by hand. The night's automatic update installs
// releases only, whatever the channel. Anything else is a 400.
//
// @Summary set the update channel
// @Accept application/json
// @Produce application/json
// @Tags sys
// @Security ApiKeyAuth
// @Success 200 {object} model.Result
// @Router /sys/update-channel [put]
func PutUpdateChannel(ctx echo.Context) error {
	var body struct {
		Channel string `json:"channel"`
	}
	if err := ctx.Bind(&body); err != nil {
		return ctx.JSON(http.StatusBadRequest, model.Result{Success: common_err.CLIENT_ERROR, Message: err.Error()})
	}
	if err := service.SetUpdateChannel(body.Channel); err != nil {
		if errors.Is(err, service.ErrUnknownChannel) {
			return ctx.JSON(http.StatusBadRequest, model.Result{Success: common_err.CLIENT_ERROR, Message: err.Error()})
		}
		return ctx.JSON(http.StatusInternalServerError, model.Result{Success: common_err.SERVICE_ERROR, Message: err.Error()})
	}
	return GetUpdateChannel(ctx)
}

// AddGPU sets m[key] to the graphics cards as the GPU service last read them; nothing when there is none.
// Shared by the utilization route and the event; the cards stay values (SendNotify marshals them).
func AddGPU(m map[string]interface{}, key string) {
	if cards := gpustats.Default.Latest(); len(cards) > 0 {
		m[key] = cards
	}
}

// CPUPayload is the cpu block of the utilization, shared by the route and the event; per_core is left out when unknown.
func CPUPayload(percent float64, perCore []float64, num int, temperature int, power map[string]string, freq int, model string) map[string]interface{} {
	d := map[string]interface{}{"percent": percent, "num": num, "temperature": temperature, "power": power, "freq": freq, "model": model}
	if len(perCore) > 0 {
		d["per_core"] = perCore
	}
	return d
}
