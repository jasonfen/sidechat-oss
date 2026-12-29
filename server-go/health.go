package main

import (
	"net/http"
	"strings"
	"time"
)

// --- Health ---

// GET /health — JSON for programmatic callers (Accept: application/json),
// otherwise a small self-refreshing page.
func handleHealth(w http.ResponseWriter, r *http.Request) {
	uptime := time.Since(startTime).Seconds()
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		n := mustRow("SELECT COUNT(*) as n FROM messages").Get("n")
		writeJSON(w, 200, obj("status", "ok", "messageCount", n, "uptime", uptime, "sseClients", sseClientCount()))
		return
	}
	writeHTML(w, 200, renderPage(healthTmpl, pageData{Nonce: st(r).cspNonce}))
}
