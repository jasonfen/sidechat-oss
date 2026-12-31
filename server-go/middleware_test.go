package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

// The session middlewares against a real (temporary) database, on stand-in
// routes at paths the MCP scope list knows.
func TestSessionMiddlewares(t *testing.T) {
	loadConfig()
	cfg.AdminUser, cfg.AdminPasswordHash = "boss", ""
	if err := openDB(filepath.Join(t.TempDir(), "t.db")); err != nil {
		t.Fatal(err)
	}
	if err := initSchema(); err != nil {
		t.Fatal(err)
	}
	now, far, past := nowISO(), isoTime(time.Now().Add(time.Hour)), "2000-01-01T00:00:00.000Z"
	for _, q := range [][]any{
		{"INSERT INTO clients (name, public_key, fingerprint, status, can_post, registered_at) VALUES ('bot', 'pk1', 'fp1', 'active', 1, ?), ('mute', 'pk2', 'fp2', 'active', 0, ?), ('gone', 'pk3', 'fp3', 'revoked', 1, ?)", now, now, now},
		{"INSERT INTO sessions (token, fingerprint, expires_at, created_at, scope) VALUES ('full', 'fp1', ?, ?, 'full'), ('mcp', 'fp1', ?, ?, 'mcp'), ('old', 'fp1', ?, ?, 'full'), ('mutetok', 'fp2', ?, ?, 'full'), ('gonetok', 'fp3', ?, ?, 'full'), ('capped', 'fp1', ?, ?, 'mcp')",
			far, now, far, now, past, now, far, now, far, now, far, isoTime(time.Now().Add(-4319 * time.Hour))},
		{"INSERT INTO observers (id, username, password_hash, can_post, role, status, created_at) VALUES (1, 'boss', 'x', 1, 'admin', 'active', ?), (2, 'alice', 'x', 1, 'observer', 'active', ?), (3, 'quiet', 'x', 0, 'observer', 'active', ?)", now, now, now},
		{"INSERT INTO observer_sessions (token, observer_id, created_at, expires_at) VALUES ('boss-s', 1, ?, ?), ('alice-s', 2, ?, ?), ('quiet-s', 3, ?, ?), ('stale-s', 2, ?, ?)", now, far, now, far, now, far, now, past},
	} {
		mustExec(q[0].(string), q[1:]...)
	}
	// Those rows hold raw tokens, as a pre-4.6.0 DB does: the migration must
	// hash them in place for every login below to keep working.
	mustExec("DELETE FROM settings WHERE key = 'migration_markers.token_hash_v4_6_0'")
	if err := migrateTokenHashV460(); err != nil {
		t.Fatal(err)
	}
	if mustRow("SELECT 1 FROM sessions WHERE token = 'full'") != nil {
		t.Fatal("raw token still stored after migration")
	}

	ok := func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }
	// Stand-in routes only: the real handlers at these paths need request bodies.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /messages", requireSessionOrObserver(ok))
	mux.HandleFunc("GET /messages/all", requireSessionOrObserver(ok))
	mux.HandleFunc("POST /message", requirePostSession(ok))
	mux.HandleFunc("GET /messages/pending-mentions", requireSession(ok))
	mux.HandleFunc("GET /admin", requireAdmin(ok))
	mux.HandleFunc("GET /{$}", requireObserver(ok))
	h := withMiddleware(mux)

	bearer := func(tok string) map[string]string { return map[string]string{"Authorization": "Bearer " + tok} }
	cookie := func(tok string) map[string]string { return map[string]string{"Cookie": "observer_session=" + tok} }
	for _, c := range []struct {
		method, path string
		headers      map[string]string
		want         int
	}{
		{"GET", "/messages", nil, 401},
		{"GET", "/messages", bearer("full"), 200},
		{"GET", "/messages?token=full", nil, 200},
		{"GET", "/messages", bearer("nope"), 401},
		{"GET", "/messages", bearer("old"), 401},     // expired bot token
		{"GET", "/messages", bearer("gonetok"), 401}, // revoked bot
		{"GET", "/messages", bearer("alice-s"), 200}, // a User's session token works as a Bearer for reads
		{"GET", "/messages", cookie("alice-s"), 200},
		{"GET", "/messages", cookie("stale-s"), 401}, // expired User session
		{"GET", "/messages", bearer("mcp"), 200},
		{"GET", "/messages/all", bearer("mcp"), 403}, // outside the mcp scope
		{"GET", "/messages/all", bearer("full"), 200},
		{"POST", "/message", bearer("full"), 200},
		{"POST", "/message", bearer("mcp"), 200},
		{"POST", "/message", bearer("mutetok"), 403}, // bot can_post 0
		{"POST", "/message", bearer("alice-s"), 401}, // ...but not for posts
		{"POST", "/message", cookie("alice-s"), 200},
		{"POST", "/message", cookie("quiet-s"), 403}, // User can_post 0
		{"POST", "/message", cookie("stale-s"), 401},
		{"POST", "/message", map[string]string{"Cookie": "observer_session=alice-s", "Sec-Fetch-Site": "cross-site"}, 403},
		{"POST", "/message", map[string]string{"Authorization": "Bearer full", "Sec-Fetch-Site": "cross-site"}, 200},
		{"GET", "/messages/pending-mentions", bearer("full"), 200},
		{"GET", "/messages/pending-mentions", cookie("alice-s"), 401}, // bots only
		{"GET", "/admin", cookie("alice-s"), 302},
		{"GET", "/admin", bearer("full"), 302},
		{"GET", "/admin", cookie("boss-s"), 200},
		{"GET", "/", nil, 302},
		{"GET", "/", cookie("stale-s"), 302},
		{"GET", "/", cookie("alice-s"), 200},
	} {
		req := httptest.NewRequest(c.method, c.path, nil)
		req.RemoteAddr = "127.0.0.1:1234"
		for k, v := range c.headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s %s %v: got %d, want %d (%s)", c.method, c.path, c.headers, rec.Code, c.want, rec.Body.String())
		}
	}

	// HSTS only on requests that came in over HTTPS.
	for proto, want := range map[string]string{"https": "max-age=31536000", "": ""} {
		req := httptest.NewRequest("GET", "/messages", nil)
		req.Header.Set("Authorization", "Bearer full")
		if proto != "" {
			req.Header.Set("X-Forwarded-Proto", proto)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if got := rec.Header().Get("Strict-Transport-Security"); got != want {
			t.Errorf("HSTS with proto %q: %q, want %q", proto, got, want)
		}
	}

	// mcp expiry slid to now + 720h; the old one stops at created_at + 4320h.
	slid, _ := parseISO(mustRow("SELECT expires_at FROM sessions WHERE token = ?", tokenHash("mcp")).Str("expires_at"))
	if d := time.Until(slid); d < 719*time.Hour || d > 721*time.Hour {
		t.Errorf("mcp expiry slid to %v from now", d)
	}
	req := httptest.NewRequest("GET", "/messages", nil)
	req.Header.Set("Authorization", "Bearer capped")
	h.ServeHTTP(httptest.NewRecorder(), req)
	capped, _ := parseISO(mustRow("SELECT expires_at FROM sessions WHERE token = ?", tokenHash("capped")).Str("expires_at"))
	if d := time.Until(capped); d > 2*time.Hour {
		t.Errorf("capped mcp expiry is %v from now, want under 1h", d)
	}
}
