//go:generate bash -c "mkdir -p codegen && go run github.com/deepmap/oapi-codegen/cmd/oapi-codegen@v1.12.4 -generate types,server,spec -package codegen api/casaos/openapi.yaml > codegen/casaos_api.go"
//go:generate bash -c "mkdir -p codegen/message_bus && go run github.com/deepmap/oapi-codegen/cmd/oapi-codegen@v1.12.4 -generate types,client -package message_bus https://raw.githubusercontent.com/ReCasaOS/CasaOS-MessageBus/v0.4.19/api/message_bus/openapi.yaml > codegen/message_bus/api.go"
package main

import (
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/model"
	"github.com/ReCasaOS/CasaOS-Common/pkg/stats"
	"github.com/ReCasaOS/CasaOS-Common/utils/command"
	"github.com/ReCasaOS/CasaOS-Common/utils/constants"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"

	util_http "github.com/ReCasaOS/CasaOS-Common/utils/http"

	_ "github.com/ReCasaOS/CasaOS/boot" // (runs `casaos module ...` before the other packages are initialised)
	"github.com/ReCasaOS/CasaOS/common"
	"github.com/ReCasaOS/CasaOS/pkg/alerts"
	"github.com/ReCasaOS/CasaOS/pkg/apiwidgets"
	"github.com/ReCasaOS/CasaOS/pkg/autoupdate"
	"github.com/ReCasaOS/CasaOS/pkg/cache"
	"github.com/ReCasaOS/CasaOS/pkg/config"
	"github.com/ReCasaOS/CasaOS/pkg/fileroots"
	"github.com/ReCasaOS/CasaOS/pkg/fleet"
	"github.com/ReCasaOS/CasaOS/pkg/gpustats"
	"github.com/ReCasaOS/CasaOS/pkg/hoststats"
	"github.com/ReCasaOS/CasaOS/pkg/hwmon"
	"github.com/ReCasaOS/CasaOS/pkg/ipv4conf"
	"github.com/ReCasaOS/CasaOS/pkg/modulecmd"
	"github.com/ReCasaOS/CasaOS/pkg/monitors"
	"github.com/ReCasaOS/CasaOS/pkg/netcheck"
	"github.com/ReCasaOS/CasaOS/pkg/podmancmd"
	"github.com/ReCasaOS/CasaOS/pkg/share"
	"github.com/ReCasaOS/CasaOS/pkg/sqlite"
	"github.com/ReCasaOS/CasaOS/pkg/telemetry"
	"github.com/ReCasaOS/CasaOS/pkg/trash"
	"github.com/ReCasaOS/CasaOS/pkg/utils/file"
	"github.com/ReCasaOS/CasaOS/pkg/utils/httper"
	"github.com/ReCasaOS/CasaOS/pkg/utils/version"
	"github.com/ReCasaOS/CasaOS/route"
	"github.com/ReCasaOS/CasaOS/service"
	"github.com/coreos/go-systemd/daemon"
	"github.com/shirou/gopsutil/v3/host"
	"go.uber.org/zap"

	"github.com/robfig/cron/v3"
	"gorm.io/gorm"
)

const LOCALHOST = "127.0.0.1"

var sqliteDB *gorm.DB

var (
	commit = "private build"
	date   = "private build"

	//go:embed api/casaos/openapi.yaml
	_docYAML string

	//go:embed build/sysroot/etc/casaos/casaos.conf.sample
	_confSample string

	configFlag  = flag.String("c", "", "config address")
	dbFlag      = flag.String("db", "", "db path")
	versionFlag = flag.Bool("v", false, "version")
)

func init() {
	// "casaos module ..." is the module assistant: it runs and ends the process before the core reads a flag, opens a log or a database
	if rest, ok := modulecmd.Dispatch(os.Args); ok {
		os.Exit(modulecmd.Run(rest, modulecmd.Production()))
	}
	// and so is "casaos podman ...", which adds Podman beside Docker or takes it away
	if rest, ok := podmancmd.Dispatch(os.Args); ok {
		os.Exit(podmancmd.Run(rest))
	}
	// and "casaos network ...", the trial of a card's IPv4 address: the backup timer of a trial runs "casaos network revert <id>"
	if rest, ok := ipv4conf.Dispatch(os.Args); ok {
		os.Exit(ipv4conf.Run(rest))
	}
	flag.Parse()
	if *versionFlag {
		fmt.Println("v" + common.VERSION)
		return
	}

	println("git commit:", commit)
	println("build date:", date)

	config.InitSetup(*configFlag, _confSample)
	httper.UseRcloneSocketFromEnv()

	logger.LogInit(config.AppInfo.LogPath, config.AppInfo.LogSaveName, config.AppInfo.LogFileExt)
	if len(*dbFlag) == 0 {
		*dbFlag = config.AppInfo.DBPath + "/db"
	}

	// [file] ManagementRoots. Not usable → the file API refuses every path (fail
	// closed, never silently unconfined; the dashboard still starts). A root not
	// there yet (disk not mounted) → its paths refused until it is.
	roots, err := fileroots.Parse(config.FileSettingInfo.ManagementRoots)
	if err == nil {
		fileroots.Default, err = fileroots.Open(roots)
	}
	if err != nil {
		logger.Error("the managed file roots are not usable: the file API refuses every path", zap.Error(err))
		fileroots.Default = fileroots.Refusing(err)
	} else {
		for root, problem := range fileroots.Default.Unavailable() {
			logger.Warn("a managed file root cannot be opened: its paths are refused until it can", zap.String("root", root), zap.Error(problem))
		}
	}

	// [file] TrustedLinks: filled once with the links root owns at /DATA, then read
	if err := config.FillTrustedLinks(filepath.Join(config.AppInfo.DBPath, "file-trusted-links.filled"), func() []string { return fileroots.RootLinks("/DATA") }); err != nil {
		logger.Error("[file] TrustedLinks could not be filled", zap.Error(err))
	}
	if links, err := fileroots.Parse(config.FileSettingInfo.TrustedLinks); err != nil {
		logger.Error("[file] TrustedLinks is not usable: the owner's file writes follow no link", zap.Error(err))
	} else {
		fileroots.TrustedLinks = links
	}

	sqliteDB = sqlite.GetDb(*dbFlag)

	service.MyService = service.NewService(sqliteDB, config.CommonInfo.RuntimePath)

	if err := service.MyService.Shares().MergeDuplicateShares(); err != nil {
		logger.Error("failed to merge duplicate shares", zap.Error(err))
	}

	apiwidgets.Default.StartHistory(config.AppInfo.DBPath)
	defer apiwidgets.Default.StopHistory()
	service.Cache = cache.Init()

	service.GetCPUThermalZone()

	route.InitFunction()

	//service.MyService.System().GenreateSystemEntry()
	///
	//service.MountLists = make(map[string]*mountlib.MountPoint)
	//configfile.Install()
}

// @title casaOS API
// @version 1.0.0
// @contact.name lauren.pan
// @contact.url https://www.zimaboard.com
// @contact.email lauren.pan@icewhale.org
// @description casaOS v1版本api
// @host 192.168.2.217:8089
// @securityDefinitions.apikey ApiKeyAuth
// @in header
// @name Authorization
// @BasePath /v1
func main() {
	if *versionFlag {
		return
	}

	// A trial of a card's IPv4 address that is still open when the core starts was never kept: the core or the machine
	// restarted during it. The old setting comes back now, before anything waits on the network (CasaOS#387).
	ipv4conf.Default.Busy = func() (string, bool) { return service.MyService.System().MaintenanceReason() }
	go ipv4conf.Default.RecoverAtStart(context.Background())

	// The plan of the upgrade of the operating system makes a directory in /var/tmp and removes it when it ends. The one that a
	// core did not live to end left its directory behind: those older than ten minutes are removed now, and the end of this
	// core removes the one it has.
	removed, err := service.RemoveStaleOSPlanDirs()
	if err != nil {
		logger.Error("the directories of plans that did not end could not all be removed", zap.Error(err), zap.Strings("removed", removed))
	} else if len(removed) > 0 {
		logger.Info("removed the directories of plans that did not end", zap.Strings("removed", removed))
	}
	go stopThePlanWhenTheCoreIsToldToStop()

	// smb.conf owned by the host: smb.casa.conf is regenerated from the share
	// database at every start (an image-built host may start with a fresh /etc)
	if v := strings.TrimSpace(config.ServerInfo.SambaMainConfig); v != "" && !strings.EqualFold(v, "managed") && !service.SambaMainConfigExternal() {
		logger.Warn("[server] SambaMainConfig is neither managed nor external: taken as managed, so CasaOS writes smb.conf", zap.String("value", v))
	}
	if service.SambaMainConfigExternal() {
		if err := service.MyService.Shares().UpdateConfigFile(); err != nil {
			logger.Error("the share configuration could not be regenerated", zap.Error(err))
		}
	} else if err := service.MyService.Shares().SyncGuestMapping(); err != nil {
		// smb.conf of CasaOS': only its guest mapping line is put back in step, so
		// a host an earlier release left on "never" next to guest shares
		// (CasaOS#283) is fixed by the update alone
		logger.Error("the samba guest mapping could not be put back in step", zap.Error(err))
	}

	// The installer's --no-telemetry leaves a marker: fold it into
	// telemetry.json before the API serves and before the first check. If it
	// cannot be folded, the checks do not start: an opt-out is never lost.
	// the statistics read the installed modules from the list the Modules page shows
	telemetry.Default.ListModules = func() (telemetry.Modules, error) {
		list, err := service.MyService.System().ListSystemModules()
		if err != nil {
			return telemetry.Modules{}, err
		}
		known, installed, catalogue := list.Statistics()
		return telemetry.Modules{Known: known, Installed: installed, Catalogue: catalogue}, nil
	}
	if err := telemetry.Default.ApplyOffMarker(); err != nil {
		logger.Error("anonymous statistics stay off: cannot apply the telemetry-off marker", zap.Error(err))
	} else {
		go telemetry.Default.Run(context.Background())
	}
	// Push alerts end with the dashboard's address, look for a newer release
	// with the update button's own check while automatic updates are off, and
	// hear from automatic updates how each attempt ended: set before those
	// settle the attempt that restarted the core.
	alerts.Default.Address = dashboardAddress
	alerts.Default.MasterLink = fleet.Default.MemberLink
	// image-managed: no release to look up, no OS support to report (the image owns both)
	if !config.ServerInfo.ImageManaged {
		alerts.Default.Latest = func() string { return service.MyService.Casa().GetCasaosVersion().Version }
	}
	alerts.Default.AutoUpdates = func() bool { return autoupdate.Default.Status().Enabled }
	autoupdate.Default.Notify = alerts.Default.AutoUpdate
	// The update of Docker stops every container, and each app's watch says so: those events are
	// dropped while it runs and for ten minutes after. When a run ends the owner is told once, from
	// the run's own log and systemd, so with the dashboard closed and across a restart of the core:
	// the alerts look when the core starts (a run that ended or goes on) and when the button
	// starts a run. Set before Run, which starts the first look.
	alerts.Default.Muted = func() bool {
		system := service.MyService.System()
		// an upgrade of the operating system stops and starts the containers as well, for as long as it holds the machine and ten
		// minutes after it lets go of it
		return system.DockerUpdateMuted() || system.OSUpgradeMuted()
	}
	alerts.Default.LastDockerRun = lastDockerRun
	alerts.Default.CPUTemperature = func() int { return hwmon.CPUCelsius("/sys/class/hwmon", "/sys/class/thermal") }
	service.MyService.System().OnDockerUpdateQueued(alerts.Default.WatchDockerUpdate)
	// What became of an upgrade of the operating system, and that it waits for the owner, is told through the same alerts, once for
	// each thing (the core keeps its own record, which survives a restart). Set before the loop that looks at the upgrade starts.
	service.MyService.System().SetOSUpgradeNotifier(func(key, sentence string) { alerts.Default.OSUpgradeNotice(key, sentence) })
	// An operating system whose security updates are about to end, or have ended, is told once for
	// each state: the alerts look at what the dashboard's badge reads, five minutes after the start
	// and every day.
	if !config.ServerInfo.ImageManaged {
		alerts.Default.OSSupport = service.MyService.System().GetSystemOS
	}
	// Public sharing hears the apps come and go (an uninstalled app is unshared): set before Run, the bus reads it unguarded.
	alerts.Default.OnAppEvent = share.Default.OnAppEvent
	go alerts.Default.Run(context.Background())
	// The addresses the owner has the box watch: one alert when an address stops answering, resolved when it answers
	// again. Nothing is read while an update of Docker or an upgrade of the system holds the apps down.
	monitors.Default.Changed = alerts.Default.MonitorDown
	monitors.Default.Paused = alerts.Default.Muted
	go monitors.Default.Run(context.Background())
	// The fleet: this box can be the master of the owner's other boxes, or a member of one. A member executes what its
	// master relays through this box's own gateway, with the identity of the box's services; a master raises one alert
	// when a box has been gone ten minutes. Set before Run, which dials at once when member.json exists. Image-managed
	// boxes take part too: what they refuse (an update of the release), they refuse through their own routes.
	fleet.Default.RuntimePath = func() string { return config.CommonInfo.RuntimePath }
	fleet.Default.Version = version.CurrentVersion
	fleet.Default.Offline = alerts.Default.FleetOffline
	fleet.Default.BackupProblem = alerts.Default.FleetBackupProblem
	fleet.Default.Notifies = func() bool { return alerts.Default.Delivers(alerts.Fleet) }
	fleet.Default.Net = fleet.NewTailscale(nil) // tailscaled stays stopped until the box joins a relay's fleet
	// Public sharing goes through the relay the fleet knows, signed with the fleet's box key. A box leaving its relay
	// forgets its sharing first, while it can still sign the call that frees its name. The adapters take no fleet lock
	// but ShareRelay's own: Reset runs from OnLeavingRelay, with the fleet's relay mutex held.
	share.Default.RuntimePath = func() string { return config.CommonInfo.RuntimePath }
	share.Default.RelayURL = fleet.Default.ShareRelay
	share.Default.Alert = alerts.Default.ShareGuardProblem
	share.Default.BoxKey = fleet.Default.BoxKey
	share.Default.Relay.Signed = func(ctx context.Context, method, path string, body []byte, maxReply int) (int, []byte, time.Duration, error) {
		relay, ok := fleet.Default.ShareRelay()
		if !ok {
			return 0, nil, 0, share.ErrNoRelay
		}
		return fleet.Default.RelayAPI.Signed(ctx, relay, method, path, body, maxReply)
	}
	share.Default.Relay.RegisterSelf = func(ctx context.Context) error {
		if _, ok := fleet.Default.ShareRelay(); !ok {
			return share.ErrNoRelay
		}
		err := fleet.Default.RegisterOwnBoxKey(ctx)
		if errors.Is(err, fleet.ErrNotFleetOwner) {
			return share.ErrWaitMaster
		}
		return err
	}
	fleet.Default.OnLeavingRelay = func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		share.Default.Reset(ctx)
	}
	go fleet.Default.Run(context.Background())
	go share.Default.Run(context.Background())
	share.DefaultDomains.Log = func(msg string, err error) { logger.Error(msg, zap.Error(err)) }
	go share.DefaultDomains.Run(context.Background())
	// Automatic updates start the button's own update, read the button's own
	// version.json, and settle an update that restarted the core before checking.
	autoupdate.Default.Releases = service.MyService.Casa()
	autoupdate.Default.Settled = service.SettledCasaosVersion
	autoupdate.Default.Start = func(release string) error {
		err := service.MyService.System().UpdateSystemRelease(release)
		if errors.Is(err, service.ErrSystemMaintenanceBusy) {
			return fmt.Errorf("%w: %v", autoupdate.ErrBusy, err)
		}
		return err
	}
	autoupdate.Default.Busy = service.MyService.System().MaintenanceBusy
	// Before it starts, the night checks the update window's own way that the release's download
	// servers answer, fast enough (CasaOS#317): a slow or silent network holds that night back.
	autoupdate.Default.NetworkCheck = func(ctx context.Context, release string) error {
		if result := service.CheckUpdateNetwork(ctx, release); result.Status != netcheck.OK {
			return fmt.Errorf("%s: %s", result.Status, result.Reason)
		}
		return nil
	}
	// After ReCasaOS, the night updates the installed modules through the dashboard's own plan and start.
	autoupdate.Default.Modules = &service.NightModules{Provider: service.MyService.System()}
	autoupdate.Default.NotifyModules = alerts.Default.ModuleUpdates
	autoupdate.Default.NotifyWithdrawn = alerts.Default.ModuleWithdrawn
	// The update of Docker stops every container: it waits for the apps that AppManagement says
	// are being installed, updated, backed up or restored, and does not start when it cannot ask.
	service.MyService.System().SetAppOperations(func(ctx context.Context) ([]string, error) {
		operations, err := autoupdate.AppOperations(ctx, config.CommonInfo.RuntimePath)
		if err != nil {
			return nil, err
		}
		return autoupdate.OperationNames(operations), nil
	})
	if !config.ServerInfo.ImageManaged {
		go autoupdate.Default.Run(context.Background())
	}
	v1Router := route.InitV1Router()

	v2Router := route.InitV2Router()
	v2DocRouter := route.InitV2DocRouter(_docYAML)
	v3File := route.InitFile()
	mux := &util_http.HandlerMultiplexer{
		HandlerMap: map[string]http.Handler{
			"v1":  v1Router,
			"v2":  v2Router,
			"v3":  v3File,
			"doc": v2DocRouter,
		},
	}

	crontab := cron.New(cron.WithSeconds())
	if _, err := crontab.AddFunc("@every 5s", route.SendAllHardwareStatusBySocket); err != nil {
		logger.Error("add crontab error", zap.Error(err))
	}
	// the trash keeps an item thirty days; checked at start and every six hours, for a box that sleeps at night
	purgeTrash := func() {
		n, err := trash.Purge(time.Now().Add(-trash.Retention))
		if err != nil {
			logger.Error("the trash could not be purged", zap.Error(err))
		}
		if n > 0 {
			logger.Info("removed items deleted more than thirty days ago from the trash", zap.Int("items", n))
		}
	}
	// the power savings chosen in the dashboard, which the kernel forgets at each boot (CasaOS#221)
	go route.ApplyPowerTuning()
	go purgeTrash()
	if _, err := crontab.AddFunc("@every 6h", purgeTrash); err != nil {
		logger.Error("add crontab error", zap.Error(err))
	}
	// the online catalogue of the modules: at start after up to two minutes (boxes that start together do not ask at once), then every six hours
	refreshModules := func() { service.MyService.System().RefreshSystemModuleCatalogue(context.Background()) }
	go func() {
		time.Sleep(rand.N(2 * time.Minute))
		refreshModules()
	}()
	if _, err := crontab.AddFunc("@every 6h", refreshModules); err != nil {
		logger.Error("add crontab error", zap.Error(err))
	}

	// The 5 s cron job reads it, so it exists before the cron starts; its goroutine starts later with statsCtx.
	gpustats.Default = gpustats.New(gpustats.Config{NameOf: cachedPCIName()})
	crontab.Start()
	defer crontab.Stop()

	listener, err := net.Listen("tcp", net.JoinHostPort(LOCALHOST, "0"))
	if err != nil {
		panic(err)
	}
	routers := []string{
		"/v1/sys",
		"/v1/port",
		"/v1/file",
		"/v1/folder",
		"/v1/batch",
		"/v1/image",
		"/v1/samba",
		"/v1/notify",
		"/v1/driver",
		"/v1/cloud",
		"/v1/recover",
		"/v1/other",
		"/v1/zt",
		"/v1/fleet",
		"/v1/share",
		"/v1/domains",
		"/v1/test",
		route.V2APIPath,
		route.V2DocPath,
		route.V3FilePath,
	}
	for _, apiPath := range routers {
		err = service.RetryGateway(func() error {
			return service.MyService.Gateway().CreateRoute(&model.Route{
				Path:   apiPath,
				Target: "http://" + listener.Addr().String(),
			})
		})
		if err != nil {
			fmt.Println("err", err)
			panic(err)
		}
	}

	// register at message bus: once whatever the time, then again until the start's deadline
	for i := 0; i < 10 && (i == 0 || time.Now().Before(service.StartDeadline)); i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		response, err := service.MyService.MessageBus().RegisterEventTypesWithResponse(ctx, common.EventTypes)
		cancel()
		if err != nil {
			logger.Error("error when trying to register one or more event types - some event type will not be discoverable", zap.Error(err))
		}
		if response != nil && response.StatusCode() != http.StatusOK {
			logger.Error("error when trying to register one or more event types - some event type will not be discoverable", zap.String("status", response.Status()), zap.String("body", string(response.Body)))
		}
		// nil when the bus could not be reached at all -- which is what a service
		// starting a second before the bus sees, and what used to be a nil pointer
		// panic on the first start of every fresh install
		if response != nil && response.StatusCode() == http.StatusOK {
			break
		}
		time.Sleep(time.Second)
	}

	// The host's statistics start after the event types are registered (building the service can
	// emit alerts rebuilt from its history), so after the alerts (their Handle exists) and before
	// the cron push, which is the order the registration loop leaves. Without them the core goes on: the routes answer 503. On a stop the
	// sampler's context ends first and the service is closed after it, never while it ticks.
	statsCtx, stopStats := context.WithCancel(context.Background())
	defer stopStats()
	// The graphics cards are read in the service's own goroutine; the sampler and the live event only
	// ask for its last reading. It runs even when the host statistics are off: the event uses it too.
	go gpustats.Default.Run(statsCtx)
	if svc, err := hoststats.New(hostStatsConfig()); err != nil {
		logger.Error("host statistics are off", zap.Error(err))
	} else {
		hoststats.Default = svc
		running := make(chan struct{})
		go func() { svc.Run(statsCtx); close(running) }()
		stop := func() {
			stopStats()
			<-running
			if err := svc.Close(); err != nil {
				logger.Error("host statistics did not close cleanly", zap.Error(err))
			}
		}
		stopHostStats.Store(&stop)
	}

	urlFilePath := filepath.Join(config.CommonInfo.RuntimePath, "casaos.url")
	if err := file.CreateFileAndWriteContent(urlFilePath, "http://"+listener.Addr().String()); err != nil {
		logger.Error("error when creating address file", zap.Error(err),
			zap.Any("address", listener.Addr().String()),
			zap.Any("filepath", urlFilePath),
		)
	}

	if supported, err := daemon.SdNotify(false, daemon.SdNotifyReady); err != nil {
		logger.Error("Failed to notify systemd that casaos main service is ready", zap.Any("error", err))
	} else if supported {
		logger.Info("Notified systemd that casaos main service is ready")
	} else {
		logger.Info("This process is not running as a systemd service.")
	}
	// The loop that looks at an upgrade of the operating system that is open, and does the one thing that is next, starts when the
	// core is ready to serve and not before: a look may start the unit of the upgrade. It looks at once, and then every half
	// minute; with no upgrade on the machine it does nothing that can be seen.
	service.MyService.System().StartSystemOSUpgradeSettle(context.Background())

	// start.d holds post-start hooks (the dashboard's registers its event types
	// with the bus) and nothing here waits for them. They run after READY: each
	// may take up to a minute, so a few of them before it would outlast
	// systemd's start timeout and get the core killed and restarted in a loop.
	go func() {
		if err := command.ExecuteScripts(filepath.Join(constants.DefaultConfigPath, "start.d")); err != nil {
			logger.Error("one or more start scripts failed", zap.Error(err))
		}
	}()
	// http.HandleFunc("/v1/file/test", func(w http.ResponseWriter, r *http.Request) {

	// 	//http.ServeFile(w, r, r.URL.Path[1:])
	// 	http.ServeFile(w, r, "/DATA/test.img")
	// })
	// go http.ListenAndServe(":8081", nil)

	s := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second, // fix G112: Potential slowloris attack (see https://github.com/securego/gosec)
	}

	logger.Info("CasaOS main service is listening...", zap.Any("address", listener.Addr().String()))
	// defer service.MyService.Storage().UnmountAllStorage()
	err = s.Serve(listener) // not using http.serve() to fix G114: Use of net/http serve function that has no support for setting timeouts (see https://github.com/securego/gosec)
	if err != nil {
		panic(err)
	}
}

// stopHostStats ends the sampler and closes the service; a no-op while the statistics are off.
var stopHostStats atomic.Pointer[func()]

// cachedPCIName looks a card up in pci.ids once: the service asks at each read.
func cachedPCIName() func(vendor, device string) string {
	var names sync.Map
	return func(vendor, device string) string {
		if n, ok := names.Load(vendor + device); ok {
			return n.(string)
		}
		n := telemetry.Default.PCIName(vendor, device)
		names.Store(vendor+device, n)
		return n
	}
}

// hostGPUs hands the history the cards that are read (state ok); a figure not measured stays nil.
func hostGPUs() []hoststats.GPU {
	var out []hoststats.GPU
	for _, c := range gpustats.Default.Latest() {
		if c.State != gpustats.StateOK {
			continue
		}
		g := hoststats.GPU{Index: c.Index, Load: c.Load, Temperature: c.Temperature}
		if c.MemoryUsed != nil && c.MemoryTotal != nil && *c.MemoryTotal > 0 {
			v := *c.MemoryUsed / *c.MemoryTotal * 100
			g.Memory = &v
		}
		out = append(out, g)
	}
	return out
}

// hostStatsConfig wires the host's statistics to this core: the same interfaces as
// /v1/sys/utilization, the storages the dashboard lists, the alerts and the message bus.
func hostStatsConfig() hoststats.Config {
	return hoststats.Config{
		Dir:   hoststats.DirForDBPath(config.AppInfo.DBPath),
		Clock: stats.SystemClock{},
		Source: &hoststats.SystemSource{
			GPUs:       hostGPUs,
			Interfaces: func() []string { return service.MyService.System().GetNet(true) },
			Volumes: func(ctx context.Context) ([]hoststats.Volume, error) {
				list, err := alerts.StorageVolumes(ctx, config.CommonInfo.RuntimePath)
				if err != nil {
					return nil, err
				}
				volumes := make([]hoststats.Volume, 0, len(list))
				for _, v := range list {
					volumes = append(volumes, hoststats.Volume{MountPoint: v.MountPoint, Size: v.Size, Used: v.Used})
				}
				return volumes, nil
			},
			IsPhysical: func(name string) bool {
				_, err := os.Stat("/sys/block/" + name + "/device")
				return err == nil
			},
		},
		Publish: func(name string, properties map[string]string) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			response, err := service.MyService.MessageBus().PublishEventWithResponse(ctx, common.SERVICENAME, name, properties)
			if err != nil {
				logger.Error("failed to publish event to message bus", zap.Error(err), zap.String("event", name))
				return
			}
			if response.StatusCode() != http.StatusOK {
				logger.Error("failed to publish event to message bus", zap.String("event", name), zap.String("status", response.Status()))
			}
		},
		Hub:  alerts.Default.Handle,
		Name: func() string { name, _ := os.Hostname(); return name },
		Boot: func() time.Time {
			seconds, err := host.BootTime()
			if err != nil {
				return time.Time{}
			}
			return time.Unix(int64(seconds), 0)
		},
	}
}

// sigintIgnoredAtStart says whether SIGINT was ignored when the process began (the job of a shell that is sent to the background
// is): it is looked at here, where nothing of the core can have listened to it yet, since listening to a signal that was ignored
// makes it one that is no longer.
var sigintIgnoredAtStart = signal.Ignored(syscall.SIGINT)

// stopThePlanWhenTheCoreIsToldToStop cancels the plan that is being made when the core is told to stop (SIGTERM, and SIGINT
// unless the core was started ignoring it), and waits a few seconds for it to remove the directory it made in /var/tmp; it ends
// the loop that looks at an upgrade of the operating system first, and waits for the look that is being made, so that no unit is
// started by a core that is going; it stops the copy that runs, which removes its temporary file; then it lets the signal end
// the core as it would have: nothing else of how the core stops is changed.
func stopThePlanWhenTheCoreIsToldToStop() {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, service.OSPlanStopSignals(sigintIgnoredAtStart)...)
	received := <-signals
	service.MyService.System().StopSystemOSUpgradeSettle(service.OSPlanStopWait)
	service.MyService.System().StopSystemOSPlan(service.OSPlanStopWait)
	// the plan ends first; then the sampler, whose last tick no longer waits for a late refresh
	if f := stopHostStats.Load(); f != nil {
		(*f)()
	}
	apiwidgets.Default.StopHistory()
	service.StopFileOperations(service.FileOperationsStopWait)
	// the default again, and the signal again
	signal.Stop(signals)
	if number, ok := received.(syscall.Signal); ok {
		_ = syscall.Kill(os.Getpid(), number)
		time.Sleep(time.Second)
		os.Exit(128 + int(number))
	}
	os.Exit(1)
}

// lastDockerRun is the last run of the Docker update as the alerts tell it, read from the run's
// log and from systemd: it asks Docker nothing and takes no lock of the update.
func lastDockerRun() alerts.DockerRun {
	status, nonce := service.MyService.System().DockerUpdateRun()
	run := alerts.DockerRun{Nonce: nonce, Outcome: status.Outcome, ErrorCode: status.ErrorCode, To: status.To}
	for _, container := range status.NotReturned {
		run.NotReturned = append(run.NotReturned, alerts.DockerNotReturned{Name: container.Name, RestartPolicy: container.RestartPolicy})
	}
	return run
}

// dashboardAddress is the dashboard's address on the box's first network, or
// "" when it has none.
func dashboardAddress() string {
	info := service.MyService.System().GetDeviceInfo()
	if len(info.LanIpv4) == 0 {
		return ""
	}
	address := "http://" + info.LanIpv4[0]
	if info.Port != 80 {
		address += ":" + strconv.Itoa(info.Port)
	}
	return address
}
