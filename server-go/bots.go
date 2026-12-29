package main

import (
	"math"
	"net/http"
	"time"
)

// --- Bot heartbeats (2.6.31) ---

// POST /bots/heartbeat {last_poll_ms, last_inject_ms?, queue_size?,
// plugin_version?} — bots only (MCP tokens too). One row per bot, upserted;
// a missing inject time or version keeps the last one.
func handleBotHeartbeat(w http.ResponseWriter, r *http.Request) {
	s := st(r)
	if s.client == nil {
		errJSON(w, 403, "Bot session required")
		return
	}
	body, err := readJSON(r)
	if err != nil {
		body = map[string]any{}
	}
	if body == nil {
		panic("null is not an object (evaluating 'body.last_poll_ms')")
	}
	lastPoll := jsToNumber(jsGet(body, "last_poll_ms"))
	if !isFinite(lastPoll) || lastPoll <= 0 {
		errJSON(w, 400, "last_poll_ms required (epoch ms)")
		return
	}
	var lastInject any
	if n := jsToNumber(jsGet(body, "last_inject_ms")); isFinite(n) && n > 0 {
		lastInject = sqlArg(n)
	}
	queueSize := any(int64(0))
	if n := jsToNumber(jsGet(body, "queue_size")); isFinite(n) && n >= 0 {
		queueSize = sqlArg(math.Floor(n))
	}
	var pluginVersion any
	if v, ok := jsGet(body, "plugin_version").(string); ok && jsLength(v) < 64 {
		pluginVersion = v
	}
	mustExec(`INSERT INTO bot_heartbeats (username, last_poll_ms, last_inject_ms, queue_size, plugin_version, updated_at)
     VALUES (?, ?, ?, ?, ?, ?)
     ON CONFLICT(username) DO UPDATE SET
       last_poll_ms = excluded.last_poll_ms,
       last_inject_ms = COALESCE(excluded.last_inject_ms, bot_heartbeats.last_inject_ms),
       queue_size = excluded.queue_size,
       plugin_version = COALESCE(excluded.plugin_version, bot_heartbeats.plugin_version),
       updated_at = excluded.updated_at`,
		s.client.Get("name"), sqlArg(lastPoll), lastInject, queueSize, pluginVersion, nowISO())
	if session := s.botSession; session != nil && session.Str("scope") == "mcp" {
		capAt, ok := mcpCapAt(session)
		if !ok {
			panic("RangeError: Invalid Date")
		}
		writeJSON(w, 200, obj("status", "ok", "expires_at", session.Get("expires_at"), "cap_at", isoTime(capAt)))
		return
	}
	writeJSON(w, 200, obj("status", "ok"))
}

var botHealthTmpl = mustPage("bot_health.html")

// GET /admin/bot-health — any signed-in User. Per bot: last poll, last
// inject, queue size, channel and version; the page renders the embedded
// DATA every second.
func handleBotHealth(w http.ResponseWriter, r *http.Request) {
	rows := mustRows(`SELECT c.name AS username,
            c.status AS client_status,
            h.last_poll_ms,
            h.last_inject_ms,
            h.queue_size,
            h.plugin_version,
            h.updated_at,
            c.last_known_version AS client_version
     FROM clients c
     LEFT JOIN bot_heartbeats h ON h.username = c.name
     WHERE c.status = 'active'
     ORDER BY (CASE WHEN h.last_poll_ms IS NULL THEN 0 ELSE h.last_poll_ms END) DESC, c.name ASC`)
	now := time.Now().UnixMilli()
	// A bot's only SSE connection is its MCP channel (2.8.0), so an open
	// stream means pushes reach its session.
	for _, b := range rows {
		b.Set("channel", sseConnections(b.Str("username")) > 0)
	}
	payload := jsonString(obj("now_ms", now, "bots", rows, "client_latest", serverVersion, "mcp_latest", MCP_EXPECTED_CLIENT_BUILD_SHA))
	writeHTML(w, 200, renderPage(botHealthTmpl, struct{ Nonce, Payload string }{st(r).cspNonce, payload}))
}
