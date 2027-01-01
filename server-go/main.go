// SideChat server, ported from server.ts (Bun + Hono). Behaviour, routes,
// JSON, headers, cookies, log lines and env vars match the TypeScript server;
// the two can take turns on one database. Run it from the repo root, like
// `bun server.ts`: package.json, version.txt, install/ and static/ are read
// relative to the working directory.
package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	// The alpine runtime image has no /usr/share/zoneinfo, so /tz failed for
	// every name (2026-12-30); this embeds the zone database (~450 KB).
	_ "time/tzdata"
)

// MCP_SCHEMA_REV bumps whenever the MCP tool surface changes in a way that
// requires clients to re-handshake (tool added/removed/renamed, arg schema
// changed). Monotonic integer. Separate from the server version because the
// REST surface can evolve without touching MCP.
const MCP_SCHEMA_REV = 3

// MCP_EXPECTED_CLIENT_BUILD_SHA is the release tag of mcp/src/server.ts this
// server release pairs with. When a client's CLIENT_BUILD_SHA diverges, the
// version probe logs a drift warning. Bump at release time in lockstep with
// the client's CLIENT_BUILD_SHA (test/mcp-version.sh checks the pair).
const MCP_EXPECTED_CLIENT_BUILD_SHA = "4.5.0"

// --- Config from env ---

type config struct {
	DBPath, FilesDir, InstallDir             string
	Port, HTTPRedirectPort                   int
	AdminUser, AdminPasswordHash             string
	SessionTTLHours, MCPSessionTTLHours      int
	MCPSessionMaxHours, AdminSessionTTLHours int
	NonceTTLSeconds                          int
	CanonicalHost, MetricsToken, PublicURL   string
	SSHPort                                  int
	SSHPublicPort                            int    // the port people connect to (e.g. 22 when Tailscale maps it); shown on /keys
	ShutdownNoticeSeconds                    int    // on SIGTERM: post a notice in general, keep serving this long, then exit (0 = exit at once)
	SSHProxyProtocol                         bool   // a proxy in front (tailscale serve --proxy-protocol=2) sends each client's real address
	Role, BackendURL, InternalToken          string // 5.0.0 split: SIDECHAT_ROLE all|backend|frontend (role.go)
}

var cfg config

// envStr is `Bun.env.X ?? def`: def only when X is unset, not when empty.
func envStr(k, def string) string {
	if v, ok := os.LookupEnv(k); ok {
		return v
	}
	return def
}

// envInt is `parseInt(Bun.env.X ?? def, 10)`: leading digits count, so "12h"
// is 12. A value with no number at all is NaN in TypeScript, which breaks
// every expiry computed from it; here it falls back to def.
func envInt(k string, def int) int {
	v := strings.TrimSpace(envStr(k, ""))
	end := 0
	for end < len(v) && (v[end] >= '0' && v[end] <= '9' || end == 0 && (v[end] == '-' || v[end] == '+')) {
		end++
	}
	if n, err := strconv.Atoi(v[:end]); err == nil {
		return n
	}
	return def
}

func loadConfig() {
	cfg = config{
		DBPath:                envStr("DB_PATH", "/var/sidechat/sidechat.db"),
		FilesDir:              envStr("FILES_DIR", "/var/sidechat/files"),
		InstallDir:            envStr("INSTALL_DIR", appDir+"/install"),
		Port:                  envInt("PORT", 3000),
		HTTPRedirectPort:      envInt("HTTP_REDIRECT_PORT", 80),
		AdminUser:             envStr("ADMIN_USER", "admin"),
		AdminPasswordHash:     envStr("ADMIN_PASSWORD_HASH", ""),
		SessionTTLHours:       envInt("SESSION_TTL_HOURS", 24),
		MCPSessionTTLHours:    envInt("MCP_SESSION_TTL_HOURS", 720),
		MCPSessionMaxHours:    envInt("MCP_SESSION_MAX_HOURS", 4320),
		NonceTTLSeconds:       envInt("NONCE_TTL_SECONDS", 60),
		AdminSessionTTLHours:  envInt("ADMIN_SESSION_TTL_HOURS", 8),
		CanonicalHost:         envStr("CANONICAL_HOST", ""),
		MetricsToken:          envStr("METRICS_TOKEN", ""),
		PublicURL:             strings.TrimSpace(envStr("PUBLIC_URL", "")),
		SSHPort:               envInt("SSH_PORT", 2222),
		SSHPublicPort:         envInt("SSH_PUBLIC_PORT", envInt("SSH_PORT", 2222)),
		SSHProxyProtocol:      envStr("SSH_PROXY_PROTOCOL", "") == "1",
		ShutdownNoticeSeconds: envInt("SHUTDOWN_NOTICE_SECONDS", 10),
		Role:                  envStr("SIDECHAT_ROLE", roleAll),
		BackendURL:            envStr("SIDECHAT_BACKEND_URL", ""),
		InternalToken:         envStr("SIDECHAT_INTERNAL_TOKEN", ""),
	}
}

// appDir stands in for import.meta.dir: the working directory at startup.
var appDir = "."

// --- Build version ---
// serverVersion = semver from package.json, shown in the admin UI.
// serverSHA = git short SHA stamped into version.txt by the Docker build.
var serverVersion, serverSHA = "0.0.0", "unknown"

func loadVersion() {
	if b, err := os.ReadFile(appDir + "/package.json"); err == nil {
		var pkg struct {
			Version string `json:"version"`
		}
		if json.Unmarshal(b, &pkg) == nil && pkg.Version != "" {
			serverVersion = strings.TrimSpace(pkg.Version)
		}
	}
	if b, err := os.ReadFile(appDir + "/version.txt"); err == nil {
		if s := strings.TrimSpace(string(b)); s != "" {
			serverSHA = s
		}
	}
}

var startTime = time.Now()

// --- Prometheus counters (served by /metrics) ---
var (
	webhookDeliveriesTotal       atomic.Int64
	webhookDeliveriesFailedTotal atomic.Int64
	authAttemptsTotal            atomic.Int64
	authAttemptsFailedTotal      atomic.Int64
	messagesPostedTotal          atomic.Int64
	fileUploadsTotal             atomic.Int64
)

// --- Cleanup loop (every 5 minutes) ---

const orphanFileTTL = 24 * time.Hour

func runCleanup() {
	defer func() {
		if err := recover(); err != nil {
			logError("cleanup failed:", err)
		}
	}()
	now := nowISO()
	mustExec("DELETE FROM nonces WHERE expires_at < ? OR used = 1", now)
	mustExec("DELETE FROM sessions WHERE expires_at < ?", now)
	mustExec("DELETE FROM admin_sessions WHERE expires_at < ?", now)
	mustExec("DELETE FROM observer_sessions WHERE expires_at IS NOT NULL AND expires_at < ?", now)

	// Orphaned files: uploaded but never attached to a message.
	cutoff := isoTime(time.Now().Add(-orphanFileTTL))
	orphans := mustRows("SELECT id, stored_name FROM files WHERE message_id IS NULL AND uploaded_at < ?", cutoff)
	for _, o := range orphans {
		os.Remove(cfg.FilesDir + "/" + o.Str("stored_name"))
		mustExec("DELETE FROM files WHERE id = ?", o.Get("id"))
	}
	if len(orphans) > 0 {
		fmt.Printf("Cleaned up %d orphaned file(s)\n", len(orphans))
	}
}

func every(d time.Duration, fn func()) {
	go func() {
		for range time.Tick(d) {
			fn()
		}
	}()
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "hash-password" {
		hashPasswordCmd(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "gen-key" {
		genKeyCmd()
		return
	}
	if wd, err := os.Getwd(); err == nil {
		appDir = wd
	}
	loadConfig()
	if err := checkRole(); err != nil {
		fatal(err)
	}
	if cfg.Role == roleFrontend {
		runFrontend()
		return
	}

	if err := openDB(cfg.DBPath); err != nil {
		fatal(err)
	}
	if err := initSchema(); err != nil {
		fatal(err)
	}
	if err := loadDataKey(); err != nil {
		fatal(err)
	}
	if err := prepareDataEncryption(); err != nil {
		fatal(err)
	}
	loadVersion()
	os.MkdirAll(cfg.FilesDir, 0o755)
	runCleanup()
	every(5*time.Minute, runCleanup)
	if err := bootstrapAdmin(); err != nil {
		fatal(err)
	}
	every(5*time.Minute, sweepAuthRateLimit)
	initMessageCounter()

	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", cfg.Port))
	if err != nil {
		fatal(err)
	}

	// HTTP redirect server: everything to the canonical HTTPS URL.
	if cfg.CanonicalHost != "" {
		go func() {
			err := http.ListenAndServe(fmt.Sprintf(":%d", cfg.HTTPRedirectPort), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				target := "https://" + cfg.CanonicalHost + r.URL.EscapedPath()
				if r.URL.RawQuery != "" {
					target += "?" + r.URL.RawQuery
				}
				redirect(w, target, 301)
			}))
			logError("HTTP redirect server:", err)
		}()
		fmt.Printf("HTTP redirect on :%d → https://%s\n", cfg.HTTPRedirectPort, cfg.CanonicalHost)
	}

	fmt.Printf("SideChat v2 running\n  Local:   http://localhost:%d\n  DB:      %s\n  Admin:   %s\n",
		cfg.Port, cfg.DBPath, cfg.AdminUser)
	if cfg.MetricsToken == "" {
		logError("  WARN: /metrics is public — set METRICS_TOKEN to gate it behind a bearer token")
	}
	go auditWriter()
	stopSSH := func() {}
	if cfg.Role == roleBackend {
		loadHostFP() // the frontend serves SSH; /keys still shows its host key
		fmt.Println("  Role:    backend (SSH is served by the frontend)")
	} else {
		stopSSH = startSSH()
	}

	// SIGTERM/SIGINT: post a notice in general and keep serving for
	// ShutdownNoticeSeconds so everyone sees it, then tell SSH sessions and
	// exit 0. A second signal skips the wait.
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sig
		if n := cfg.ShutdownNoticeSeconds; n > 0 {
			postSystemNotice(fmt.Sprintf("System going down for restart in %d seconds.", n))
			select {
			case <-sig:
			case <-time.After(time.Duration(n) * time.Second):
			}
		}
		stopSSH()
		os.Exit(0)
	}()

	// No WriteTimeout or IdleTimeout: SSE streams stay open (Bun idleTimeout: 0).
	srv := &http.Server{Handler: newHandler(), ReadHeaderTimeout: 30 * time.Second}
	fatal(srv.Serve(ln))
}

func fatal(err error) {
	logError(err)
	os.Exit(1)
}
