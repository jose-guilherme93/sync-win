package app

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	neturl "net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	syncwincrypto "sync-win/server/internal/crypto"
	"sync-win/server/internal/docker"
	"sync-win/server/internal/logging"
	"sync-win/server/internal/notify"
	"sync-win/server/internal/store"
	"sync-win/server/internal/tunnel"
)

const maxRequestBytes = 2 << 20

type Server struct {
	store             *store.Store
	logStore          *logging.Store
	log               *logging.Logger
	aggregator        *store.Aggregator
	notifier          *notify.Dispatcher
	dockerQueue       *docker.Queue
	dockerBroadcaster *docker.Broadcaster
	streamTickets     *streamTicketStore
	rateLimiter       *rateLimiter
	tunnelHub         *tunnel.Hub
	flags             featureFlags
	trustProxy        bool
	// logRetentionDays is the persisted log retention window, cached so the
	// daily cleanup goroutine and the settings endpoint agree without a read
	// on every tick. It is atomic because the settings handler writes it while
	// the cleanup goroutine reads it.
	logRetentionDays atomic.Int32
	// logStreamInterval is how often the log SSE endpoint checks the table for
	// new rows. It is a field so tests can shorten it.
	logStreamInterval time.Duration
	// storageRollup remembers the last rollup per device. The daily table only
	// needs the day's last sample, not one write per heartbeat.
	storageRollup sync.Map
	// liveLeases holds the in-memory Live viewing leases; nothing is persisted
	// and a restart simply drops the accelerated cadence for one lease period.
	liveLeases *liveLeaseStore
	// now is the lease clock; tests replace it to exercise expiry.
	now func() time.Time
}

type registerRequest struct {
	Hostname string `json:"hostname"`
	UserID   string `json:"user_id"`
}

type accessTokenRequest struct {
	Token string `json:"token"`
}

type syncRequest struct {
	DeviceToken string                  `json:"device_token"`
	Preferences []store.PreferenceInput `json:"preferences"`
}

type telemetryRequest struct {
	DeviceToken string              `json:"device_token"`
	Hardware    store.HardwareStats `json:"hardware"`
	Error       string              `json:"error,omitempty"`
}

type appsRequest struct {
	DeviceToken string          `json:"device_token"`
	Apps        []store.AppInfo `json:"apps"`
}

type commandResultRequest struct {
	DeviceToken string `json:"device_token"`
	Status      string `json:"status"`
	Message     string `json:"message"`
}

type appInstallRequest struct {
	Source string `json:"source"`
	Name   string `json:"name"`
}

type heartbeatRequest struct {
	DeviceToken string `json:"device_token"`
}

type dockerRequestUI struct {
	Type    string `json:"type"`
	Target  string `json:"target"`
	Payload string `json:"payload,omitempty"`
}

type dockerAgentResult struct {
	DeviceToken string `json:"device_token"`
	RequestID   string `json:"request_id"`
	Status      string `json:"status"`
	Message     string `json:"message,omitempty"`
}

func Run() error {
	root := os.Getenv("SYNCWIN_DATA_DIR")
	if root == "" {
		root = "/data"
	}
	dataStore, err := store.NewStore(root)
	if err != nil {
		return fmt.Errorf("new store: %w", err)
	}

	// Initialize structured logging system
	logCfg := logging.DefaultConfig()
	logCfg.Level = logging.ParseLevelFromEnv()
	logCfg.ConsoleLevel = logging.ParseConsoleLevelFromEnv()
	logDB := dataStore.DB()
	logStore := logging.NewStore(logDB)
	structLogger := logging.New(logCfg, logStore)
	// Stop the logger (which flushes buffered entries into the log store)
	// before closing the database; closing first dropped the final logs.
	defer func() {
		structLogger.Stop()
		_ = dataStore.Close()
	}()

	// Notification credentials are encrypted with SYNCWIN_SECRET_KEY. In
	// production the key is mandatory; in development (SYNCWIN_ENV=development)
	// we fall back to a well-known insecure key with a loud warning so the
	// project still boots out of the box without leaking secrets to disk.
	if _, err := syncwincrypto.Key(); err != nil {
		if os.Getenv("SYNCWIN_ENV") != "development" {
			return fmt.Errorf("%v — generate one with: openssl rand -hex 32", err)
		}
		os.Setenv("SYNCWIN_SECRET_KEY", "sync-win-development-only-insecure-key")
		structLogger.Warn(logging.CatSecurity, logging.EventAppStarted,
			"SYNCWIN_SECRET_KEY not set; using an insecure development key — never do this in production", nil)
	}

	aggregator := store.NewAggregator(dataStore)
	notifier := notify.NewDispatcher(dataStore, structLogger)
	dockerQueue := docker.NewQueue(30 * time.Second)
	dockerBroadcaster := docker.NewBroadcaster()
	flags := loadFeatureFlags()
	if !flags.AccessTokenUsable() {
		// Fail closed but keep running: devices sync against the API with their
		// own tokens, so a misconfigured dashboard token must not stop the fleet.
		structLogger.Warn(logging.CatSecurity, logging.EventAppStarted, flags.AccessTokenProblem, nil)
	}
	server := &Server{store: dataStore, logStore: logStore, log: structLogger, aggregator: aggregator, notifier: notifier, dockerQueue: dockerQueue, dockerBroadcaster: dockerBroadcaster, streamTickets: newStreamTicketStore(), rateLimiter: newRateLimiter(), tunnelHub: tunnel.NewHub(), liveLeases: newLiveLeaseStore(), flags: flags, trustProxy: envBool("SYNCWIN_TRUST_PROXY", false), logStreamInterval: time.Second}

	// Logging settings are persisted so an operator's choice survives a
	// restart. Seed the row on first boot from the configured defaults, then
	// apply whatever is stored: the stored value wins over the environment, so
	// the settings screen and the running logger never disagree.
	server.logRetentionDays.Store(int32(logCfg.RetentionDays))
	if settings, found, err := logStore.GetSettings(); err != nil {
		structLogger.Warn(logging.CatSystem, logging.EventAppError, "could not read log settings", map[string]any{"error": err.Error()})
	} else {
		if !found {
			settings = logging.DefaultSettings()
			settings.Level = logCfg.Level.String()
			settings.ConsoleLevel = logCfg.ConsoleLevel.String()
			settings.RetentionDays = logCfg.RetentionDays
			if err := logStore.SaveSettings(settings); err != nil {
				structLogger.Warn(logging.CatSystem, logging.EventAppError, "could not seed log settings", map[string]any{"error": err.Error()})
			}
		}
		if lvl, ok := logging.ParseLevelStrict(settings.Level); ok {
			structLogger.SetLevel(lvl)
		}
		if lvl, ok := logging.ParseLevelStrict(settings.ConsoleLevel); ok {
			structLogger.SetConsoleLevel(lvl)
		}
		server.logRetentionDays.Store(int32(settings.RetentionDays))
	}

	// Log application startup
	structLogger.Info(logging.CatSystem, logging.EventAppStarted,
		fmt.Sprintf("SyncWin server starting version=%s", readAgentVersion()),
		map[string]any{
			"data_dir":              root,
			"fingerprint_reconnect": flags.EnableFingerprintReconnect,
			"legacy_install":        flags.EnableLegacyInstall,
			"remote_mutations":      flags.EnableRemoteMutations,
			"docker_mutations":      flags.EnableDockerMutations,
			"access_token_set":      flags.AccessTokenUsable(),
		})

	mux := http.NewServeMux()
	mux.HandleFunc("/health", server.handleHealth)
	mux.HandleFunc("/api/auth/login", server.handleAuthLogin)
	mux.HandleFunc("/api/auth/me", server.handleAuthMe)
	mux.HandleFunc("/api/auth/logout", server.handleAuthLogout)
	mux.HandleFunc("/api/sync-config", server.handleSyncConfig)
	mux.HandleFunc("/api/agent/version", server.handleAgentVersion)
	mux.HandleFunc("/api/devices", server.handleDevices)
	mux.HandleFunc("/api/agents/usage", server.handleAgentUsage)
	mux.HandleFunc("/api/devices/", server.handleDeviceDetail)
	mux.HandleFunc("/api/agent/install.sh", server.handleAgentInstallScript)
	mux.HandleFunc("/api/agent/unit", server.handleAgentUnitTemplate)
	mux.HandleFunc("/api/agent/units", server.handleAgentUnitFile)
	mux.HandleFunc("/api/agent/download", server.handleAgentDownload)
	mux.HandleFunc("/api/agent/enroll-token", server.handleEnrollToken)
	mux.HandleFunc("/api/agent/enroll", server.handleEnroll)
	mux.HandleFunc("/api/agent/reconnect", server.handleReconnect)
	mux.HandleFunc("/api/agent/checksums", server.handleChecksums)
	mux.HandleFunc("/api/agent/signature", server.handleAgentSignature)
	mux.HandleFunc("/install/", server.handleInstallScript)

	// Logging API endpoints
	mux.HandleFunc("/api/logs", server.handleLogs)
	mux.HandleFunc("/api/logs/", server.handleLogByID)
	mux.HandleFunc("/api/logs/stats", server.handleLogStats)
	mux.HandleFunc("/api/logs/stream-token", server.handleLogStreamToken)
	mux.HandleFunc("/api/logs/stream", server.handleLogStream)
	mux.HandleFunc("/api/log-settings", server.handleLogSettings)
	mux.HandleFunc("/api/audit", server.handleAudit)
	mux.HandleFunc("/api/errors", server.handleErrors)

	// Telemetry history v2 and retention
	mux.HandleFunc("/api/retention", server.handleRetention)
	mux.HandleFunc("/api/logs/delete", server.handleDeleteLogs)

	// Alert acknowledgement state (the alerts themselves are derived by the UI)
	mux.HandleFunc("/api/alerts", server.handleAlerts)

	// Notification providers and inbox
	mux.HandleFunc("/api/notifications/config", server.handleNotificationConfig)
	mux.HandleFunc("/api/notifications/providers", server.handleNotificationProviders)
	mux.HandleFunc("/api/notifications/events", server.handleNotificationEvents)
	mux.HandleFunc("/api/notifications/test", server.handleNotificationTest)
	mux.HandleFunc("/api/notifications/telegram/detect-chat", server.handleTelegramDetectChat)
	mux.HandleFunc("/api/notifications/inbox", server.handleNotificationInbox)
	mux.HandleFunc("/api/notifications/inbox/read", server.handleNotificationInboxRead)
	mux.HandleFunc("/api/notifications/stream-token", server.handleNotificationStreamToken)
	mux.HandleFunc("/api/notifications/stream", server.handleNotificationStream)

	// Serve the built dashboard from the same origin when a web build is
	// available (SYNCWIN_WEB_DIR). This avoids the slow dev-server workflow and
	// cross-origin preflights. API routes above always win over "/".
	webDir := os.Getenv("SYNCWIN_WEB_DIR")
	if webDir == "" {
		webDir = "/app/web"
	}
	if info, err := os.Stat(webDir); err == nil && info.IsDir() {
		fileServer := http.FileServer(http.Dir(webDir))
		indexPage := filepath.Join(webDir, "index.html")
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/" {
				if _, err := os.Stat(filepath.Join(webDir, r.URL.Path)); err == nil {
					// Vite fingerprints everything under /assets, so those files
					// can never change behind a URL and are safe to cache forever.
					if strings.HasPrefix(r.URL.Path, "/assets/") {
						w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
					}
					fileServer.ServeHTTP(w, r)
					return
				}
			}
			// The shell must revalidate. A cached index.html keeps serving the
			// previous bundle, and an old bundle calling an API that changed under
			// it is exactly what an upgrade looks like when it is "broken": the
			// sign-in form still posts an email and a password to an endpoint that
			// now wants a token. no-cache still allows a 304 when nothing changed.
			w.Header().Set("Cache-Control", "no-cache")
			http.ServeFile(w, r, indexPage)
		})
		structLogger.Info(logging.CatSystem, logging.EventAppStarted, "serving web dashboard", map[string]any{"web_dir": webDir})
	} else {
		structLogger.Warn(logging.CatSystem, logging.EventAppError, "web dashboard not found, API only", map[string]any{"web_dir": webDir})
	}

	addr := os.Getenv("SYNCWIN_HTTP_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           securityHeadersMiddleware(corsMiddleware(csrfMiddleware(logging.HTTPMiddleware(structLogger, gzipMiddleware(limitBody(mux)))))),
		ReadHeaderTimeout: 5 * time.Second,
		// Bound how long a client may take to send the request body. This does
		// not affect SSE responses, which have no request body.
		ReadTimeout: 15 * time.Second,
		// No write timeout: SSE connections stay open for hours.
		WriteTimeout: 0,
		IdleTimeout:  15 * time.Second,
	}
	structLogger.Info(logging.CatSystem, logging.EventAppStarted, fmt.Sprintf("server listening on %s", addr))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	notifier.StartStatusWatcher(ctx)

	// Start Docker queue cleanup goroutine
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				dockerQueue.Cleanup()
			case <-ctx.Done():
				return
			}
		}
	}()
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- srv.ListenAndServe()
	}()

	// Start retention cleanup goroutine
	go func() {
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if _, err := logStore.Cleanup(int(server.logRetentionDays.Load())); err != nil {
					structLogger.Error(logging.CatSystem, logging.EventAppError, "retention cleanup failed", map[string]any{"error": err.Error()})
				}
			case <-ctx.Done():
				return
			}
		}
	}()

	// Start telemetry retention cleanup goroutine.
	// Runs once on startup (after 30s grace) then every 6 hours.
	go func() {
		timer := time.NewTimer(30 * time.Second)
		defer timer.Stop()
		for {
			select {
			case <-timer.C:
				if deleted, err := dataStore.RunRetentionCleanup(); err != nil {
					structLogger.Error(logging.CatSystem, logging.EventAppError, "telemetry retention cleanup failed", map[string]any{"error": err.Error()})
				} else if deleted > 0 {
					structLogger.Info(logging.CatSystem, logging.EventAppStarted, "telemetry retention cleanup completed", map[string]any{"deleted": deleted})
				}
				// The per-interface traffic history is rolled up and pruned on
				// the same schedule: the minute buckets are folded into five
				// minute buckets and the ones past the retention go.
				if rolled, err := dataStore.RollupNetworkHistory(context.Background()); err != nil {
					structLogger.Error(logging.CatSystem, logging.EventAppError, "network history rollup failed", map[string]any{"error": err.Error()})
				} else if rolled > 0 {
					structLogger.Info(logging.CatSystem, logging.EventAppStarted, "network history rollup completed", map[string]any{"rows": rolled})
				}
				if deleted, err := dataStore.CleanupNetworkHistory(context.Background(), 7, 30); err != nil {
					structLogger.Error(logging.CatSystem, logging.EventAppError, "network history cleanup failed", map[string]any{"error": err.Error()})
				} else if deleted > 0 {
					structLogger.Info(logging.CatSystem, logging.EventAppStarted, "network history cleanup completed", map[string]any{"deleted": deleted})
				}
				timer.Reset(6 * time.Hour)
			case <-ctx.Done():
				return
			}
		}
	}()

	// Start periodic WAL checkpoint goroutine.
	go func() {
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				_ = dataStore.CheckpointWAL()
			case <-ctx.Done():
				return
			}
		}
	}()

	// Device log retention. Ingestion is append-only, so without this the table
	// grows forever. Runs once on startup after a short grace period, then daily
	// alongside the server log retention.
	go func() {
		timer := time.NewTimer(60 * time.Second)
		defer timer.Stop()
		for {
			select {
			case <-timer.C:
				if deleted, err := dataStore.CleanupOldDeviceLogs(store.DeviceLogRetentionDays); err != nil {
					structLogger.Error(logging.CatSystem, logging.EventAppError, "device log retention cleanup failed", map[string]any{"error": err.Error()})
				} else if deleted > 0 {
					structLogger.Info(logging.CatSystem, logging.EventAppStarted, "device log retention cleanup completed", map[string]any{"deleted": deleted})
				}
				timer.Reset(24 * time.Hour)
			case <-ctx.Done():
				return
			}
		}
	}()

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
		structLogger.Info(logging.CatSystem, logging.EventAppShutdown, "shutting down SyncWin server")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		_ = srv.Close()
	}
	return nil
}

func limitBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Attachment uploads have their own (larger) limit enforced in the
		// handler. Applying the global JSON cap here would silently clamp them
		// to 2 MB and make the advertised 8 MB unreachable.
		if r.Body != nil && !isAttachmentUpload(r) {
			r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
		}
		next.ServeHTTP(w, r)
	})
}

// isAttachmentUpload reports whether the request is a device attachment
// upload (POST /api/devices/{id}/attachments), which enforces its own body cap.
func isAttachmentUpload(r *http.Request) bool {
	return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/attachments")
}

// gzipMiddleware compresses JSON API responses when the client advertises
// gzip support. Streaming endpoints (SSE) and non-API paths are passed
// through untouched.
func gzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") ||
			r.URL.Path == "/api/notifications/stream" ||
			isWebSocketUpgrade(r) ||
			!strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}
		gz := gzip.NewWriter(w)
		grw := &gzipResponseWriter{ResponseWriter: w, gz: gz}
		next.ServeHTTP(grw, r)
		if grw.compress {
			_ = gz.Close()
		}
	})
}

// isWebSocketUpgrade reports whether the request is a WebSocket handshake.
func isWebSocketUpgrade(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket") &&
		strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade")
}

// gzipResponseWriter decides lazily whether a response should be compressed,
// so empty (204) and redirect responses are left alone.
type gzipResponseWriter struct {
	http.ResponseWriter
	gz          *gzip.Writer
	wroteHeader bool
	compress    bool
}

func (g *gzipResponseWriter) WriteHeader(status int) {
	if g.wroteHeader {
		return
	}
	g.wroteHeader = true
	if status >= 200 && status != http.StatusNoContent && status != http.StatusNotModified && compressibleContentType(g.Header().Get("Content-Type")) {
		g.compress = true
		g.Header().Del("Content-Length")
		g.Header().Set("Content-Encoding", "gzip")
		g.Header().Add("Vary", "Accept-Encoding")
	}
	g.ResponseWriter.WriteHeader(status)
}

// compressibleContentType reports whether a response body benefits from gzip.
// Binary downloads (the agent binary, attachments) are already incompressible
// and gzipping them wastes CPU and memory for no size win, so they pass
// through untouched. JSON APIs, shell scripts and other text stay compressed.
func compressibleContentType(contentType string) bool {
	if contentType == "" {
		return true
	}
	base := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	if strings.HasPrefix(base, "text/") {
		return true
	}
	switch base {
	case "application/json", "application/javascript", "application/xml",
		"application/x-sh", "application/x-shellscript":
		return true
	default:
		return strings.HasSuffix(base, "+json") || strings.HasSuffix(base, "+xml")
	}
}

func (g *gzipResponseWriter) Write(b []byte) (int, error) {
	if !g.wroteHeader {
		g.WriteHeader(http.StatusOK)
	}
	if !g.compress {
		return g.ResponseWriter.Write(b)
	}
	return g.gz.Write(b)
}

// Flush forwards to the underlying writer so streaming handlers keep working
// even if a response is later switched to a streaming content type.
func (g *gzipResponseWriter) Flush() {
	if g.compress && g.gz != nil {
		_ = g.gz.Flush()
	}
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (g *gzipResponseWriter) Unwrap() http.ResponseWriter {
	return g.ResponseWriter
}

// Hijack forwards to the underlying writer so a WebSocket upgrade can take the
// connection even if this wrapper is still in the chain.
func (g *gzipResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := g.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, http.ErrNotSupported
	}
	return hj.Hijack()
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setCORSHeaders(w, r)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func (s *Server) handleAgentVersion(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	version := readAgentVersion()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"version": version})
}

func readAgentVersion() string {
	// Read from file generated during Docker build (extracted from contract.json)
	if data, err := os.ReadFile("/app/agent-version.txt"); err == nil {
		if v := strings.TrimSpace(string(data)); v != "" {
			return v
		}
	}
	// Fallback: read from env
	if v := os.Getenv("SYNCWIN_AGENT_VERSION"); v != "" {
		return v
	}
	return "0.5.0"
}

// handleAuthLogin exchanges the dashboard access token for a session cookie.
//
// The token comes from SYNCWIN_ACCESS_TOKEN and is compared against its digest
// so the timing does not depend on how much of the token a caller guessed. A
// server without a usable token answers 503 naming the setting instead of
// pretending the password was wrong.
func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !s.flags.AccessTokenUsable() {
		// Answer directly: writeError redacts 5xx messages, and this one names
		// the exact setting an operator has to fix.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": s.flags.AccessTokenProblem})
		return
	}
	if !s.allowRate(w, r, "auth-login", 10, time.Minute) {
		return
	}
	var req accessTokenRequest
	if !s.decodeBody(w, r, &req) {
		return
	}
	want := sha256.Sum256([]byte(s.flags.AccessToken))
	got := sha256.Sum256([]byte(strings.TrimSpace(req.Token)))
	if subtle.ConstantTimeCompare(want[:], got[:]) != 1 {
		s.log.Warn(logging.CatAuth, logging.EventAuthFailed, "access token rejected", map[string]any{"remote": r.RemoteAddr})
		s.writeError(w, http.StatusUnauthorized, errors.New("invalid access token"))
		return
	}
	owner, err := s.store.EnsureOwner()
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.log.Audit(logging.CatAuth, logging.EventAuthSuccess, "dashboard session opened", map[string]any{"user_id": owner.ID})
	s.writeAuth(w, r, owner)
}

func (s *Server) decodeBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(dst); err != nil {
		status := http.StatusBadRequest
		if strings.Contains(err.Error(), "request body too large") {
			status = http.StatusRequestEntityTooLarge
		}
		s.writeError(w, status, err)
		return false
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			err = errors.New("request body must contain one JSON value")
		}
		s.writeError(w, http.StatusBadRequest, err)
		return false
	}
	return true
}

func (s *Server) writeAuth(w http.ResponseWriter, r *http.Request, user store.User) {
	session, err := s.store.CreateSession(user.ID)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	setSessionCookie(w, r, session.Token)
	csrfToken, err := newCSRFToken()
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	setCSRFCookie(w, r, csrfToken)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"token": session.Token, "owner_id": user.ID})
}

// handleAuthMe validates an existing session so the dashboard can restore a
// login on page load without trusting stale localStorage state.
func (s *Server) handleAuthMe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	ownerID, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	user, err := s.store.UserByID(ownerID)
	if err != nil {
		s.writeError(w, http.StatusUnauthorized, errors.New("invalid or expired session"))
		return
	}
	if _, err := r.Cookie(csrfCookieName); err != nil {
		if csrfToken, csrfErr := newCSRFToken(); csrfErr == nil {
			setCSRFCookie(w, r, csrfToken)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"owner_id": user.ID})
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	token := s.sessionToken(r)
	if token == "" {
		clearSessionCookie(w, r)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err := s.store.RevokeSession(token); err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	clearSessionCookie(w, r)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleSyncConfig(w http.ResponseWriter, r *http.Request) {
	ownerID, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		dirs, err := s.store.GetSyncConfig(ownerID)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, err)
			return
		}
		workspaceDirs, err := s.store.GetWorkspaceDirs(ownerID)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"extra_dirs": dirs, "workspace_dirs": workspaceDirs})
	case http.MethodPut:
		var req struct {
			ExtraDirs     []string  `json:"extra_dirs"`
			WorkspaceDirs *[]string `json:"workspace_dirs"`
		}
		if !s.decodeBody(w, r, &req) {
			return
		}
		if err := s.store.SetSyncConfig(ownerID, req.ExtraDirs); err != nil {
			s.writeError(w, http.StatusBadRequest, err)
			return
		}
		if req.WorkspaceDirs != nil {
			if err := s.store.SetWorkspaceDirs(ownerID, *req.WorkspaceDirs); err != nil {
				s.writeError(w, http.StatusBadRequest, err)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleDeviceSyncConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	deviceID := strings.TrimPrefix(r.URL.Path, "/api/devices/")
	deviceID = strings.TrimSuffix(deviceID, "/sync-config")
	if deviceID == "" {
		s.writeError(w, http.StatusBadRequest, errors.New("device id required"))
		return
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if token == "" {
		token = r.URL.Query().Get("device_token")
	}
	if token == "" {
		s.writeError(w, http.StatusUnauthorized, errors.New("device token required"))
		return
	}
	device, err := s.store.GetDevice(deviceID)
	if err != nil {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}
	if !s.validDeviceTokenValue(deviceID, token) {
		s.writeError(w, http.StatusUnauthorized, errors.New("invalid device token"))
		return
	}
	dirs, err := s.store.GetSyncConfig(device.OwnerID)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	workspaceDirs, err := s.store.GetWorkspaceDirs(device.OwnerID)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"extra_dirs": dirs, "workspace_dirs": workspaceDirs})
}

func (s *Server) ownerID(r *http.Request) string {
	ownerID, _ := s.sessionOwner(r)
	return ownerID
}

func scheme(r *http.Request) string {
	if value := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))); value == "http" || value == "https" {
		return value
	}
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

// validHostPattern restricts request hosts to characters that are legal in a
// host[:port] and cannot break out of the quoted shell assignment in the
// generated install scripts.
var validHostPattern = regexp.MustCompile(`^[A-Za-z0-9._:\[\]-]+$`)

// publicBaseURL returns the externally reachable base URL embedded in install
// scripts. SYNCWIN_PUBLIC_URL wins when set (recommended behind a reverse proxy);
// otherwise it is derived from the request. The request-derived value is
// validated so untrusted headers can never inject shell fragments into the
// generated script.
func publicBaseURL(r *http.Request) (string, error) {
	if configured := strings.TrimSpace(os.Getenv("SYNCWIN_PUBLIC_URL")); configured != "" {
		u, err := neturl.Parse(configured)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return "", errors.New("SYNCWIN_PUBLIC_URL must be an absolute http(s) URL")
		}
		return strings.TrimRight(configured, "/"), nil
	}
	host := strings.TrimSpace(r.Host)
	if host == "" || !validHostPattern.MatchString(host) || strings.Contains(host, "..") {
		return "", errors.New("invalid request host")
	}
	return scheme(r) + "://" + host, nil
}

// shellDoubleQuote escapes a value interpolated inside a double-quoted shell
// string so it cannot terminate the quote or expand a command.
func shellDoubleQuote(value string) string {
	return strings.NewReplacer(
		`\`, `\\`,
		`"`, `\"`,
		"`", "\\`",
		`$`, `\$`,
	).Replace(value)
}

// storageRollupEvery is how often a device's daily storage row is written.
const storageRollupEvery = 5 * time.Minute

func (s *Server) shouldRollupStorage(deviceID string) bool {
	now := time.Now()
	if value, ok := s.storageRollup.Load(deviceID); ok {
		if last, ok := value.(time.Time); ok && now.Sub(last) < storageRollupEvery {
			return false
		}
	}
	s.storageRollup.Store(deviceID, now)
	return true
}

// handleAgentUsage serves the per-device history of the agent's own cost.
//
// The fleet view needs one series per device to draw a sparkline; asking the
// per-device telemetry history N times would be N authentication checks and N
// scans for the same two numbers. This reads the raw window once and returns
// the downsample.
func (s *Server) handleAgentUsage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	ownerID, ok := s.requireSession(w, r)
	if !ok {
		return
	}

	to := time.Now().UTC()
	from := to.Add(-2 * time.Hour)
	if v := r.URL.Query().Get("from"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			s.writeError(w, http.StatusBadRequest, errors.New("invalid 'from' timestamp (expected RFC3339)"))
			return
		}
		from = t
	}
	if v := r.URL.Query().Get("to"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			s.writeError(w, http.StatusBadRequest, errors.New("invalid 'to' timestamp (expected RFC3339)"))
			return
		}
		to = t
	}
	if to.Before(from) {
		s.writeError(w, http.StatusBadRequest, errors.New("'to' must not be before 'from'"))
		return
	}
	// The raw window is bounded by retention anyway; cap it so a hand-written
	// query cannot turn into a full-table scan.
	if to.Sub(from) > 24*time.Hour {
		from = to.Add(-24 * time.Hour)
	}

	series, err := s.store.AgentUsageSeries(ownerID, from, to, 0)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"from":    from.Format(time.RFC3339),
		"to":      to.Format(time.RFC3339),
		"devices": series,
	})
}

func (s *Server) handleDevices(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		ownerID, ok := s.requireSession(w, r)
		if !ok {
			return
		}
		devices, err := s.store.ListDeviceSummariesForOwner(ownerID)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(devices)
	case http.MethodPost:
		ownerID, ok := s.requireSession(w, r)
		if !ok {
			return
		}
		var req registerRequest
		if !s.decodeBody(w, r, &req) {
			return
		}
		if strings.TrimSpace(req.Hostname) == "" {
			s.writeError(w, http.StatusBadRequest, errors.New("hostname is required"))
			return
		}
		device, err := s.store.RegisterDevice(req.Hostname, req.UserID, ownerID, "")
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, err)
			return
		}
		s.log.Audit(logging.CatDevice, logging.EventDeviceRegistered, "device registered", map[string]any{"device_id": device.ID, "hostname": req.Hostname, "owner_id": ownerID})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(device)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleDeviceDetail(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/devices/")
	parts := strings.Split(path, "/")
	if len(parts) == 2 && parts[1] == "tunnel" {
		s.handleAgentTunnel(w, r, parts[0])
		return
	}
	if len(parts) == 3 && parts[1] == "tunnel" && parts[2] == "session" {
		s.handleAgentTunnelSession(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "terminal" {
		s.handleTerminal(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "remote-access" {
		s.handleRemoteAccessInfo(w, r, parts[0])
		return
	}
	if len(parts) == 3 && parts[1] == "remote-access" && parts[2] == "session" {
		s.handleRemoteAccessRequest(w, r, parts[0])
		return
	}
	if len(parts) == 3 && parts[1] == "remote-access" && parts[2] == "sessions" {
		s.handleRemoteAccessSessions(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "telemetry" {
		s.handleTelemetry(w, r, parts[0])
		return
	}
	if len(parts) == 3 && parts[1] == "telemetry" && parts[2] == "history" {
		s.handleTelemetryHistory(w, r, parts[0])
		return
	}
	if len(parts) == 3 && parts[1] == "telemetry" && parts[2] == "history-v2" {
		s.handleTelemetryHistoryV2(w, r, parts[0])
		return
	}
	if len(parts) == 3 && parts[1] == "telemetry" && parts[2] == "series" {
		s.handleTelemetrySeries(w, r, parts[0])
		return
	}
	if len(parts) == 3 && parts[1] == "storage" && parts[2] == "history" {
		s.handleStorageHistory(w, r, parts[0])
		return
	}
	if len(parts) == 3 && parts[1] == "telemetry" && parts[2] == "delete" && r.Method == http.MethodDelete {
		s.handleDeleteDeviceTelemetry(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "heartbeat" {
		s.handleHeartbeat(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "settings" {
		s.handleDeviceSettings(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "live" {
		s.handleDeviceLive(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "updates" {
		s.handleDeviceUpdates(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "commands" {
		s.handleCommands(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "actions" {
		s.handleDeviceAction(w, r, parts[0])
		return
	}
	if len(parts) == 3 && parts[1] == "commands" {
		if r.Method == http.MethodGet {
			s.handleCommandStatus(w, r, parts[0], parts[2])
		} else {
			s.handleCommandResult(w, r, parts[0], parts[2])
		}
		return
	}
	if len(parts) == 3 && parts[1] == "files" {
		s.handleFileDelete(w, r, parts[0], parts[2])
		return
	}
	if len(parts) == 1 && parts[0] != "" && r.Method == http.MethodDelete {
		s.handleDeviceDelete(w, r, parts[0])
		return
	}
	if len(parts) == 1 && parts[0] != "" && r.Method == http.MethodPatch {
		s.handleDeviceSettings(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "apps" {
		if r.Method == http.MethodPost && r.URL.Query().Get("action") == "install" {
			s.handleAppInstall(w, r, parts[0])
			return
		}
		s.handleApps(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "system-inventory" {
		s.handleSystemInventory(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "services" {
		s.handleDeviceServices(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "ports" {
		s.handleDevicePorts(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "network" {
		s.handleDeviceNetwork(w, r, parts[0])
		return
	}
	if len(parts) == 3 && parts[1] == "network" && parts[2] == "history" {
		s.handleDeviceNetworkHistory(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "sync" {
		s.handleSync(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "sync-config" {
		s.handleDeviceSyncConfig(w, r)
		return
	}
	if len(parts) == 2 && parts[1] == "restore-saves" {
		s.handleRestoreSaves(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "notes" {
		s.handleDeviceNotes(w, r, parts[0])
		return
	}
	if len(parts) == 3 && parts[1] == "notes" {
		s.handleDeviceNoteByID(w, r, parts[0], parts[2])
		return
	}
	if len(parts) == 2 && parts[1] == "attachments" {
		s.handleDeviceAttachments(w, r, parts[0])
		return
	}
	if len(parts) == 3 && parts[1] == "attachments" {
		s.handleDeviceAttachmentByID(w, r, parts[0], parts[2])
		return
	}
	// Security audit endpoints
	if len(parts) == 3 && parts[1] == "security" && parts[2] == "audit" && r.Method == http.MethodPost {
		s.handleSecurityAudit(w, r, parts[0])
		return
	}
	// Device log history. Separate from the fleet-wide /api/logs, which is the
	// server's own log.
	if len(parts) == 2 && parts[1] == "logs" && r.Method == http.MethodGet {
		s.handleDeviceLogs(w, r, parts[0])
		return
	}
	if len(parts) == 3 && parts[1] == "security" && parts[2] == "audits" && r.Method == http.MethodGet {
		s.handleSecurityAudits(w, r, parts[0])
		return
	}
	if len(parts) == 4 && parts[1] == "security" && parts[2] == "audits" && r.Method == http.MethodGet {
		s.handleSecurityAuditDetail(w, r, parts[0], parts[3])
		return
	}
	if len(parts) == 4 && parts[1] == "security" && parts[2] == "audits" && r.Method == http.MethodDelete {
		s.handleSecurityAuditDelete(w, r, parts[0], parts[3])
		return
	}
	// Docker management endpoints (new request/response architecture)
	if len(parts) == 2 && parts[1] == "docker" && r.Method == http.MethodGet {
		s.handleDockerState(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "docker" && r.Method == http.MethodPost {
		s.handleDockerRequest(w, r, parts[0])
		return
	}
	if len(parts) == 3 && parts[1] == "docker" && parts[2] == "stream" && r.Method == http.MethodGet {
		s.handleDockerStream(w, r, parts[0])
		return
	}
	if len(parts) == 3 && parts[1] == "docker" && parts[2] == "pending" && r.Method == http.MethodGet {
		s.handleDockerPending(w, r, parts[0])
		return
	}
	if len(parts) == 3 && parts[1] == "docker" && parts[2] == "result" && r.Method == http.MethodPost {
		s.handleDockerPostResult(w, r, parts[0])
		return
	}
	if len(parts) == 4 && parts[1] == "docker" && parts[2] == "result" && r.Method == http.MethodGet {
		s.handleDockerGetResult(w, r, parts[0], parts[3])
		return
	}
	if len(parts) == 2 && parts[1] == "detail" && r.Method == http.MethodGet {
		s.handleDeviceDetailFull(w, r, parts[0])
		return
	}
	// Docker sub-path endpoints: the UI posts to /docker/action, /docker/logs, etc.
	// Translate these into the canonical handleDockerRequest format.
	if len(parts) == 3 && parts[1] == "docker" && r.Method == http.MethodPost {
		s.handleDockerSubRequest(w, r, parts[0], parts[2])
		return
	}
	// Processes endpoints
	if len(parts) == 2 && parts[1] == "processes" {
		s.handleProcesses(w, r, parts[0])
		return
	}
	if len(parts) == 3 && parts[1] == "processes" && parts[2] == "history" {
		s.handleProcessesHistory(w, r, parts[0])
		return
	}
	if len(parts) == 4 && parts[1] == "processes" && (parts[3] == "signal" || parts[3] == "nice" || parts[3] == "ionice") {
		pid, err := strconv.Atoi(parts[2])
		if err != nil {
			s.writeError(w, http.StatusBadRequest, errors.New("invalid pid"))
			return
		}
		s.handleProcessMutation(w, r, parts[0], pid, parts[3])
		return
	}
	s.handleDeviceFiles(w, r, parts[0])
}

// handleDeviceDetailFull returns a single device with its full hardware payload
// (including logs, processes and Docker state) for the detail modal.
func (s *Server) handleDeviceDetailFull(w http.ResponseWriter, r *http.Request, deviceID string) {
	device, err := s.store.GetDeviceDetail(deviceID)
	if err != nil || device.OwnerID != s.ownerID(r) {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(device)
}

// handleDeviceLogs returns a device's stored journal history. This is a separate
// endpoint from /detail on purpose: the detail payload carries the newest
// telemetry sample, whose log batch is only present on the cycles the agent
// sampled the journal, so it could not back a log viewer. Lines are persisted
// as they arrive and queried here.
//
// Query parameters: level, source, search, since (RFC3339), limit, offset.
func (s *Server) handleDeviceLogs(w http.ResponseWriter, r *http.Request, deviceID string) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	device, err := s.store.GetDevice(deviceID)
	if err != nil || device.OwnerID != s.ownerID(r) {
		// Same response as a missing device: a foreign device must not be
		// distinguishable from a nonexistent one.
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}

	query := r.URL.Query()
	limit := 100
	if l := query.Get("limit"); l != "" {
		if v, convErr := strconv.Atoi(l); convErr == nil && v > 0 && v <= 1000 {
			limit = v
		}
	}
	offset := 0
	if o := query.Get("offset"); o != "" {
		if v, convErr := strconv.Atoi(o); convErr == nil && v >= 0 {
			offset = v
		}
	}

	var since time.Time
	if raw := query.Get("since"); raw != "" {
		parsed, parseErr := time.Parse(time.RFC3339, raw)
		if parseErr != nil {
			s.writeError(w, http.StatusBadRequest, errors.New("since must be an RFC3339 timestamp"))
			return
		}
		since = parsed
	}

	page, err := s.store.ListDeviceLogs(deviceID, store.DeviceLogQuery{
		Level:  query.Get("level"),
		Source: query.Get("source"),
		Search: query.Get("search"),
		Since:  since,
		Limit:  limit,
		Offset: offset,
	})
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(page)
}

func (s *Server) handleDeviceSettings(w http.ResponseWriter, r *http.Request, deviceID string) {
	device, err := s.store.GetDevice(deviceID)
	if err != nil {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}

	switch r.Method {
	case http.MethodGet:
		if s.ownerID(r) != device.OwnerID && !s.validDeviceToken(r, deviceID) {
			s.writeError(w, http.StatusUnauthorized, errors.New("authentication required"))
			return
		}
		settings, err := s.store.GetDeviceSettings(r.Context(), deviceID)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, err)
			return
		}
		resp := deviceSettingsResponse{DeviceSettings: settings}
		if s.liveLeases.active(deviceID, s.liveClock()) {
			resp.LiveActive = true
			// Only while the lease holds: the stored value stays untouched.
			resp.CollectionIntervalSeconds = liveIntervalSeconds
		}
		_ = json.NewEncoder(w).Encode(resp)
	case http.MethodPatch:
		if s.ownerID(r) != device.OwnerID {
			s.writeError(w, http.StatusForbidden, errors.New("not authorized"))
			return
		}
		var settings store.DeviceSettings
		if !s.decodeBody(w, r, &settings) {
			return
		}
		if err := s.store.UpdateDeviceSettings(r.Context(), deviceID, settings); err != nil {
			s.writeError(w, http.StatusBadRequest, err)
			return
		}
		updated, err := s.store.GetDeviceSettings(r.Context(), deviceID)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, err)
			return
		}
		_ = json.NewEncoder(w).Encode(updated)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleDeviceUpdates(w http.ResponseWriter, r *http.Request, deviceID string) {
	switch r.Method {
	case http.MethodGet:
		if !s.requireOwnedDevice(w, r, deviceID) {
			return
		}
		report, err := s.store.GetPendingUpdates(r.Context(), deviceID)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, err)
			return
		}
		_ = json.NewEncoder(w).Encode(report)
	case http.MethodPost:
		var req struct {
			DeviceToken string                `json:"device_token"`
			Status      string                `json:"status"`
			CheckedAt   string                `json:"checked_at"`
			Message     string                `json:"message"`
			Updates     []store.PendingUpdate `json:"updates"`
		}
		if !s.decodeBody(w, r, &req) {
			return
		}
		if !s.validDeviceTokenValue(deviceID, req.DeviceToken) {
			s.writeError(w, http.StatusUnauthorized, errors.New("invalid device token"))
			return
		}
		report := store.UpdateInventory{Status: req.Status, CheckedAt: req.CheckedAt, Message: req.Message, Updates: req.Updates}
		if err := s.store.UpdatePendingUpdates(r.Context(), deviceID, report); err != nil {
			s.writeError(w, http.StatusBadRequest, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleAppInstall(w http.ResponseWriter, r *http.Request, deviceID string) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !s.flags.EnableRemoteMutations {
		s.writeError(w, http.StatusServiceUnavailable, errors.New("remote mutations are disabled"))
		return
	}
	device, err := s.store.GetDevice(deviceID)
	if err != nil || device.OwnerID != s.ownerID(r) {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}
	var req appInstallRequest
	if !s.decodeBody(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Name) == "" || strings.TrimSpace(req.Source) == "" {
		s.writeError(w, http.StatusBadRequest, errors.New("app source and name are required"))
		return
	}
	command, err := s.store.QueueInstallApp(deviceID, req.Source, req.Name)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, err)
		return
	}
	_ = json.NewEncoder(w).Encode(command)
}

func (s *Server) handleDeviceAction(w http.ResponseWriter, r *http.Request, deviceID string) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !s.flags.EnableRemoteMutations {
		s.writeError(w, http.StatusServiceUnavailable, errors.New("remote mutations are disabled"))
		return
	}
	device, err := s.store.GetDevice(deviceID)
	if err != nil || device.OwnerID != s.ownerID(r) {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}
	var req struct {
		Action string `json:"action"`
	}
	if !s.decodeBody(w, r, &req) {
		return
	}
	commandType := ""
	switch req.Action {
	case "restart_agent", "update_packages", "reboot_device":
		commandType = req.Action
	default:
		s.writeError(w, http.StatusBadRequest, errors.New("unsupported device action"))
		return
	}
	pending, err := s.store.GetPendingCommands(deviceID)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	for _, command := range pending {
		if command.Type == commandType {
			s.writeError(w, http.StatusConflict, errors.New("this action is already queued"))
			return
		}
	}
	command, err := s.store.QueueCommand(deviceID, commandType, "", "", "", "")
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(command)
}

func (s *Server) handleDeviceDelete(w http.ResponseWriter, r *http.Request, deviceID string) {
	if r.Method != http.MethodDelete {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	device, err := s.store.GetDevice(deviceID)
	if err != nil || device.OwnerID != s.ownerID(r) {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}
	if err := s.store.DeleteDevice(deviceID); err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleFileDelete(w http.ResponseWriter, r *http.Request, deviceID, fileID string) {
	if r.Method != http.MethodDelete {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !s.flags.EnableRemoteMutations {
		s.writeError(w, http.StatusServiceUnavailable, errors.New("remote mutations are disabled"))
		return
	}
	device, err := s.store.GetDevice(deviceID)
	if err != nil || device.OwnerID != s.ownerID(r) {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}
	files, err := s.store.ListFiles(deviceID)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	var target *store.PreferenceFile
	for index := range files {
		if files[index].ID == fileID {
			target = &files[index]
			break
		}
	}
	if target == nil {
		s.writeError(w, http.StatusNotFound, errors.New("file not found"))
		return
	}
	if err := s.store.DeletePreferenceFile(deviceID, fileID); err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	command, err := s.store.QueueExcludeFile(deviceID, target.RelativePath)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	_ = json.NewEncoder(w).Encode(command)
}

func isRemoteMutationCommand(cmdType string) bool {
	switch cmdType {
	case "install_app", "restore_saves", "exclude_file", "restart_agent", "update_packages", "reboot_device", "process_signal", "process_renice", "process_ionice":
		return true
	default:
		return false
	}
}

func (s *Server) handleCommands(w http.ResponseWriter, r *http.Request, deviceID string) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if token == "" {
		token = r.URL.Query().Get("device_token")
	}
	if !s.validDeviceTokenValue(deviceID, token) {
		s.writeError(w, http.StatusUnauthorized, errors.New("invalid device token"))
		return
	}
	pending := s.store.ListPendingCommands(deviceID)
	allowed := make([]store.DeviceCommand, 0, len(pending))
	for _, cmd := range pending {
		if !s.flags.EnableRemoteMutations && isRemoteMutationCommand(cmd.Type) {
			if err := s.store.CompleteCommand(cmd.ID, deviceID, "failed", "remote mutations are disabled"); err != nil && s.log != nil {
				s.log.Warn(logging.CatCommand, logging.EventCmdRejected, "queued remote mutation rejected by feature flag", map[string]any{"command_id": cmd.ID, "device_id": deviceID, "type": cmd.Type})
			}
			continue
		}
		allowed = append(allowed, cmd)
	}
	_ = json.NewEncoder(w).Encode(allowed)
}

func (s *Server) handleCommandStatus(w http.ResponseWriter, r *http.Request, deviceID, commandID string) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	device, err := s.store.GetDevice(deviceID)
	if err != nil {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}
	ownerID := s.ownerID(r)
	if ownerID != device.OwnerID && !s.validDeviceToken(r, deviceID) {
		s.writeError(w, http.StatusUnauthorized, errors.New("invalid device token"))
		return
	}
	cmd, err := s.store.GetCommand(commandID, deviceID)
	if err != nil {
		s.writeError(w, http.StatusNotFound, errors.New("command not found"))
		return
	}
	_ = json.NewEncoder(w).Encode(cmd)
}

func (s *Server) handleCommandResult(w http.ResponseWriter, r *http.Request, deviceID, commandID string) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req commandResultRequest
	if !s.decodeBody(w, r, &req) {
		return
	}
	if !s.validDeviceTokenValue(deviceID, req.DeviceToken) {
		s.writeError(w, http.StatusUnauthorized, errors.New("invalid device token"))
		return
	}
	if req.Status != "completed" && req.Status != "failed" {
		s.writeError(w, http.StatusBadRequest, errors.New("invalid command status"))
		return
	}
	// A Lynis report is the largest thing an agent returns through this path.
	// The agent is allowed report_max_bytes (1 MiB, see
	// agent/internal/contract/contract.json); the old 64 KiB cap silently
	// rejected real reports, so SaveSecurityAudit never ran and the dashboard
	// showed "No security audits yet" while the command stayed queued. Match the
	// contract here so the persisted limit and the collected limit agree.
	if len(req.Message) > 1<<20 {
		s.writeError(w, http.StatusRequestEntityTooLarge, errors.New("command result is too large"))
		return
	}

	// Persist a Lynis report before exposing the command as completed. The
	// dashboard uses command completion as the signal to refresh audit history.
	cmdType, _ := s.store.GetCommandType(commandID, deviceID)
	if cmdType == "lynis_audit" && req.Status == "completed" {
		device, err := s.store.GetDevice(deviceID)
		if err != nil {
			s.writeError(w, http.StatusNotFound, errors.New("device not found"))
			return
		}
		if _, err := s.store.SaveSecurityAudit(deviceID, device.OwnerID, req.Message); err != nil {
			s.writeError(w, http.StatusInternalServerError, fmt.Errorf("failed to save security audit: %w", err))
			return
		}
	}

	if err := s.store.CompleteCommand(commandID, deviceID, req.Status, req.Message); err != nil {
		s.writeError(w, http.StatusNotFound, err)
		return
	}

	s.log.Info(logging.CatCommand, logging.EventCommandResult, "command completed", map[string]any{"command_id": commandID, "device_id": deviceID, "status": req.Status})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleRestoreSaves(w http.ResponseWriter, r *http.Request, deviceID string) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !s.flags.EnableRemoteMutations {
		s.writeError(w, http.StatusServiceUnavailable, errors.New("remote mutations are disabled"))
		return
	}
	device, err := s.store.GetDevice(deviceID)
	if err != nil || device.OwnerID != s.ownerID(r) {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}
	var req struct {
		PrefixID       string `json:"prefix_id"`
		GameName       string `json:"game_name"`
		TargetDeviceID string `json:"target_device_id"`
	}
	if !s.decodeBody(w, r, &req) {
		return
	}
	if req.PrefixID == "" {
		s.writeError(w, http.StatusBadRequest, errors.New("prefix_id is required"))
		return
	}
	if req.TargetDeviceID == "" {
		s.writeError(w, http.StatusBadRequest, errors.New("target_device_id is required"))
		return
	}
	target, err := s.store.GetDevice(req.TargetDeviceID)
	if err != nil || target.OwnerID != device.OwnerID {
		s.writeError(w, http.StatusNotFound, errors.New("target device not found"))
		return
	}
	files, err := s.store.GetSaveFilesForGame(deviceID, req.PrefixID, req.GameName)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	if len(files) == 0 {
		s.writeError(w, http.StatusNotFound, errors.New("no save files found for this game"))
		return
	}
	command, err := s.store.QueueRestoreSavesWithFiles(target.ID, deviceID, req.PrefixID, req.GameName, files)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"command_id":    command.ID,
		"files":         len(files),
		"prefix_id":     req.PrefixID,
		"game_name":     req.GameName,
		"target_device": target.Hostname,
	})
}

// systemInventoryRequest is the agent upload. Both sections are pointers so an
// omitted section is distinguishable from an empty one: the agent omits a
// section it could not collect, and the server must keep the previous snapshot
// for it rather than recording a device that suddenly reports nothing.
type systemInventoryRequest struct {
	DeviceToken string                `json:"device_token"`
	Services    *[]store.ServiceUnit  `json:"services,omitempty"`
	Ports       *[]store.OpenPort     `json:"ports,omitempty"`
	Users       *store.LoginUsers     `json:"users,omitempty"`
	Network     *store.NetworkSection `json:"network,omitempty"`
}

// handleSystemInventory accepts the agent's systemd and port snapshots.
func (s *Server) handleSystemInventory(w http.ResponseWriter, r *http.Request, deviceID string) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req systemInventoryRequest
	if !s.decodeBody(w, r, &req) {
		return
	}
	if !s.validDeviceTokenValue(deviceID, req.DeviceToken) {
		s.writeError(w, http.StatusUnauthorized, errors.New("invalid device token"))
		return
	}
	if req.Services == nil && req.Ports == nil && req.Users == nil && req.Network == nil {
		s.writeError(w, http.StatusBadRequest, errors.New("no system inventory section in payload"))
		return
	}
	if err := s.store.UpdateSystemInventory(r.Context(), deviceID, req.Services, req.Ports); err != nil {
		s.writeError(w, http.StatusNotFound, err)
		return
	}
	if err := s.store.UpdateLoginUsers(r.Context(), deviceID, req.Users); err != nil {
		s.writeError(w, http.StatusNotFound, err)
		return
	}
	if err := s.store.UpdateNetworkSection(r.Context(), deviceID, req.Network); err != nil {
		s.writeError(w, http.StatusNotFound, err)
		return
	}
	s.log.Info(logging.CatSystem, logging.EventSystemInventory,
		"system inventory updated", map[string]any{
			"device_id": deviceID,
			"services":  inventoryCount(req.Services),
			"ports":     inventoryPortCount(req.Ports),
			"network":   inventoryNetworkCount(req.Network),
		})
	w.WriteHeader(http.StatusNoContent)
}

func inventoryCount(services *[]store.ServiceUnit) int {
	if services == nil {
		return -1
	}
	return len(*services)
}

func inventoryPortCount(ports *[]store.OpenPort) int {
	if ports == nil {
		return -1
	}
	return len(*ports)
}

// inventoryNetworkCount reports how much of the network topology arrived, so
// the log says whether the section was collected or simply missing.
func inventoryNetworkCount(network *store.NetworkSection) int {
	if network == nil {
		return -1
	}
	return len(network.Topology.Routes) + len(network.Topology.Neighbors)
}

// handleDeviceServices serves the last services snapshot to the dashboard. The
// session owner must match the device owner; the device token is never accepted
// here, because this endpoint exists for the panel and not for the agent.
func (s *Server) handleDeviceServices(w http.ResponseWriter, r *http.Request, deviceID string) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !s.requireOwnedDevice(w, r, deviceID) {
		return
	}
	units, err := s.store.GetServices(r.Context(), deviceID)
	if err != nil {
		s.writeError(w, http.StatusNotFound, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(units)
}

// handleDevicePorts serves the last listening socket snapshot.
func (s *Server) handleDevicePorts(w http.ResponseWriter, r *http.Request, deviceID string) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !s.requireOwnedDevice(w, r, deviceID) {
		return
	}
	ports, err := s.store.GetPorts(r.Context(), deviceID)
	if err != nil {
		s.writeError(w, http.StatusNotFound, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(ports)
}

// handleDeviceNetwork serves the network topology of a device: the gateway,
// the resolvers, the routes, the neighbors, the radio quality, the tunnels
// and the state of the host firewall.
//
// It is a separate endpoint because this half of the network view changes on
// the order of minutes. The fast half, the counters and the packet health,
// travels with the telemetry the dashboard already has.
func (s *Server) handleDeviceNetwork(w http.ResponseWriter, r *http.Request, deviceID string) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !s.requireOwnedDevice(w, r, deviceID) {
		return
	}
	section, err := s.store.GetNetworkSection(r.Context(), deviceID)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(section)
}

// handleDeviceNetworkHistory serves the per-interface traffic history.
//
// The resolution follows the window the dashboard asked for: the minute
// buckets for the last two days, the five minute buckets for anything older.
func (s *Server) handleDeviceNetworkHistory(w http.ResponseWriter, r *http.Request, deviceID string) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !s.requireOwnedDevice(w, r, deviceID) {
		return
	}

	to := time.Now().UTC()
	from := to.Add(-24 * time.Hour)
	if v := r.URL.Query().Get("from"); v != "" {
		parsed, err := time.Parse(time.RFC3339, v)
		if err != nil {
			s.writeError(w, http.StatusBadRequest, errors.New("invalid 'from' timestamp (expected RFC3339)"))
			return
		}
		from = parsed
	}
	if v := r.URL.Query().Get("to"); v != "" {
		parsed, err := time.Parse(time.RFC3339, v)
		if err != nil {
			s.writeError(w, http.StatusBadRequest, errors.New("invalid 'to' timestamp (expected RFC3339)"))
			return
		}
		to = parsed
	}
	if to.Before(from) {
		s.writeError(w, http.StatusBadRequest, errors.New("'to' must not be before 'from'"))
		return
	}
	// The window is bounded so one request cannot scan the whole table.
	if to.Sub(from) > 30*24*time.Hour {
		from = to.Add(-30 * 24 * time.Hour)
	}

	resolution := "1m"
	if to.Sub(from) > 48*time.Hour {
		resolution = "5m"
	}
	if v := r.URL.Query().Get("resolution"); v == "1m" || v == "5m" {
		resolution = v
	}

	history, err := s.store.GetNetworkHistory(r.Context(), deviceID, resolution, from, to)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(history)
}

// requireOwnedDevice resolves the session owner and fails the request unless it
// owns the device. A device that does not exist is reported as not found so the
// endpoint does not confirm the existence of another owner's device.
func (s *Server) requireOwnedDevice(w http.ResponseWriter, r *http.Request, deviceID string) bool {
	owner := s.ownerID(r)
	if owner == "" {
		s.writeError(w, http.StatusUnauthorized, errors.New("authentication required"))
		return false
	}
	device, err := s.store.GetDevice(deviceID)
	if err != nil {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return false
	}
	if device.OwnerID != owner {
		s.writeError(w, http.StatusForbidden, errors.New("not authorized"))
		return false
	}
	return true
}

func (s *Server) handleApps(w http.ResponseWriter, r *http.Request, deviceID string) {
	if r.Method == http.MethodGet {
		device, err := s.store.GetDevice(deviceID)
		if err != nil || device.OwnerID != s.ownerID(r) {
			s.writeError(w, http.StatusNotFound, errors.New("device not found"))
			return
		}
		_ = json.NewEncoder(w).Encode(device.Apps)
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req appsRequest
	if !s.decodeBody(w, r, &req) {
		return
	}
	if !s.validDeviceTokenValue(deviceID, req.DeviceToken) {
		s.writeError(w, http.StatusUnauthorized, errors.New("invalid device token"))
		return
	}
	if err := s.store.UpdateApps(deviceID, req.Apps); err != nil {
		s.writeError(w, http.StatusNotFound, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) validDeviceToken(r *http.Request, deviceID string) bool {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if token == "" {
		token = r.URL.Query().Get("device_token")
	}
	return s.validDeviceTokenValue(deviceID, token)
}

func (s *Server) validDeviceTokenValue(deviceID, token string) bool {
	device, err := s.store.GetDevice(deviceID)
	if err != nil || token == "" || device.DeviceToken == "" {
		return false
	}
	stored := device.DeviceToken
	if isDeviceTokenDigest(stored) {
		return subtle.ConstantTimeCompare([]byte(stored), []byte(deviceTokenDigest(token))) == 1
	}
	// Compatibility for databases that have not been migrated yet. New writes
	// always store only the hash above.
	return subtle.ConstantTimeCompare([]byte(stored), []byte(token)) == 1
}

func (s *Server) handleTelemetry(w http.ResponseWriter, r *http.Request, deviceID string) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req telemetryRequest
	if !s.decodeBody(w, r, &req) {
		return
	}
	if !s.validDeviceTokenValue(deviceID, req.DeviceToken) {
		s.writeError(w, http.StatusUnauthorized, errors.New("invalid device token"))
		return
	}
	if req.Error != "" {
		if err := s.store.RecordSyncError(deviceID, req.Error); err != nil {
			s.writeError(w, http.StatusInternalServerError, err)
			return
		}
		s.log.Warn(logging.CatSync, logging.EventSyncError, "sync error reported", map[string]any{"device_id": deviceID, "error": req.Error})
		if device, derr := s.store.GetDevice(deviceID); derr == nil {
			s.notifier.Emit(device.OwnerID, notify.Event{Type: notify.EventSyncError, DeviceID: deviceID, Hostname: device.Hostname, Message: req.Error})
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// The container list is sampled on a slow cadence. Persist that sample in
	// the dedicated column and keep it out of the per-sample hardware JSON: the
	// list is several kilobytes and would otherwise be copied into every raw
	// telemetry row. A sample that did list containers (even an empty list)
	// replaces the column; other samples leave it untouched.
	if req.Hardware.DockerContainersSampled || len(req.Hardware.DockerContainers) > 0 {
		if derr := s.store.UpdateDockerState(deviceID, req.Hardware.DockerContainers); derr != nil {
			s.log.Warn(logging.CatDevice, logging.EventSyncError, "docker state store failed",
				map[string]any{"device_id": deviceID, "error": derr.Error()})
		}
	}
	req.Hardware.DockerContainers = nil
	req.Hardware.DockerContainersSampled = false

	// Process table is sampled on the fast cycle but stored in its own column,
	// mirroring the Docker state handling above.
	if req.Hardware.ProcessesCollected {
		snapshot := store.ProcessSnapshot{
			Processes:   req.Hardware.Processes,
			Stats:       req.Hardware.ProcessStats,
			CollectedAt: req.Hardware.CollectedAt,
			IOAvailable: req.Hardware.ProcessIOAvailable,
			Collected:   true,
		}
		if snapshot.Processes == nil {
			snapshot.Processes = []store.ProcessRow{}
		}
		if derr := s.store.UpdateProcessState(deviceID, snapshot); derr != nil {
			s.log.Warn(logging.CatDevice, logging.EventSyncError, "process state store failed",
				map[string]any{"device_id": deviceID, "error": derr.Error()})
		}
	}
	req.Hardware.Processes = nil
	req.Hardware.ProcessStats = nil
	req.Hardware.ProcessesCollected = false
	if req.Hardware.ProcessHistory != nil {
		if herr := s.store.RecordProcessHistory(deviceID, *req.Hardware.ProcessHistory, time.Now().UTC()); herr != nil {
			s.log.Warn(logging.CatDevice, logging.EventSyncError, "process history store failed",
				map[string]any{"device_id": deviceID, "error": herr.Error()})
		}
	}
	req.Hardware.ProcessHistory = nil

	updated, err := s.store.UpdateHardwareStats(deviceID, req.Hardware)
	if err == nil && s.shouldRollupStorage(deviceID) {
		// Best effort: the daily rollup feeds the Storage screen, and failing it
		// must never fail a heartbeat the device depends on. It runs at most
		// every five minutes per device: the table keeps one row per day, so a
		// write per heartbeat bought nothing but WAL churn.
		if derr := s.store.UpsertStorageDaily(deviceID, req.Hardware.DiskPartitions, time.Now().UTC()); derr != nil {
			s.log.Warn(logging.CatDevice, logging.EventAppError, "storage rollup failed", map[string]any{"device_id": deviceID, "error": derr.Error()})
		}
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	// Journal samples ride along with telemetry. Persist them separately: the
	// hardware_json blob above is overwritten on every cycle, so a batch is only
	// visible there until the next telemetry post erases it.
	if len(req.Hardware.Logs) > 0 {
		if inserted, lerr := s.store.AppendDeviceLogs(deviceID, updated.OwnerID, req.Hardware.Logs); lerr != nil {
			// A log ingest failure must not fail the heartbeat; the telemetry
			// above is the important part of this request.
			s.log.Warn(logging.CatSync, logging.EventSyncError, "device log ingest failed",
				map[string]any{"device_id": deviceID, "error": lerr.Error()})
		} else if inserted > 0 {
			s.log.Debug(logging.CatSync, logging.EventSyncComplete, "device logs stored",
				map[string]any{"device_id": deviceID, "inserted": inserted})
		}
	}
	// Append to telemetry history for chart data
	if payload, err := json.Marshal(req.Hardware); err == nil {
		_ = s.store.AppendTelemetry(deviceID, payload)
		// Feed to aggregator for down-sampling
		s.aggregator.FeedRaw(deviceID, payload, time.Now().UTC())
	}
	// The per-interface traffic history is folded in here: it is the same
	// sample the dashboard sees live, kept so the chart has a past.
	if err := s.store.RecordNetworkSample(r.Context(), deviceID, req.Hardware.NetworkIFaces, time.Now().UTC()); err != nil {
		s.log.Warn(logging.CatSync, logging.EventSyncError, "network history sample failed",
			map[string]any{"device_id": deviceID, "error": err.Error()})
	}
	_ = json.NewEncoder(w).Encode(updated)

	// Broadcast Docker state via SSE if Docker data is present
	if req.Hardware.DockerAvailable {
		state := s.getDockerState(deviceID)
		s.dockerBroadcaster.Broadcast(deviceID, state)
	}
}

func (s *Server) handleTelemetryHistory(w http.ResponseWriter, r *http.Request, deviceID string) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	device, err := s.store.GetDevice(deviceID)
	if err != nil {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}
	if device.OwnerID != s.ownerID(r) {
		s.writeError(w, http.StatusForbidden, errors.New("not authorized"))
		return
	}
	limit := 120
	if l := r.URL.Query().Get("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	points, err := s.store.GetTelemetryHistory(deviceID, limit)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	_ = json.NewEncoder(w).Encode(points)
}

// handleStorageHistory serves the daily per-mount usage kept in storage_daily.
// It is what makes the growth chart and its ETA real rather than extrapolated
// from the two-hour raw window.
func (s *Server) handleStorageHistory(w http.ResponseWriter, r *http.Request, deviceID string) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	ownerID, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	device, err := s.store.GetDevice(deviceID)
	// A device of another owner answers the same as one that does not exist:
	// otherwise an unauthenticated caller can enumerate real device IDs.
	if err != nil || device.OwnerID != ownerID {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}

	days := 90
	if v := r.URL.Query().Get("days"); v != "" {
		parsed, parseErr := strconv.Atoi(v)
		if parseErr != nil || parsed <= 0 {
			s.writeError(w, http.StatusBadRequest, errors.New("invalid 'days' (expected a positive integer)"))
			return
		}
		// Clamp here and echo the effective value: the store refuses windows over
		// 400, and a response claiming 401 while returning 90 is a lie.
		if parsed > 400 {
			parsed = 400
		}
		days = parsed
	}

	mounts, err := s.store.StorageDailyHistory(deviceID, days)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"device_id": deviceID,
		"days":      days,
		"mounts":    mounts,
	})
}

func (s *Server) handleTelemetryHistoryV2(w http.ResponseWriter, r *http.Request, deviceID string) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	ownerID, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	device, err := s.store.GetDevice(deviceID)
	if err != nil || device.OwnerID != ownerID {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}

	to := time.Now().UTC()
	from := to.Add(-7 * 24 * time.Hour) // default 1 week
	resolution := "auto"

	if v := r.URL.Query().Get("from"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			s.writeError(w, http.StatusBadRequest, errors.New("invalid 'from' timestamp (expected RFC3339)"))
			return
		}
		from = t
	}
	if v := r.URL.Query().Get("to"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			s.writeError(w, http.StatusBadRequest, errors.New("invalid 'to' timestamp (expected RFC3339)"))
			return
		}
		to = t
	}
	if to.Before(from) {
		s.writeError(w, http.StatusBadRequest, errors.New("'to' must not be before 'from'"))
		return
	}
	// Bound the window so an extreme range cannot force a full scan; the store
	// also caps the number of returned rows.
	if to.Sub(from) > 90*24*time.Hour {
		from = to.Add(-90 * 24 * time.Hour)
	}
	if v := r.URL.Query().Get("resolution"); v != "" {
		resolution = v
	}

	if resolution == "auto" {
		if store.ResolutionForInterval(from, to) == "raw" {
			rawPoints, rerr := s.store.GetTelemetryHistoryRaw(deviceID, from, to)
			if rerr != nil {
				s.writeError(w, http.StatusInternalServerError, rerr)
				return
			}
			if len(rawPoints) > 0 {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"device_id":  deviceID,
					"resolution": "raw",
					"from":       from.Format(time.RFC3339),
					"to":         to.Format(time.RFC3339),
					"points":     rawPoints,
					"count":      len(rawPoints),
				})
				return
			}
		}
		points, res, err := s.store.GetBestHistory(deviceID, from, to)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"device_id":  deviceID,
			"resolution": res,
			"from":       from.Format(time.RFC3339),
			"to":         to.Format(time.RFC3339),
			"points":     points,
			"count":      len(points),
		})
		return
	}

	// Specific resolution requested
	if resolution == "raw" {
		points, err := s.store.GetTelemetryHistoryRaw(deviceID, from, to)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"device_id":  deviceID,
			"resolution": "raw",
			"from":       from.Format(time.RFC3339),
			"to":         to.Format(time.RFC3339),
			"points":     points,
			"count":      len(points),
		})
		return
	}

	points, err := s.store.GetDownsampledRange(deviceID, resolution, from, to)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"device_id":  deviceID,
		"resolution": resolution,
		"from":       from.Format(time.RFC3339),
		"to":         to.Format(time.RFC3339),
		"points":     points,
		"count":      len(points),
	})
}

// telemetrySeriesWindows are the predeclared chart windows the dashboard uses.
// A fixed set keeps the resolution choice and the point cap predictable.
var telemetrySeriesWindows = map[string]time.Duration{
	"30m": 30 * time.Minute,
	"1h":  time.Hour,
	"12h": 12 * time.Hour,
	"24h": 24 * time.Hour,
	"7d":  7 * 24 * time.Hour,
	"30d": 30 * 24 * time.Hour,
}

// maxTelemetrySeriesPoints caps one series response. A window that would
// render more is decimated by stride server-side; the client never downloads
// thousands of rows just to draw a line.
const maxTelemetrySeriesPoints = 900

// handleTelemetrySeries serves the compact chart series for a device. Unlike
// /telemetry/history-v2 it returns only the series values, never the raw ~8 KB
// telemetry payload, and supports ?since= so the dashboard can fetch only the
// delta instead of re-reading the whole window.
func (s *Server) handleTelemetrySeries(w http.ResponseWriter, r *http.Request, deviceID string) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	device, err := s.store.GetDevice(deviceID)
	if err != nil {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}
	if device.OwnerID != s.ownerID(r) {
		s.writeError(w, http.StatusForbidden, errors.New("not authorized"))
		return
	}

	window := r.URL.Query().Get("window")
	duration, ok := telemetrySeriesWindows[window]
	if !ok {
		s.writeError(w, http.StatusBadRequest, errors.New("invalid 'window' (expected 30m, 1h, 12h, 24h, 7d or 30d)"))
		return
	}
	var since int64
	if v := r.URL.Query().Get("since"); v != "" {
		parsed, parseErr := strconv.ParseInt(v, 10, 64)
		if parseErr != nil {
			s.writeError(w, http.StatusBadRequest, errors.New("invalid 'since' timestamp (expected unix seconds)"))
			return
		}
		since = parsed
	}

	to := time.Now().UTC()
	from := to.Add(-duration)
	points, resolution, err := s.store.GetTelemetrySeries(deviceID, from, to)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	if since != 0 {
		filtered := points[:0:0]
		for _, p := range points {
			if p.T > since {
				filtered = append(filtered, p)
			}
		}
		points = filtered
	}
	if len(points) > maxTelemetrySeriesPoints {
		stride := (len(points) + maxTelemetrySeriesPoints - 1) / maxTelemetrySeriesPoints
		strided := points[:0:0]
		for i := 0; i < len(points); i += stride {
			strided = append(strided, points[i])
		}
		points = strided
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"window":     window,
		"resolution": resolution,
		"from":       from.Unix(),
		"to":         to.Unix(),
		"points":     points,
	})
}

func (s *Server) handleRetention(w http.ResponseWriter, r *http.Request) {
	ownerID := s.ownerID(r)
	if ownerID == "" {
		s.writeError(w, http.StatusUnauthorized, errors.New("authentication required"))
		return
	}
	switch r.Method {
	case http.MethodGet:
		rs, err := s.store.GetRetentionSettings(ownerID)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(rs)
	case http.MethodPut:
		var rs store.RetentionSettings
		if !s.decodeBody(w, r, &rs) {
			return
		}
		rs.OwnerID = ownerID
		if err := s.store.UpdateRetentionSettings(rs); err != nil {
			if errors.Is(err, store.ErrInvalidRetention) {
				s.writeError(w, http.StatusBadRequest, err)
				return
			}
			s.writeError(w, http.StatusInternalServerError, err)
			return
		}
		s.log.Audit(logging.CatSystem, logging.EventAppStarted, "retention settings updated", map[string]any{
			"owner_id":  ownerID,
			"raw_hours": rs.RawHours,
			"1m_days":   rs.Resolution1mDays,
			"5m_days":   rs.Resolution5mDays,
			"1h_days":   rs.Resolution1hDays,
		})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(rs)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleDeleteDeviceTelemetry(w http.ResponseWriter, r *http.Request, deviceID string) {
	if r.Method != http.MethodDelete {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	device, err := s.store.GetDevice(deviceID)
	if err != nil {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}
	if device.OwnerID != s.ownerID(r) {
		s.writeError(w, http.StatusForbidden, errors.New("not authorized"))
		return
	}
	if err := s.store.CleanupDeviceTelemetry(deviceID); err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.log.Audit(logging.CatSystem, logging.EventAppStarted, "device telemetry deleted", map[string]any{"device_id": deviceID})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleDeleteLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if _, ok := s.requireSession(w, r); !ok {
		return
	}
	days := 5
	if v := r.URL.Query().Get("days"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 {
			days = parsed
		}
	}
	deleted, err := s.store.CleanupOldLogs(days)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.log.Audit(logging.CatSystem, logging.EventAppStarted, "old logs deleted", map[string]any{"days": days, "deleted": deleted})
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"deleted": deleted, "days": days})
}

func (s *Server) handleHeartbeat(w http.ResponseWriter, r *http.Request, deviceID string) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req heartbeatRequest
	if !s.decodeBody(w, r, &req) {
		return
	}
	if !s.validDeviceTokenValue(deviceID, req.DeviceToken) {
		s.writeError(w, http.StatusUnauthorized, errors.New("invalid device token"))
		return
	}
	device, err := s.store.RecordHeartbeat(deviceID)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	_ = json.NewEncoder(w).Encode(device)
}

func (s *Server) handleSync(w http.ResponseWriter, r *http.Request, deviceID string) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req syncRequest
	if !s.decodeBody(w, r, &req) {
		return
	}
	if !s.validDeviceTokenValue(deviceID, req.DeviceToken) {
		s.writeError(w, http.StatusUnauthorized, errors.New("invalid device token"))
		return
	}
	if _, err := s.store.RecordHeartbeat(deviceID); err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	saved, rejected, err := s.store.SavePreferenceBatch(deviceID, req.Preferences)
	if err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "request body too large") {
			status = http.StatusRequestEntityTooLarge
		}
		s.writeError(w, status, err)
		return
	}
	if rejected == nil {
		rejected = []store.Rejection{}
	}
	s.log.Info(logging.CatSync, logging.EventSyncComplete, "sync completed", map[string]any{"device_id": deviceID, "saved": saved, "rejected": len(rejected)})
	_ = json.NewEncoder(w).Encode(map[string]any{"device_id": deviceID, "saved": saved, "rejected": rejected})
}

func (s *Server) handleDeviceFiles(w http.ResponseWriter, r *http.Request, deviceID string) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	device, err := s.store.GetDevice(deviceID)
	if err != nil || device.OwnerID != s.ownerID(r) {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}
	files, err := s.store.ListFiles(deviceID)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	_ = json.NewEncoder(w).Encode(files)
}

// allowedOrigins parses SYNCWIN_CORS_ALLOWED_ORIGIN into an allowlist. The variable
// accepts a comma-separated list because a dashboard is routinely reached under
// more than one name (localhost, 127.0.0.1, a LAN address) and a single fixed
// value only ever matched one of them, which the browser reports as a CORS
// error. Wildcards and malformed entries are dropped: reflecting an arbitrary
// origin alongside Allow-Credentials would let any site ride the session.
func allowedOrigins() map[string]bool {
	raw := strings.TrimSpace(os.Getenv("SYNCWIN_CORS_ALLOWED_ORIGIN"))
	if raw == "" || strings.Contains(raw, "*") {
		return nil
	}
	allowed := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		origin := strings.TrimSpace(part)
		if origin == "" {
			continue
		}
		parsed, err := neturl.Parse(origin)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
			parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" ||
			parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
			continue
		}
		allowed[origin] = true
	}
	if len(allowed) == 0 {
		return nil
	}
	return allowed
}

// setCORSHeaders answers with the origin the request actually came from, but
// only when that origin is on the allowlist. With an empty allowlist (the
// production default) the dashboard is served from the same origin and no CORS
// header is emitted at all.
func setCORSHeaders(w http.ResponseWriter, r *http.Request) {
	allowed := allowedOrigins()
	if len(allowed) > 0 {
		origin := ""
		if r != nil {
			origin = strings.TrimSpace(r.Header.Get("Origin"))
		}
		if allowed[origin] {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Credentials", "true")
		}
		w.Header().Add("Vary", "Origin")
	}
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-SYNCWIN-CSRF")
}

func (s *Server) handleAgentDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	binaryPath := os.Getenv("SYNCWIN_AGENT_BINARY")
	if binaryPath == "" {
		binaryPath = "/app/sync-win-agent"
	}
	// ServeContent streams the file with a correct Content-Length and supports
	// HTTP Range, so a cut transfer can be resumed instead of restarting from
	// zero. Reading the whole binary into memory first made a dropped
	// connection lose the entire download and left the client with no length to
	// verify against.
	file, err := os.Open(binaryPath)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, fmt.Errorf("read agent binary: %w", err))
		return
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, fmt.Errorf("stat agent binary: %w", err))
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment; filename=sync-win-agent")
	http.ServeContent(w, r, "sync-win-agent", info.ModTime(), file)
}

func (s *Server) handleAgentInstallScript(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !s.flags.EnableLegacyInstall {
		s.writeError(w, http.StatusGone, errors.New("legacy installer is disabled"))
		return
	}
	ownerID, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	userID := r.URL.Query().Get("user")
	if userID == "" {
		userID = "$(whoami)"
	}
	hostname := r.URL.Query().Get("hostname")
	if hostname == "" {
		hostname = "$(hostname)"
	}
	serverURL, err := publicBaseURL(r)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, err)
		return
	}
	device, err := s.store.RegisterDevice(hostname, userID, ownerID, "")
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	script := fmt.Sprintf(`#!/usr/bin/env bash
set -eu
SERVER_URL="%s"
DEVICE_ID="%s"
DEVICE_TOKEN="%s"

say()  { printf '%%s\n' "$*"; }
step() { printf '\n[%%s] %%s\n' "$1" "$2"; }

step "1/5" "Downloading SyncWin agent from $SERVER_URL ..."
TARGET_USER="${SUDO_USER:-${USER:-$(whoami)}}"
TARGET_HOME="${HOME:-$(getent passwd "$TARGET_USER" | cut -d: -f6)}"
mkdir -p "$TARGET_HOME/.local/bin"
agent_tmp="$(mktemp "$TARGET_HOME/.local/bin/.sync-win-agent.XXXXXX")"
trap 'rm -f "$agent_tmp"' EXIT
if ! curl --fail --silent --show-error --location "$SERVER_URL/api/agent/download" -o "$agent_tmp"; then
  say ""
  say "  ERROR - could not download the agent from $SERVER_URL"
  say "  Check that THIS machine can reach that address (IP, firewall, port)."
  exit 1
fi

step "2/5" "Installing agent binary to $TARGET_HOME/.local/bin/sync-win-agent"
chmod 755 "$agent_tmp"
mv -f "$agent_tmp" "$TARGET_HOME/.local/bin/sync-win-agent"

step "3/5" "Creating systemd user service (sync-win-agent.service)"
mkdir -p "$TARGET_HOME/.config/systemd/user"
TOKEN_DIR="$TARGET_HOME/.config/sync-win"
TOKEN_FILE="$TOKEN_DIR/device-token"
mkdir -p "$TOKEN_DIR"
chmod 700 "$TOKEN_DIR"
# The unit used to carry the device token in ExecStart and was therefore
# world-readable under a 022 umask. Keep the credential in a 0600 file and
# point the agent at it, the way the root installer does.
( umask 077 && printf '%%s\n' "$DEVICE_TOKEN" > "$TOKEN_FILE" )
chmod 600 "$TOKEN_FILE"
cat > "$TARGET_HOME/.config/systemd/user/sync-win-agent.service" <<UNIT
[Unit]
Description=SyncWin agent
After=network-online.target
StartLimitIntervalSec=0

[Service]
Type=simple
ExecStart=${TARGET_HOME}/.local/bin/sync-win-agent daemon --server $SERVER_URL --device-id $DEVICE_ID --device-token-file $TOKEN_FILE
Restart=always
RestartSec=15

[Install]
WantedBy=default.target
UNIT
systemctl --user daemon-reload

step "4/5" "Starting service for user $TARGET_USER"
systemctl --user enable sync-win-agent.service > /dev/null
systemctl --user restart sync-win-agent.service
if [ "\${SYNCWIN_AUTO_UPDATE:-1}" = "1" ]; then
  cat > "$TARGET_HOME/.config/systemd/user/sync-win-agent-update.service" <<UNIT
[Unit]
Description=SyncWin Agent automatic update
After=network-online.target
Wants=network-online.target

[Service]
Type=oneshot
ExecStart=${TARGET_HOME}/.local/bin/sync-win-agent update --server $SERVER_URL --service sync-win-agent.service --user-systemd
UNIT
  cat > "$TARGET_HOME/.config/systemd/user/sync-win-agent-update.timer" <<UNIT
[Unit]
Description=Check for SyncWin Agent updates

[Timer]
OnBootSec=5min
OnUnitActiveSec=15min
Persistent=true

[Install]
WantedBy=timers.target
UNIT
  systemctl --user daemon-reload
  systemctl --user enable --now sync-win-agent-update.timer > /dev/null 2>&1 || true
fi
loginctl enable-linger "$TARGET_USER" > /dev/null 2>&1 || true

step "5/5" "Verifying connection to the server (up to 20 seconds)"
ok=0
for _ in 1 2 3 4 5 6 7 8 9 10; do
  if curl --fail --silent --show-error -X POST \
      "$SERVER_URL/api/devices/$DEVICE_ID/heartbeat" \
      -H 'Content-Type: application/json' \
      -d "{\"device_token\":\"$DEVICE_TOKEN\"}" > /dev/null 2>&1; then
    ok=1
    break
  fi
  printf '.'
  sleep 2
done
printf '\n\n'

if [ "$ok" = "1" ]; then
  say "  SUCCESS - SyncWin agent installed AND connected."
  say "  Device '$(hostname)' (user: $TARGET_USER, id: $DEVICE_ID)"
  say "  should already appear on your web dashboard."
  say ""
  say "  Useful commands:"
  say "    journalctl --user -u sync-win-agent -f      # follow live logs"
  say "    systemctl --user restart sync-win-agent     # restart after changes"
else
  say "  ATTENTION - the agent is installed and running, but it could NOT reach the server:"
  say "    $SERVER_URL"
  say ""
  say "  Check on THIS machine:"
  say "    1. Is the server reachable?"
  say "       curl -fsSL $SERVER_URL/api/devices -o /dev/null && echo reachable"
  say "    2. Use the Docker HOST LAN IP (container-internal IPs like 172.x do not work)."
  say "    3. A firewall or router may be blocking the port."
  say ""
  say "  Live logs:   journalctl --user -u sync-win-agent -e"
  say "  After fixing the network/address:"
  say "               systemctl --user restart sync-win-agent"
  exit 1
fi
`, shellDoubleQuote(serverURL), device.ID, device.DeviceToken)
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	_, _ = w.Write([]byte(script))
}

type enrollTokenRequest struct{}

func (s *Server) handleEnrollToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !s.allowRate(w, r, "enroll-token", 20, time.Minute) {
		return
	}
	ownerID := s.ownerID(r)
	if ownerID == "" {
		s.writeError(w, http.StatusUnauthorized, errors.New("authentication required"))
		return
	}
	token, err := s.store.CreateEnrollmentToken(ownerID)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.log.Info(logging.CatAgent, logging.EventAgentEnrollStart, "enrollment token created", map[string]any{"owner_id": ownerID})
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"token": token})
}

func (s *Server) handleInstallScript(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	token := strings.TrimPrefix(r.URL.Path, "/install/")
	if token == "" {
		s.writeError(w, http.StatusBadRequest, errors.New("enrollment token required"))
		return
	}
	if _, err := s.store.ValidateEnrollmentToken(token); err != nil {
		s.writeError(w, http.StatusUnauthorized, err)
		return
	}
	serverURL, err := publicBaseURL(r)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, err)
		return
	}
	// Optional capabilities chosen on the "Add device" screen travel as query
	// parameters so the operator's install-time consent is baked into the
	// command. They only ever turn things on for the device being installed.
	query := r.URL.Query()
	preamble := fmt.Sprintf(`#!/usr/bin/env bash
set -Eeuo pipefail

SYNCWIN_SERVER="%s"
SYNCWIN_TOKEN="%s"
`, shellDoubleQuote(serverURL), token)
	// Only carry a capability the Add-device screen actually chose. An unset one
	// lets the installer ask (interactively) or take its default, so a bare
	// install does not silently pin a choice the operator never made.
	if query.Get("ssh") == "1" {
		preamble += "SYNCWIN_SSH_ON_INSTALL=\"1\"\n"
	}
	if query.Get("ssh") == "0" {
		preamble += "SYNCWIN_SSH_ON_INSTALL=\"0\"\n"
	}
	if v := query.Get("autoupdate"); v == "1" || v == "0" {
		preamble += "SYNCWIN_AUTO_UPDATE=\"" + v + "\"\n"
	}
	if v := query.Get("lynis"); v == "1" || v == "0" {
		preamble += "SYNCWIN_LYNIS=\"" + v + "\"\n"
	}
	script := preamble + "\n"
	// Append the static installer from the embedded filesystem.
	data, err := os.ReadFile("/app/install.sh")
	if err != nil {
		// Fallback: serve the inline installer.
		data = []byte(installerScript)
	}
	script += string(data)
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	_, _ = w.Write([]byte(script))
}

// handleAgentUnitTemplate serves the agent systemd unit with its placeholders
// resolved from the caller's device credentials.
//
// The agent updater fetches this after replacing its own binary. A unit change
// (a new SupplementaryGroups entry, a flag) is invisible to a binary-only
// update, so without this endpoint every unit-level fix needs someone to SSH
// into each machine. Authenticated by device token, like every other agent
// endpoint.
func (s *Server) handleAgentUnitTemplate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	query := r.URL.Query()
	deviceID := strings.TrimSpace(query.Get("device_id"))
	token := strings.TrimSpace(query.Get("device_token"))
	if deviceID == "" || token == "" {
		s.writeError(w, http.StatusBadRequest, errors.New("device_id and device_token are required"))
		return
	}
	if !s.validDeviceTokenValue(deviceID, token) {
		s.writeError(w, http.StatusUnauthorized, errors.New("invalid device token"))
		return
	}

	template, err := os.ReadFile("/app/sync-win-agent.service")
	if err != nil {
		s.writeError(w, http.StatusNotFound, errors.New("agent unit template not available"))
		return
	}
	// Same host the installer uses, so the unit's ExecStart keeps pointing at
	// the server the agent already talks to. A unit rewrite must never repoint
	// a device at a different server.
	serverURL, err := publicBaseURL(r)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, errors.New("cannot determine public server URL"))
		return
	}
	serverURL = strings.TrimRight(serverURL, "/")
	unit := strings.NewReplacer(
		"{{SERVER_URL}}", serverURL,
		"{{DEVICE_ID}}", deviceID,
	).Replace(string(template))

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(unit))
}

// agentUnitFiles maps a short name to a unit template on the server.
//
// The installer runs on the device, so it cannot read these from /app: that path
// exists only inside the server container. It fetches them instead. Serving from
// an allowlist keeps this from becoming an arbitrary file read of /app.
var agentUnitFiles = map[string]string{
	"agent":          "sync-win-agent.service",
	"update-service": "sync-win-agent-update.service",
	"update-timer":   "sync-win-agent-update.timer",
	"update-path":    "sync-win-agent-update.path",
	"helper":         "sync-win-agent-helper.service",
}

// agentUnitDir is where the unit templates live. Overridable so the handler can
// be tested without a container filesystem, matching SYNCWIN_AGENT_BINARY.
func agentUnitDir() string {
	if dir := strings.TrimSpace(os.Getenv("SYNCWIN_UNIT_DIR")); dir != "" {
		return dir
	}
	return "/app"
}

// handleAgentUnitFile serves a raw unit template, placeholders included. The
// client substitutes them, because only the client knows its own paths and
// credentials. Not secret: the templates carry no credentials of their own.
func (s *Server) handleAgentUnitFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	name, ok := agentUnitFiles[strings.TrimSpace(r.URL.Query().Get("name"))]
	if !ok {
		s.writeError(w, http.StatusNotFound, errors.New("unknown unit template"))
		return
	}
	data, err := os.ReadFile(filepath.Join(agentUnitDir(), name))
	if err != nil {
		s.writeError(w, http.StatusNotFound, errors.New("unit template not available"))
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write(data)
}

type enrollRequest struct {
	Token        string `json:"token"`
	Hostname     string `json:"hostname"`
	Architecture string `json:"architecture"`
	OS           string `json:"os"`
	Kernel       string `json:"kernel"`
	AgentVersion string `json:"agent_version"`
	Fingerprint  string `json:"fingerprint"`
	// MachineID is /etc/machine-id from the enrolling host. It identifies which
	// of the owner's devices to adopt when the same machine enrolls again, so a
	// reinstall replaces its own record instead of creating a duplicate.
	MachineID string `json:"machine_id"`
}

func (s *Server) handleEnroll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !s.allowRate(w, r, "enroll", 30, time.Minute) {
		return
	}
	var req enrollRequest
	if !s.decodeBody(w, r, &req) {
		return
	}
	ownerID, err := s.store.ValidateEnrollmentToken(req.Token)
	if err != nil {
		s.writeError(w, http.StatusUnauthorized, err)
		return
	}
	hostname := req.Hostname
	if hostname == "" {
		hostname = "unknown"
	}
	// A device re-enrolling with the same machine identifier adopts its existing
	// record, so reinstalling the agent does not leave a duplicate behind.
	device, adopted, err := s.store.EnrollDevice(hostname, ownerID, req.MachineID, req.Fingerprint)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := s.store.ConsumeEnrollmentToken(req.Token, device.ID); err != nil {
		prefix := req.Token
		if len(prefix) > 8 {
			prefix = prefix[:8]
		}
		s.log.Warn(logging.CatAgent, logging.EventAgentEnrollFailed, "enrollment token consume failed", map[string]any{"token_prefix": prefix, "error": err.Error()})
	}
	if adopted {
		s.log.Audit(logging.CatAgent, logging.EventDeviceRegistered, "device re-enrolled, existing record adopted", map[string]any{"device_id": device.ID, "hostname": hostname})
	} else {
		s.log.Audit(logging.CatAgent, logging.EventAgentEnrollComplete, "device enrolled", map[string]any{"device_id": device.ID, "hostname": hostname, "architecture": req.Architecture})
	}
	s.notifier.Emit(ownerID, notify.Event{Type: notify.EventDeviceEnrolled, DeviceID: device.ID, Hostname: hostname, Message: "was enrolled"})
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"device_id": device.ID, "device_token": device.DeviceToken})
}

type reconnectRequest struct {
	Fingerprint string `json:"fingerprint"`
	Hostname    string `json:"hostname"`
}

type reconnectResponse struct {
	DeviceID    string `json:"device_id"`
	DeviceToken string `json:"device_token"`
	Reconnected bool   `json:"reconnected"`
}

func (s *Server) handleReconnect(w http.ResponseWriter, r *http.Request) {
	// A hardware fingerprint is observable metadata, not an authenticator.
	// Recovery therefore always requires a fresh, single-use enrollment token.
	s.writeError(w, http.StatusGone, errors.New("fingerprint reconnect is permanently disabled; enroll again"))
}

func (s *Server) handleChecksums(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	data, err := os.ReadFile("/app/checksums.txt")
	if err != nil {
		s.writeError(w, http.StatusNotFound, errors.New("checksums not available"))
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write(data)
}

// handleAgentSignature serves the detached Ed25519 signature of the agent
// binary. The agent verifies it against the public key embedded at build time
// before installing an update, so a compromised or spoofed server cannot ship
// an arbitrary binary.
func (s *Server) handleAgentSignature(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	path := os.Getenv("SYNCWIN_AGENT_SIGNATURE")
	if path == "" {
		path = "/app/sync-win-agent.sig"
	}
	data, err := os.ReadFile(path)
	if err != nil || len(strings.TrimSpace(string(data))) == 0 {
		s.writeError(w, http.StatusNotFound, errors.New("agent signature not available"))
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write(data)
}

// installerScript is a fallback embedded copy of the SyncWin agent installer.
// When the server can read /app/install.sh from disk, it uses that instead.
const installerScript = `# SyncWin agent installer (fallback — see scripts/install.sh for full version)
echo "ERROR: install.sh not found on server. Deploy scripts/install.sh to /app/install.sh."
exit 1
`

func (s *Server) writeError(w http.ResponseWriter, status int, err error) {
	message := err.Error()
	if status >= http.StatusInternalServerError {
		message = "internal server error"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

// =============================================================================
// Logging API endpoints
// =============================================================================

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if _, ok := s.requireSession(w, r); !ok {
		return
	}

	result, err := s.logStore.Query(logParamsFromRequest(r))
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

func (s *Server) handleLogByID(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if _, ok := s.requireSession(w, r); !ok {
		return
	}

	// Extract ID from path: /api/logs/{id}
	idStr := strings.TrimPrefix(r.URL.Path, "/api/logs/")
	if idStr == "" {
		s.writeError(w, http.StatusBadRequest, errors.New("log id required"))
		return
	}

	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, errors.New("invalid log id"))
		return
	}

	entry, err := s.logStore.GetByID(id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			s.writeError(w, http.StatusNotFound, errors.New("log entry not found"))
			return
		}
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(entry)
}

func (s *Server) handleLogStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if _, ok := s.requireSession(w, r); !ok {
		return
	}

	stats, err := s.logStore.Stats()
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(stats)
}

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if _, ok := s.requireSession(w, r); !ok {
		return
	}

	limit := 100
	offset := 0
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}
	if v := r.URL.Query().Get("offset"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			offset = n
		}
	}

	result, err := s.logStore.GetAuditTrail(limit, offset)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

func (s *Server) handleErrors(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if _, ok := s.requireSession(w, r); !ok {
		return
	}

	limit := 100
	offset := 0
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}
	if v := r.URL.Query().Get("offset"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			offset = n
		}
	}

	result, err := s.logStore.GetErrors(limit, offset)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

// ──────────────────────────────────────────────────────────────────────────────
// Device notes
// ──────────────────────────────────────────────────────────────────────────────

func (s *Server) handleDeviceNotes(w http.ResponseWriter, r *http.Request, deviceID string) {
	device, err := s.store.GetDevice(deviceID)
	if err != nil {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}
	if device.OwnerID != s.ownerID(r) {
		s.writeError(w, http.StatusForbidden, errors.New("not authorized"))
		return
	}
	switch r.Method {
	case http.MethodGet:
		notes, err := s.store.GetDeviceNotes(deviceID, s.ownerID(r))
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(notes)
	case http.MethodPost:
		var req struct {
			Content string `json:"content"`
		}
		if !s.decodeBody(w, r, &req) {
			return
		}
		note, err := s.store.CreateDeviceNote(deviceID, s.ownerID(r), req.Content)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(note)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleDeviceNoteByID(w http.ResponseWriter, r *http.Request, deviceID, noteID string) {
	device, err := s.store.GetDevice(deviceID)
	if err != nil {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}
	if device.OwnerID != s.ownerID(r) {
		s.writeError(w, http.StatusForbidden, errors.New("not authorized"))
		return
	}
	switch r.Method {
	case http.MethodPut:
		var req struct {
			Content string `json:"content"`
		}
		if !s.decodeBody(w, r, &req) {
			return
		}
		if err := s.store.UpdateDeviceNote(noteID, s.ownerID(r), req.Content); err != nil {
			s.writeError(w, http.StatusNotFound, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case http.MethodDelete:
		if err := s.store.DeleteDeviceNote(noteID, s.ownerID(r)); err != nil {
			s.writeError(w, http.StatusNotFound, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// ──────────────────────────────────────────────────────────────────────────────
// Device attachments
// ──────────────────────────────────────────────────────────────────────────────

const maxAttachmentSize = 8 << 20 // 8 MB

// inlineSafeMimeType returns a browser-safe content type for serving an
// attachment inline, or "" when it must be downloaded as an opaque stream.
// The type is derived from the bytes and never trusted from the uploader, so
// an authenticated user cannot store HTML/JS/SVG and have it execute on the
// dashboard origin.
func inlineSafeMimeType(data []byte) string {
	sample := data
	if len(sample) > 512 {
		sample = sample[:512]
	}
	switch detected := http.DetectContentType(sample); detected {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return detected
	default:
		return ""
	}
}

func (s *Server) handleDeviceAttachments(w http.ResponseWriter, r *http.Request, deviceID string) {
	device, err := s.store.GetDevice(deviceID)
	if err != nil {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}
	if device.OwnerID != s.ownerID(r) {
		s.writeError(w, http.StatusForbidden, errors.New("not authorized"))
		return
	}
	switch r.Method {
	case http.MethodGet:
		atts, err := s.store.GetDeviceAttachments(deviceID, s.ownerID(r))
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(atts)
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, maxAttachmentSize+1024)
		if err := r.ParseMultipartForm(maxAttachmentSize); err != nil {
			s.writeError(w, http.StatusBadRequest, errors.New("file too large (max 8 MB)"))
			return
		}
		file, header, err := r.FormFile("file")
		if err != nil {
			s.writeError(w, http.StatusBadRequest, errors.New("no file provided"))
			return
		}
		defer file.Close()
		if header.Size > maxAttachmentSize {
			s.writeError(w, http.StatusBadRequest, errors.New("file too large (max 8 MB)"))
			return
		}
		data, err := io.ReadAll(file)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, err)
			return
		}
		mimeType := inlineSafeMimeType(data)
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		caption := r.FormValue("caption")
		att, err := s.store.CreateDeviceAttachment(deviceID, s.ownerID(r), header.Filename, mimeType, caption, data)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, err)
			return
		}
		// Optionally create a note alongside the attachment
		if noteContent := r.FormValue("content"); noteContent != "" {
			_, _ = s.store.CreateDeviceNote(deviceID, s.ownerID(r), noteContent)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(att)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleDeviceAttachmentByID(w http.ResponseWriter, r *http.Request, deviceID, attID string) {
	ownerID, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	device, err := s.store.GetDevice(deviceID)
	if err != nil {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}
	if device.OwnerID != ownerID {
		s.writeError(w, http.StatusForbidden, errors.New("not authorized"))
		return
	}
	switch r.Method {
	case http.MethodGet:
		att, data, err := s.store.GetDeviceAttachmentData(attID, ownerID)
		if err != nil {
			s.writeError(w, http.StatusNotFound, err)
			return
		}
		contentType := att.MimeType
		disposition := "attachment"
		if safe := inlineSafeMimeType(data); safe != "" {
			contentType = safe
			disposition = "inline"
		} else if contentType != "application/octet-stream" {
			contentType = "application/octet-stream"
		}
		w.Header().Set("Content-Type", contentType)
		if cd := mime.FormatMediaType(disposition, map[string]string{"filename": att.Filename}); cd != "" {
			w.Header().Set("Content-Disposition", cd)
		} else {
			w.Header().Set("Content-Disposition", disposition)
		}
		// Attachments are user-controlled: forbid scripts and subresources so a
		// stored HTML/JS/SVG payload can never execute on the dashboard origin.
		w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
		w.Header().Set("Content-Length", strconv.FormatInt(att.SizeBytes, 10))
		_, _ = w.Write(data)
	case http.MethodPut:
		var req struct {
			Caption string `json:"caption"`
		}
		if !s.decodeBody(w, r, &req) {
			return
		}
		if err := s.store.UpdateDeviceAttachmentCaption(attID, ownerID, req.Caption); err != nil {
			s.writeError(w, http.StatusNotFound, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case http.MethodDelete:
		if err := s.store.DeleteDeviceAttachment(attID, ownerID); err != nil {
			s.writeError(w, http.StatusNotFound, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// ──────────────────────────────────────────────────────────────────────────────
// Notification API
// ──────────────────────────────────────────────────────────────────────────────

type notificationConfigRequest struct {
	Provider string          `json:"provider"`
	Enabled  bool            `json:"enabled"`
	Events   []string        `json:"events"`
	Config   json.RawMessage `json:"config"`
}

// maskedConfig returns the config with non-public fields replaced by "***".
func maskedConfig(raw json.RawMessage, publicFields []string) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage(`{}`)
	}
	var all map[string]any
	if err := json.Unmarshal(raw, &all); err != nil {
		return json.RawMessage(`{}`)
	}
	public := map[string]bool{}
	for _, f := range publicFields {
		public[f] = true
	}
	for k := range all {
		if !public[k] {
			all[k] = "***"
		}
	}
	out, _ := json.Marshal(all)
	return out
}

// mergeConfigs combines existing stored config with incoming updates. Fields in
// incoming that are masked ("***") are replaced with their stored values.
func mergeConfigs(existing, incoming json.RawMessage) json.RawMessage {
	var stored map[string]any
	if err := json.Unmarshal(existing, &stored); err != nil {
		return incoming
	}
	var incomingMap map[string]any
	if err := json.Unmarshal(incoming, &incomingMap); err != nil {
		return incoming
	}
	for k, v := range incomingMap {
		if s, ok := v.(string); ok && s == "***" {
			if storedVal, exists := stored[k]; exists {
				incomingMap[k] = storedVal
			}
		}
	}
	out, err := json.Marshal(incomingMap)
	if err != nil {
		return incoming
	}
	return out
}

// notificationConfigResponse is the payload returned to the dashboard for
// GET /api/notifications/config. Secrets are masked; configured indicates
// whether a config has been saved (even if masked).
type notificationConfigResponse struct {
	Provider   string          `json:"provider"`
	Enabled    bool            `json:"enabled"`
	Events     []string        `json:"events"`
	Config     json.RawMessage `json:"config"`
	Configured bool            `json:"configured"`
}

func (s *Server) handleNotificationConfig(w http.ResponseWriter, r *http.Request) {
	ownerID := s.ownerID(r)
	if ownerID == "" {
		s.writeError(w, http.StatusUnauthorized, errors.New("authentication required"))
		return
	}

	switch r.Method {
	case http.MethodGet:
		configs, err := s.store.ListNotificationConfigs(ownerID)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, err)
			return
		}
		// Always include web_inbox in the response even if no row exists yet.
		result := make([]notificationConfigResponse, 0, len(configs))
		seen := map[string]bool{}
		for _, cfg := range configs {
			seen[cfg.Provider] = true
			p := notify.Lookup(cfg.Provider)
			publicFields := []string{}
			if p != nil {
				publicFields = p.PublicFields()
			}
			result = append(result, notificationConfigResponse{
				Provider:   cfg.Provider,
				Enabled:    cfg.Enabled,
				Events:     cfg.Events,
				Config:     maskedConfig(cfg.Config, publicFields),
				Configured: true,
			})
		}
		// Ensure web_inbox is always present. A fresh account receives every
		// event; events_set=false tells the dashboard the list is a default, not
		// a deliberate empty selection.
		if !seen["web_inbox"] {
			events := make([]string, 0, len(notify.AllEventTypes))
			for _, e := range notify.AllEventTypes {
				events = append(events, string(e))
			}
			result = append(result, notificationConfigResponse{
				Provider:   "web_inbox",
				Enabled:    true,
				Events:     events,
				Config:     json.RawMessage(`{"sound":"beep","volume":0.5,"events_set":false}`),
				Configured: false,
			})
		}
		// The in-app channel answers with the effective popup list. A row that
		// predates the setting gets the server's default — the events the
		// catalog marks as needing attention — so the dashboard never has to
		// keep a copy of that list of its own.
		for i := range result {
			if result[i].Provider != "web_inbox" {
				continue
			}
			result[i].Config = effectiveInboxConfig(result[i].Config)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)

	case http.MethodPut:
		var req notificationConfigRequest
		if !s.decodeBody(w, r, &req) {
			return
		}
		p := notify.Lookup(req.Provider)
		if p == nil {
			s.writeError(w, http.StatusBadRequest, errors.New("unknown notification provider"))
			return
		}
		events := notify.SanitizeEvents(req.Events)
		if req.Config == nil {
			req.Config = json.RawMessage(`{}`)
		}
		// Merge incoming config with existing stored config so that masked
		// fields (e.g. bot_token) are preserved when the frontend sends "***".
		existing, _ := s.store.GetNotificationConfig(ownerID, req.Provider)
		if existing != nil && len(existing.Config) > 0 {
			req.Config = mergeConfigs(existing.Config, req.Config)
		}
		if err := p.Validate(req.Config); err != nil {
			s.writeError(w, http.StatusBadRequest, err)
			return
		}
		if err := s.store.SaveNotificationConfig(ownerID, req.Provider, req.Enabled, events, req.Config); err != nil {
			s.writeError(w, http.StatusInternalServerError, err)
			return
		}
		s.log.Audit(logging.CatSystem, logging.EventDeviceUpdated,
			"notification config updated",
			map[string]any{"owner_id": ownerID, "provider": req.Provider, "enabled": req.Enabled},
		)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleNotificationProviders(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	providers := notify.Providers()
	type providerInfo struct {
		Name        string `json:"name"`
		Label       string `json:"label"`
		Description string `json:"description"`
	}
	list := make([]providerInfo, len(providers))
	for i, p := range providers {
		list[i] = providerInfo{Name: p.Name(), Label: p.Label(), Description: p.Description()}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(list)
}

// effectiveInboxConfig fills the popup list of the in-app channel when the
// stored row does not have one.
//
// The default is the set of events the server's catalog marks as needing
// attention. Filling it here keeps the decision on the server: the dashboard
// reads the list it is given instead of keeping a second copy that can drift.
func effectiveInboxConfig(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return raw
	}
	if _, ok := doc["popups"]; !ok {
		popups := make([]string, 0, len(notify.DefaultPopupEvents()))
		for _, event := range notify.DefaultPopupEvents() {
			popups = append(popups, string(event))
		}
		doc["popups"] = popups
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return raw
	}
	return out
}

type notificationTestRequest struct {
	Provider string          `json:"provider"`
	Config   json.RawMessage `json:"config"`
}

func (s *Server) handleNotificationTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !s.allowRate(w, r, "notification-test", 10, time.Minute) {
		return
	}
	ownerID := s.ownerID(r)
	if ownerID == "" {
		s.writeError(w, http.StatusUnauthorized, errors.New("authentication required"))
		return
	}
	var req notificationTestRequest
	if !s.decodeBody(w, r, &req) {
		return
	}
	config := req.Config
	if config == nil {
		// Use the saved config for this provider.
		saved, err := s.store.GetNotificationConfig(ownerID, req.Provider)
		if err != nil {
			s.log.Warn(logging.CatSystem, logging.EventNotifyTest,
				"notification test: failed to load saved config",
				map[string]any{"owner_id": ownerID, "provider": req.Provider, "error": err.Error()},
			)
			s.writeError(w, http.StatusInternalServerError, err)
			return
		}
		if saved == nil {
			s.log.Warn(logging.CatSystem, logging.EventNotifyTest,
				"notification test: no config saved for provider",
				map[string]any{"owner_id": ownerID, "provider": req.Provider},
			)
			s.writeError(w, http.StatusBadRequest, errors.New("no configuration saved for this provider"))
			return
		}
		config = saved.Config
		s.log.Info(logging.CatSystem, logging.EventNotifyTest,
			"notification test: loaded saved config",
			map[string]any{"owner_id": ownerID, "provider": req.Provider},
		)
	}
	if err := s.notifier.TestProvider(r.Context(), req.Provider, config); err != nil {
		s.log.Warn(logging.CatSystem, logging.EventNotifyTest,
			"notification test: provider returned error",
			map[string]any{"owner_id": ownerID, "provider": req.Provider, "error": err.Error()},
		)
		s.writeError(w, http.StatusBadRequest, err)
		return
	}
	s.log.Audit(logging.CatSystem, logging.EventNotifyTest,
		"notification test sent successfully",
		map[string]any{"owner_id": ownerID, "provider": req.Provider},
	)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// POST /api/notifications/telegram/detect-chat — auto-detect the user's chat_id
// by calling the Telegram getUpdates API with the provided bot_token.
func (s *Server) handleTelegramDetectChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !s.allowRate(w, r, "telegram-detect", 10, time.Minute) {
		return
	}
	ownerID := s.ownerID(r)
	if ownerID == "" {
		s.writeError(w, http.StatusUnauthorized, errors.New("authentication required"))
		return
	}
	var req struct {
		BotToken string `json:"bot_token"`
	}
	if !s.decodeBody(w, r, &req) {
		return
	}
	if req.BotToken == "" {
		s.writeError(w, http.StatusBadRequest, errors.New("bot_token is required"))
		return
	}
	chatID, err := notify.DetectChatID(r.Context(), s.notifier.HTTPClient(), req.BotToken)
	if err != nil {
		s.log.Warn(logging.CatSystem, logging.EventNotifyTest,
			"telegram detect-chat failed",
			map[string]any{"owner_id": ownerID, "error": err.Error()},
		)
		s.writeError(w, http.StatusBadRequest, err)
		return
	}
	s.log.Audit(logging.CatSystem, logging.EventNotifyTest,
		"telegram detect-chat succeeded",
		map[string]any{"owner_id": ownerID, "chat_id": chatID},
	)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"chat_id": chatID})
}

func (s *Server) handleNotificationInbox(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	ownerID := s.ownerID(r)
	if ownerID == "" {
		s.writeError(w, http.StatusUnauthorized, errors.New("authentication required"))
		return
	}
	var sinceID int64
	if v := r.URL.Query().Get("since"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			sinceID = n
		}
	}
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 100 {
			limit = n
		}
	}
	events, err := s.store.ListNotificationEvents(ownerID, sinceID, limit)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(events)
}

func (s *Server) handleNotificationInboxRead(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	ownerID := s.ownerID(r)
	if ownerID == "" {
		s.writeError(w, http.StatusUnauthorized, errors.New("authentication required"))
		return
	}
	var req struct {
		IDs []int64 `json:"ids"`
		All bool    `json:"all"`
	}
	if !s.decodeBody(w, r, &req) {
		return
	}
	if req.All {
		if err := s.store.MarkAllNotificationEventsRead(ownerID); err != nil {
			s.writeError(w, http.StatusInternalServerError, err)
			return
		}
	} else if err := s.store.MarkNotificationEventsRead(ownerID, req.IDs); err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleNotificationEvents returns the catalog the notification center uses
// for its per-event preferences. The copy lives next to the event type in the
// notify package so a new event cannot ship without it.
func (s *Server) handleNotificationEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if _, ok := s.requireSession(w, r); !ok {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(notify.EventCatalog())
}

func (s *Server) handleNotificationStreamToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	ownerID, ok := s.requireSession(w, r)
	if !ok || s.streamTickets == nil {
		if ok {
			s.writeError(w, http.StatusServiceUnavailable, errors.New("stream tickets unavailable"))
		}
		return
	}
	ticket, err := s.streamTickets.issue(ownerID)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"ticket": ticket})
}

// handleNotificationStream is an SSE endpoint that streams notification events in real-time.
func (s *Server) handleNotificationStream(w http.ResponseWriter, r *http.Request) {

	ownerID := s.ownerID(r)
	ticket := strings.TrimSpace(r.URL.Query().Get("ticket"))
	if ownerID == "" || s.streamTickets == nil || !s.streamTickets.consume(ticket, ownerID) {
		s.writeError(w, http.StatusUnauthorized, errors.New("invalid stream ticket"))
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		s.writeError(w, http.StatusInternalServerError, errors.New("streaming not supported"))
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ch := s.notifier.NotifBroadcaster().Subscribe(ownerID)
	defer s.notifier.NotifBroadcaster().Unsubscribe(ownerID, ch)

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-ch:
			if !ok {
				return
			}
			data, err := json.Marshal(event)
			if err != nil {
				continue
			}
			fmt.Fprintf(w, "data: %s\n\n", data)
			flusher.Flush()
		}
	}
}

// --- Docker Management Handlers ---

func dockerRequestIsReadOnly(reqType string) bool {
	switch reqType {
	case "list", "inspect", "stats", "logs", "image_list", "image_inspect",
		"compose_read", "compose_ps", "compose_logs":
		return true
	default:
		return false
	}
}

// validDockerRequestType is the allowlist the dashboard may ask an agent to
// execute. Keep it in one place so a new action cannot be accepted by the
// handler but rejected by the agent (or the other way around).
func validDockerRequestType(reqType string) bool {
	switch reqType {
	case "list", "inspect", "stats", "logs",
		"image_list", "image_inspect", "image_pull", "image_remove",
		"start", "stop", "restart", "kill", "remove", "pause", "unpause",
		"exec",
		"compose_read", "compose_write", "compose_up", "compose_down", "compose_ps", "compose_logs",
		"prune_system", "prune_image", "prune_container", "prune_network":
		return true
	default:
		return false
	}
}

// enqueueDockerRequest validates ownership, validates the type, enqueues, and returns the ID.
func (s *Server) enqueueDockerRequest(w http.ResponseWriter, r *http.Request, deviceID string, req dockerRequestUI) {
	device, err := s.store.GetDevice(deviceID)
	if err != nil || device.OwnerID != s.ownerID(r) {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}
	if req.Type == "" {
		s.writeError(w, http.StatusBadRequest, errors.New("type is required"))
		return
	}
	if !validDockerRequestType(req.Type) {
		s.writeError(w, http.StatusBadRequest, errors.New("unsupported docker type"))
		return
	}
	if !s.flags.EnableDockerMutations && !dockerRequestIsReadOnly(req.Type) {
		// 403, not 503: writeError masks 5xx bodies, and "internal server error"
		// hides the one fact the user needs — the action was refused on purpose.
		s.writeError(w, http.StatusForbidden, errors.New("docker mutations are disabled on this server"))
		return
	}
	reqID := s.dockerQueue.EnqueueForDevice(deviceID, req.Type, req.Target, req.Payload)
	s.log.Info(logging.CatCommand, logging.EventCommandResult,
		"docker request queued",
		map[string]any{"device_id": deviceID, "type": req.Type, "target": req.Target, "request_id": reqID},
	)
	_ = json.NewEncoder(w).Encode(map[string]string{"id": reqID})
}

// handleDockerSubRequest translates UI sub-path requests (/docker/action, /docker/logs, etc.)
// into the canonical Docker request format and enqueues them.
func (s *Server) handleDockerSubRequest(w http.ResponseWriter, r *http.Request, deviceID, subPath string) {
	var body struct {
		Action      string `json:"action,omitempty"`
		ContainerID string `json:"container_id,omitempty"`
		Command     any    `json:"command,omitempty"`
		Path        string `json:"path,omitempty"`
		Content     string `json:"content,omitempty"`
		Tail        int    `json:"tail,omitempty"`
		Target      string `json:"target,omitempty"`
	}
	if !s.decodeBody(w, r, &body) {
		return
	}

	var req dockerRequestUI
	switch subPath {
	case "action":
		req.Type = body.Action
		req.Target = body.ContainerID
	case "logs":
		req.Type = "logs"
		req.Target = body.ContainerID
		if body.Tail > 0 {
			req.Payload = fmt.Sprintf("%d", body.Tail)
		}
	case "exec":
		req.Type = "exec"
		req.Target = body.ContainerID
		if body.Command != nil {
			data, _ := json.Marshal(body.Command)
			req.Payload = string(data)
		}
	case "compose":
		switch body.Action {
		case "read":
			req.Type = "compose_read"
		case "write":
			req.Type = "compose_write"
			req.Target = body.Path
			req.Payload = body.Content
		case "up":
			req.Type = "compose_up"
			req.Target = body.Path
		case "down":
			req.Type = "compose_down"
			req.Target = body.Path
		case "ps":
			req.Type = "compose_ps"
			req.Target = body.Path
		case "logs":
			req.Type = "compose_logs"
			req.Target = body.Path
		default:
			s.writeError(w, http.StatusBadRequest, errors.New("unsupported compose action"))
			return
		}
	case "prune":
		target := body.Target
		if target == "" {
			target = "system"
		}
		req.Type = "prune_" + target
	default:
		s.writeError(w, http.StatusBadRequest, errors.New("unsupported docker sub-path"))
		return
	}

	s.enqueueDockerRequest(w, r, deviceID, req)
}

// handleDockerList queues a docker_list_containers command and returns the command ID
// so the client can poll for results.
// =============================================================================
// Docker management — request/response + SSE architecture
// =============================================================================

// handleDockerRequest queues a Docker operation requested by the UI.
// Returns the request ID so the UI can poll for the result.
func (s *Server) handleDockerRequest(w http.ResponseWriter, r *http.Request, deviceID string) {
	var req dockerRequestUI
	if !s.decodeBody(w, r, &req) {
		return
	}
	s.enqueueDockerRequest(w, r, deviceID, req)
}

// handleDockerGetResult returns the result of a Docker request.
func (s *Server) handleDockerGetResult(w http.ResponseWriter, r *http.Request, deviceID, requestID string) {
	device, err := s.store.GetDevice(deviceID)
	if err != nil || device.OwnerID != s.ownerID(r) {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}
	result := s.dockerQueue.GetAndConsumeResult(deviceID, requestID)
	if result == nil {
		w.WriteHeader(http.StatusAccepted) // 202 = still pending
		return
	}
	_ = json.NewEncoder(w).Encode(result)
}

// handleDockerState returns the cached Docker state (last sampled container
// list plus the engine info from the latest telemetry).
func (s *Server) handleDockerState(w http.ResponseWriter, r *http.Request, deviceID string) {
	device, err := s.store.GetDevice(deviceID)
	if err != nil || device.OwnerID != s.ownerID(r) {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}
	_ = json.NewEncoder(w).Encode(s.getDockerState(deviceID))
}

// handleDockerStream is an SSE endpoint that streams Docker state updates.
func (s *Server) handleDockerStream(w http.ResponseWriter, r *http.Request, deviceID string) {
	device, err := s.store.GetDevice(deviceID)
	if err != nil || device.OwnerID != s.ownerID(r) {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}
	_ = device

	flusher, ok := w.(http.Flusher)
	if !ok {
		s.writeError(w, http.StatusInternalServerError, errors.New("streaming not supported"))
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ch := s.dockerBroadcaster.Subscribe(deviceID)
	defer s.dockerBroadcaster.Unsubscribe(deviceID, ch)

	// Send current state immediately
	currentState := s.getDockerState(deviceID)
	if data, err := json.Marshal(currentState); err == nil {
		fmt.Fprintf(w, "data: %s\n\n", data)
		flusher.Flush()
	}

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case data, ok := <-ch:
			if !ok {
				return
			}
			fmt.Fprintf(w, "data: %s\n\n", data)
			flusher.Flush()
		}
	}
}

// getDockerState builds a DockerState from the last sampled container list and
// the engine info from the latest telemetry.
func (s *Server) getDockerState(deviceID string) docker.DockerState {
	device, err := s.store.GetDevice(deviceID)
	if err != nil {
		return docker.DockerState{}
	}
	state := docker.DockerState{
		Available:  device.Hardware.DockerAvailable,
		Containers: make([]docker.DockerSummary, 0),
	}
	containers, _ := s.store.GetDockerStateContainers(deviceID)
	for _, c := range containers {
		summary := docker.DockerSummary{
			ID: c.ID, Name: c.Name, Image: c.Image, State: c.State, Status: c.Status,
			CreatedAt: c.CreatedAt,
		}
		for _, p := range c.Ports {
			summary.Ports = append(summary.Ports, docker.PortMapping{
				PrivatePort: p.PrivatePort, PublicPort: p.PublicPort, Type: p.Type, IP: p.IP,
			})
		}
		for _, m := range c.Mounts {
			summary.Mounts = append(summary.Mounts, docker.MountInfo{
				Type: m.Type, Source: m.Source, Destination: m.Destination, RW: m.RW,
			})
		}
		state.Containers = append(state.Containers, summary)
	}
	if device.Hardware.DockerInfo != nil {
		state.Info = &docker.DockerInfoData{
			Version: device.Hardware.DockerInfo.Version, Total: device.Hardware.DockerInfo.Total,
			Running: device.Hardware.DockerInfo.Running, Stopped: device.Hardware.DockerInfo.Stopped,
			Paused: device.Hardware.DockerInfo.Paused, Images: device.Hardware.DockerInfo.Images,
			Driver: device.Hardware.DockerInfo.Driver, NCPU: device.Hardware.DockerInfo.NCPU,
		}
	}
	return state
}

// handleDockerPending returns all pending Docker requests for a device (agent-facing).
func (s *Server) handleDockerPending(w http.ResponseWriter, r *http.Request, deviceID string) {
	if !s.validDeviceToken(r, deviceID) {
		s.writeError(w, http.StatusUnauthorized, errors.New("invalid device token"))
		return
	}
	requests := s.dockerQueue.DequeueAll(deviceID)
	if requests == nil {
		requests = make([]*docker.Request, 0)
	}
	_ = json.NewEncoder(w).Encode(requests)
}

// dockerListResultContainer is the Engine shape a `list` command returns. The
// agent sends `names` (with a leading slash) and never the cached `name`, so it
// is converted before it can replace the stored snapshot.
type dockerListResultContainer struct {
	ID        string              `json:"id"`
	Names     []string            `json:"names,omitempty"`
	Name      string              `json:"name,omitempty"`
	Image     string              `json:"image"`
	State     string              `json:"state"`
	Status    string              `json:"status,omitempty"`
	CreatedAt int64               `json:"created_at,omitempty"`
	Ports     []store.DockerPort  `json:"ports,omitempty"`
	Mounts    []store.DockerMount `json:"mounts,omitempty"`
}

// parseDockerListResult decodes a completed list command into the shape the
// docker_state_json column stores. An unreadable body is an error: an empty
// device and a broken reply look identical if this returns an empty slice.
func parseDockerListResult(message string) ([]store.DockerContainer, error) {
	var raw []dockerListResultContainer
	if err := json.Unmarshal([]byte(message), &raw); err != nil {
		return nil, fmt.Errorf("decode container list: %w", err)
	}
	containers := make([]store.DockerContainer, 0, len(raw))
	for _, c := range raw {
		if c.ID == "" {
			continue
		}
		name := c.Name
		if name == "" && len(c.Names) > 0 {
			name = c.Names[0]
		}
		containers = append(containers, store.DockerContainer{
			ID:        c.ID,
			Name:      strings.TrimPrefix(name, "/"),
			Image:     c.Image,
			State:     c.State,
			Status:    c.Status,
			CreatedAt: c.CreatedAt,
			Ports:     c.Ports,
			Mounts:    c.Mounts,
		})
	}
	return containers, nil
}

// handleDockerPostResult stores a Docker result from the agent and broadcasts to SSE subscribers.
func (s *Server) handleDockerPostResult(w http.ResponseWriter, r *http.Request, deviceID string) {
	if !s.validDeviceToken(r, deviceID) {
		s.writeError(w, http.StatusUnauthorized, errors.New("invalid device token"))
		return
	}
	var req dockerAgentResult
	if !s.decodeBody(w, r, &req) {
		return
	}
	if req.Status != "completed" && req.Status != "failed" {
		s.writeError(w, http.StatusBadRequest, errors.New("invalid docker result status"))
		return
	}
	if len(req.Message) > 64<<10 {
		s.writeError(w, http.StatusRequestEntityTooLarge, errors.New("docker result is too large"))
		return
	}
	// A completed list is a fresh sample of the truth, and the cache is only
	// sampled by the agent once a minute. Persisting it here means the screen
	// that asked for a refresh, the next screen that opens, and every SSE
	// subscriber all see the same list instead of falling back to the stale
	// sample. Other commands change state too, but their effect is only known
	// after a follow-up list, so they must not touch this column.
	if req.Status == "completed" && s.dockerQueue.RequestType(req.RequestID) == "list" {
		if containers, perr := parseDockerListResult(req.Message); perr != nil {
			s.log.Warn(logging.CatCommand, logging.EventCommandResult, "docker list result not cached",
				map[string]any{"device_id": deviceID, "request_id": req.RequestID, "error": perr.Error()})
		} else if derr := s.store.UpdateDockerState(deviceID, containers); derr != nil {
			s.log.Warn(logging.CatCommand, logging.EventCommandResult, "docker list cache update failed",
				map[string]any{"device_id": deviceID, "request_id": req.RequestID, "error": derr.Error()})
		}
	}
	s.dockerQueue.StoreResult(&docker.Response{
		DeviceID:  deviceID,
		RequestID: req.RequestID,
		Status:    req.Status,
		Message:   req.Message,
	})
	// Broadcast updated Docker state to SSE subscribers
	state := s.getDockerState(deviceID)
	s.dockerBroadcaster.Broadcast(deviceID, state)
	w.WriteHeader(http.StatusNoContent)
}

// handleSecurityAudit queues a Lynis audit command for a device.
func (s *Server) handleSecurityAudit(w http.ResponseWriter, r *http.Request, deviceID string) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	device, err := s.store.GetDevice(deviceID)
	if err != nil || device.OwnerID != s.ownerID(r) {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}
	// Check for existing pending lynis_audit command
	pending, err := s.store.GetPendingCommands(deviceID)
	if err == nil {
		for _, cmd := range pending {
			if cmd.Type == "lynis_audit" {
				s.writeError(w, http.StatusConflict, errors.New("audit already in progress"))
				return
			}
		}
	}
	command, err := s.store.QueueCommand(deviceID, "lynis_audit", "", "", "", "")
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.log.Info(logging.CatDevice, logging.EventCmdCreated,
		"lynis audit queued",
		map[string]any{"device_id": deviceID, "command_id": command.ID},
	)
	_ = json.NewEncoder(w).Encode(command)
}

// handleSecurityAudits lists audit history for a device.
func (s *Server) handleSecurityAudits(w http.ResponseWriter, r *http.Request, deviceID string) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	device, err := s.store.GetDevice(deviceID)
	if err != nil || device.OwnerID != s.ownerID(r) {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}
	limit := 20
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 && v <= 100 {
			limit = v
		}
	}
	audits, err := s.store.GetSecurityAudits(deviceID, limit)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	if audits == nil {
		audits = []store.SecurityAudit{}
	}
	_ = json.NewEncoder(w).Encode(audits)
}

// handleSecurityAuditDetail returns a single audit with full report.
func (s *Server) handleSecurityAuditDetail(w http.ResponseWriter, r *http.Request, deviceID, auditID string) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	device, err := s.store.GetDevice(deviceID)
	if err != nil || device.OwnerID != s.ownerID(r) {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}
	audit, err := s.store.GetSecurityAudit(auditID)
	if err != nil {
		s.writeError(w, http.StatusNotFound, errors.New("audit not found"))
		return
	}
	if audit.DeviceID != deviceID {
		s.writeError(w, http.StatusNotFound, errors.New("audit not found for this device"))
		return
	}
	_ = json.NewEncoder(w).Encode(audit)
}

// handleSecurityAuditDelete removes an audit record.
func (s *Server) handleSecurityAuditDelete(w http.ResponseWriter, r *http.Request, deviceID, auditID string) {
	if r.Method != http.MethodDelete {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	device, err := s.store.GetDevice(deviceID)
	if err != nil || device.OwnerID != s.ownerID(r) {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}
	if err := s.store.DeleteSecurityAudit(auditID, device.OwnerID); err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleProcesses serves the latest process table for a device.
func (s *Server) handleProcesses(w http.ResponseWriter, r *http.Request, deviceID string) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	owner := s.ownerID(r)
	if owner == "" {
		s.writeError(w, http.StatusUnauthorized, errors.New("authentication required"))
		return
	}
	device, deviceErr := s.store.GetDevice(deviceID)
	if deviceErr != nil || device.OwnerID != owner {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}
	state, err := s.store.GetProcessState(deviceID)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	if state.Processes == nil {
		state.Processes = []store.ProcessRow{}
	}
	resp := map[string]any{
		"processes":       state.Processes,
		"stats":           state.Stats,
		"collected_at":    state.CollectedAt,
		"io_available":    state.IOAvailable,
		"signals_enabled": s.flags.EnableRemoteMutations,
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// handleProcessesHistory serves process history.
func (s *Server) handleProcessesHistory(w http.ResponseWriter, r *http.Request, deviceID string) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	owner := s.ownerID(r)
	if owner == "" {
		s.writeError(w, http.StatusUnauthorized, errors.New("authentication required"))
		return
	}
	device, deviceErr := s.store.GetDevice(deviceID)
	if deviceErr != nil || device.OwnerID != owner {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}
	rangeParam := r.URL.Query().Get("range")
	var from time.Time
	now := time.Now().UTC()
	switch rangeParam {
	case "1h":
		from = now.Add(-time.Hour)
	case "24h":
		from = now.Add(-24 * time.Hour)
	case "7d":
		from = now.Add(-7 * 24 * time.Hour)
	default:
		s.writeError(w, http.StatusBadRequest, errors.New("invalid range"))
		return
	}
	result, err := s.store.GetProcessHistory(deviceID, from)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

// handleProcessMutation handles signal/nice/ionice requests.
func (s *Server) handleProcessMutation(w http.ResponseWriter, r *http.Request, deviceID string, pid int, kind string) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	owner := s.ownerID(r)
	if owner == "" {
		s.writeError(w, http.StatusUnauthorized, errors.New("authentication required"))
		return
	}
	if !s.flags.EnableRemoteMutations {
		s.writeError(w, http.StatusServiceUnavailable, errors.New("remote mutations are disabled"))
		return
	}
	device, deviceErr := s.store.GetDevice(deviceID)
	if deviceErr != nil || device.OwnerID != owner {
		s.writeError(w, http.StatusNotFound, errors.New("device not found"))
		return
	}

	rejected := true
	defer func() {
		if rejected && s.log != nil {
			s.log.Warn(logging.CatDevice, logging.EventCmdRejected, "process command rejected",
				map[string]any{"device_id": deviceID, "pid": pid, "process_kind": kind})
		}
	}()

	// strict decode
	body, bodyErr := io.ReadAll(r.Body)
	if bodyErr != nil {
		s.writeError(w, http.StatusBadRequest, bodyErr)
		return
	}
	if len(body) > 4096 {
		s.writeError(w, http.StatusBadRequest, errors.New("payload too large"))
		return
	}

	cmdType := ""
	var payloadMap map[string]any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()

	switch kind {
	case "signal":
		cmdType = "process_signal"
		var req struct {
			Signal        string `json:"signal"`
			StartTimeUnix int64  `json:"start_time_unix"`
		}
		if err := decoder.Decode(&req); err != nil {
			s.writeError(w, http.StatusBadRequest, err)
			return
		}
		var extra any
		if err := decoder.Decode(&extra); err != io.EOF {
			s.writeError(w, http.StatusBadRequest, errors.New("request body must contain one JSON value"))
			return
		}
		switch req.Signal {
		case "TERM", "KILL", "STOP", "CONT":
		default:
			s.writeError(w, http.StatusBadRequest, errors.New("signal not allowed"))
			return
		}
		// pid bounds
		if pid < 2 || pid > 4194304 || pid == 1 {
			s.writeError(w, http.StatusBadRequest, errors.New("pid out of range"))
			return
		}
		// snapshot membership + start time
		state, err := s.store.GetProcessState(deviceID)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, err)
			return
		}
		var found *store.ProcessRow
		for i := range state.Processes {
			if state.Processes[i].PID == pid {
				found = &state.Processes[i]
				break
			}
		}
		if found == nil {
			s.writeError(w, http.StatusNotFound, errors.New("process not found"))
			return
		}
		if req.StartTimeUnix != 0 && req.StartTimeUnix != found.StartTimeUnix {
			s.writeError(w, http.StatusConflict, errors.New("stale process snapshot"))
			return
		}
		payloadMap = map[string]any{
			"pid":             pid,
			"signal":          req.Signal,
			"start_time_unix": found.StartTimeUnix,
		}
	case "nice":
		cmdType = "process_renice"
		var req struct {
			Nice          int   `json:"nice"`
			StartTimeUnix int64 `json:"start_time_unix"`
		}
		if err := decoder.Decode(&req); err != nil {
			s.writeError(w, http.StatusBadRequest, err)
			return
		}
		var extra any
		if err := decoder.Decode(&extra); err != io.EOF {
			s.writeError(w, http.StatusBadRequest, errors.New("request body must contain one JSON value"))
			return
		}
		if req.Nice < -20 || req.Nice > 19 {
			s.writeError(w, http.StatusBadRequest, errors.New("nice out of range"))
			return
		}
		if pid < 2 || pid > 4194304 || pid == 1 {
			s.writeError(w, http.StatusBadRequest, errors.New("pid out of range"))
			return
		}
		state, err := s.store.GetProcessState(deviceID)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, err)
			return
		}
		var found *store.ProcessRow
		for i := range state.Processes {
			if state.Processes[i].PID == pid {
				found = &state.Processes[i]
				break
			}
		}
		if found == nil {
			s.writeError(w, http.StatusNotFound, errors.New("process not found"))
			return
		}
		if req.StartTimeUnix != 0 && req.StartTimeUnix != found.StartTimeUnix {
			s.writeError(w, http.StatusConflict, errors.New("stale process snapshot"))
			return
		}
		payloadMap = map[string]any{
			"pid":             pid,
			"nice":            req.Nice,
			"start_time_unix": found.StartTimeUnix,
		}
	case "ionice":
		cmdType = "process_ionice"
		var req struct {
			Class         int   `json:"class"`
			Level         int   `json:"level"`
			StartTimeUnix int64 `json:"start_time_unix"`
		}
		if err := decoder.Decode(&req); err != nil {
			s.writeError(w, http.StatusBadRequest, err)
			return
		}
		var extra any
		if err := decoder.Decode(&extra); err != io.EOF {
			s.writeError(w, http.StatusBadRequest, errors.New("request body must contain one JSON value"))
			return
		}
		if req.Class < 1 || req.Class > 3 {
			s.writeError(w, http.StatusBadRequest, errors.New("ionice class out of range"))
			return
		}
		if req.Level < 0 || req.Level > 7 {
			s.writeError(w, http.StatusBadRequest, errors.New("ionice level out of range"))
			return
		}
		if pid < 2 || pid > 4194304 || pid == 1 {
			s.writeError(w, http.StatusBadRequest, errors.New("pid out of range"))
			return
		}
		state, err := s.store.GetProcessState(deviceID)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, err)
			return
		}
		var found *store.ProcessRow
		for i := range state.Processes {
			if state.Processes[i].PID == pid {
				found = &state.Processes[i]
				break
			}
		}
		if found == nil {
			s.writeError(w, http.StatusNotFound, errors.New("process not found"))
			return
		}
		if req.StartTimeUnix != 0 && req.StartTimeUnix != found.StartTimeUnix {
			s.writeError(w, http.StatusConflict, errors.New("stale process snapshot"))
			return
		}
		payloadMap = map[string]any{
			"pid":             pid,
			"class":           req.Class,
			"level":           req.Level,
			"start_time_unix": found.StartTimeUnix,
		}
	default:
		s.writeError(w, http.StatusBadRequest, errors.New("unsupported"))
		return
	}

	payloadBytes, err := json.Marshal(payloadMap)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err)
		return
	}
	payload := string(payloadBytes)

	command, err := s.store.QueueProcessCommand(deviceID, cmdType, payload)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, err)
		return
	}
	rejected = false

	// audit
	s.log.Info(logging.CatDevice, logging.EventCmdCreated,
		"process command queued",
		map[string]any{"device_id": deviceID, "command_id": command.ID, "pid": pid, "process_kind": kind},
	)

	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(command)
}

// audit denied attempts? The test checks EventCmdRejected or EventCmdCreated with metadata.
// handleProcessMutation validates before queue, so denied attempts never reach here.
// But test sends bad signal and expects audit entry. Need audit on rejection too.
