package server

import (
	"context"
	cryptotls "crypto/tls"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/go-chi/chi/v5"
	"nhooyr.io/websocket"

	"github.com/austinkregel/compute-agent-server/internal/allowlist"
	"github.com/austinkregel/compute-agent-server/internal/api"
	"github.com/austinkregel/compute-agent-server/internal/audit"
	"github.com/austinkregel/compute-agent-server/internal/auth"
	servercli "github.com/austinkregel/compute-agent-server/internal/cli"
	"github.com/austinkregel/compute-agent-server/internal/clientaddr"
	"github.com/austinkregel/compute-agent-server/internal/config"
	"github.com/austinkregel/compute-agent-server/internal/database"
	"github.com/austinkregel/compute-agent-server/internal/devices"
	"github.com/austinkregel/compute-agent-server/internal/heartbeat"
	"github.com/austinkregel/compute-agent-server/internal/relay"
	"github.com/austinkregel/compute-agent-server/internal/reports"
	"github.com/austinkregel/compute-agent-server/internal/spa"
	"github.com/austinkregel/compute-agent-server/internal/state"
	tlspkg "github.com/austinkregel/compute-agent-server/internal/tls"
	"github.com/austinkregel/compute-agent-server/internal/traefikcert"
	"github.com/austinkregel/compute-agent-server/internal/traefikroute"
	"github.com/austinkregel/compute-agent-server/internal/ws"
	"github.com/austinkregel/compute-agent/pkg/logging"
)

// Server is the top-level coordinator for the Compute Agent control plane.
type Server struct {
	cfg   *config.Config
	log   *logging.Logger
	store *state.Store

	httpServer *http.Server
	agents     *ws.AgentHandler
	dashboard  *ws.DashboardHandler
	relayer    *relay.Relay
	oidc       *auth.OIDCProvider
	allowlist  *allowlist.Store
	sms        *database.SMSStore
	audit      *audit.Logger
	reports    *reports.Store
	devices    *devices.Registry

	// EnableCLI controls whether the interactive CLI runs. Defaults to true.
	EnableCLI bool
}

// New constructs a fully wired Server. It does not start listening.
func New(ctx context.Context, cfg *config.Config, log *logging.Logger) (*Server, error) {
	store := state.New()

	s := &Server{
		cfg:       cfg,
		log:       log,
		store:     store,
		EnableCLI: true,
	}

	// OIDC (optional). Retried with backoff — a dependency like an OIDC
	// provider deployed alongside this server may not be reachable yet on
	// first boot (e.g. still starting up), and failing instantly here used
	// to crash-loop hammering it every ~1s. Still fails loudly if it never
	// comes up within the budget, surfacing genuinely broken config.
	if cfg.OIDC.Enabled {
		var oidcProvider *auth.OIDCProvider
		err := retryWithBackoff(ctx, time.Second, 30*time.Second, 5*time.Minute, func() error {
			p, err := auth.NewOIDCProvider(ctx, cfg.OIDC, log)
			if err != nil {
				log.Warn("oidc discovery failed, retrying", "error", err)
				return err
			}
			oidcProvider = p
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("oidc init: %w", err)
		}
		s.oidc = oidcProvider
	}

	// Audit trail. Opened before anything that can be audited, and fatal if it
	// cannot be opened, so a bad path or a full disk does not silently leave
	// the control plane unaudited.
	auditLog, err := audit.Open(cfg.AuditLogFile)
	if err != nil {
		return nil, fmt.Errorf("audit log: %w", err)
	}
	s.audit = auditLog
	if s.oidc != nil {
		s.oidc.SetAudit(auditLog)
	}

	// Canonical exec allowlist (persisted; seeded from config on first run).
	allowlistPath := os.Getenv("EXEC_ALLOWLIST_STATE_PATH")
	if allowlistPath == "" {
		allowlistPath = "exec-allowlist.json"
	}
	s.allowlist = allowlist.New(allowlistPath, cfg.ExecAllowedCommands, log)

	// The registered machines, and this server's own key. Fatal if either can't be opened:
	// without them nobody could tell which machine is which, or revoke one.
	db, err := database.Open(cfg.DatabaseDSN)
	if err != nil {
		return nil, fmt.Errorf("the database of registered machines can't be opened: %w", err)
	}
	s.devices, err = devices.Open(db, cfg.IdentityKeyFile, cfg.AuthToken != "", time.Now)
	if err != nil {
		return nil, fmt.Errorf("machine identities: %w", err)
	}
	if _, accepted := s.devices.SharedSecret(); accepted {
		log.Warn("machines can still connect with the shared secret (authToken), which doesn't tell them apart; " +
			"once all have a key of their own, turn it off on the dashboard and remove authToken (docs/DEVICES.md)")
	}

	// SMS history. Non-fatal if its key can't be read — SMS is an optional phone-agent
	// feature, so the server still starts without it and logs why.
	if key, err := database.LoadOrCreateKey(cfg.SMSEncryptionKeyFile); err != nil {
		log.Error("sms encryption key unavailable; SMS history will not be persisted", "error", err)
	} else {
		s.sms = database.NewSMSStore(db, key)
	}

	// Diagnostics reports from devices. Non-fatal like SMS: without it the
	// endpoint answers 503, and the rest of the control plane runs.
	if store, err := reports.Open(cfg.DeviceReportsDir); err != nil {
		log.Error("device reports unavailable; none will be accepted", "dir", cfg.DeviceReportsDir, "error", err)
	} else {
		s.reports = store
	}

	// Agent handler
	maxSkew := time.Duration(cfg.AgentAuthMaxSkewSec) * time.Second
	s.agents = ws.NewAgentHandler(store, log, cfg.AuthToken, maxSkew)
	s.agents.SetDevices(s.devices)

	// Dashboard handler
	s.dashboard = ws.NewDashboardHandler(store, log, s.oidc, cfg.DashboardAllowedOrigins)
	s.dashboard.SetAudit(auditLog)
	s.dashboard.SetInsecureAllowUnauthenticated(s.oidc == nil && cfg.InsecureAllowUnauthenticated)
	s.agents.SetAudit(auditLog)

	// Relay
	s.relayer = relay.New(store, log, s.dashboard)
	s.relayer.SetAudit(auditLog)
	if s.sms != nil {
		s.relayer.SetSMSStore(s.sms)
	}

	// Push the canonical command allowlist to an agent.
	pushAllowlist := func(clientID string) {
		if ws.Refusal(store, clientID, "exec_allowlist") != "" {
			// It runs no commands. It gets the list when it is allowed to.
			return
		}
		ws.SendSignedCommand(store, clientID, "exec_allowlist",
			map[string]any{"commands": s.allowlist.Commands()}, log)
	}
	devicesChanged := func() {
		s.dashboard.Broadcast("devices_changed", map[string]any{})
		// It has the state and scope of the connected ones.
		s.dashboard.BroadcastClientList()
	}
	s.devices.SetOnChange(devicesChanged)

	// Wire agent callbacks
	s.agents.OnAllowed = pushAllowlist
	s.agents.OnRestricted = func(clientID string) {
		s.relayer.EndSessions(clientID, "this machine may not be controlled any more")
	}
	s.agents.OnConnect = func(clientID string) {
		// Also when this connection took the place of one that never closed.
		s.relayer.DetachTerminals(clientID)
		devicesChanged()
		pushAllowlist(clientID)
	}
	// Backstop for a half-open socket: an agent that vanishes without closing
	// its connection (power-cut, dead link) otherwise leaves its handler parked
	// in Read. Generous relative to the heartbeat — a live agent answers a ping
	// every PingIntervalSec, so silence for three pong timeouts means gone.
	s.agents.SetReadTimeout(time.Duration(s.cfg.PongTimeoutSec*3) * time.Second)

	s.agents.OnDisconnect = func(clientID string) {
		s.relayer.DetachTerminals(clientID)
		devicesChanged()
	}
	s.agents.OnMetadataChanged = func(clientID string) {
		s.dashboard.BroadcastClientList()
	}

	s.agents.OnEvent = func(clientID string, msg *ws.Message) {
		// Stats updates are broadcast to dashboards
		if msg.Event == "stats" {
			stats := store.GetStats(clientID)
			s.dashboard.Broadcast("stats", map[string]any{
				"clientId": clientID,
				"data":     stats,
			})

			// Extract and cache OS alerts from stats if present
			if stats != nil {
				if alertsRaw, ok := stats["alerts"]; ok {
					if newAlerts, ok := alertsRaw.(map[string]any); ok {
						prevAlerts := store.GetAlerts(clientID)
						store.SetAlerts(clientID, newAlerts)

						// Broadcast if there are new or changed alerts
						prevCount, _ := prevAlerts["totalCount"].(float64)
						newCount, _ := newAlerts["totalCount"].(float64)
						prevCritical, _ := prevAlerts["hasCritical"].(bool)
						newCritical, _ := newAlerts["hasCritical"].(bool)

						hasNew := prevAlerts == nil ||
							newCount > prevCount ||
							(newCritical && !prevCritical)

						if hasNew {
							if alertList, ok := newAlerts["alerts"].([]any); ok && len(alertList) > 0 {
								s.dashboard.Broadcast("alerts", map[string]any{
									"clientId": clientID,
									"data":     newAlerts,
								})

								// Emit individual os_alert events for critical alerts
								if newCritical {
									count := 0
									for _, a := range alertList {
										if alert, ok := a.(map[string]any); ok {
											if sev, _ := alert["severity"].(string); sev == "critical" {
												s.dashboard.Broadcast("os_alert", map[string]any{
													"clientId": clientID,
													"alert":    alert,
												})
												count++
												if count >= 5 {
													break
												}
											}
										}
									}
								}
							}
						}
					}
				}
			}
		}
		s.relayer.HandleAgentEvent(clientID, msg)
	}

	// Wire dashboard callbacks
	s.dashboard.OnEvent = func(dc *ws.DashboardConn, msg *ws.Message) {
		s.relayer.HandleDashboardEvent(dc, msg)
	}
	s.dashboard.OnDisconnect = func(dc *ws.DashboardConn) {
		s.relayer.CleanupDashboard(dc)
	}

	// Build HTTP handler
	proxies, err := clientaddr.ParseProxies(cfg.TrustedProxies)
	if err != nil {
		return nil, fmt.Errorf("trustedProxies: %w", err)
	}
	handler := clientaddr.Middleware(proxies, s.buildHandler())

	s.httpServer = &http.Server{
		Handler: handler,
	}

	return s, nil
}

// Run starts the server and blocks until the context is cancelled.
// It handles TLS if certs are present, otherwise runs plain HTTP.
func (s *Server) Run(ctx context.Context) error {
	// Some events are still being counted then, and get recorded.
	defer func() {
		if err := s.audit.Close(); err != nil {
			s.log.Error("closing the audit log failed", "error", err)
		}
	}()

	addr := fmt.Sprintf(":%d", s.cfg.Port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}

	// TLS setup (optional — use certs if present, with auto-reload)
	certDir := "certs"

	// Traefik integration (optional — no-op unless TLSDomain is configured).
	// Self-register a route so Traefik requests/renews a cert for TLSDomain,
	// and keep certDir synced from Traefik's ACME store as it does. Neither
	// step is fatal to startup — this server runs fine without Traefik.
	if s.cfg.TraefikDynamicDir != "" && s.cfg.TLSDomain != "" {
		if err := traefikroute.WriteRouterConfig(s.cfg.TraefikDynamicDir, s.cfg.TLSDomain, s.cfg.TraefikBackendURL); err != nil {
			s.log.Warn("traefik route registration failed", "domain", s.cfg.TLSDomain, "error", err)
		} else {
			s.log.Info("traefik route registered", "domain", s.cfg.TLSDomain)
		}
	}
	var cancelTraefikCertWatch func()
	if s.cfg.TraefikACMEPath != "" && s.cfg.TLSDomain != "" {
		cancel, err := traefikcert.WatchAndSync(s.cfg.TraefikACMEPath, s.cfg.TLSDomain, certDir, s.log)
		if err != nil {
			s.log.Warn("traefik cert watcher failed to start", "domain", s.cfg.TLSDomain, "error", err)
		} else {
			cancelTraefikCertWatch = cancel
		}
	}

	var cancelTLSWatch func()
	if tlspkg.CertDirExists(certDir) {
		tlsCfg, cancel, err := tlspkg.NewTLSConfigWithWatcher(certDir, s.log)
		if err != nil {
			// Certs are present, so TLS was intended. Downgrading to cleartext
			// would serve agent tokens, shell traffic, and SMS bodies in the
			// clear because a cert expired.
			_ = ln.Close()
			return fmt.Errorf("TLS certs present in %s but unusable (refusing to downgrade to plain HTTP): %w", certDir, err)
		}
		cancelTLSWatch = cancel
		ln = cryptotls.NewListener(ln, tlsCfg)
		s.log.Info("TLS enabled", "certDir", certDir)
	} else {
		s.log.Info("no TLS certs found, running plain HTTP", "certDir", certDir)
	}

	// Start heartbeat
	hb := heartbeat.New(s.newHeartbeatStore(), heartbeat.Config{
		PingInterval: time.Duration(s.cfg.PingIntervalSec) * time.Second,
		PongTimeout:  time.Duration(s.cfg.PongTimeoutSec) * time.Second,
		OnEvict: func(clientID string) {
			s.log.Warn("client timed out; evicting", "clientId", clientID)
			entry := s.store.GetClient(clientID)
			if entry != nil {
				entry.Mu.Lock()
				conn := entry.Conn
				entry.Mu.Unlock()
				if conn != nil {
					conn.Close(websocket.StatusGoingAway, "pong timeout")
				}
			}
		},
	})
	hb.Start(ctx)

	// Start stale file op cleanup ticker (every 60s, removes ops idle > 5min)
	go func() {
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.relayer.CleanupStaleFileOps()
			}
		}
	}()

	// Forget machines that nobody approved and that don't come back.
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			s.sweepDevices()
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	s.log.Info("server listening", "addr", addr)

	// Start CLI in background (if enabled and stdin is available)
	if s.EnableCLI {
		go s.runCLI(ctx)
	}

	// Run HTTP server
	errCh := make(chan error, 1)
	go func() {
		if err := s.httpServer.Serve(ln); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
		close(errCh)
	}()

	// Wait for shutdown signal
	<-ctx.Done()
	s.log.Info("shutting down...")

	// Stop TLS cert watcher if running
	if cancelTLSWatch != nil {
		cancelTLSWatch()
	}
	if cancelTraefikCertWatch != nil {
		cancelTraefikCertWatch()
	}

	// Graceful shutdown: stop accepting, drain with timeout
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()

	if err := s.httpServer.Shutdown(shutdownCtx); err != nil {
		s.log.Warn("HTTP shutdown error", "error", err)
	}

	// Wait for serve goroutine to finish
	if err := <-errCh; err != nil {
		return err
	}

	s.log.Info("server stopped")
	return nil
}

func (s *Server) sweepDevices() {
	gone, err := s.devices.Sweep(s.store.HasClient)
	if err != nil {
		s.log.Error("old pending machines not removed", "error", err)
	}
	for _, d := range gone {
		s.log.Info("pending machine forgotten", "clientId", d.ClientID)
		s.audit.Emit(audit.Event{
			Type: audit.TypeDeviceDeleted, Outcome: audit.OutcomeAllow,
			Actor: ws.ActorSystem, ClientID: d.ClientID,
			Detail: map[string]any{"reason": "never approved, and not seen for a week"},
		})
	}
}

// buildHandler creates the combined HTTP handler (API + WebSocket + SPA).
func (s *Server) buildHandler() http.Handler {
	mux := chi.NewMux()

	// API routes. A nil middleware denies (see api.DenyAll); running without
	// authentication requires the explicit opt-in, which config.Validate
	// refuses to default on.
	var authMW func(http.Handler) http.Handler
	switch {
	case s.oidc != nil:
		authMW = s.oidc.RequireAuth
	case s.cfg.InsecureAllowUnauthenticated:
		s.log.Error("insecureAllowUnauthenticated is set: the API, dashboard and SPA are served with NO authentication — every route, including server shutdown and exec-allowlist mutation, is open to anyone who can reach this port")
		authMW = api.PassThrough
	}
	deps := api.Deps{
		Store:     s.store,
		Log:       s.log,
		Config:    s.cfg,
		Relay:     s.relayer,
		Allowlist: s.allowlist,
		SMS:       s.sms,
		Audit:     s.audit,
		AuditPath: s.cfg.AuditLogFile,
		Reports:   s.reports,
		Devices:   s.devices,
		StartTime: time.Now(),
	}
	if s.oidc == nil && s.cfg.InsecureAllowUnauthenticated {
		deps.AdminMiddleware = api.PassThrough
	}
	if s.oidc != nil {
		deps.AuthStatusHandler = s.oidc.HandleAuthStatus
		deps.AdminMiddleware = s.oidc.RequireAdmin
		if s.cfg.OIDC.AdminGroup == "" && s.cfg.OIDC.AdminPermission == "" {
			s.log.Error("neither oidc.adminPermission nor oidc.adminGroup is set: ALL admin actions are denied, " +
				"including the remote shell. Log in and read /api/auth/status, then set oidc.adminPermission to a " +
				"value from its \"permissions\" array (preferred: scoped to this client), or oidc.adminGroup to one " +
				"from \"groups\" (Authentik emits numeric team IDs, not group names)")
		}
		if s.cfg.OIDC.AdminPermission != "" && s.cfg.OIDC.PermissionsEndpoint == "" {
			s.log.Error("oidc.adminPermission is set but oidc.permissionsEndpoint is not: permissions are never " +
				"fetched, so this can never match and admin is denied. Set permissionsEndpoint to the IdP's " +
				"per-client permissions URL (aut.hair: <issuer>/api/client-permissions)")
		}
		if s.cfg.OIDC.RequireEntitlement && s.cfg.OIDC.PermissionsEndpoint == "" {
			s.log.Error("oidc.requireEntitlement is set but oidc.permissionsEndpoint is not: entitlement is never " +
				"checked, so this setting has no effect")
		}
	}
	apiRouter := api.NewRouter(deps, authMW)

	// OIDC auth routes
	if s.oidc != nil {
		mux.Get("/auth/login", s.oidc.HandleLogin)
		mux.Get("/auth/app", s.oidc.HandleAppLogin)
		mux.Get("/auth/callback", s.oidc.HandleCallback)
		mux.Get("/auth/logout", s.oidc.HandleLogout)
		// Legacy /login redirect
		mux.Get("/login", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/auth/login", http.StatusFound)
		})
	}

	// Mount API
	mux.Mount("/", apiRouter)

	// WebSocket endpoints
	mux.Handle("/ws/agent", s.agents)
	mux.Handle("/ws/dashboard", s.dashboard)

	// SPA (only if dist directory exists)
	// Try multiple paths: "dist" (deployed layout), "../client/dist" (running from server/),
	// "client/dist" (running from repo root)
	distDir := "dist"
	if _, err := os.Stat(distDir); err != nil {
		distDir = "../client/dist"
	}
	if _, err := os.Stat(distDir); err != nil {
		distDir = "client/dist"
	}
	if _, err := os.Stat(distDir); err == nil {
		s.log.Info("SPA enabled", "distDir", distDir)
		spaHandler := spa.NewHandler(distDir)
		return &spaFallback{
			primary:  mux,
			spa:      spaHandler,
			oidc:     s.oidc,
			insecure: s.cfg.InsecureAllowUnauthenticated,
		}
	}

	s.log.Warn("SPA disabled: client dist directory not found", "tried", distDir)
	return mux
}

// spaFallback routes API/auth/WS requests to primary handler, everything else to SPA.
// When oidc is set, unauthenticated requests are redirected to /auth/login.
type spaFallback struct {
	primary  http.Handler
	spa      http.Handler
	oidc     *auth.OIDCProvider
	insecure bool
}

func (f *spaFallback) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if isAPIPaths(path) {
		f.primary.ServeHTTP(w, r)
		return
	}
	// Require OIDC auth for SPA routes. A nil provider means authentication was
	// never configured, and there is no login to redirect to.
	if f.oidc == nil {
		if f.insecure {
			f.spa.ServeHTTP(w, r)
			return
		}
		http.Error(w, "unauthorized: no authentication provider configured", http.StatusUnauthorized)
		return
	}
	if f.oidc.GetSessionUser(r) == nil {
		http.Redirect(w, r, "/auth/login", http.StatusFound)
		return
	}
	f.spa.ServeHTTP(w, r)
}

func isAPIPaths(path string) bool {
	prefixes := []string{"/api/", "/auth/", "/ws/", "/login", "/healthz", "/github-version-release"}
	for _, p := range prefixes {
		if len(path) >= len(p) && path[:len(p)] == p {
			return true
		}
	}
	return false
}

// runCLI starts the interactive CLI on stdin/stdout.
func (s *Server) runCLI(ctx context.Context) {
	c := servercli.NewCLI(s.newCLIStore(), os.Stdin, os.Stdout)
	c.Run(ctx)
}

// --- Adapter types ---

// heartbeatStoreAdapter adapts the state.Store for the heartbeat package.
type heartbeatStoreAdapter struct {
	store *state.Store
	log   *logging.Logger
}

func (s *Server) newHeartbeatStore() *heartbeatStoreAdapter {
	return &heartbeatStoreAdapter{store: s.store, log: s.log}
}

func (a *heartbeatStoreAdapter) AllPingableClients() []heartbeat.Client {
	entries := a.store.AllClients()
	out := make([]heartbeat.Client, len(entries))
	for i, e := range entries {
		out[i] = &heartbeatClientAdapter{entry: e, log: a.log}
	}
	return out
}

func (a *heartbeatStoreAdapter) EvictClient(clientID string) {
	a.store.RemoveClient(clientID)
}

// heartbeatClientAdapter adapts a state.ClientEntry for the heartbeat.Client interface.
type heartbeatClientAdapter struct {
	entry *state.ClientEntry
	log   *logging.Logger
}

func (c *heartbeatClientAdapter) ClientID() string {
	return c.entry.ClientID
}

func (c *heartbeatClientAdapter) LastPong() time.Time {
	c.entry.Mu.Lock()
	defer c.entry.Mu.Unlock()
	return c.entry.LastPong
}

func (c *heartbeatClientAdapter) Ping() error {
	c.entry.Mu.Lock()
	conn := c.entry.Conn
	c.entry.Mu.Unlock()

	if conn == nil {
		return fmt.Errorf("no connection")
	}

	msg, err := ws.Encode("ping", map[string]any{
		"ts": time.Now().UnixMilli(),
	})
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return conn.Write(ctx, websocket.MessageText, msg)
}

// cliStoreAdapter adapts server state for the CLI package.
type cliStoreAdapter struct {
	store *state.Store
	log   *logging.Logger
}

func (s *Server) newCLIStore() *cliStoreAdapter {
	return &cliStoreAdapter{store: s.store, log: s.log}
}

func (a *cliStoreAdapter) ListClients() []servercli.ClientInfo {
	entries := a.store.AllClients()
	out := make([]servercli.ClientInfo, len(entries))
	for i, e := range entries {
		e.Mu.Lock()
		out[i] = servercli.ClientInfo{
			ClientID: e.ClientID,
			Hostname: e.Hostname,
			Platform: e.Platform,
		}
		e.Mu.Unlock()
	}
	return out
}

func (a *cliStoreAdapter) GetClientStats(clientID string) map[string]any {
	return a.store.GetStats(clientID)
}

func (a *cliStoreAdapter) HasClient(clientID string) bool {
	return a.store.HasClient(clientID)
}

func (a *cliStoreAdapter) SendCommand(clientID, event string, payload any) bool {
	return ws.SendSignedCommand(a.store, clientID, event, payload, a.log)
}

// retryWithBackoff calls attempt until it succeeds, ctx is cancelled, or
// budget elapses since the first attempt — whichever comes first. Delay
// between attempts starts at initial and doubles each time, capped at max.
// Returns the last error from attempt on budget exhaustion, or ctx.Err() if
// cancelled while waiting.
func retryWithBackoff(ctx context.Context, initial, max, budget time.Duration, attempt func() error) error {
	deadline := time.Now().Add(budget)
	delay := initial

	for {
		err := attempt()
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}

		delay *= 2
		if delay > max {
			delay = max
		}
	}
}
