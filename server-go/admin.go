package main

import (
	"net/http"
	"regexp"
)

// --- Admin API: bot lifecycle and creating Users ---
// Only what the test harness needs to enroll bots and users; the rest of the
// admin API (data, revoke/promote/demote, settings, rooms) is still to port.

func adminSid(r *http.Request) any { return adminSessionIdShort(st(r).adminSessionToken) }

// POST /admin/clients/{fingerprint}/approve. None of the lifecycle calls
// check that the fingerprint exists: unknown ones still answer 200.
func handleClientApprove(w http.ResponseWriter, r *http.Request) {
	fp := r.PathValue("fingerprint")
	row := mustRow("SELECT name FROM clients WHERE fingerprint = ?", fp)
	mustExec("UPDATE clients SET status = 'active', approved_at = ? WHERE fingerprint = ? AND status = 'pending'", nowISO(), fp)
	var name any = undefined
	if row != nil {
		name = row.Get("name")
		if truthy(name) {
			joinGeneral(row.Str("name"), st(r).adminUsername)
		}
	}
	logEvent("client.approved", "fingerprint", fp, "username", name, "admin_session_id", adminSid(r))
	writeJSON(w, 200, obj("status", "approved"))
}

// POST /admin/clients/{fingerprint}/reject — deletes a pending bot.
func handleClientReject(w http.ResponseWriter, r *http.Request) {
	fp := r.PathValue("fingerprint")
	mustExec("DELETE FROM clients WHERE fingerprint = ? AND status = 'pending'", fp)
	logEvent("client.rejected", "fingerprint", fp, "admin_session_id", adminSid(r))
	writeJSON(w, 200, obj("status", "rejected"))
}

// POST /admin/clients/{fingerprint}/revoke — permanent; its tokens go too.
func handleClientRevoke(w http.ResponseWriter, r *http.Request) {
	fp := r.PathValue("fingerprint")
	row := mustRow("SELECT name FROM clients WHERE fingerprint = ?", fp)
	mustExec("UPDATE clients SET status = 'revoked' WHERE fingerprint = ?", fp)
	mustExec("DELETE FROM sessions WHERE fingerprint = ?", fp)
	logEvent("client.revoked", "fingerprint", fp, "username", row.Get("name"), "admin_session_id", adminSid(r))
	writeJSON(w, 200, obj("status", "revoked"))
}

// POST /admin/clients/{fingerprint}/clear-webhook
func handleClientClearWebhook(w http.ResponseWriter, r *http.Request) {
	fp := r.PathValue("fingerprint")
	mustExec("UPDATE clients SET webhook_url = NULL, webhook_secret = NULL WHERE fingerprint = ?", fp)
	logEvent("webhook.cleared", "fingerprint", fp, "admin_session_id", adminSid(r))
	writeJSON(w, 200, obj("status", "webhook_cleared"))
}

// POST /admin/clients/{fingerprint}/reply-mention — toggle whether a reply
// to this bot's message implicitly @-mentions it.
func handleClientReplyMention(w http.ResponseWriter, r *http.Request) {
	fp := r.PathValue("fingerprint")
	mustExec("UPDATE clients SET auto_mention_replies_to_me = 1 - auto_mention_replies_to_me WHERE fingerprint = ?", fp)
	row := mustRow("SELECT name, auto_mention_replies_to_me AS v FROM clients WHERE fingerprint = ?", fp)
	if row == nil {
		errJSON(w, 404, "Client not found")
		return
	}
	on := row.Int("v") == 1
	logEvent("client.reply_mention", "fingerprint", fp, "username", row.Get("name"), "on", on, "admin_session_id", adminSid(r))
	status := "off"
	if on {
		status = "on"
	}
	writeJSON(w, 200, obj("status", status))
}

var observerNameRe = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// POST /admin/observers — create a User, or reactivate a revoked one with a
// new password. The body is parsed unguarded, so bad JSON is a 500.
func handleCreateObserver(w http.ResponseWriter, r *http.Request) {
	body, err := readJSON(r)
	if err != nil {
		panic(err)
	}
	if body == nil {
		panic("null is not an object (evaluating 'body.username')")
	}
	username, _ := jsGet(body, "username").(string)
	if username == "" || len(username) > 64 || !observerNameRe.MatchString(username) {
		errJSON(w, 400, "Invalid username: must be 1-64 chars, alphanumeric, hyphens, underscores")
		return
	}
	pwArg := jsGet(body, "password")
	if !strictEqual(pwArg, jsGet(body, "confirm_password")) {
		errJSON(w, 400, "Passwords do not match")
		return
	}
	password, isStr := pwArg.(string)
	if !truthy(pwArg) || isStr && jsLength(password) < 8 {
		errJSON(w, 400, "Password must be at least 8 characters")
		return
	}
	if !isStr {
		panic("Bun.password.hash: password must be a string") // a number here throws in Bun too
	}

	existing := mustRow("SELECT id, status FROM observers WHERE username = ?", username)
	if existing != nil && existing.Str("status") == "active" {
		errJSON(w, 409, "Username already exists")
		return
	}
	passwordHash, err := bunPasswordHash(password, 10)
	if err != nil {
		panic(err)
	}
	canPost := int64(1)
	if jsGet(body, "can_post") == false {
		canPost = 0
	}

	s := st(r)
	if existing != nil {
		mustExec("UPDATE observers SET password_hash = ?, can_post = ?, status = 'active', last_seen = NULL, last_ip = NULL WHERE id = ?",
			passwordHash, canPost, existing.Get("id"))
		joinGeneral(username, s.adminUsername)
		logEvent("observer.created", "username", username, "can_post", canPost == 1, "reactivated", true, "admin_session_id", adminSid(r))
		writeJSON(w, 201, obj("id", existing.Get("id"), "username", username, "can_post", canPost == 1))
		return
	}
	_, id := mustExec("INSERT INTO observers (username, password_hash, can_post, created_at) VALUES (?, ?, ?, ?)",
		username, passwordHash, canPost, nowISO())
	joinGeneral(username, s.adminUsername)
	logEvent("observer.created", "username", username, "can_post", canPost == 1, "admin_session_id", adminSid(r))
	writeJSON(w, 201, obj("id", id, "username", username, "can_post", canPost == 1))
}

// jsLength is a JS string's .length (UTF-16 code units).
func jsLength(s string) int {
	n := 0
	for _, c := range s {
		n++
		if c > 0xFFFF {
			n++
		}
	}
	return n
}
