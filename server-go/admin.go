package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// --- Admin API: bot lifecycle and Users ---

// adminSid names the admin session in audit lines; SSH calls have no token.
func adminSid(r *http.Request) any {
	s := st(r)
	if s.adminSSH {
		return "ssh:" + s.adminUsername
	}
	return adminSessionIdShort(s.adminSessionToken)
}

// POST /admin/clients/{fingerprint}/approve. None of the lifecycle calls
// check that the fingerprint exists: unknown ones still answer 200.
func handleClientApprove(w http.ResponseWriter, r *http.Request) {
	fp := r.PathValue("fingerprint")
	row := mustRow("SELECT name, status FROM clients WHERE fingerprint = ?", fp)
	if row == nil {
		errJSON(w, 404, "Client not found")
		return
	}
	if row.Str("status") != "pending" {
		errJSON(w, 409, "Client is not pending")
		return
	}
	mustExec("UPDATE clients SET status = 'active', approved_at = ? WHERE fingerprint = ? AND status = 'pending'", nowISO(), fp)
	name := row.Get("name")
	if truthy(name) {
		joinGeneral(row.Str("name"), st(r).adminUsername)
	}
	logEvent("client.approved", "fingerprint", fp, "username", name, "admin_session_id", adminSid(r))
	writeJSON(w, 200, obj("status", "approved"))
}

// POST /admin/clients/{fingerprint}/reject — deletes a pending bot.
func handleClientReject(w http.ResponseWriter, r *http.Request) {
	fp := r.PathValue("fingerprint")
	if n, _ := mustExec("DELETE FROM clients WHERE fingerprint = ? AND status = 'pending'", fp); n == 0 {
		errJSON(w, 404, "No pending client with that fingerprint")
		return
	}
	logEvent("client.rejected", "fingerprint", fp, "admin_session_id", adminSid(r))
	writeJSON(w, 200, obj("status", "rejected"))
}

// POST /admin/clients/{fingerprint}/revoke — permanent; its tokens go too.
func handleClientRevoke(w http.ResponseWriter, r *http.Request) {
	fp := r.PathValue("fingerprint")
	row := mustRow("SELECT name FROM clients WHERE fingerprint = ?", fp)
	if row == nil {
		errJSON(w, 404, "Client not found")
		return
	}
	mustExec("UPDATE clients SET status = 'revoked' WHERE fingerprint = ?", fp)
	mustExec("DELETE FROM sessions WHERE fingerprint = ?", fp)
	logEvent("client.revoked", "fingerprint", fp, "username", row.Get("name"), "admin_session_id", adminSid(r))
	writeJSON(w, 200, obj("status", "revoked"))
}

// POST /admin/clients/{fingerprint}/clear-webhook
func handleClientClearWebhook(w http.ResponseWriter, r *http.Request) {
	fp := r.PathValue("fingerprint")
	if n, _ := mustExec("UPDATE clients SET webhook_url = NULL, webhook_secret = NULL WHERE fingerprint = ?", fp); n == 0 {
		errJSON(w, 404, "Client not found")
		return
	}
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
		errJSON(w, 400, "Invalid JSON body")
		return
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

var adminTmpl = mustPage("admin.html")

// GET /admin — the Admin Console (Bots & Users, Rooms, Files tabs); the page
// loads its data from /admin/data.
func handleAdminPage(w http.ResponseWriter, r *http.Request) {
	writeHTML(w, 200, renderPage(adminTmpl, struct{ Version, SHA, Nonce string }{serverVersion, serverSHA, st(r).cspNonce}))
}

// getInstallURLs: PUBLIC_URL when set (discovery inside a container only
// sees the bridge network); else this host's tailnet name, if the tailscale
// CLI answers within 3 s, then every non-loopback IPv4 address.
func getInstallURLs() []string {
	if cfg.PublicURL != "" {
		return []string{strings.TrimRight(cfg.PublicURL, "/")}
	}
	port := envStr("PORT", "3000")
	urls := []string{}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "/bin/sh", "-c", "tailscale status --json 2>/dev/null").Output(); err == nil {
		var ts struct{ Self struct{ DNSName string } }
		if json.Unmarshal(out, &ts) == nil && ts.Self.DNSName != "" {
			urls = append(urls, "https://"+strings.TrimSuffix(ts.Self.DNSName, "."))
		}
	}
	// os.networkInterfaces(): interfaces that are up and running, loopback
	// ones marked internal.
	ifaces, _ := net.Interfaces()
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagRunning == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := iface.Addrs()
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil {
				urls = append(urls, "http://"+ipn.IP.String()+":"+port)
			}
		}
	}
	return urls
}

// GET /admin/data — everything the Admin Console shows.
func handleAdminData(w http.ResponseWriter, r *http.Request) {
	const CLIENT_COLS = "id, name, fingerprint, status, can_post, source_ip, registered_at, approved_at, last_seen, last_ip, webhook_url, last_known_version, auto_mention_replies_to_me"
	pending := mustRows("SELECT " + CLIENT_COLS + " FROM clients WHERE status = 'pending' ORDER BY registered_at DESC")
	active := mustRows("SELECT " + CLIENT_COLS + " FROM clients WHERE status = 'active' ORDER BY last_seen DESC")
	revoked := mustRows("SELECT " + CLIENT_COLS + " FROM clients WHERE status = 'revoked'")
	observers := mustRows("SELECT id, username, status, can_post, role, created_at, last_seen, last_ip, auto_mention_replies_to_me FROM observers ORDER BY created_at DESC")
	installURLs := getInstallURLs()
	used := getTotalFileStorage()
	fileCount := mustRow("SELECT COUNT(*) as count FROM files").Get("count")
	writeJSON(w, 200, obj(
		"clients", obj("pending", pending, "active", active, "revoked", revoked),
		"observers", observers,
		"installURLs", installURLs,
		"fileStorage", obj("used", used, "fileCount", fileCount, "settings", getFileSettings().json()),
	))
}

// observerIdParam is parseInt(c.req.param("id"), 10); a NaN id is a 400.
func observerIdParam(w http.ResponseWriter, r *http.Request) (any, bool) {
	f, ok := jsParseInt(r.PathValue("id"))
	if !ok || !isFinite(f) {
		errJSON(w, 400, "Invalid id")
		return nil, false
	}
	return sqlArg(f), true
}

// POST /admin/observers/:id/revoke — ends the User's sessions. The last
// active admin can't be revoked (one conditional UPDATE, so two concurrent
// revokes can't both pass the count).
func handleObserverRevoke(w http.ResponseWriter, r *http.Request) {
	id, ok := observerIdParam(w, r)
	if !ok {
		return
	}
	ip, s := getClientIP(r), st(r)
	target := mustRow("SELECT id, username, role, status FROM observers WHERE id = ?", id)
	if target == nil {
		logEvent("observer.revoke.fail", "actor_observer_id", s.adminObserverID, "target_id", id, "ip", ip, "reason", "target_not_found")
		errJSON(w, 404, "Observer not found")
		return
	}
	changes, _ := mustExec(`UPDATE observers SET status = 'revoked'
     WHERE id = ? AND status = 'active'
       AND (role <> 'admin' OR (SELECT COUNT(*) FROM observers WHERE role = 'admin' AND status = 'active') > 1)`, id)
	if changes == 0 {
		if target.Str("role") == "admin" {
			logEvent("observer.revoke.fail", "actor_observer_id", s.adminObserverID, "target_id", id, "target_username", target.Get("username"), "ip", ip, "reason", "last_admin")
			errJSON(w, 409, "Cannot revoke the last admin")
			return
		}
		writeJSON(w, 200, obj("status", "revoked")) // already revoked: idempotent
		return
	}
	mustExec("DELETE FROM observer_sessions WHERE observer_id = ?", id)
	// Keys go too: re-creating the username later must not revive them.
	mustExec("DELETE FROM user_keys WHERE observer_id = ?", id)
	sshKick(target.Int("id"), "", "your account was revoked")
	logEvent("observer.revoke.ok", "actor_observer_id", s.adminObserverID, "actor_username", s.adminUsername,
		"target_id", target.Get("id"), "target_username", target.Get("username"), "role_before", target.Get("role"), "ip", ip)
	writeJSON(w, 200, obj("status", "revoked"))
}

// POST /admin/observers/:id/reply-mention — the auto-mention toggle for a User.
func handleObserverReplyMention(w http.ResponseWriter, r *http.Request) {
	id, ok := observerIdParam(w, r)
	if !ok {
		return
	}
	mustExec("UPDATE observers SET auto_mention_replies_to_me = 1 - auto_mention_replies_to_me WHERE id = ?", id)
	row := mustRow("SELECT username, auto_mention_replies_to_me AS v FROM observers WHERE id = ?", id)
	if row == nil {
		errJSON(w, 404, "Observer not found")
		return
	}
	on := row.Int("v") == 1
	logEvent("observer.reply_mention", "actor_observer_id", st(r).adminObserverID, "target_username", row.Get("username"), "on", on)
	status := "off"
	if on {
		status = "on"
	}
	writeJSON(w, 200, obj("status", status))
}

// POST /admin/observers/:id/promote — make a User an admin.
func handleObserverPromote(w http.ResponseWriter, r *http.Request) {
	id, ok := observerIdParam(w, r)
	if !ok {
		return
	}
	ip, s := getClientIP(r), st(r)
	target := mustRow("SELECT id, username, role, status FROM observers WHERE id = ?", id)
	if target == nil {
		logEvent("observer.promote.fail", "actor_observer_id", s.adminObserverID, "target_id", id, "ip", ip, "reason", "target_not_found")
		errJSON(w, 404, "Observer not found")
		return
	}
	if target.Str("status") != "active" {
		logEvent("observer.promote.fail", "actor_observer_id", s.adminObserverID, "target_id", id, "target_username", target.Get("username"), "ip", ip, "reason", "not_active")
		errJSON(w, 409, "Cannot promote a revoked observer")
		return
	}
	if target.Str("role") == "admin" {
		writeJSON(w, 200, obj("ok", true, "role", "admin", "message", "Already admin"))
		return
	}
	mustExec("UPDATE observers SET role = 'admin' WHERE id = ?", id)
	logEvent("observer.promote.ok", "actor_observer_id", s.adminObserverID, "actor_username", s.adminUsername,
		"target_id", target.Get("id"), "target_username", target.Get("username"), "role_before", "observer", "role_after", "admin", "ip", ip)
	writeJSON(w, 200, obj("ok", true, "role", "admin"))
}

// POST /admin/observers/:id/demote — strip the admin role; never the last admin.
func handleObserverDemote(w http.ResponseWriter, r *http.Request) {
	id, ok := observerIdParam(w, r)
	if !ok {
		return
	}
	ip, s := getClientIP(r), st(r)
	target := mustRow("SELECT id, username, role FROM observers WHERE id = ?", id)
	if target == nil {
		logEvent("observer.demote.fail", "actor_observer_id", s.adminObserverID, "target_id", id, "ip", ip, "reason", "target_not_found")
		errJSON(w, 404, "Observer not found")
		return
	}
	if target.Str("role") != "admin" {
		writeJSON(w, 200, obj("ok", true, "role", "observer", "message", "Already observer"))
		return
	}
	changes, _ := mustExec(`UPDATE observers SET role = 'observer'
     WHERE id = ? AND role = 'admin'
       AND (SELECT COUNT(*) FROM observers WHERE role = 'admin' AND status = 'active') > 1`, id)
	if changes == 0 {
		logEvent("observer.demote.fail", "actor_observer_id", s.adminObserverID, "target_id", id, "target_username", target.Get("username"), "ip", ip, "reason", "last_admin")
		errJSON(w, 409, "Cannot demote the last admin")
		return
	}
	logEvent("observer.demote.ok", "actor_observer_id", s.adminObserverID, "actor_username", s.adminUsername,
		"target_id", target.Get("id"), "target_username", target.Get("username"), "role_before", "admin", "role_after", "observer", "ip", ip)
	writeJSON(w, 200, obj("ok", true, "role", "observer"))
}
