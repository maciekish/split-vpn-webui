package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"split-vpn-webui/internal/auth"
	"split-vpn-webui/internal/backup"
	"split-vpn-webui/internal/config"
	"split-vpn-webui/internal/database"
	"split-vpn-webui/internal/diaglog"
	"split-vpn-webui/internal/latency"
	"split-vpn-webui/internal/prewarm"
	"split-vpn-webui/internal/remotelist"
	"split-vpn-webui/internal/routing"
	"split-vpn-webui/internal/server"
	"split-vpn-webui/internal/settings"
	"split-vpn-webui/internal/stats"
	"split-vpn-webui/internal/systemd"
	"split-vpn-webui/internal/update"
	"split-vpn-webui/internal/util"
	"split-vpn-webui/internal/version"
	"split-vpn-webui/internal/vpn"
)

const defaultDataDir = "/data/split-vpn-webui"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "tunnel" {
		runTunnelCommand(os.Args[2:])
		return
	}

	addr := flag.String("addr", "127.0.0.1:8091", "listen address (host:port)")
	dataDir := flag.String("data-dir", defaultDataDir, "persistent data directory")
	dbPath := flag.String("db", "", "SQLite database path (defaults to <data-dir>/stats.db)")
	poll := flag.Duration("poll", 2*time.Second, "statistics poll interval")
	history := flag.Int("history", 120, "number of samples to retain for charts")
	latencyInterval := flag.Duration("latency-interval", 10*time.Second, "latency refresh interval")
	systemdMode := flag.Bool("systemd", false, "indicate the process is managed by systemd")
	versionOnly := flag.Bool("version", false, "print version and exit")
	versionJSON := flag.Bool("version-json", false, "print version metadata as JSON and exit")
	selfUpdateRun := flag.Bool("self-update-run", false, "run pending self-update job and exit")
	flag.Parse()

	if *versionJSON {
		payload, err := version.Current().JSON()
		if err != nil {
			log.Fatalf("failed to encode version JSON: %v", err)
		}
		fmt.Println(string(payload))
		return
	}
	if *versionOnly {
		fmt.Println(version.Current().String())
		return
	}

	// Ensure the data directory tree exists.
	for _, sub := range []string{"", "vpns", "units", "logs", "updates"} {
		dir := filepath.Join(*dataDir, sub)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			log.Fatalf("failed to create directory %s: %v", dir, err)
		}
	}
	if *selfUpdateRun {
		updater, err := update.NewManager(update.Options{
			DataDir:    *dataDir,
			BinaryPath: filepath.Join(*dataDir, "split-vpn-webui"),
		})
		if err != nil {
			log.Fatalf("failed to initialize updater for self-update mode: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		if err := updater.RunPendingJob(ctx); err != nil {
			log.Fatalf("self-update run failed: %v", err)
		}
		return
	}

	resolvedDB := *dbPath
	if resolvedDB == "" {
		resolvedDB = filepath.Join(*dataDir, "stats.db")
	}

	db, err := database.Open(resolvedDB)
	if err != nil {
		log.Fatalf("failed to open database %s: %v", resolvedDB, err)
	}
	defer db.Close()
	if err := database.Cleanup(db); err != nil {
		log.Printf("warning: failed to prune stale stats history: %v", err)
	}

	settingsPath := filepath.Join(*dataDir, "settings.json")
	settingsManager := settings.NewManager(settingsPath)
	diagLogger := diaglog.New(filepath.Join(*dataDir, "logs", "diagnostics.log"))
	defer func() {
		if err := diagLogger.Close(); err != nil {
			log.Printf("warning: failed to close diagnostics log: %v", err)
		}
	}()

	authManager := auth.NewManager(settingsManager)
	if err := authManager.EnsureDefaults(); err != nil {
		log.Fatalf("failed to initialise auth: %v", err)
	}

	// VPN config discovery scans the vpns/ subdirectory.
	vpnsDir := filepath.Join(*dataDir, "vpns")
	cfgManager := config.NewManager(vpnsDir)
	systemdManager := systemd.NewManager(*dataDir)
	if err := systemdManager.WriteBootHook(); err != nil {
		log.Printf("warning: failed to write boot hook: %v", err)
	}
	updater, err := update.NewManager(update.Options{
		DataDir:    *dataDir,
		BinaryPath: filepath.Join(*dataDir, "split-vpn-webui"),
		Systemd:    systemdManager,
	})
	if err != nil {
		log.Fatalf("failed to initialize updater: %v", err)
	}
	vpnManager, err := vpn.NewManager(vpnsDir, nil, systemdManager)
	if err != nil {
		log.Fatalf("failed to initialize vpn manager: %v", err)
	}
	routingManager, err := routing.NewManager(db, vpnManager)
	if err != nil {
		log.Fatalf("failed to initialize routing manager: %v", err)
	}
	remoteListManager, err := remotelist.NewManager(db)
	if err != nil {
		log.Fatalf("failed to initialize remote list manager: %v", err)
	}
	routingManager.SetRemoteListProvider(remoteListManager)
	if err := routingManager.Apply(context.Background()); err != nil {
		log.Printf("warning: failed to apply routing state on startup: %v", err)
	}
	backupManager, err := backup.NewManager(
		cfgManager,
		settingsManager,
		vpnManager,
		routingManager,
		remoteListManager,
		systemdManager,
	)
	if err != nil {
		log.Fatalf("failed to initialize backup manager: %v", err)
	}
	resolverScheduler, err := routing.NewResolverScheduler(routingManager, settingsManager)
	if err != nil {
		log.Fatalf("failed to initialize resolver scheduler: %v", err)
	}
	// A remote list whose content actually changed must reapply ipsets, dnsmasq
	// and iptables; domain/ASN lists additionally need a resolver pass so their
	// new selectors get resolved to prefixes.
	remoteListManager.SetChangeHandler(func(ctx context.Context, changed []remotelist.RefreshResult) {
		if err := routingManager.Apply(ctx); err != nil {
			log.Printf("warning: failed to apply routing state after remote list change: %v", err)
		}
		if !remoteListChangeNeedsResolver(changed) {
			return
		}
		if err := resolverScheduler.TriggerNow(); err != nil && !errors.Is(err, routing.ErrResolverRunInProgress) {
			log.Printf("warning: failed to trigger resolver after remote list change: %v", err)
		}
	})
	prewarmScheduler, err := prewarm.NewScheduler(db, settingsManager, routingManager, vpnManager, nil)
	if err != nil {
		log.Fatalf("failed to initialize prewarm scheduler: %v", err)
	}

	storedSettings, err := settingsManager.Get()
	if err != nil {
		log.Printf("warning: failed to load settings: %v", err)
	}
	diagEnabled := false
	if storedSettings.DebugLogEnabled != nil {
		diagEnabled = *storedSettings.DebugLogEnabled
	}
	if err := diagLogger.Configure(diagEnabled, storedSettings.DebugLogLevel); err != nil {
		log.Printf("warning: failed to configure diagnostics logging: %v", err)
	}

	collector := stats.NewCollector("", *poll, *history)
	if storedSettings.WANInterface != "" {
		collector.SetWANInterface(storedSettings.WANInterface)
	}
	latencyMonitor := latency.NewMonitor(*latencyInterval)

	listenAddr := resolveListenAddress(*addr, storedSettings.ListenInterface)

	srv, err := server.New(
		cfgManager,
		vpnManager,
		routingManager,
		resolverScheduler,
		remoteListManager,
		prewarmScheduler,
		systemdManager,
		collector,
		latencyMonitor,
		settingsManager,
		diagLogger,
		authManager,
		backupManager,
		updater,
		*systemdMode,
	)
	if err != nil {
		log.Fatalf("failed to build server: %v", err)
	}
	if err := resolverScheduler.Start(); err != nil {
		log.Fatalf("failed to start resolver scheduler: %v", err)
	}
	defer func() {
		if err := resolverScheduler.Stop(); err != nil {
			log.Printf("resolver scheduler stop warning: %v", err)
		}
	}()
	if err := prewarmScheduler.Start(); err != nil {
		log.Fatalf("failed to start prewarm scheduler: %v", err)
	}
	defer func() {
		if err := prewarmScheduler.Stop(); err != nil {
			log.Printf("prewarm scheduler stop warning: %v", err)
		}
	}()
	if err := remoteListManager.Start(); err != nil {
		log.Fatalf("failed to start remote list scheduler: %v", err)
	}
	defer func() {
		if err := remoteListManager.Stop(); err != nil {
			log.Printf("remote list scheduler stop warning: %v", err)
		}
	}()

	router, err := srv.Router()
	if err != nil {
		log.Fatalf("failed to prepare router: %v", err)
	}
	if err := collector.LoadHistory(db); err != nil {
		log.Printf("warning: failed to load persisted stats history: %v", err)
	}

	stop := make(chan struct{})
	go collector.Start(stop)
	go srv.StartBackground(stop)

	httpServer := &http.Server{
		Addr:        listenAddr,
		Handler:     router,
		ReadTimeout: 15 * time.Second,
		// WriteTimeout is intentionally not set (or set long) because SSE
		// connections are long-lived; a strict timeout would drop them.
		WriteTimeout: 0,
		IdleTimeout:  120 * time.Second,
	}

	go func() {
		log.Printf("split-vpn-webui listening on %s (data: %s)", listenAddr, *dataDir)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("http server error: %v", err)
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	<-sigCh
	log.Println("shutting down...")
	close(stop)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(ctx); err != nil {
		log.Printf("graceful shutdown error: %v", err)
	}
	if err := srv.ShutdownFlowTracking(); err != nil {
		log.Printf("flow tracking cleanup warning: %v", err)
	}
	if err := collector.Persist(db); err != nil {
		log.Printf("warning: failed to persist stats history: %v", err)
	}
}

// remoteListChangeNeedsResolver reports whether any changed list feeds a
// selector that must be resolved to prefixes before it can populate an ipset.
func remoteListChangeNeedsResolver(changed []remotelist.RefreshResult) bool {
	for _, item := range changed {
		switch item.Kind {
		case remotelist.KindASN, remotelist.KindDomain, remotelist.KindWildcard:
			return true
		}
	}
	return false
}

func resolveListenAddress(defaultAddr, listenInterface string) string {
	host, port, err := net.SplitHostPort(defaultAddr)
	if err != nil {
		trimmed := strings.TrimPrefix(defaultAddr, ":")
		if trimmed == "" {
			port = "8091"
		} else {
			port = trimmed
		}
		host = ""
	}
	if listenInterface == "" {
		if defaultAddr == "127.0.0.1:8091" && isLoopbackHost(host) {
			if lanIP, err := util.DetectLANIPv4(); err == nil && lanIP != "" {
				return net.JoinHostPort(lanIP, port)
			}
		}
		if host == "" {
			return ":" + port
		}
		return net.JoinHostPort(host, port)
	}
	ip, err := util.InterfaceIPv4(listenInterface)
	if err != nil || ip == "" {
		log.Printf("warning: unable to resolve IP for interface %s: %v", listenInterface, err)
		if host == "" {
			return ":" + port
		}
		return net.JoinHostPort(host, port)
	}
	return net.JoinHostPort(ip, port)
}

func isLoopbackHost(host string) bool {
	trimmed := strings.TrimSpace(strings.Trim(host, "[]"))
	if trimmed == "" {
		return false
	}
	if strings.EqualFold(trimmed, "localhost") {
		return true
	}
	ip := net.ParseIP(trimmed)
	return ip != nil && ip.IsLoopback()
}
