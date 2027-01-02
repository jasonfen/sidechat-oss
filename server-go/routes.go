package main

import (
	"fmt"
	"net/http"
	"os"
	"sync"
)

// routes registers every route, in server.ts order. Anything not here is
// Hono's plain-text 404 (the "/" catch-all also turns Go's 405 for a known
// path with another method into that 404, as Hono does).
func routes(mux *http.ServeMux) {
	mux.HandleFunc("/", notFound)

	mux.HandleFunc("POST /csp-report", handleCspReport)

	mux.HandleFunc("GET /watch/login", handleWatchLoginPage)
	mux.HandleFunc("POST /watch/login", handleWatchLogin)
	mux.HandleFunc("POST /watch/logout", requireObserver(handleWatchLogout))
	mux.HandleFunc("GET /{$}", requireObserver(handleChatPage))
	mux.HandleFunc("GET /metrics", handleMetrics)

	// SSH keys (4.1.0): a User's own, for the SSH screen.
	mux.HandleFunc("GET /keys", requireObserver(handleKeysPage))
	mux.HandleFunc("GET /keys/data", requireObserver(handleKeysData))
	mux.HandleFunc("DELETE /keys/{id}", requireObserver(handleKeysDelete))

	mux.HandleFunc("GET /version", handleVersion)
	mux.HandleFunc("GET /internal/events", handleInternalEvents) // 5.0.0 split roles (role.go)
	mux.HandleFunc("POST /internal/call", handleInternalCall)
	mux.HandleFunc("POST /internal/upload", handleInternalUpload)
	mux.HandleFunc("GET /install/version", handleInstallVersion)
	mux.HandleFunc("GET /install/mcp-version", handleMcpVersion)
	mux.HandleFunc("GET /health", handleHealth)

	mux.HandleFunc("GET /install/commands/{file}", installFile("/commands", "file", installMdRe))
	mux.HandleFunc("GET /install/agents/{file}", installFile("/agents", "file", installMdRe))
	mux.HandleFunc("GET /install/hooks/{script}", installFile("/hooks", "script", installHookRe))
	mux.HandleFunc("GET /install/claude-md-block", fixedInstallFile("claude-md-block.md"))
	mux.HandleFunc("GET /install/sc-cheatsheet.md", fixedInstallFile("sc-cheatsheet.md"))
	mux.HandleFunc("GET /install/{script}", installFile("", "script", installScriptRe))

	mux.HandleFunc("POST /register", handleRegister)
	mux.HandleFunc("GET /auth/challenge", handleAuthChallenge)
	mux.HandleFunc("POST /auth/token", handleAuthToken)

	mux.HandleFunc("GET /admin/login", handleAdminLoginPage)
	mux.HandleFunc("GET /admin", requireAdmin(handleAdminPage))
	mux.HandleFunc("GET /admin/bot-health", requireObserverAny(handleBotHealth))
	mux.HandleFunc("POST /admin/login", handleAdminLogin)
	mux.HandleFunc("POST /admin/logout", requireAdmin(handleAdminLogout))
	adminRoutes(func(p string, h func(http.ResponseWriter, *http.Request)) { mux.HandleFunc(p, requireAdmin(h)) })

	mux.HandleFunc("GET /messages/{id}/replies", requireSessionOrObserver(handleReplies))
	mux.HandleFunc("GET /users", requireSessionOrObserver(handleUsers))

	mux.HandleFunc("GET /rooms", requireSessionOrObserver(handleRooms))
	mux.HandleFunc("POST /rooms/dm", requirePostSession(handleRoomsDm))
	mux.HandleFunc("POST /admin/superuser", requireAdmin(handleAdminSuperuser))

	mux.HandleFunc("GET /static/{filename}", handleStatic)
	mux.HandleFunc("POST /files/upload", requirePostSession(handleFilesUpload))
	mux.HandleFunc("POST /files/create", requirePostSession(handleFilesCreate))
	mux.HandleFunc("GET /files/storage", requireSessionOrObserver(handleFilesStorage))
	mux.HandleFunc("GET /files/{id}/download", requireSessionOrObserver(handleFilesDownload))

	mux.HandleFunc("POST /message", requirePostSession(handlePostMessage))
	mux.HandleFunc("POST /messages/{id}/read", requirePostSession(handleMarkRead))
	mux.HandleFunc("POST /messages/{id}/engaged", requirePostSession(handleMarkEngaged))
	mux.HandleFunc("POST /messages/{id}/delivered", requirePostSession(handleMarkDelivered))
	mux.HandleFunc("POST /bots/heartbeat", requirePostSession(handleBotHeartbeat))
	mux.HandleFunc("POST /webhook", requirePostSession(handleWebhookSet))
	mux.HandleFunc("GET /webhook", requirePostSession(handleWebhookGet))
	mux.HandleFunc("DELETE /webhook", requirePostSession(handleWebhookDelete))

	mux.HandleFunc("GET /messages", requireSessionOrObserver(handleMessages))
	mux.HandleFunc("GET /messages/all", requireSessionOrObserver(handleMessagesAll))
	mux.HandleFunc("GET /messages/pending-mentions", requireSession(handlePendingMentions))
	mux.HandleFunc("GET /files-list", requireSessionOrObserver(handleFilesList))
	mux.HandleFunc("GET /dates", requireSessionOrObserver(handleDates))
	mux.HandleFunc("GET /events", requireSessionOrObserver(handleEvents))
}

// adminRoutes lists the admin API once: routes() serves it behind
// requireAdmin, and the SSH screen calls the same handlers (adminCall).
func adminRoutes(handle func(string, func(http.ResponseWriter, *http.Request))) {
	handle("GET /admin/data", handleAdminData)

	handle("POST /admin/clients/{fingerprint}/approve", handleClientApprove)
	handle("POST /admin/clients/{fingerprint}/reject", handleClientReject)
	handle("POST /admin/clients/{fingerprint}/revoke", handleClientRevoke)
	handle("POST /admin/clients/{fingerprint}/clear-webhook", handleClientClearWebhook)
	handle("POST /admin/clients/{fingerprint}/reply-mention", handleClientReplyMention)
	handle("POST /admin/observers", handleCreateObserver)
	handle("POST /admin/observers/{id}/revoke", handleObserverRevoke)
	handle("POST /admin/observers/{id}/reply-mention", handleObserverReplyMention)
	handle("POST /admin/observers/{id}/promote", handleObserverPromote)
	handle("POST /admin/observers/{id}/demote", handleObserverDemote)
	handle("GET /admin/observers/{id}/keys", handleAdminKeys)
	handle("DELETE /admin/observers/{id}/keys/{keyId}", handleAdminKeysDelete)
	handle("POST /admin/settings/files", handleAdminFileSettings)
	handle("DELETE /admin/messages", handleAdminDeleteMessages)

	handle("GET /admin/stats", handleAdminStats)
	handle("GET /admin/audit", handleAdminAudit)
	handle("GET /admin/rooms", handleAdminRooms)
	handle("POST /admin/rooms", handleAdminCreateRoom)
	handle("PATCH /admin/rooms/{id}", handleAdminPatchRoom)
	handle("PUT /admin/rooms/{id}/members/{username}", handleAdminPutMember)
	handle("DELETE /admin/rooms/{id}/members/{username}", handleAdminDeleteMember)
}

var adminMux = sync.OnceValue(func() *http.ServeMux {
	m := http.NewServeMux()
	adminRoutes(m.HandleFunc)
	return m
})

// `sidechat hash-password <pw>` prints a bcrypt hash Bun.password.verify
// accepts (for docker-entrypoint.sh's ADMIN_PASSWORD).
func hashPasswordCmd(args []string) {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: sidechat hash-password <password>")
		os.Exit(2)
	}
	h, err := bunPasswordHash(args[0], 10)
	if err != nil {
		fatal(err)
	}
	fmt.Println(h)
}
