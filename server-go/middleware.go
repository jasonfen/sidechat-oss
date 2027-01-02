package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// reqState is what Hono handlers keep on `c` with c.set/c.get. The auth
// middlewares fill it; handlers read it through st(r).
type reqState struct {
	cspNonce string

	// requireSession / requirePostSession / requireSessionOrObserver
	client       Row    // the bot's clients row
	observer     Row    // observer_sessions joined with observers
	sender       string // requirePostSession: who is posting
	sessionScope string // "full" or "mcp"
	botSession   Row    // requirePostSession: the sessions row

	// requireAdmin
	adminObserverID   any
	adminUsername     string
	adminSessionToken string
	adminSSH          bool // an admin action made on the SSH screen (adminCall)

	// requireObserverAny (/admin/bot-health)
	observerUsername, observerRole string
}

type ctxKey struct{}

func st(r *http.Request) *reqState { return r.Context().Value(ctxKey{}).(*reqState) }

// newHandler wraps the routes in the global middleware, in server.ts order:
// Server-Timing, CSP nonce and headers, the cross-site guard, then (except
// for POST /csp-report, registered before it) the CANONICAL_HOST redirect.
func newHandler() http.Handler {
	mux := http.NewServeMux()
	routes(mux)
	return withMiddleware(mux)
}

func withMiddleware(mux *http.ServeMux) http.Handler {
	h := routeOrNotFound(mux)
	h = canonicalRedirect(h)
	h = crossSiteGuard(h)
	h = recoverer(h)
	h = securityHeaders(h)
	return removeDotSegments(bodyLimit(h))
}

// maxBodyBytes caps request bodies; the upload route sets its own limit
// from the file-size setting.
const maxBodyBytes = 1 << 20

func bodyLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil && r.URL.Path != "/files/upload" && r.URL.Path != "/internal/upload" {
			r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		}
		next.ServeHTTP(w, r)
	})
}

// --- Server-Timing, CSP nonce, security headers ---

// cspPolicy: script-src uses a per-request nonce; style-src keeps
// 'unsafe-inline' for now. Violations report to /csp-report.
func cspPolicy(nonce string) string {
	return strings.Join([]string{
		"default-src 'self'",
		"script-src 'self' 'nonce-" + nonce + "'",
		"style-src 'self' 'unsafe-inline'",
		"img-src 'self' data:",
		"font-src 'self' data:",
		"connect-src 'self'",
		"frame-ancestors 'none'",
		"base-uri 'self'",
		"form-action 'self'",
		"report-uri /csp-report",
	}, "; ")
}

// respWriter adds the headers Hono's middleware adds after next(): they go
// on when the status is written, so they override anything a handler set.
type respWriter struct {
	http.ResponseWriter
	start  time.Time
	nonce  string
	wrote  bool
	secure bool // came in over HTTPS (directly or via the proxy)
}

func (w *respWriter) WriteHeader(code int) {
	if !w.wrote {
		w.wrote = true
		h := w.Header()
		ms := float64(time.Since(w.start).Microseconds()) / 1000
		h.Add("Server-Timing", fmt.Sprintf(`total;dur=%.1f;desc="Total Response Time"`, ms))
		h.Set("Content-Security-Policy", cspPolicy(w.nonce))
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		if w.secure {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *respWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(200)
	}
	return w.ResponseWriter.Write(b)
}

// Flush and Unwrap keep http.Flusher / http.ResponseController working (SSE).
func (w *respWriter) Flush() {
	if !w.wrote {
		w.WriteHeader(200)
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *respWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := &reqState{cspNonce: randHex(16)}
		rw := &respWriter{ResponseWriter: w, start: time.Now(), nonce: s.cspNonce, secure: isRequestSecure(r)}
		next.ServeHTTP(rw, r.WithContext(context.WithValue(r.Context(), ctxKey{}, s)))
		if !rw.wrote {
			rw.WriteHeader(200)
		}
	})
}

// recoverer is Hono's default onError: a thrown error becomes a plain-text
// 500 and the error goes to stderr.
func recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if err := recover(); err != nil {
				if err == http.ErrAbortHandler {
					panic(err)
				}
				logError(err)
				internalError(w)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func internalError(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=UTF-8")
	w.WriteHeader(500)
	io.WriteString(w, "Internal Server Error")
}

// notFound is Hono's default 404.
func notFound(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=UTF-8")
	w.WriteHeader(404)
	io.WriteString(w, "404 Not Found")
}

// removeDotSegments resolves `.` and `..` path segments (%2e too), as Bun's
// URL parsing does before Hono routes; Go's ServeMux would redirect instead.
func removeDotSegments(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ep := r.URL.EscapedPath()
		if strings.HasPrefix(ep, "/") {
			var out []string
			dot := false
			for _, seg := range strings.Split(ep[1:], "/") {
				switch strings.ToLower(seg) {
				case ".", "%2e":
					dot = true
				case "..", ".%2e", "%2e.", "%2e%2e":
					if len(out) > 0 {
						out = out[:len(out)-1]
					}
					dot = true
				default:
					dot = false
					out = append(out, seg)
				}
			}
			np := "/" + strings.Join(out, "/")
			if dot && np != "/" {
				np += "/"
			}
			if np != ep {
				if u, err := url.Parse(np); err == nil {
					r.URL.Path, r.URL.RawPath = u.Path, u.RawPath
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// routeOrNotFound is the mux, except that a path with an empty segment
// ("//health") is a 404: no Hono route matches one, and ServeMux would
// redirect it.
func routeOrNotFound(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.EscapedPath(), "//") {
			notFound(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// --- CSP reports ---

// POST /csp-report — log the violation, always 204.
func handleCspReport(w http.ResponseWriter, r *http.Request) {
	body, err := readJSON(r)
	if err != nil {
		body = nil
	}
	report := coalesce(jsGet(body, "csp-report"), body)
	logEvent("csp.violation",
		"ip", getClientIP(r),
		"directive", coalesce(jsGet(report, "violated-directive"), jsGet(report, "effective-directive")),
		"blocked", jsGet(report, "blocked-uri"),
		"document", jsGet(report, "document-uri"),
		"source", jsGet(report, "source-file"),
		"line", jsGet(report, "line-number"),
	)
	w.WriteHeader(204)
}

// --- Cross-site request guard ---
// A browser marks every request with Sec-Fetch-Site; refuse state changes
// another site (or another *.ts.net host, which is "same-site") started.
// Bearer-token clients and non-browser clients without the header pass.
// ponytail: relies on Sec-Fetch-Site (all current browsers); add an Origin check if older browsers matter.
func crossSiteGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := r.Method
		if m != "GET" && m != "HEAD" && m != "OPTIONS" && r.Header.Get("Authorization") == "" {
			if site := r.Header.Get("Sec-Fetch-Site"); site == "cross-site" || site == "same-site" {
				logEvent("session.denied", "ip", getClientIP(r), "reason", "cross_site", "path", r.URL.Path, "method", m)
				errJSON(w, 403, "Cross-site request refused")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// --- Canonical URL redirect ---
// Requests for another hostname go to https://CANONICAL_HOST. POST
// /csp-report is registered ahead of this middleware in server.ts, so it is
// never redirected.
func canonicalRedirect(next http.Handler) http.Handler {
	if cfg.CanonicalHost == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A split SSH frontend reaches the backend by its compose service name.
		internal := r.URL.Path == "/health" || strings.HasPrefix(r.URL.Path, "/internal/")
		if !(r.Method == "POST" && r.URL.Path == "/csp-report") && !internal {
			host := strings.Split(r.Host, ":")[0]
			if host != "" && host != cfg.CanonicalHost && host != "localhost" && host != "127.0.0.1" {
				redirect(w, "https://"+cfg.CanonicalHost+r.URL.RequestURI(), 301)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// --- Client IP ---

var privatePeerRe = regexp.MustCompile(`^(127\.|10\.|192\.168\.|172\.(1[6-9]|2\d|3[01])\.)`)

// getClientIP is the TCP peer's address. X-Forwarded-For is believed only
// when the peer is a local proxy (loopback or a private IPv4 such as Docker's
// gateway), and then only its last entry, the one that proxy added.
// tailscale serve proxies from the host, so in production this is the
// tailnet client's address.
func getClientIP(r *http.Request) string {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		peer = r.RemoteAddr
	}
	peer = strings.TrimPrefix(peer, "::ffff:")
	xff := strings.Join(r.Header.Values("X-Forwarded-For"), ", ")
	if xff != "" && (peer == "" || peer == "::1" || privatePeerRe.MatchString(peer)) {
		parts := strings.Split(xff, ",")
		if ip := strings.TrimSpace(parts[len(parts)-1]); ip != "" {
			return ip
		}
		return "unknown"
	}
	if peer == "" {
		return "unknown"
	}
	return peer
}

// isRequestSecure: whether the original request was HTTPS, honouring
// X-Forwarded-Proto from a TLS-terminating proxy so cookies keep Secure.
func isRequestSecure(r *http.Request) bool {
	if xf := r.Header.Get("X-Forwarded-Proto"); xf != "" {
		return strings.ToLower(strings.TrimSpace(strings.Split(xf, ",")[0])) == "https"
	}
	return r.TLS != nil
}

// --- Cookies, the Hono way ---

var (
	cookieNameRe  = regexp.MustCompile("^[\\w!#$%&'*.^`|~+-]+$")
	cookieValueRe = regexp.MustCompile(`^[ !#-:<-\[\]-~]*$`)
)

// getCookie is hono/cookie's getCookie: the first well-formed cookie with
// that name, quotes stripped, %-decoded.
func getCookie(r *http.Request, name string) string {
	for _, pair := range strings.Split(strings.Join(r.Header.Values("Cookie"), "; "), ";") {
		i := strings.Index(pair, "=")
		if i < 0 {
			continue
		}
		n := strings.Trim(pair[:i], " \t")
		if n != name || !cookieNameRe.MatchString(n) {
			continue
		}
		v := strings.Trim(pair[i+1:], " \t")
		if len(v) >= 2 && strings.HasPrefix(v, `"`) && strings.HasSuffix(v, `"`) {
			v = v[1 : len(v)-1]
		}
		if !cookieValueRe.MatchString(v) {
			continue
		}
		if strings.Contains(v, "%") {
			if d, err := url.PathUnescape(v); err == nil {
				v = d
			}
		}
		return v
	}
	return ""
}

// setCookie writes Hono's attribute order:
// name=value; Max-Age=N; Path=/; HttpOnly; Secure; SameSite=X.
// maxAge < 0 leaves Max-Age out.
func setCookie(w http.ResponseWriter, name, value string, maxAge int, secure bool, sameSite string) {
	c := name + "=" + value
	if maxAge >= 0 {
		c += fmt.Sprintf("; Max-Age=%d", maxAge)
	}
	c += "; Path=/; HttpOnly"
	if secure {
		c += "; Secure"
	}
	c += "; SameSite=" + sameSite
	w.Header().Add("Set-Cookie", c)
}

// deleteCookie is hono's deleteCookie(c, name, { path: "/" }).
func deleteCookie(w http.ResponseWriter, name string) {
	w.Header().Add("Set-Cookie", name+"=; Max-Age=0; Path=/")
}

// --- Misc ---

// randHex returns 2n hex chars. randHex(32) stands in for two dash-stripped
// crypto.randomUUID()s (64 hex chars); randHex(16) for one.
// tokenHash is how session tokens are stored: the DB holds only the SHA-256
// of each token (4.6.0), so a copy of the DB or a backup can't log anyone in.
func tokenHash(t string) string {
	s := sha256.Sum256([]byte(t))
	return hex.EncodeToString(s[:])
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// bearerToken is `c.req.header("Authorization")?.replace("Bearer ", "") ??
// c.req.query("token")`: the query param only when there's no header.
func bearerToken(r *http.Request) string {
	if _, ok := r.Header["Authorization"]; ok {
		return strings.Replace(r.Header.Get("Authorization"), "Bearer ", "", 1)
	}
	return r.URL.Query().Get("token")
}
