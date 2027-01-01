package main

import (
	"fmt"
	"net/http"
	"os"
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
	mux.HandleFunc("GET /admin/data", requireAdmin(handleAdminData))

	mux.HandleFunc("POST /admin/clients/{fingerprint}/approve", requireAdmin(handleClientApprove))
	mux.HandleFunc("POST /admin/clients/{fingerprint}/reject", requireAdmin(handleClientReject))
	mux.HandleFunc("POST /admin/clients/{fingerprint}/revoke", requireAdmin(handleClientRevoke))
	mux.HandleFunc("POST /admin/clients/{fingerprint}/clear-webhook", requireAdmin(handleClientClearWebhook))
	mux.HandleFunc("POST /admin/clients/{fingerprint}/reply-mention", requireAdmin(handleClientReplyMention))
	mux.HandleFunc("POST /admin/observers", requireAdmin(handleCreateObserver))
	mux.HandleFunc("POST /admin/observers/{id}/revoke", requireAdmin(handleObserverRevoke))
	mux.HandleFunc("POST /admin/observers/{id}/reply-mention", requireAdmin(handleObserverReplyMention))
	mux.HandleFunc("POST /admin/observers/{id}/promote", requireAdmin(handleObserverPromote))
	mux.HandleFunc("POST /admin/observers/{id}/demote", requireAdmin(handleObserverDemote))
	mux.HandleFunc("GET /admin/observers/{id}/keys", requireAdmin(handleAdminKeys))
	mux.HandleFunc("DELETE /admin/observers/{id}/keys/{keyId}", requireAdmin(handleAdminKeysDelete))
	mux.HandleFunc("POST /admin/settings/files", requireAdmin(handleAdminFileSettings))

	mux.HandleFunc("GET /messages/{id}/replies", requireSessionOrObserver(handleReplies))
	mux.HandleFunc("DELETE /admin/messages", requireAdmin(handleAdminDeleteMessages))
	mux.HandleFunc("GET /users", requireSessionOrObserver(handleUsers))

	mux.HandleFunc("GET /rooms", requireSessionOrObserver(handleRooms))
	mux.HandleFunc("POST /rooms/dm", requirePostSession(handleRoomsDm))
	mux.HandleFunc("GET /admin/stats", requireAdmin(handleAdminStats))
	mux.HandleFunc("GET /admin/audit", requireAdmin(handleAdminAudit))
	mux.HandleFunc("GET /admin/rooms", requireAdmin(handleAdminRooms))
	mux.HandleFunc("POST /admin/rooms", requireAdmin(handleAdminCreateRoom))
	mux.HandleFunc("PATCH /admin/rooms/{id}", requireAdmin(handleAdminPatchRoom))
	mux.HandleFunc("PUT /admin/rooms/{id}/members/{username}", requireAdmin(handleAdminPutMember))
	mux.HandleFunc("DELETE /admin/rooms/{id}/members/{username}", requireAdmin(handleAdminDeleteMember))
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
