package main

import (
	"crypto/subtle"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"
)

// GET /metrics — Prometheus text format. With METRICS_TOKEN set it needs
// `Authorization: Bearer <token>`; otherwise it's open (startup warns).
func handleMetrics(w http.ResponseWriter, r *http.Request) {
	if cfg.MetricsToken != "" {
		auth, expected := r.Header.Get("Authorization"), "Bearer "+cfg.MetricsToken
		// Constant-time compare so timing can't leak the token.
		if len(auth) != len(expected) || subtle.ConstantTimeCompare([]byte(auth), []byte(expected)) != 1 {
			errJSON(w, 401, "Unauthorized")
			return
		}
	}
	count := func(q string, args ...any) any { return mustRow(q, args...).vals[0] }
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	lines := []string{
		"# HELP sidechat_messages_posted_total Total messages posted",
		"# TYPE sidechat_messages_posted_total counter",
		fmt.Sprintf("sidechat_messages_posted_total %d", messagesPostedTotal.Load()),
		"",
		"# HELP sidechat_messages_total Total messages in SQLite",
		"# TYPE sidechat_messages_total gauge",
		fmt.Sprintf("sidechat_messages_total %v", count("SELECT COUNT(*) as n FROM messages")),
		"",
		"# HELP sidechat_rooms_total Rooms by kind (room or dm), archived included",
		"# TYPE sidechat_rooms_total gauge",
	}
	for _, k := range []string{"room", "dm"} {
		lines = append(lines, fmt.Sprintf(`sidechat_rooms_total{kind="%s"} %v`, k, count("SELECT COUNT(*) AS n FROM rooms WHERE kind = ?", k)))
	}
	lines = append(lines,
		"",
		"# HELP sidechat_sse_clients_active Active SSE connections",
		"# TYPE sidechat_sse_clients_active gauge",
		fmt.Sprintf("sidechat_sse_clients_active %d", sseClientCount()),
		"",
		"# HELP sidechat_bot_channel_connected 1 while an active bot's MCP channel holds its event stream open",
		"# TYPE sidechat_bot_channel_connected gauge",
	)
	labelEsc := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	for _, b := range mustRows("SELECT name FROM clients WHERE status='active' ORDER BY name") {
		on := 0
		if sseConnections(b.Str("name")) > 0 {
			on = 1
		}
		lines = append(lines, fmt.Sprintf(`sidechat_bot_channel_connected{bot="%s"} %d`, labelEsc.Replace(b.Str("name")), on))
	}
	lines = append(lines,
		"",
		"# HELP sidechat_webhook_subscribers_active Active clients with a registered webhook URL",
		"# TYPE sidechat_webhook_subscribers_active gauge",
		fmt.Sprintf("sidechat_webhook_subscribers_active %v", count("SELECT COUNT(*) as n FROM clients WHERE status='active' AND webhook_url IS NOT NULL")),
		"",
		"# HELP sidechat_webhook_deliveries_total Total webhook deliveries",
		"# TYPE sidechat_webhook_deliveries_total counter",
		fmt.Sprintf(`sidechat_webhook_deliveries_total{status="success"} %d`, webhookDeliveriesTotal.Load()),
		fmt.Sprintf(`sidechat_webhook_deliveries_total{status="failed"} %d`, webhookDeliveriesFailedTotal.Load()),
		"",
		"# HELP sidechat_auth_attempts_total Total auth attempts",
		"# TYPE sidechat_auth_attempts_total counter",
		fmt.Sprintf(`sidechat_auth_attempts_total{status="success"} %d`, authAttemptsTotal.Load()),
		fmt.Sprintf(`sidechat_auth_attempts_total{status="failed"} %d`, authAttemptsFailedTotal.Load()),
		"",
		"# HELP sidechat_file_uploads_total Total file uploads",
		"# TYPE sidechat_file_uploads_total counter",
		fmt.Sprintf("sidechat_file_uploads_total %d", fileUploadsTotal.Load()),
		"",
		"# HELP sidechat_file_storage_bytes Current file storage usage",
		"# TYPE sidechat_file_storage_bytes gauge",
		"sidechat_file_storage_bytes "+jsNumString(getTotalFileStorage()),
		"",
		"# HELP process_heap_bytes Process heap size in bytes",
		"# TYPE process_heap_bytes gauge",
		fmt.Sprintf("process_heap_bytes %d", mem.HeapAlloc),
		"",
		"# HELP process_rss_bytes Process RSS in bytes",
		"# TYPE process_rss_bytes gauge",
		fmt.Sprintf("process_rss_bytes %d", rssBytes()),
		"",
		"# HELP process_uptime_seconds Process uptime in seconds",
		"# TYPE process_uptime_seconds gauge",
		"process_uptime_seconds "+jsNumString(time.Since(startTime).Seconds()),
		"",
	)
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	io.WriteString(w, strings.Join(lines, "\n"))
}

// rssBytes is the resident set size from /proc/self/statm (0 elsewhere).
func rssBytes() int64 {
	var size, resident int64
	if b, err := os.ReadFile("/proc/self/statm"); err == nil {
		fmt.Sscan(string(b), &size, &resident)
	}
	return resident * int64(os.Getpagesize())
}
