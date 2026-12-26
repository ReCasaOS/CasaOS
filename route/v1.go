package route

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/ReCasaOS/CasaOS-Common/external"
	"github.com/ReCasaOS/CasaOS/common"
	"github.com/ReCasaOS/CasaOS/pkg/config"
	v1 "github.com/ReCasaOS/CasaOS/route/v1"
	echojwt "github.com/labstack/echo-jwt/v4"
	"github.com/labstack/echo/v4"
	echo_middleware "github.com/labstack/echo/v4/middleware"
)

// skipJWT reports whether the JWT check can be skipped for a request: only
// for one of this box's own services, which come from loopback with the secret
// the gateway wrote for this boot. Loopback alone used to be enough for most of
// the API, with a list of root-privileged routes excluded by hand; but any
// local process reaches 127.0.0.1 -- a container CasaOS itself started on the
// host network, any local account -- and every route here acts as root, the
// file manager on any path. The dashboard always sends a token; the services
// send the secret through CasaOS-Common's clients; nothing else is expected.
func skipJWT(realIP, authorization string) bool {
	return external.IsInternalRequest(realIP, authorization, config.CommonInfo.RuntimePath)
}

// internalNotifyPrefix is where CasaOS-LocalStorage POSTs sys_disk/sys_usb
// every 5s (misc.go sendStorageStats). Logging each call floods journald
// (issue #2211), so loopback callers of these routes skip the access log.
const internalNotifyPrefix = "/v1/notify/"

func isLoopback(realIP string) bool {
	return realIP == "::1" || realIP == "127.0.0.1"
}

// recoverPrefix is the way back of a cloud sign-in: its path carries the state
// of this box, which must not reach the journal any more than a token.
const recoverPrefix = "/v1/recover/"

// skipAccessLog reports whether the Echo access-log line is dropped for a
// request: internal notify posts from the host itself, and the way back of a
// cloud sign-in, which the handler logs itself without its state.
func skipAccessLog(path, realIP string) bool {
	return strings.HasPrefix(path, recoverPrefix) || strings.HasPrefix(path, internalNotifyPrefix) && isLoopback(realIP)
}

func InitV1Router() http.Handler {
	e := echo.New()

	e.Use((echo_middleware.CORSWithConfig(echo_middleware.CORSConfig{
		AllowOrigins:     []string{"*"},
		AllowMethods:     []string{echo.POST, echo.GET, echo.OPTIONS, echo.PUT, echo.DELETE},
		AllowHeaders:     []string{echo.HeaderAuthorization, echo.HeaderContentLength, echo.HeaderXCSRFToken, echo.HeaderContentType, echo.HeaderAccessControlAllowOrigin, echo.HeaderAccessControlAllowHeaders, echo.HeaderAccessControlAllowMethods, echo.HeaderConnection, echo.HeaderOrigin, echo.HeaderXRequestedWith, "If-Match"},
		ExposeHeaders:    []string{echo.HeaderContentLength, echo.HeaderAccessControlAllowOrigin, echo.HeaderAccessControlAllowHeaders, "ETag"},
		MaxAge:           172800,
		AllowCredentials: true,
	})))
	e.Use(echo_middleware.Gzip())
	e.Use(echo_middleware.Recover())
	e.Use(echo_middleware.LoggerWithConfig(echo_middleware.LoggerConfig{
		Format: accessLogFormat,
		Skipper: func(c echo.Context) bool {
			// The registered route is /v1/notify/:path, so match on the request
			// path rather than c.Path().
			return skipAccessLog(c.Request().URL.Path, c.RealIP())
		},
	}))

	e.GET("/v1/sys/version/check", v1.GetSystemCheckVersion)
	e.GET("/v1/fleet/tunnel", v1.FleetTunnel)
	e.GET("/v1/sys/version/current", func(ctx echo.Context) error {
		return ctx.String(200, common.VERSION)
	})
	e.GET("/ping", func(ctx echo.Context) error {
		return ctx.String(200, "pong")
	})
	e.GET("/v1/recover/:type", v1.GetRecoverStorage)
	registerNetworkTrial(e)
	v1Group := e.Group("/v1")
	//	e.Any("/v1/test", v1.CheckNetwork)
	v1Group.Use(echojwt.WithConfig(echojwt.Config{
		Skipper: func(c echo.Context) bool {
			return skipJWT(c.RealIP(), c.Request().Header.Get(echo.HeaderAuthorization))
		},
		ParseTokenFunc: func(c echo.Context, token string) (interface{}, error) {
			claims, err := accessClaims(token)
			if err != nil {
				return nil, err
			}

			c.Request().Header.Set("user_id", strconv.Itoa(claims.ID))

			return claims, nil
		},
		TokenLookupFuncs: []echo_middleware.ValuesExtractor{lookupToken},
	}))
	{
		v1SysGroup := v1Group.Group("/sys")
		v1SysGroup.Use()
		{
			// The bug-report template: OS, version, disks, the configuration.
			// It sat outside the group, readable by anyone on the network.
			v1SysGroup.GET("/debug", v1.GetSystemConfigDebug)
			v1SysGroup.GET("/version", v1.GetSystemCheckVersion) // version/check
			registerHostManagement(v1SysGroup)

			// The modules of this release: what can be installed, and the install and the remove, which start a unit as root and so take
			// the access token in the header and no other, as the upgrade's calls do. The list and the status are read-only and take what
			// the group takes. The name in the address is checked before anything else. On an image-managed host the system image's
			// modules (service.ModuleProvider).
			v1SysGroup.GET("/modules", v1.GetSystemModules)
			// the installed modules whose card the dashboard may ask for; read only, like the list (a module named "cards" keeps its /cards/status: the static segment has no :name route of its length)
			v1SysGroup.GET("/modules/cards", v1.GetModuleCards)
			v1SysGroup.POST("/modules/:name/plan", v1.PlanSystemModule, headerTokenOnly)
			v1SysGroup.POST("/modules/:name/install", v1.InstallSystemModule, headerTokenOnly)
			v1SysGroup.POST("/modules/:name/remove", v1.RemoveSystemModule, headerTokenOnly)
			v1SysGroup.GET("/modules/:name/status", v1.GetSystemModuleStatus)
			// whether the night may update a module written outside ReCasaOS: owner only, as every route the Gateway's table does not open
			v1SysGroup.PUT("/modules/:name/auto-update", v1.PutSystemModuleAutoUpdate, headerTokenOnly)

			v1SysGroup.GET("/hardware", v1.GetSystemHardwareInfo) // hardware/info

			v1SysGroup.GET("/wsssh", v1.WsSsh)
			v1SysGroup.POST("/ssh-login", v1.PostSshLogin)
			// v1SysGroup.GET("/config", v1.GetSystemConfig) //delete
			// v1SysGroup.POST("/config", v1.PostSetSystemConfig)
			v1SysGroup.GET("/logs", v1.GetCasaOSErrorLogs) // error/logs
			// v1SysGroup.GET("/widget/config", v1.GetWidgetConfig)//delete
			// v1SysGroup.POST("/widget/config", v1.PostSetWidgetConfig)//delete

			v1SysGroup.GET("/utilization", v1.GetSystemUtilization)
			// v1SysGroup.GET("/cpu", v1.GetSystemCupInfo)
			// v1SysGroup.GET("/mem", v1.GetSystemMemInfo)
			// v1SysGroup.GET("/disk", v1.GetSystemDiskInfo)
			// v1SysGroup.GET("/network", v1.GetSystemNetInfo)

			v1SysGroup.GET("/server-info", nil)
			v1SysGroup.PUT("/server-info", nil)
			// v1SysGroup.GET("/port", v1.GetCasaOSPort)
			// v1SysGroup.PUT("/port", v1.PutCasaOSPort)
			v1SysGroup.GET("/proxy", v1.GetSystemProxy)
			v1SysGroup.PUT("/state/:state", v1.PutSystemState)
			v1SysGroup.GET("/entry", v1.GetSystemEntry)
			// Statistics of the machine: the item, its series, its alert rules.
			v1SysGroup.GET("/stats", v1.GetStats)
			v1SysGroup.GET("/stats/:id", v1.GetStatsSeries)
			v1SysGroup.GET("/stats/:id/alerts", v1.GetStatsAlerts)
			v1SysGroup.PUT("/stats/:id/alerts", v1.PutStatsAlerts)
			// Anonymous statistics: their state, the heartbeat as it would be
			// sent, and the switch (dashboard notice and settings).
			v1SysGroup.GET("/telemetry", v1.GetTelemetry)
			v1SysGroup.PUT("/telemetry", v1.PutTelemetry)
			// Push alerts: their channels, categories and disk threshold, and a
			// test message (settings).
			v1SysGroup.GET("/alerts", v1.GetAlerts)
			v1SysGroup.PUT("/alerts", v1.PutAlerts)
			v1SysGroup.POST("/alerts/test", v1.PostAlertsTest)
			// The footer's RSS/Atom feeds and their headlines (owner only: the Gateway
			// lets an account of role user reach none of these).
			v1SysGroup.GET("/feeds", v1.GetFeeds)
			v1SysGroup.PUT("/feeds", v1.PutFeeds)
			// The dashboard's weather, read from Open-Meteo by the box (owner only,
			// as the feeds).
			v1SysGroup.GET("/weather", v1.GetWeather)
			v1SysGroup.PUT("/weather", v1.PutWeather)
			v1SysGroup.GET("/weather/places", v1.GetWeatherPlaces)
			// The dashboard's API widgets: an address on the network, read by the box
			// with secrets it keeps (owner only, as the feeds). What writes one, or reads
			// an address for one, takes the access token in the header and no other, as
			// the modules do; the list and a card are read-only and take what the group takes.
			v1SysGroup.GET("/widgets", v1.GetAPIWidgets)
			v1SysGroup.POST("/widgets", v1.PostAPIWidget, headerTokenOnly)
			v1SysGroup.POST("/widgets/test", v1.PostAPIWidgetTest, headerTokenOnly)
			v1SysGroup.POST("/widgets/preview", v1.PostAPIWidgetPreview, headerTokenOnly)
			v1SysGroup.PUT("/widgets/:id", v1.PutAPIWidget, headerTokenOnly)
			v1SysGroup.DELETE("/widgets/:id", v1.DeleteAPIWidget, headerTokenOnly)
			v1SysGroup.GET("/widgets/:id/card", v1.GetAPIWidgetCard)
			v1SysGroup.GET("/widgets/history-capabilities", v1.GetWidgetHistoryCapabilities, v1.WidgetOwner, headerTokenOnly)
			v1SysGroup.GET("/widgets/:id/history-config", v1.GetWidgetHistoryConfig, v1.WidgetOwner, headerTokenOnly)
			v1SysGroup.PUT("/widgets/:id/history-config", v1.PutWidgetHistoryConfig, v1.WidgetOwner, headerTokenOnly)
			v1SysGroup.DELETE("/widgets/:id/history", v1.DeleteWidgetHistory, v1.WidgetOwner, headerTokenOnly)
			v1SysGroup.GET("/widgets/:id/history", v1.GetWidgetHistory, v1.WidgetOwner, headerTokenOnly)

			// The addresses the box watches, each with what its last read said (owner only, as the
			// feeds). A change takes the access token in the header, as a widget's does.
			v1SysGroup.GET("/monitors", v1.GetMonitors)
			v1SysGroup.POST("/monitors", v1.PostMonitor, headerTokenOnly)
			v1SysGroup.PUT("/monitors/:id", v1.PutMonitor, headerTokenOnly)
			v1SysGroup.DELETE("/monitors/:id", v1.DeleteMonitor, headerTokenOnly)
		}
		v1PortGroup := v1Group.Group("/port")
		v1PortGroup.Use()
		{
			v1PortGroup.GET("/", v1.GetPort)              // app/port
			v1PortGroup.GET("/state/:port", v1.PortCheck) // app/check/:port
		}
		v1FileGroup := v1Group.Group("/file")
		v1FileGroup.Use()
		{
			v1FileGroup.GET("", v1.GetDownloadSingleFile) // download/:path
			// Files' search by name (CasaOS#184), held to the roots as the listing is
			v1FileGroup.GET("/search", v1.SearchFiles)
			v1FileGroup.GET("/checksum", v1.GetFileChecksum) // SHA-256 of one file (CasaOS#325)
			v1FileGroup.POST("", v1.PostCreateFile)
			v1FileGroup.PUT("", v1.PutFileContent)
			v1FileGroup.PUT("/name", v1.RenamePath)
			// file/rename
			v1FileGroup.GET("/content", v1.GetFilerContent) // file/read

			// File uploads need to be handled separately, and will not be modified here
			// v1FileGroup.POST("/upload", v1.PostFileUpload)
			v1FileGroup.POST("/upload", v1.PostFileUpload)
			v1FileGroup.GET("/upload", v1.GetFileUpload)
			// v1FileGroup.GET("/download", v1.UserFileDownloadCommonService)
			v1FileGroup.GET("/ws", v1.ConnectWebSocket)
			v1FileGroup.GET("/peers", v1.GetPeers)
			v1FileGroup.GET("/trash", v1.GetTrash)
			v1FileGroup.POST("/trash/restore", v1.RestoreTrash)
			v1FileGroup.DELETE("/trash", v1.DeleteTrash)
			v1FileGroup.DELETE("/trash/all", v1.EmptyTrash)
			v1FileGroup.GET("/roots", v1.GetFileRoots)
			// the owner given to what Files writes (none: root's); the write and the box's accounts are the owner account's
			v1FileGroup.GET("/owner", v1.GetFilesOwner)
			v1FileGroup.PUT("/owner", v1.PutFilesOwner, headerTokenOnly)
			v1FileGroup.GET("/owner/users", v1.GetFilesOwnerUsers, headerTokenOnly)
		}
		v1CloudGroup := v1Group.Group("/cloud")
		v1CloudGroup.Use()
		{
			v1CloudGroup.GET("", v1.ListStorages)
			v1CloudGroup.POST("", v1.PostCloudDrive) // a drive signed in to with rclone authorize (CasaOS#176)
			v1CloudGroup.DELETE("", v1.UmountStorage)
			v1CloudGroup.PUT("/shared", v1.PutCloudShared) // a Google Drive's "Shared with me", shown or not (CasaOS#372)
		}
		v1DriverGroup := v1Group.Group("/driver")
		v1DriverGroup.Use()
		{
			v1DriverGroup.GET("", v1.ListDriverInfo)
		}

		v1FolderGroup := v1Group.Group("/folder")
		v1FolderGroup.Use()
		{
			v1FolderGroup.PUT("/name", v1.RenamePath)
			v1FolderGroup.GET("", v1.DirPath)   ///file/dirpath
			v1FolderGroup.POST("", v1.MkdirAll) ///file/mkdir
			v1FolderGroup.GET("/size", v1.GetSize)
			v1FolderGroup.GET("/count", v1.GetFileCount)
		}
		v1BatchGroup := v1Group.Group("/batch")
		v1BatchGroup.Use()
		{

			v1BatchGroup.DELETE("", v1.DeleteFile) // file/delete
			v1BatchGroup.DELETE("/:id/task", v1.DeleteOperateFileOrDir)
			v1BatchGroup.POST("/task", v1.PostOperateFileOrDir) // file/operate
			v1BatchGroup.GET("", v1.GetDownloadFile)
			// the archives of Files (CasaOS#335): the formats, an extraction, an archive made
			v1BatchGroup.GET("/archive", v1.GetArchiveFormats)
			v1BatchGroup.POST("/extract", v1.PostExtractArchive)
			v1BatchGroup.POST("/compress", v1.PostCompressArchive)
		}
		v1ImageGroup := v1Group.Group("/image")
		v1ImageGroup.Use()
		{
			v1ImageGroup.GET("", v1.GetFileImage)
		}
		v1SambaGroup := v1Group.Group("/samba")
		v1SambaGroup.Use()
		{
			v1ConnectionsGroup := v1SambaGroup.Group("/connections")
			v1ConnectionsGroup.Use()
			{
				v1ConnectionsGroup.GET("", v1.GetSambaConnectionsList)
				v1ConnectionsGroup.POST("", v1.PostSambaConnectionsCreate)
				v1ConnectionsGroup.DELETE("/:id", v1.DeleteSambaConnections)
			}
			v1SharesGroup := v1SambaGroup.Group("/shares")
			v1SharesGroup.Use()
			{
				v1SharesGroup.GET("", v1.GetSambaSharesList)
				v1SharesGroup.POST("", v1.PostSambaSharesCreate)
				v1SharesGroup.PUT("/:id", v1.PutSambaShare)
				v1SharesGroup.DELETE("/:id", v1.DeleteSambaShares)
				v1SharesGroup.GET("/status", v1.GetSambaStatus)
			}

			v1SambaUsersGroup := v1SambaGroup.Group("/users")
			v1SambaUsersGroup.Use()
			{
				v1SambaUsersGroup.GET("", v1.GetSambaUsersList)
				v1SambaUsersGroup.POST("", v1.PostSambaUserCreate)
				v1SambaUsersGroup.PUT("/:username/password", v1.PutSambaUserPassword)
				v1SambaUsersGroup.PUT("/:username/shares", v1.PutSambaUserShares)
				v1SambaUsersGroup.DELETE("/:username", v1.DeleteSambaUser)
			}
		}
		v1NotifyGroup := v1Group.Group("/notify")
		v1NotifyGroup.Use()
		{
			v1NotifyGroup.POST("/:path", v1.PostNotifyMessage)
			// merge to system
			v1NotifyGroup.POST("/system_status", v1.PostSystemStatusNotify)
		}

		v1OtherGroup := v1Group.Group("/other")
		v1OtherGroup.Use()
		{
			v1OtherGroup.GET("/search", v1.GetSearchResult)
		}
		v1ZerotierGroup := v1Group.Group("/zt")
		v1ZerotierGroup.Use()
		{
			v1ZerotierGroup.Any("/*url", v1.ZerotierProxy)
		}

		// The fleet: this box's role and its boxes, and the relay that forwards
		// one of a box's own routes into its tunnel. Reads take what the group
		// takes; everything that changes a box, or relays an action, wants the
		// access token in the header, like POST /v1/sys/update. The tunnel
		// itself is a WebSocket outside the group (next to version/check).
		v1FleetGroup := v1Group.Group("/fleet")
		v1FleetGroup.Use()
		{
			v1FleetGroup.GET("", v1.GetFleet)
			v1FleetGroup.PUT("/master", v1.PutFleetMaster, headerTokenOnly)
			v1FleetGroup.PUT("/relay", v1.PutFleetRelay, headerTokenOnly)
			v1FleetGroup.POST("/boxes", v1.PostFleetBoxes, headerTokenOnly)
			v1FleetGroup.PATCH("/boxes/:id", v1.PatchFleetBox)
			v1FleetGroup.DELETE("/boxes/:id", v1.DeleteFleetBox, headerTokenOnly)
			v1FleetGroup.POST("/boxes/:id/code", v1.PostFleetBoxCode, headerTokenOnly)
			v1FleetGroup.POST("/boxes/:id/handover", v1.PostFleetBoxHandover, headerTokenOnly)
			v1FleetGroup.POST("/handover/cancel", v1.PostFleetHandoverCancel, headerTokenOnly)
			v1FleetGroup.GET("/backups", v1.GetFleetBackups)
			v1FleetGroup.GET("/journal", v1.GetFleetJournal)
			v1FleetGroup.GET("/queue", v1.GetFleetQueue)
			v1FleetGroup.POST("/boxes/:id/queue", v1.PostFleetBoxQueue, headerTokenOnly)
			v1FleetGroup.DELETE("/queue/:id", v1.DeleteFleetQueue, headerTokenOnly)
			v1FleetGroup.GET("/boxes/:id/relay/*", v1.FleetRelay)
			v1FleetGroup.Match([]string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}, "/boxes/:id/relay/*", v1.FleetRelay, headerTokenOnly)
			v1FleetGroup.PUT("/remote", v1.PutFleetRemote, headerTokenOnly)
			v1FleetGroup.GET("/remote", v1.GetFleetRemote)
			v1FleetGroup.POST("/remote/devices", v1.PostFleetRemoteDevice, headerTokenOnly)
			v1FleetGroup.DELETE("/remote/devices/:id", v1.DeleteFleetRemoteDevice, headerTokenOnly)
			v1FleetGroup.PUT("/member", v1.PutFleetMember, headerTokenOnly)
			v1FleetGroup.DELETE("/member", v1.DeleteFleetMember, headerTokenOnly)
			// the cluster (Docker swarm): on the master, and the acceptance on a member itself
			v1FleetGroup.GET("/swarm", v1.GetFleetSwarm)
			v1FleetGroup.PUT("/swarm", v1.PutFleetSwarm, headerTokenOnly)
			v1FleetGroup.POST("/swarm/nodes/:id", v1.PostFleetSwarmNode, headerTokenOnly)
			v1FleetGroup.DELETE("/swarm/nodes/:id", v1.DeleteFleetSwarmNode, headerTokenOnly)
			v1FleetGroup.PUT("/swarm/nodes/:id/labels", v1.PutFleetSwarmLabels, headerTokenOnly)
			v1FleetGroup.PUT("/swarm/managers", v1.PutFleetSwarmManagers, headerTokenOnly)
			v1FleetGroup.GET("/member/swarm", v1.GetFleetMemberSwarm)
			v1FleetGroup.PUT("/member/swarm", v1.PutFleetMemberSwarm, headerTokenOnly)
			v1FleetGroup.DELETE("/member/swarm", v1.DeleteFleetMemberSwarm, headerTokenOnly)
		}

		// Public sharing: the box's name at its relay and the apps published under it. Reads take what the group
		// takes; everything that changes the sharing wants the access token in the header, like the fleet's.
		v1ShareGroup := v1Group.Group("/share")
		v1ShareGroup.Use()
		{
			v1ShareGroup.GET("", v1.GetShare)
			v1ShareGroup.PUT("/name", v1.PutShareName, headerTokenOnly)
			v1ShareGroup.PUT("/apps/:name", v1.PutShareApp, headerTokenOnly)
			v1ShareGroup.DELETE("/apps/:name", v1.DeleteShareApp, headerTokenOnly)
			v1ShareGroup.DELETE("/apps", v1.DeleteShareApps, headerTokenOnly)
			v1ShareGroup.GET("/guard", v1.GetShareGuard)
			v1ShareGroup.PUT("/guard/protection", v1.PutShareGuardProtection, headerTokenOnly)
			v1ShareGroup.PUT("/guard/box", v1.PutShareGuardBox, headerTokenOnly)
			v1ShareGroup.PUT("/guard/apps/:name", v1.PutShareGuardApp, headerTokenOnly)
			v1ShareGroup.POST("/guard/people", v1.PostShareGuardPerson, headerTokenOnly)
			v1ShareGroup.PUT("/guard/people/:id", v1.PutShareGuardPerson, headerTokenOnly)
			v1ShareGroup.POST("/guard/people/:id/code", v1.PostShareGuardPersonCode, headerTokenOnly)
			v1ShareGroup.DELETE("/guard/people/:id", v1.DeleteShareGuardPerson, headerTokenOnly)
			v1ShareGroup.PUT("/guard/relay", v1.PutShareGuardRelay, headerTokenOnly)
			v1ShareGroup.GET("/guard/relay-refusals", v1.GetShareGuardRelayRefusals)
			v1ShareGroup.GET("/guard/events", v1.GetShareGuardEvents)
			v1ShareGroup.GET("/guard/bans", v1.GetShareGuardBans)
			v1ShareGroup.DELETE("/guard/bans/:key", v1.DeleteShareGuardBan, headerTokenOnly)
		}

		// The owner's domains (CasaOS#294): owner only, as every route the Gateway's table does not open. Reads take
		// what the group takes; changes want the access token in the header, like the sharing's.
		v1DomainsGroup := v1Group.Group("/domains")
		{
			v1DomainsGroup.GET("", v1.GetDomains)
			v1DomainsGroup.POST("", v1.PostDomain, headerTokenOnly)
			v1DomainsGroup.PUT("/access", v1.PutDomainsAccess, headerTokenOnly)
			// the Cloudflare token: saved and removed, never read back
			v1DomainsGroup.GET("/dns/cloudflare", v1.GetDomainsCloudflare)
			v1DomainsGroup.PUT("/dns/cloudflare", v1.PutDomainsCloudflare, headerTokenOnly, echo_middleware.BodyLimit("8K"))
			v1DomainsGroup.DELETE("/dns/cloudflare", v1.DeleteDomainsCloudflare, headerTokenOnly)
			v1DomainsGroup.DELETE("/wildcards/:parent", v1.DeleteDomainWildcard, headerTokenOnly)
			v1DomainsGroup.PUT("/:host", v1.PutDomain, headerTokenOnly)
			v1DomainsGroup.DELETE("/:host", v1.DeleteDomain, headerTokenOnly)
			v1DomainsGroup.PUT("/:host/certificate", v1.PutDomainCertificate, headerTokenOnly, echo_middleware.BodyLimit("160K"))
			v1DomainsGroup.DELETE("/:host/certificate", v1.DeleteDomainCertificate, headerTokenOnly)
			v1DomainsGroup.POST("/:host/retry", v1.PostDomainRetry, headerTokenOnly)
			v1DomainsGroup.PUT("/:host/access", v1.PutDomainAccess, headerTokenOnly)
		}
	}

	return e
}

// registerHostManagement: what changes the host itself — the OS upgrade, the
// release update and automatic updates, apt and Docker packages, the core's own
// stop. An image-managed host ([server] ImageManaged) gets none of these routes:
// 404, as from a core without the feature, so the dashboard shows none of it
// (its rows appear only where the core answers). Modules are not here: their
// routes stay, answered by the image's provider (service.ModuleProvider).
func registerHostManagement(v1SysGroup *echo.Group) {
	if config.ServerInfo.ImageManaged {
		return
	}

	// The operating system and how long its security updates last: it only reads.
	v1SysGroup.GET("/os", v1.GetSystemOS)
	// Whether this machine could be upgraded to the next release, and why not: a report, that
	// only reads the machine. It takes up to twenty seconds.
	v1SysGroup.GET("/os/readiness", v1.GetSystemOSReadiness)
	// The plan of the upgrade to the next release: what apt would do, planned in a sandbox with the
	// machine unchanged. Starting one runs apt-get update against a temporary copy of the sources, as
	// the update of Docker runs apt: the token goes in the header, and is not the refresh token. The
	// runbook has the lines of the box's own sources as the files have them (a URL's password among
	// them): the same. The plan itself is read-only and takes what the group takes.
	v1SysGroup.POST("/os/upgrade/plan", v1.StartSystemOSPlan, headerTokenOnly)
	v1SysGroup.GET("/os/upgrade/plan", v1.GetSystemOSPlan)
	v1SysGroup.GET("/os/upgrade/runbook", v1.GetSystemOSRunbook, headerTokenOnly)
	// The upgrade itself, which the plan prepares. Its status is read-only and takes what the group takes; every call that
	// acts, or that switches the feature, takes the access token in the header and no other, as the plan's start does, and
	// the runbook of the run that is open (?run=current) is the same route as the plan's: it holds the owner's sources. All
	// of them but the refresh, the start and the switch work with the feature off, so that a machine that is half upgraded is never
	// trapped behind it.
	v1SysGroup.GET("/os/upgrade/status", v1.GetSystemOSUpgradeStatus)
	v1SysGroup.POST("/os/upgrade/refresh", v1.StartSystemOSUpgradeRefresh, headerTokenOnly)
	v1SysGroup.POST("/os/upgrade/start", v1.StartSystemOSUpgrade, headerTokenOnly)
	v1SysGroup.POST("/os/upgrade/reboot", v1.RebootSystemOSUpgrade, headerTokenOnly)
	v1SysGroup.POST("/os/upgrade/resume", v1.ResumeSystemOSUpgrade, headerTokenOnly)
	v1SysGroup.POST("/os/upgrade/abort", v1.AbortSystemOSUpgrade, headerTokenOnly)
	v1SysGroup.POST("/os/upgrade/ack", v1.AckSystemOSUpgrade, headerTokenOnly)
	v1SysGroup.POST("/os/upgrade/beta", v1.SetSystemOSUpgradeBeta, headerTokenOnly)

	v1SysGroup.POST("/update", v1.SystemUpdate, headerTokenOnly)
	// whether the addresses that update downloads from answer, and how fast: it sends requests out, so the token is the header's
	v1SysGroup.POST("/update/check", v1.SystemUpdateCheck, headerTokenOnly)
	// the channel the update button follows: releases, or pre-releases too (the night stays on releases)
	v1SysGroup.GET("/update-channel", v1.GetUpdateChannel)
	v1SysGroup.PUT("/update-channel", v1.PutUpdateChannel)
	// the power savings a person turns on one by one (CasaOS#221)
	v1SysGroup.GET("/power-tuning", v1.GetPowerTuning)
	v1SysGroup.PUT("/power-tuning", v1.PutPowerTuning)
	v1SysGroup.DELETE("/power-tuning", v1.DeletePowerTuning)
	v1SysGroup.GET("/packages", v1.GetSystemPackageUpdates)
	v1SysGroup.POST("/packages/update", v1.StartSystemPackageUpdate)
	v1SysGroup.GET("/packages/update/status", v1.GetSystemPackageUpdateStatus)
	v1SysGroup.GET("/docker/containers", v1.GetSystemDockerContainers)
	// Updating Docker stops every container: the token goes in the header, and is not the
	// refresh token. The status is read-only and takes what the group takes.
	v1SysGroup.POST("/docker/update", v1.StartDockerUpdate, headerTokenOnly)
	v1SysGroup.GET("/docker/update/status", v1.GetDockerUpdateStatus)
	// The NVIDIA Container Toolkit's install job: the start takes the token in the header, as the update
	// of Docker. Owner only, as every route the Gateway's table does not open.
	v1SysGroup.POST("/nvidia-toolkit/install", v1.StartNvidiaToolkit, headerTokenOnly)
	v1SysGroup.GET("/nvidia-toolkit/status", v1.GetNvidiaToolkitStatus)
	// Podman beside Docker (CasaOS#328): the start installs packages: it takes the token as Docker's update does
	v1SysGroup.POST("/podman/add", v1.StartPodman, headerTokenOnly)
	v1SysGroup.GET("/podman/status", v1.GetPodmanStatus)

	v1SysGroup.POST("/stop", v1.PostKillCasaOS)

	// The IPv4 address of a wired card (CasaOS#387): what each card has and who manages it, and a trial
	// of a new setting that goes back by itself unless it is kept. Owner only, as every route the
	// Gateway's table does not open; the apply and the revert take the access token in the header.
	v1SysGroup.GET("/network/ipv4", v1.GetNetworkIPv4)
	v1SysGroup.POST("/network/ipv4/:iface/apply", v1.PostNetworkIPv4Apply, headerTokenOnly)
	v1SysGroup.POST("/network/ipv4/revert", v1.PostNetworkIPv4Revert, headerTokenOnly)
	v1SysGroup.GET("/network/ipv4/last", v1.GetNetworkIPv4Last)

	// Automatic updates: their switch, window and state (settings).
	v1SysGroup.GET("/autoupdate", v1.GetAutoUpdate)
	v1SysGroup.PUT("/autoupdate", v1.PutAutoUpdate, headerTokenOnly)
}

// ApplyPowerTuning writes the power savings chosen in the dashboard again, at the start of the box.
func ApplyPowerTuning() { v1.ApplyPowerTuning() }

// registerNetworkTrial registers the two routes the confirm page at a card's new address calls. That
// page has no session (a new address is a new origin): the trial's id and its code, given once to the
// owner who started it, are the proof, so they sit outside the JWT group, and the Gateway's table opens
// them. Not on a host whose image manages it, as the rest of the trial.
func registerNetworkTrial(e *echo.Echo) {
	if config.ServerInfo.ImageManaged {
		return
	}
	e.POST("/v1/sys/network/ipv4/trial/status", v1.PostNetworkIPv4TrialStatus)
	e.POST("/v1/sys/network/ipv4/trial/keep", v1.PostNetworkIPv4TrialKeep)
}
