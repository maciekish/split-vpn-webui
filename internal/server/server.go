package server

import (
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"split-vpn-webui/internal/auth"
	"split-vpn-webui/internal/backup"
	"split-vpn-webui/internal/config"
	"split-vpn-webui/internal/diaglog"
	"split-vpn-webui/internal/flowtrace"
	"split-vpn-webui/internal/latency"
	"split-vpn-webui/internal/prewarm"
	"split-vpn-webui/internal/remotelist"
	"split-vpn-webui/internal/routing"
	"split-vpn-webui/internal/settings"
	"split-vpn-webui/internal/stats"
	"split-vpn-webui/internal/systemd"
	"split-vpn-webui/internal/update"
	"split-vpn-webui/internal/vpn"
	"split-vpn-webui/ui"
)

// ConfigStatus summarises runtime information for a VPN configuration.
type ConfigStatus struct {
	Name          string `json:"name"`
	Path          string `json:"path"`
	InterfaceName string `json:"interfaceName"`
	VPNType       string `json:"vpnType"`
	Gateway       string `json:"gateway"`
	Autostart     bool   `json:"autostart"`
	Connected     bool   `json:"connected"`
	OperState     string `json:"operState"`
	RoutingV4Size int    `json:"routingV4Size"`
	RoutingV6Size int    `json:"routingV6Size"`
}

// UpdatePayload is pushed to SSE listeners.
type UpdatePayload struct {
	Stats   stats.Snapshot    `json:"stats"`
	Latency []latency.Result  `json:"latency"`
	Configs []ConfigStatus    `json:"configs"`
	Errors  map[string]string `json:"errors"`
}

// Server handles HTTP requests and background coordination.
type Server struct {
	configManager  *config.Manager
	vpnManager     *vpn.Manager
	routingManager *routing.Manager
	resolver       *routing.ResolverScheduler
	remoteLists    *remotelist.Manager
	prewarm        *prewarm.Scheduler
	systemd        systemd.ServiceManager
	stats          *stats.Collector
	latency        *latency.Monitor
	settings       *settings.Manager
	diagLog        *diaglog.Manager
	auth           *auth.Manager
	backup         *backup.Manager
	updater        *update.Manager
	templates      *template.Template

	systemdManaged bool
	flowInspector  *vpnFlowInspector
	flowRunner     conntrackRunner
	flowASNLookup  destinationASNLookup

	watchersMu sync.Mutex
	watchers   map[chan streamMessage]struct{}

	// speedtestActive guards against concurrent speed tests, which would
	// contend for bandwidth and corrupt each other's measurements.
	speedtestActive atomic.Bool

	broadcastInterval time.Duration
	gatewayMu         sync.RWMutex
	gateways          map[string]string
}

// New creates an HTTP server.
func New(
	cfgManager *config.Manager,
	vpnManager *vpn.Manager,
	routingManager *routing.Manager,
	resolverScheduler *routing.ResolverScheduler,
	remoteListManager *remotelist.Manager,
	prewarmScheduler *prewarm.Scheduler,
	systemdManager systemd.ServiceManager,
	statsCollector *stats.Collector,
	latencyMonitor *latency.Monitor,
	settingsManager *settings.Manager,
	diagLogger *diaglog.Manager,
	authManager *auth.Manager,
	backupManager *backup.Manager,
	updateManager *update.Manager,
	systemdManaged bool,
) (*Server, error) {
	tmpl, err := template.ParseFS(ui.Assets, "web/templates/*.html")
	if err != nil {
		return nil, fmt.Errorf("parse templates: %w", err)
	}
	server := &Server{
		configManager:     cfgManager,
		vpnManager:        vpnManager,
		routingManager:    routingManager,
		resolver:          resolverScheduler,
		remoteLists:       remoteListManager,
		prewarm:           prewarmScheduler,
		systemd:           systemdManager,
		stats:             statsCollector,
		latency:           latencyMonitor,
		settings:          settingsManager,
		diagLog:           diagLogger,
		auth:              authManager,
		backup:            backupManager,
		updater:           updateManager,
		templates:         tmpl,
		systemdManaged:    systemdManaged,
		flowInspector:     newVPNFlowInspector(),
		flowASNLookup:     newRIPEDestinationASNLookup(nil),
		watchers:          make(map[chan streamMessage]struct{}),
		broadcastInterval: 2 * time.Second,
		gateways:          make(map[string]string),
	}
	server.flowRunner = &tracedRunner{base: conntrackCLIRunner{}, withID: conntrackCLIRunner{includeID: true},
		routes: routingManager, enabled: server.flowTrackingEnabled, open: func() (packetReader, error) { return flowtrace.Open() }}
	if prewarmScheduler != nil {
		if diagLogger != nil {
			prewarmScheduler.SetLogger(diagLogger)
		}
		prewarmScheduler.SetProgressHandler(func(progress prewarm.Progress) {
			server.broadcastEvent("prewarm", progress)
		})
	}
	if resolverScheduler != nil {
		resolverScheduler.SetProgressHandler(func(progress routing.ResolverProgress) {
			server.broadcastEvent("resolver", progress)
		})
	}
	return server, nil
}

// Router constructs the http.Handler with all routes.
func (s *Server) Router() (http.Handler, error) {
	if err := s.refreshState(); err != nil {
		return nil, err
	}
	s.applyAutostart()

	r := chi.NewRouter()
	r.Use(middleware.RealIP)
	r.Use(middleware.RequestID)
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)

	// Static assets — public, needed by the login page.
	staticFS, err := fs.Sub(ui.Assets, "web/static")
	if err != nil {
		return nil, err
	}
	r.Handle("/static/*", http.StripPrefix("/static/", http.FileServer(http.FS(staticFS))))

	// Auth endpoints — always public.
	r.Get("/login", s.handleLoginGet)
	r.Post("/login", s.handleLoginPost)
	r.Post("/logout", s.handleLogout)

	// All remaining routes require authentication.
	r.Group(func(protected chi.Router) {
		protected.Use(s.auth.Middleware)

		protected.Get("/", s.handleIndex)

		protected.Route("/api", func(api chi.Router) {
			api.Get("/groups", s.handleListGroups)
			api.Post("/groups", s.handleCreateGroup)
			api.Get("/groups/{id}", s.handleGetGroup)
			api.Put("/groups/{id}", s.handleUpdateGroup)
			api.Delete("/groups/{id}", s.handleDeleteGroup)
			api.Post("/routing/asn-preview", s.handleASNPreview)
			api.Get("/resolver/status", s.handleResolverStatus)
			api.Post("/resolver/run", s.handleResolverRun)
			api.Post("/resolver/clear-run", s.handleResolverClearRun)
			api.Get("/remote-lists", s.handleListRemoteLists)
			api.Post("/remote-lists", s.handleCreateRemoteList)
			api.Post("/remote-lists/refresh", s.handleRefreshAllRemoteLists)
			api.Get("/remote-lists/{id}/entries", s.handleGetRemoteListEntries)
			api.Put("/remote-lists/{id}", s.handleUpdateRemoteList)
			api.Delete("/remote-lists/{id}", s.handleDeleteRemoteList)
			api.Post("/remote-lists/{id}/refresh", s.handleRefreshRemoteList)
			api.Get("/prewarm/status", s.handlePrewarmStatus)
			api.Post("/prewarm/run", s.handlePrewarmRun)
			api.Post("/prewarm/clear-run", s.handlePrewarmClearRun)
			api.Post("/prewarm/stop", s.handlePrewarmStop)
			api.Get("/auth/token", s.handleGetAuthToken)
			api.Post("/auth/token", s.handleRegenerateAuthToken)
			api.Post("/auth/password", s.handleChangePassword)

			api.Get("/vpns", s.handleListVPNs)
			api.Post("/vpns", s.handleCreateVPN)
			api.Get("/vpns/{name}", s.handleGetVPN)
			api.Put("/vpns/{name}", s.handleUpdateVPN)
			api.Delete("/vpns/{name}", s.handleDeleteVPN)
			api.Post("/vpns/{name}/restart", s.handleRestartVPN)
			api.Get("/vpns/{name}/routing-inspector", s.handleVPNRoutingInspector)
			api.Post("/vpns/{name}/flow-inspector/start", s.handleStartVPNFlowInspector)
			api.Get("/vpns/{name}/flow-inspector/{sessionID}", s.handlePollVPNFlowInspector)
			api.Post("/vpns/{name}/flow-inspector/{sessionID}/stop", s.handleStopVPNFlowInspector)
			api.Get("/devices", s.handleListDevices)

			api.Get("/configs", s.handleListConfigs)
			api.Get("/configs/{name}/file", s.handleReadConfig)
			api.Put("/configs/{name}/file", s.handleWriteConfig)
			api.Post("/configs/{name}/start", s.handleStartVPN)
			api.Post("/configs/{name}/stop", s.handleStopVPN)
			api.Post("/configs/{name}/autostart", s.handleAutostart)
			api.Post("/reload", s.handleReload)
			api.Post("/system/restart", s.handleSystemRestart)
			api.Get("/stats", s.handleStats)
			api.Get("/stream", s.handleStream)
			api.Get("/speedtest/stream", s.handleSpeedtestStream)
			api.Get("/settings", s.handleGetSettings)
			api.Put("/settings", s.handleSaveSettings)
			api.Get("/update/status", s.handleUpdateStatus)
			api.Post("/update/check", s.handleCheckUpdates)
			api.Post("/update/apply", s.handleApplyUpdate)
			api.Get("/backup/export", s.handleExportBackup)
			api.Post("/backup/import", s.handleImportBackup)
		})
	})

	return r, nil
}

// StartBackground launches the broadcaster loop.
func (s *Server) StartBackground(stop <-chan struct{}) {
	ticker := time.NewTicker(s.broadcastInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			s.broadcastUpdate(nil)
		case <-stop:
			return
		}
	}
}
