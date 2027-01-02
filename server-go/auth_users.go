package main

import (
	"crypto/sha512"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// --- Passwords (Bun.password, bcrypt) ---

// bunPrehash: Bun hashes passwords over 72 bytes with SHA-512 (the raw
// 64-byte digest) before bcrypt. Plain Go bcrypt would reject them, so long
// passwords would silently stop working.
func bunPrehash(pw string) []byte {
	b := []byte(pw)
	if len(b) > 72 {
		d := sha512.Sum512(b)
		return d[:]
	}
	return b
}

// bunPasswordOK is Bun.password.verify for bcrypt hashes. An empty password
// or hash is false; a hash that isn't bcrypt is an error, which Bun throws
// (a 500). ponytail: argon2 hashes (Bun's default algorithm) aren't
// verified; every hash this server writes is bcrypt.
func bunPasswordOK(hash, pw string) (bool, error) {
	if pw == "" || hash == "" {
		return false, nil
	}
	if !strings.HasPrefix(hash, "$2") {
		return false, errors.New(`Password verification failed with error "UnsupportedAlgorithm"`)
	}
	err := bcrypt.CompareHashAndPassword([]byte(hash), bunPrehash(pw))
	if err == nil {
		return true, nil
	}
	if errors.Is(err, bcrypt.ErrMismatchedHashAndPassword) {
		return false, nil
	}
	return false, err
}

// bunPasswordHash is Bun.password.hash(pw, { algorithm: "bcrypt" }), labelled
// $2b$ like Bun's (Go's bcrypt is the 2b algorithm; it just writes $2a$).
func bunPasswordHash(pw string, cost int) (string, error) {
	h, err := bcrypt.GenerateFromPassword(bunPrehash(pw), cost)
	if err != nil {
		return "", err
	}
	return "$2b$" + strings.TrimPrefix(string(h), "$2a$"), nil
}

// verifyPassword is `await Bun.password.verify(pw, hash)` in a handler: a
// non-string password is false, a bad hash throws.
func verifyPassword(pw any, hash string) bool {
	s, _ := pw.(string)
	ok, err := bunPasswordOK(hash, s)
	if err != nil {
		panic(err)
	}
	return ok
}

// --- CSRF (double-submit cookie) ---
// Issue: an httpOnly cookie plus the same token in the page as
// <meta name="csrf">. Verify on POST: the cookie must equal X-CSRF-Token.

var csrfRe = regexp.MustCompile(`^[a-f0-9]{32,}$`)

func issueCsrfToken(w http.ResponseWriter, r *http.Request) string {
	if existing := getCookie(r, "csrf_token"); csrfRe.MatchString(existing) {
		return existing
	}
	token := randHex(32)
	setCookie(w, "csrf_token", token, 60*60*4, isRequestSecure(r), "Lax")
	return token
}

func verifyCsrfToken(r *http.Request) bool {
	c, h := getCookie(r, "csrf_token"), r.Header.Get("X-CSRF-Token")
	return c != "" && h != "" && c == h
}

func adminSessionIdShort(token string) any {
	if token == "" {
		return undefined
	}
	return tokenHash(token)[:6]
}

// --- Observer (User) sessions ---

// The live-session join every cookie middleware uses.
const observerSessionSQL = `SELECT os.*, o.username, o.status, o.can_post, o.role
       FROM observer_sessions os
       JOIN observers o ON o.id = os.observer_id
       WHERE os.token = ? AND o.status = 'active' AND (os.expires_at IS NULL OR os.expires_at > strftime('%Y-%m-%dT%H:%M:%fZ','now'))`

func activeObserverSession(token string) Row {
	return mustRow(observerSessionSQL, tokenHash(token))
}

func touchObserver(r *http.Request, observerID any) {
	mustExec("UPDATE observers SET last_seen = ?, last_ip = ? WHERE id = ?", nowISO(), getClientIP(r), observerID)
}

// Principal: who is asking. superuser = an admin who switched on superuser
// mode, which lets them read every room and DM.
type Principal struct {
	Username         string
	Admin, Superuser bool
}

// principalOf is the principal behind a request, after any of the auth
// middlewares. An admin is in superuser mode only if their own session
// switched it on.
func principalOf(r *http.Request) Principal {
	s := st(r)
	if s.client != nil {
		return Principal{Username: s.client.Str("name")}
	}
	if o := s.observer; o != nil {
		admin := o.Str("role") == "admin"
		return Principal{Username: o.Str("username"), Admin: admin, Superuser: admin && o.Int("superuser") == 1}
	}
	return Principal{}
}

// requirePostSession: a bot bearer token (which must have can_post), else an
// observer cookie (which must have can_post). An observer token as a Bearer
// doesn't count here.
func requirePostSession(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s := st(r)
		token := bearerToken(r)
		if token != "" {
			if botSession := lookupBotSession(token); botSession != nil {
				scope := sessionScopeOf(botSession)
				if scope == "mcp" && !mcpScopeAllows(r.Method, r.URL.Path) {
					denyScope(w, r, scope)
					return
				}
				if client := activeClient(botSession.Get("fingerprint")); client != nil {
					if !truthy(client.Get("can_post")) {
						errJSON(w, 403, "Client not authorized to post")
						return
					}
					s.client, s.sender, s.sessionScope, s.botSession = client, client.Str("name"), scope, botSession
					next(w, r)
					return
				}
			}
		}

		observerToken := getCookie(r, "observer_session")
		if observerToken != "" {
			if obs := activeObserverSession(observerToken); obs != nil {
				if !truthy(obs.Get("can_post")) {
					errJSON(w, 403, "Observer not authorized to post")
					return
				}
				s.observer, s.sender = obs, obs.Str("username")
				next(w, r)
				return
			}
		}

		reason := "no_bearer"
		if token != "" {
			reason = "bad_bearer_or_expired"
		} else if observerToken != "" {
			reason = "bad_observer_session"
		}
		logEvent("session.denied", "ip", getClientIP(r), "reason", reason, "path", r.URL.Path)
		errJSON(w, 401, "Unauthorized")
	}
}

// requireSessionOrObserver: a bot bearer token, an observer session token as
// a Bearer or ?token= (the SSE page), or the observer cookie.
func requireSessionOrObserver(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s := st(r)
		token := bearerToken(r)
		if token != "" {
			if botSession := lookupBotSession(token); botSession != nil {
				scope := sessionScopeOf(botSession)
				if scope == "mcp" && !mcpScopeAllows(r.Method, r.URL.Path) {
					denyScope(w, r, scope)
					return
				}
				if client := activeClient(botSession.Get("fingerprint")); client != nil {
					mustExec("UPDATE clients SET last_seen = ?, last_ip = ? WHERE fingerprint = ?", nowISO(), getClientIP(r), botSession.Get("fingerprint"))
					s.client, s.sessionScope = client, scope
					next(w, r)
					return
				}
			}
			if obs := activeObserverSession(token); obs != nil {
				touchObserver(r, obs.Get("observer_id"))
				s.observer = obs
				next(w, r)
				return
			}
		}

		cookieToken := getCookie(r, "observer_session")
		if cookieToken != "" {
			if obs := activeObserverSession(cookieToken); obs != nil {
				touchObserver(r, obs.Get("observer_id"))
				s.observer = obs
				next(w, r)
				return
			}
		}

		reason := "no_bearer"
		if token != "" || cookieToken != "" {
			reason = "bad_bearer_or_expired"
		}
		logEvent("session.denied", "ip", getClientIP(r), "reason", reason, "path", r.URL.Path)
		errJSON(w, 401, "Unauthorized")
	}
}

// requireObserver: the observer cookie, for pages. No session → the login
// page. Note the query checks expiry but not status; a revoked observer is
// caught after it.
func requireObserver(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := getCookie(r, "observer_session")
		if token == "" {
			redirect(w, "/watch/login", 302)
			return
		}
		session := mustRow(`SELECT os.*, o.username, o.status, o.can_post, o.role
     FROM observer_sessions os
     JOIN observers o ON o.id = os.observer_id
     WHERE os.token = ? AND (os.expires_at IS NULL OR os.expires_at > strftime('%Y-%m-%dT%H:%M:%fZ','now'))`, tokenHash(token))
		if session == nil || session.Str("status") == "revoked" {
			redirect(w, "/watch/login", 302)
			return
		}
		touchObserver(r, session.Get("observer_id"))
		st(r).observer = session
		next(w, r)
	}
}

// requireAdmin: the observer cookie of an active observer with role admin.
// The role is re-read on every request, so a demoted admin loses access at
// once. Anything else → /admin/login (bearer tokens included).
func requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if token := getCookie(r, "observer_session"); token != "" {
			session := mustRow(`SELECT os.observer_id, os.expires_at, o.username, o.role, o.status
       FROM observer_sessions os
       JOIN observers o ON o.id = os.observer_id
       WHERE os.token = ? AND (os.expires_at IS NULL OR os.expires_at > ?)`, tokenHash(token), nowISO())
			if session != nil && session.Str("role") == "admin" && session.Str("status") == "active" {
				s := st(r)
				s.adminObserverID, s.adminUsername, s.adminSessionToken = session.Get("observer_id"), session.Str("username"), token
				next(w, r)
				return
			}
		}
		// The chat page's delete button: a fetch needs an error, not the login page.
		if r.Method == "DELETE" && r.URL.Path == "/admin/messages" {
			errJSON(w, 403, "Admins only.")
			return
		}
		redirect(w, "/admin/login", 302)
	}
}

// requireObserverAny: any active observer's cookie (admin or not), else
// /admin/login. Used by /admin/bot-health.
func requireObserverAny(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if token := getCookie(r, "observer_session"); token != "" {
			session := mustRow(`SELECT os.observer_id, os.expires_at, o.username, o.role, o.status
       FROM observer_sessions os
       JOIN observers o ON o.id = os.observer_id
       WHERE os.token = ? AND (os.expires_at IS NULL OR os.expires_at > ?)`, tokenHash(token), nowISO())
			if session != nil && session.Str("status") == "active" {
				s := st(r)
				s.observerUsername, s.observerRole = session.Str("username"), session.Str("role")
				next(w, r)
				return
			}
		}
		redirect(w, "/admin/login", 302)
	}
}

// --- Watch (User) login ---

// GET /watch/login — the login page; a live session goes straight to /.
func handleWatchLoginPage(w http.ResponseWriter, r *http.Request) {
	if token := getCookie(r, "observer_session"); token != "" {
		if mustRow(`SELECT os.*, o.status FROM observer_sessions os
       JOIN observers o ON o.id = os.observer_id
       WHERE os.token = ? AND o.status = 'active'
       AND (os.expires_at IS NULL OR os.expires_at > strftime('%Y-%m-%dT%H:%M:%fZ','now'))`, tokenHash(token)) != nil {
			redirect(w, "/", 302)
			return
		}
	}
	csrf := issueCsrfToken(w, r)
	writeHTML(w, 200, renderPage(watchLoginTmpl, pageData{CSRF: csrf, Nonce: st(r).cspNonce}))
}

func failedLoginSleep() { time.Sleep(500 * time.Millisecond) }

// POST /watch/login — observer authentication. Sessions last 30 days.
func handleWatchLogin(w http.ResponseWriter, r *http.Request) {
	if !verifyCsrfToken(r) {
		logEvent("observer.login.fail", "ip", getClientIP(r), "reason", "csrf_invalid")
		errJSON(w, 403, "CSRF verification failed")
		return
	}
	if checkAuthRateLimit(w, r) {
		logEvent("observer.login.fail", "username_attempted", "unknown", "ip", getClientIP(r), "reason", "rate_limit")
		return
	}
	ip := getClientIP(r)
	body, ok := parseJsonBody(w, r)
	if !ok {
		logEvent("observer.login.fail", "ip", ip, "reason", "bad_request_body")
		return
	}
	username := jsGet(body, "username")

	observer := mustRow("SELECT * FROM observers WHERE username = ?", sqlArg(username))
	if observer == nil {
		authAttemptsFailedTotal.Add(1)
		recordAuthFailure(r)
		logEvent("observer.login.fail", "username_attempted", username, "ip", ip, "reason", "no_such_user")
		failedLoginSleep()
		errJSON(w, 401, "Invalid credentials")
		return
	}
	if observer.Str("status") == "revoked" {
		authAttemptsFailedTotal.Add(1)
		recordAuthFailure(r)
		logEvent("observer.login.fail", "username_attempted", username, "ip", ip, "reason", "revoked")
		errJSON(w, 403, "Account has been revoked")
		return
	}
	if !verifyPassword(jsGet(body, "password"), observer.Str("password_hash")) {
		authAttemptsFailedTotal.Add(1)
		recordAuthFailure(r)
		logEvent("observer.login.fail", "username_attempted", username, "ip", ip, "reason", "bad_password")
		failedLoginSleep()
		errJSON(w, 401, "Invalid credentials")
		return
	}

	authAttemptsTotal.Add(1)
	logEvent("observer.login.ok", "username", observer.Get("username"), "ip", ip)
	token := randHex(32)
	expiresAt := isoTime(time.Now().Add(30 * 24 * time.Hour))
	mustExec("INSERT INTO observer_sessions (token, observer_id, created_at, expires_at) VALUES (?, ?, ?, ?)", tokenHash(token), observer.Get("id"), nowISO(), expiresAt)
	setCookie(w, "observer_session", token, -1, isRequestSecure(r), "Strict")
	writeJSON(w, 200, obj("ok", true))
}

// POST /watch/logout
func handleWatchLogout(w http.ResponseWriter, r *http.Request) {
	if token := getCookie(r, "observer_session"); token != "" {
		mustExec("DELETE FROM observer_sessions WHERE token = ?", tokenHash(token))
	}
	deleteCookie(w, "observer_session")
	logEvent("observer.logout", "username", st(r).observer.Get("username"), "ip", getClientIP(r))
	redirect(w, "/watch/login", 302)
}

// --- Admin login ---

// GET /admin/login
func handleAdminLoginPage(w http.ResponseWriter, r *http.Request) {
	csrf := issueCsrfToken(w, r)
	writeHTML(w, 200, renderPage(adminLoginTmpl, pageData{CSRF: csrf, Nonce: st(r).cspNonce}))
}

// POST /admin/login — an active observer with role admin. The session is an
// observer session with ADMIN_SESSION_TTL_HOURS, so it also works in the chat.
func handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	if !verifyCsrfToken(r) {
		logEvent("admin.login.fail", "ip", getClientIP(r), "reason", "csrf_invalid")
		errJSON(w, 403, "CSRF verification failed")
		return
	}
	if checkAuthRateLimit(w, r) {
		logEvent("admin.login.fail", "ip", getClientIP(r), "reason", "rate_limit")
		return
	}
	ip := getClientIP(r)
	body, ok := parseJsonBody(w, r)
	if !ok {
		logEvent("admin.login.fail", "ip", ip, "reason", "bad_request_body")
		return
	}
	username := jsGet(body, "username")

	observer := mustRow("SELECT * FROM observers WHERE username = ?", sqlArg(username))
	if observer == nil || observer.Str("status") != "active" || observer.Str("role") != "admin" {
		recordAuthFailure(r)
		reason := "not_admin"
		if observer == nil {
			reason = "no_such_user"
		} else if observer.Str("status") != "active" {
			reason = "inactive"
		}
		logEvent("admin.login.fail", "ip", ip, "reason", reason, "username_attempted", username)
		failedLoginSleep()
		errJSON(w, 401, "Invalid credentials")
		return
	}
	if !verifyPassword(jsGet(body, "password"), observer.Str("password_hash")) {
		recordAuthFailure(r)
		logEvent("admin.login.fail", "ip", ip, "reason", "bad_password", "username_attempted", username)
		failedLoginSleep()
		errJSON(w, 401, "Invalid credentials")
		return
	}

	token := randHex(32)
	now := time.Now()
	mustExec("INSERT INTO observer_sessions (token, observer_id, created_at, expires_at) VALUES (?, ?, ?, ?)",
		tokenHash(token), observer.Get("id"), isoTime(now), isoTime(now.Add(hours(cfg.AdminSessionTTLHours))))
	mustExec("UPDATE observers SET last_seen = ?, last_ip = ? WHERE id = ?", isoTime(now), ip, observer.Get("id"))
	setCookie(w, "observer_session", token, -1, isRequestSecure(r), "Strict")
	logEvent("admin.login.ok", "ip", ip, "observer_id", observer.Get("id"), "username", observer.Get("username"), "admin_session_id", adminSessionIdShort(token))
	writeJSON(w, 200, obj("ok", true))
}

// POST /admin/logout
func handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	if token := getCookie(r, "observer_session"); token != "" {
		mustExec("DELETE FROM observer_sessions WHERE token = ?", tokenHash(token))
	}
	deleteCookie(w, "observer_session")
	s := st(r)
	logEvent("admin.logout", "ip", getClientIP(r), "observer_id", s.adminObserverID, "username", s.adminUsername)
	redirect(w, "/admin/login", 302)
}
