package server

import (
	"context"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/0ceanslim/grain/client"
	"github.com/0ceanslim/grain/client/core/tools"
	"github.com/0ceanslim/grain/config"
	cfgType "github.com/0ceanslim/grain/config/types"
	relay "github.com/0ceanslim/grain/server/api"
	"github.com/0ceanslim/grain/server/branding"
	"github.com/0ceanslim/grain/server/db/nostrdb"
	"github.com/0ceanslim/grain/server/handlers"
	"github.com/0ceanslim/grain/server/metrics"
	"github.com/0ceanslim/grain/server/utils"
	"github.com/0ceanslim/grain/server/utils/log"
	"github.com/0ceanslim/grain/server/validation"

	"golang.org/x/net/websocket"
)

// Run starts the GRAIN relay server with configuration management and graceful shutdown
func Run() error {
	// Ensure required configuration files exist
	if err := ensureConfigFiles(); err != nil {
		return fmt.Errorf("failed to ensure config files: %w", err)
	}

	// Load initial configuration and setup logging
	cfg, err := config.LoadConfig(config.ConfigPath("config.yml"))
	if err != nil {
		return fmt.Errorf("failed to load initial config: %w", err)
	}
	resolveLogFile(cfg)
	log.InitializeLoggers(cfg)

	// Overlay the NIP-11 limitation block from live config at serve time so
	// the info document advertises what the relay actually enforces (rather
	// than the stale/zero values baked into relay_metadata.json). Only the
	// config-backed fields are set; anything else on disk is left as-is.
	// X-Forwarded-For is believed only from these peers (GetClientIP).
	utils.TrustedProxiesProvider = func() []string {
		if c := config.GetConfig(); c != nil {
			return c.Server.TrustedProxies
		}
		return nil
	}

	utils.LimitationProvider = func(lim *utils.RelayLimitation) {
		c := config.GetConfig()
		if c == nil {
			return
		}
		lim.MaxMessageLength = c.RateLimit.MaxEventSize     // whole-event byte cap
		lim.MaxContentLength = c.RateLimit.MaxContentLength // content-field char cap (0 = unset)
		lim.MaxSubscriptions = c.Server.MaxSubscriptionsPerClient
		lim.MaxLimit = c.Server.ImplicitReqLimit // max events returned per REQ
		lim.AuthRequired = c.Auth.Required
		lim.PaymentRequired = false // grain has no payment gate
		// restricted_writes: true when a gate governs *who* may write.
		if wl := config.GetWhitelistConfig(); wl != nil {
			lim.RestrictedWrites = config.WhitelistEnforced(wl)
		}
		// created_at bounds: advertise the same window the timestamp validator
		// enforces (recomputed per request so relative "now±X" bounds stay live).
		minTs, maxTs := validation.ResolveTimeBounds(c)
		lim.CreatedAtLowerLimit = &minTs
		lim.CreatedAtUpperLimit = &maxTs
	}

	// Setup configuration file watchers and signal handlers
	restartChan := make(chan struct{}, 1) // Buffered channel to prevent blocking
	signalChan := make(chan os.Signal, 1)

	startConfigWatchers(restartChan)
	// Wire the NIP-86 grain_reloadconfig method's restart trigger
	// into the same channel the file watcher uses. Non-blocking
	// send: if a restart is already queued we don't need to enqueue
	// another one.
	config.SetTriggerRestart(func() {
		select {
		case restartChan <- struct{}{}:
		default:
		}
	})

	// Provide server-side counters to NIP-86 grain_stats_overview.
	// Hook pattern (instead of an import) — server already imports
	// server/api for the dispatcher, so the reverse direction
	// would cycle. Atomic loads keep the call cheap.
	startTime := time.Now()
	relay.SetServerStatsHook(func() relay.ServerStats {
		limitMB := 0
		if c := config.GetConfig(); c != nil {
			limitMB = c.ResourceLimits.HeapSizeMB
		}
		return relay.ServerStats{
			ActiveConnections: currentConnections.Load(),
			TotalMessagesSent: atomic.LoadInt64(&totalMessagesSent),
			UptimeSeconds:     int64(time.Since(startTime).Seconds()),
			Version:           Version,
			BuildTime:         BuildTime,
			GitCommit:         GitCommit,
			MemHeapBytes:      heapInUse(),
			MemLimitMB:        limitMB,
		}
	})

	// Levels for the metrics history and /metrics (#12). The counters
	// and their history live for the whole process.
	metrics.SetGauges(func() metrics.Gauges {
		g := metrics.Gauges{
			Conns:          currentConnections.Load(),
			HeapBytes:      heapInUse(),
			HeapLimitBytes: heapLimit(),
			MessagesSent:   atomic.LoadInt64(&totalMessagesSent),
			UptimeSeconds:  int64(time.Since(startTime).Seconds()),
		}
		if db := nostrdb.GetDB(); db != nil {
			if used, total, ok := db.MapUsage(); ok {
				g.DBUsedBytes, g.DBMapBytes = int64(used), int64(total)
			}
			g.WriteErrors = int64(db.WriteErrorCount())
			if n, ok := relay.EventTotal(db); ok {
				g.DBEvents = int64(n)
			}
		}
		return g
	})
	metrics.Start(config.GetDataDir())

	signal.Notify(signalChan, syscall.SIGINT, syscall.SIGTERM)

	log.Startup().Info("GRAIN relay server starting")

	// Main server lifecycle loop
	for {
		// Create shutdown channel for this instance
		shutdownChan := make(chan struct{})

		// Start server instance in goroutine
		go func() {
			runServerInstance(shutdownChan, restartChan, signalChan)
		}()

		// Wait for restart or shutdown signal
		select {
		case <-restartChan:
			log.Startup().Info("Restarting server due to configuration change")
			close(shutdownChan)         // Signal server instance to shutdown
			time.Sleep(3 * time.Second) // Brief pause before restart

			// Reset configurations to allow fresh loading
			resetConfigurations()
			restartedForConfig.Store(true)
			continue
		case <-signalChan:
			log.Startup().Info("Shutting down server gracefully")
			close(shutdownChan)         // Signal server instance to shutdown
			time.Sleep(1 * time.Second) // Allow cleanup time
			metrics.Flush()
			return nil
		}
	}
}

// ensureConfigFiles creates default configuration files if they don't exist
func ensureConfigFiles() error {
	return config.EnsureAllConfigFiles()
}

// startConfigWatchers starts file watchers for configuration files
func startConfigWatchers(restartChan chan<- struct{}) {
	watchFiles := []string{
		"config.yml",
		"whitelist.yml",
		"blacklist.yml",
		"relay_metadata.json",
	}

	for _, file := range watchFiles {
		go config.WatchConfigFile(config.ConfigPath(file), restartChan)
	}
}

// runServerInstance runs a single server instance until shutdown signal
func runServerInstance(shutdownChan <-chan struct{}, restartChan <-chan struct{}, signalChan <-chan os.Signal) {
	// Load all configuration files
	cfg, err := loadAllConfigs()
	if err != nil {
		log.Startup().Error("Failed to load configurations", "error", err)
		return
	}

	// Per-instance context. Cancelled when this instance tears down (config
	// reload, restart, or signal), which stops every background goroutine the
	// instance started instead of leaking a fresh set on each restart (#93).
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Initialize nostrdb database
	dbPath := cfg.Database.Path
	if dbPath == "" {
		dbPath = "data"
	}
	if !filepath.IsAbs(dbPath) {
		dbPath = filepath.Join(config.GetDataDir(), dbPath)
	}
	mapSizeMB := cfg.Database.MapSizeMB
	if mapSizeMB <= 0 {
		mapSizeMB = 65536 // 64GB ceiling (sparse virtual reservation on Linux, not a preallocation)
	}

	// Ensure data directory exists
	if err := os.MkdirAll(dbPath, 0755); err != nil {
		log.Startup().Error("Failed to create database directory", "path", dbPath, "error", err)
		return
	}

	db, err := nostrdb.OpenWithOptions(dbPath, nostrdb.Options{
		MapSizeMB:     mapSizeMB,
		IngestThreads: 4,
		FulltextKinds: cfg.Database.FulltextKinds,
	})
	dbAvailable := err == nil
	if err != nil {
		log.Startup().Error("Failed to open nostrdb", "path", dbPath, "error", err)
	} else {
		nostrdb.SetGlobalDB(db)
		// The ledger lives with the DB it describes. It records under either
		// retention clock so switching clocks leaves no gap.
		if cfg.EventPurge.Enabled {
			ledgerPath := filepath.Join(dbPath, "arrivals.log")
			if err := db.TrackArrivals(ctx, ledgerPath, cfg.EventPurge.LateArrival()); err != nil {
				log.Startup().Warn("Late-arrival ledger unavailable; purge will age every event from created_at",
					"path", ledgerPath, "error", err)
			}
		}
	}
	defer func() {
		if db != nil {
			db.Close()
		}
	}()

	// Initialize all subsystems
	if err := initializeSubsystems(ctx, cfg); err != nil {
		log.Startup().Error("Failed to initialize subsystems", "error", err)
		return
	}

	startMetricsListener(ctx, cfg.Metrics)

	// Tear down the client subsystem on instance stop. ctx cancellation stops
	// the periodic client goroutines; this closes the core relay pool itself,
	// which ctx can't reach (#93).
	defer func() {
		if err := client.ShutdownClient(); err != nil {
			log.Startup().Warn("Error shutting down client subsystem", "error", err)
		}
	}()

	// Setup HTTP server
	httpServer := setupHTTPServer(cfg)
	defer func() {
		log.Startup().Debug("Closing HTTP server")
		httpServer.Close()
	}()

	// Start background services (pass DB availability status)
	startBackgroundServices(ctx, cfg, dbAvailable)

	log.Startup().Info("Server instance started successfully",
		"database_available", dbAvailable,
		"port", cfg.Server.Port)

	// Wait for shutdown, restart, or signal
	select {
	case <-shutdownChan:
		log.Startup().Debug("Server instance received shutdown signal")
	case <-restartChan:
		log.Startup().Debug("Server instance received restart signal")
		// Don't reset configs here - let main loop handle it
	case <-signalChan:
		log.Startup().Debug("Server instance received OS signal")
	}
}

// resolveLogFile anchors a relative logging.file at the data directory. It
// must run before every InitializeLoggers call: the first one in Run used to
// get the raw "debug.log", so everything up to initializeSubsystems — startup
// lines, the nostrdb open and its migrations — went to the process's working
// directory instead of --data-dir.
func resolveLogFile(cfg *cfgType.ServerConfig) {
	if !filepath.IsAbs(cfg.Logging.File) {
		cfg.Logging.File = filepath.Join(config.GetDataDir(), cfg.Logging.File)
	}
}

// loadAllConfigs loads all configuration files with error handling
func loadAllConfigs() (*cfgType.ServerConfig, error) {
	cfg, err := config.LoadConfig(config.ConfigPath("config.yml"))
	if err != nil {
		return nil, fmt.Errorf("failed to load server config: %w", err)
	}

	if _, err := config.LoadWhitelistConfig(config.ConfigPath("whitelist.yml")); err != nil {
		log.Startup().Error("Failed to load whitelist config", "error", err, "file", "whitelist.yml")
	}

	if _, err := config.LoadBlacklistConfig(config.ConfigPath("blacklist.yml")); err != nil {
		log.Startup().Error("Failed to load blacklist config", "error", err, "file", "blacklist.yml")
	}

	return cfg, nil
}

// initializeSubsystems sets up all server subsystems. ctx is the per-instance
// context that bounds the background goroutines started here (#93).
func initializeSubsystems(ctx context.Context, cfg *cfgType.ServerConfig) error {
	log.Startup().Debug("Initializing server subsystems")

	// This instance runs with every saved section; nothing waits for Apply.
	config.ClearPending()

	// Re-initialize logger with current configuration
	resolveLogFile(cfg)
	log.InitializeLoggers(cfg)

	// Set resource limits
	config.SetResourceLimit(&cfg.ResourceLimits)

	// Configure rate and size limiting
	config.SetRateLimit(cfg)
	config.SetSizeLimit(cfg)

	// Clear any temporary bans from previous instance
	config.ClearTemporaryBans()

	// Load relay metadata and wire the admin write path: NIP-86's
	// changerelay* methods need to write back through the same
	// atomic-write + watcher-suppression pipeline the config files
	// use, but server/utils can't import config (would cycle), so
	// startup installs hooks into the loader.
	metadataPath := config.ConfigPath("relay_metadata.json")
	utils.SetRelayMetadataWritePath(metadataPath)
	utils.SetAdminWriteHooks(config.AtomicWriteFile, config.SuppressWatcherFor)
	if err := utils.LoadRelayMetadata(metadataPath); err != nil {
		log.Startup().Error("Failed to load relay metadata", "error", err, "file", "relay_metadata.json")
	}

	// Branding images grain stores (grain_storebrandingimage, the /admin
	// upload) live on the data volume (<data dir>/branding), served at
	// /branding/ and kept in the metadata as relay-relative paths. NIP-11
	// makes such a path absolute per request (auth.relay_url, else the
	// request's origin), so clients on other origins can load it. Values
	// set any other way are served exactly as set.
	branding.SetDir(config.ConfigPath("branding"))
	// Read per request so a hot-reloaded auth.relay_url applies at once.
	utils.PublicBaseProvider = func(r *http.Request) string {
		relayURL := ""
		if c := config.GetConfig(); c != nil {
			relayURL = c.Auth.RelayURL
		}
		return branding.PublicBase(relayURL, r)
	}

	// Wire the relay's own web pages (header logo, favicon, browser-tab
	// title, PWA manifest) to the live relay metadata. Reading through
	// GetRelayMetadataCopy on each call means a NIP-86 changerelayname /
	// changerelayicon / grain_changerelaylogo[light] (the /admin relay-information
	// form) shows up on the next page render without a restart. Nothing set
	// => grain's own "🌾 grain" logo, title and icons.
	client.SetRelayBranding(func() client.RelayBranding {
		m := utils.GetRelayMetadataCopy()
		return client.RelayBranding{Name: m.Name, Icon: m.Icon, Logo: m.Logo, LogoLight: m.LogoLight}
	})

	// First-run owner provisioning. GRAIN_OWNER_PUBKEY is the
	// declarative path — wins over whatever the JSON says and is
	// re-applied every startup (never written to disk). If the var
	// isn't set and the metadata has no owner, log a WARN so the
	// operator knows to visit /setup (the page itself is the primary
	// signal — banner on every page — but the log line helps anyone
	// watching `docker logs` too).
	if envHex, ok := resolveOwnerEnv(); ok {
		utils.OverrideRelayOwnerInMemory(envHex)
		log.Startup().Info("Relay owner set from GRAIN_OWNER_PUBKEY", "pubkey", envHex)
	} else if utils.IsRelayUnowned() {
		log.Startup().Warn("Relay has no owner configured — visit /setup to claim ownership")
	}

	// Wire up real-time event broadcasting to active subscribers
	handlers.OnEventStored = BroadcastEvent

	// Initialize client package with server configuration. This must happen
	// BEFORE InitializePubkeyCache because the initial blacklist refresh
	// fetches per-author NIP-65 mute lists via the core client; without it
	// the first refresh produces an empty grouped-mutelist cache and the
	// dashboard sees zero mutelist entries until the next scheduled refresh
	// (mutelist_cache_refresh_minutes later — up to 30 min by default).
	if err := client.InitializeClient(ctx, cfg); err != nil {
		log.Startup().Error("Failed to initialize client package", "error", err)
		return fmt.Errorf("client initialization failed: %w", err)
	}

	// Load the owner's synced private mute list (#60) BEFORE the cache init
	// below — the initial blacklist refresh folds the sidecar in as a source,
	// so loading it afterwards (as we used to) left the enforcement cache
	// empty until the next scheduled refresh, even though the dashboard's
	// in-memory count looked correct. Data dir is set in main before any of
	// this runs.
	config.LoadAdminMutelist()

	// Initialize pubkey cache system (after client init — see comment above)
	config.InitializePubkeyCache(ctx)

	log.Startup().Info("Server subsystems initialized successfully")
	return nil
}

// restartedForConfig is set by the lifecycle loop before it starts an
// instance to replace one torn down by a config change.
var restartedForConfig atomic.Bool

// setupHTTPServer creates and starts the HTTP server
func setupHTTPServer(cfg *cfgType.ServerConfig) *http.Server {
	mux := initClient()

	server := &http.Server{
		Addr:         cfg.Server.Port,
		Handler:      mux,
		ReadTimeout:  time.Duration(cfg.Server.ReadTimeout) * time.Second,
		WriteTimeout: time.Duration(cfg.Server.WriteTimeout) * time.Second,
		IdleTimeout:  time.Duration(cfg.Server.IdleTimeout) * time.Second,
		ConnContext:  withCorkConn,
	}

	go func() {
		if restartedForConfig.Load() {
			fmt.Printf("Server restarted after a config change, running on http://localhost%s\n", cfg.Server.Port)
		} else {
			fmt.Printf("Server is running on http://localhost%s\n", cfg.Server.Port)
		}
		log.Startup().Info("HTTP server started",
			"address", cfg.Server.Port,
			"read_timeout", cfg.Server.ReadTimeout,
			"write_timeout", cfg.Server.WriteTimeout,
			"idle_timeout", cfg.Server.IdleTimeout)

		// ListenAndServe, with each connection wrapped so its websocket
		// write loop can batch frames (see corkConn).
		addr := server.Addr
		if addr == "" {
			addr = ":http"
		}
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			log.Startup().Error("HTTP server error", "error", err)
			return
		}
		if err := server.Serve(corkListener{ln}); err != nil && err != http.ErrServerClosed {
			log.Startup().Error("HTTP server error", "error", err)
		}
	}()

	return server
}

// startBackgroundServices starts all background services. ctx bounds every
// goroutine started here to the lifetime of the server instance (#93).
func startBackgroundServices(ctx context.Context, cfg *cfgType.ServerConfig, dbAvailable bool) {
	log.Startup().Debug("Starting background services",
		"database_available", dbAvailable)

	// Always start these services regardless of DB availability
	// Start client statistics monitoring
	go InitStatsMonitoring(ctx)

	// Load IP blocklist (admin + sidecar) and start the temp-ban
	// expiry sweeper. See #62. Both safe to call before the DB is up.
	config.LoadIPBlocklist(cfg.Blacklist)
	config.StartIPBlocklistSweeper(ctx)

	// Only start DB-dependent services if database is available
	if dbAvailable {
		// Start event purging service
		db := nostrdb.GetDB()
		if db != nil {
			go db.ScheduleEventPurging(ctx, cfg, func() ([]string, error) {
				pubkeyCache := config.GetPubkeyCache()
				if err := pubkeyCache.WhitelistComplete(); err != nil {
					return nil, err
				}
				return pubkeyCache.GetWhitelistedPubkeys(), nil
			})

			// NIP-40: rebuild the in-memory expiration heap from
			// stored events, then start the sweeper. Bootstrap runs
			// in a goroutine so a multi-million-event scan doesn't
			// stall startup; the sweeper joins the heap as
			// bootstrap populates it. ctx is intentionally
			// background — the sweeper runs for the lifetime of
			// this server instance and is unwound by process exit.
			go func() {
				if err := db.BootstrapExpirations(); err != nil {
					log.Startup().Error("NIP-40 expiration bootstrap failed", "error", err)
				}
			}()
			go db.RunExpirationSweeper(ctx)

			// Surface LMDB map usage (WARN 80% / ERROR 95%) so a filling
			// database is visible before writes start getting rejected.
			db.StartMapUsageMonitor(ctx, 10*time.Minute)

			// #47: pull users' events from their outbox relays.
			startUserSync(ctx, cfg, db)
		}

		log.Startup().Info("All background services started")
	} else {
		log.Startup().Warn("Database-dependent services disabled",
			"disabled_services", "event_purging")
		log.Startup().Info("Non-database background services started")
	}
}

// resetConfigurations resets all configuration state for restart
func resetConfigurations() {
	config.ResetConfig()
	config.ResetWhitelistConfig()
	config.ResetBlacklistConfig()
	// Size limits are held behind a sync.Once; clear it so the reloaded
	// config's max_event_size / max_content_length / per-kind limits are
	// re-applied instead of keeping the first-loaded values.
	config.ResetSizeLimiter()
}

// initClient initializes the HTTP application routes and middleware
func initClient() http.Handler {
	mux := http.NewServeMux()

	// Main route handles WebSocket upgrades, NIP-11 relay info, and web interface
	mux.HandleFunc("/", initRoot)

	// Register API endpoints only (no view routes)
	client.RegisterEndpoints(mux)

	// Register PWA routes
	client.RegisterPWARoutes(mux)

	return mux // Return the mux as the HTTP handler
}

// wsServer handles WebSocket connections for the Nostr relay protocol
var wsServer = &websocket.Server{
	Handshake: func(config *websocket.Config, r *http.Request) error {
		// Skip origin check for maximum compatibility
		return nil
	},
	Handler: websocket.Handler(ClientHandler),
}

// initRoot handles the root endpoint, routing between WebSocket, NIP-11, and web interface
func initRoot(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.Header.Get("Content-Type") == relay.NIP86ContentType:
		// NIP-86 relay management API. Matched ahead of the WebSocket
		// branch because a malformed Upgrade header on a POST request
		// would otherwise swallow it. Auth and owner checks happen
		// inside HandleNIP86 via RequireOwner.
		relay.HandleNIP86(w, r)
	case r.Header.Get("Upgrade") == "websocket":
		// Pre-upgrade per-IP connection rate limit (#61). Rejecting here
		// avoids paying the WS-upgrade cost for connection-storm
		// attempts. Disabled when limit is 0.
		cfg := config.GetConfig()
		if cfg != nil {
			if !EnforceConnectionRateLimit(w, r, cfg.Server.ConnectionRateLimitPerIP) {
				return
			}
		}
		// Handle Nostr WebSocket connections
		wsServer.ServeHTTP(w, r)
	case r.Header.Get("Accept") == "application/nostr+json":
		// Handle NIP-11 relay information requests
		utils.RelayInfoHandler(w, r)
	case r.URL.Path == "/":
		// Serve the main application template. Title follows the operator's
		// configured relay branding (grain's default when none is set).
		data := client.PageData{
			Title: client.RelayPageTitle(),
		}
		client.RenderTemplate(w, data, "app.html")
	case strings.HasPrefix(r.URL.Path, branding.URLPrefix):
		// The relay's own copies of its branding images (favicon, logo,
		// banner); see server/branding.
		branding.ServeHTTP(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/login") || strings.HasPrefix(r.URL.Path, "/logout"):
		// Let API and auth endpoints fall through to be handled by registered endpoints
		http.NotFound(w, r)
	case r.URL.Path == "/favicon.ico" || strings.HasPrefix(r.URL.Path, "/views/") || strings.HasPrefix(r.URL.Path, "/static/") || strings.HasPrefix(r.URL.Path, "/style/"):
		// Serve actual static files from embedded FS (CSS, JS, view templates, etc.).
		// no-cache so a rebuilt binary's updated assets are picked up on the next
		// load without a manual hard-refresh: the bytes are embedded in the binary,
		// so the same URL serves new content after every build.
		w.Header().Set("Cache-Control", "no-cache")
		subFS, _ := fs.Sub(client.GetEmbeddedWWW(), "www")
		fileServer := http.FileServer(http.FS(subFS))
		http.StripPrefix("/", fileServer).ServeHTTP(w, r)
	default:
		// Client-side routes get the app shell; routing.js takes it from
		// there. Anything else is a real 404 for monitors and crawlers, but
		// still renders the shell so a mistyped URL lands a person on home
		// (routing.js rewrites unknown paths to "/") rather than a bare page.
		if !isSPARoute(r.URL.Path) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
		}
		data := client.PageData{
			Title: client.RelayPageTitle(),
		}
		client.RenderTemplate(w, data, "app.html")
	}

}

// isSPARoute reports whether path is one routing.js serves. Keep in sync with
// handleRouteLoad in www/static/js/routing.js ("/" is handled by initRoot).
func isSPARoute(path string) bool {
	switch {
	case path == "/settings":
		return true
	case strings.HasPrefix(path, "/p/") && len(path) > len("/p/"):
		return true
	case strings.HasPrefix(path, "/e/") && len(path) > len("/e/"):
		return true
	}
	return false
}

// resolveOwnerEnv reads GRAIN_OWNER_PUBKEY and returns the
// lowercased-hex pubkey + ok=true if the var is set to a usable
// value. Accepts hex (64 chars) or npub (bech32 — routed through
// tools.DecodeNpub). Malformed values log a WARN and return ok=false
// so the relay still serves traffic, just unowned.
//
// Lives in startup.go (not server/utils) because it depends on the
// client/core/tools package, which utils intentionally doesn't pull in.
func resolveOwnerEnv() (string, bool) {
	raw := strings.TrimSpace(os.Getenv("GRAIN_OWNER_PUBKEY"))
	if raw == "" {
		return "", false
	}
	if strings.HasPrefix(raw, "npub") {
		hex, err := tools.DecodeNpub(raw)
		if err != nil {
			log.Startup().Warn("GRAIN_OWNER_PUBKEY: npub decode failed, ignoring", "error", err)
			return "", false
		}
		return hex, true
	}
	lower := strings.ToLower(raw)
	if len(lower) != 64 || !isHex(lower) {
		log.Startup().Warn("GRAIN_OWNER_PUBKEY: must be 64-char hex or npub, ignoring",
			"length", len(lower))
		return "", false
	}
	return lower, true
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
		case c >= 'a' && c <= 'f':
		default:
			return false
		}
	}
	return true
}

// startMetricsListener serves Prometheus /metrics on metrics.listen when
// metrics are enabled, for this instance's lifetime: an Apply restarts it
// with the new settings. It never shares the relay's public port.
func startMetricsListener(ctx context.Context, mc cfgType.MetricsConfig) {
	if !mc.Enabled {
		return
	}
	srv := &http.Server{
		Addr:              mc.Listen,
		Handler:           metrics.Handler(metrics.BuildInfo{Version: Version, Commit: GitCommit}),
		ReadHeaderTimeout: 5 * time.Second,
	}
	ln, err := net.Listen("tcp", mc.Listen)
	if err != nil {
		log.Startup().Error("Metrics listener not started", "listen", mc.Listen, "error", err)
		return
	}
	log.Startup().Info("Serving Prometheus metrics", "url", "http://"+mc.Listen+"/metrics")
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Startup().Error("Metrics listener stopped", "error", err)
		}
	}()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(shutdown)
	}()
}
