package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// --- SSH key parsing and signatures ---

// parseOpenSSHEd25519PublicKey returns the raw key from an
// "ssh-ed25519 AAAA... comment" line. Like the Buffer code in server.ts, a
// truncated blob yields a short key rather than an error once the length
// fields have been read.
func parseOpenSSHEd25519PublicKey(line string) ([]byte, error) {
	parts := strings.Fields(line)
	if len(parts) == 0 || parts[0] != "ssh-ed25519" {
		return nil, errors.New("Unsupported key type")
	}
	if len(parts) < 2 {
		return nil, errors.New("missing key blob")
	}
	blob := nodeBase64(parts[1])
	typ, rest, ok := sshString(blob)
	if !ok {
		return nil, errors.New("short blob")
	}
	if string(typ) != "ssh-ed25519" {
		return nil, errors.New("Key type mismatch in blob: " + string(typ))
	}
	if len(rest) < 4 {
		return nil, errors.New("short blob")
	}
	if n := binary.BigEndian.Uint32(rest); n != 32 {
		return nil, errors.New("Unexpected Ed25519 key length")
	}
	return clamp(rest[4:], 32), nil
}

func computeFingerprint(line string) (string, error) {
	raw, err := parseOpenSSHEd25519PublicKey(line)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// verifySignature accepts a raw 64-byte Ed25519 signature of the nonce, or an
// SSHSIG blob from `ssh-keygen -Y sign -n sidechat`.
func verifySignature(pubkeyLine, nonce, signatureB64 string) bool {
	pub, err := parseOpenSSHEd25519PublicKey(pubkeyLine)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return false
	}
	sig := nodeBase64(signatureB64)
	if len(sig) == 64 && ed25519.Verify(pub, []byte(nonce), sig) {
		return true
	}
	return verifySSHSignature(pub, nonce, sig)
}

// verifySSHSignature checks an SSHSIG blob: "SSHSIG", uint32 version, then
// length-prefixed public key, namespace, reserved, hash algorithm and
// signature. As in server.ts, the embedded public key isn't compared (the
// signature is checked against the registered key), and the message is always
// hashed with SHA-512, which is what ssh-keygen uses for Ed25519.
func verifySSHSignature(pub ed25519.PublicKey, nonce string, blob []byte) bool {
	if len(blob) < 10 || string(blob[:6]) != "SSHSIG" {
		return false
	}
	o := blob[10:] // magic + version
	_, o, ok1 := sshString(o)
	ns, o, ok2 := sshString(o)
	if !ok1 || !ok2 || string(ns) != "sidechat" { // clients sign with -n sidechat
		return false
	}
	_, o, ok1 = sshString(o) // reserved
	hashAlgo, o, ok2 := sshString(o)
	sigBlob, _, ok3 := sshString(o)
	if !ok1 || !ok2 || !ok3 {
		return false
	}
	// Inner signature blob: key type, then the raw signature.
	_, s, ok1 := sshString(sigBlob)
	rawSig, _, ok2 := sshString(s)
	if !ok1 || !ok2 || len(rawSig) != ed25519.SignatureSize {
		return false
	}
	h := sha512.Sum512([]byte(nonce))
	var msg bytes.Buffer
	msg.WriteString("SSHSIG")
	putSSHString(&msg, ns)
	putSSHString(&msg, nil) // reserved
	putSSHString(&msg, hashAlgo)
	putSSHString(&msg, h[:])
	return ed25519.Verify(pub, msg.Bytes(), rawSig)
}

// sshString reads a uint32-length-prefixed field. Like Buffer.subarray, a
// length past the end yields what's there; only a missing length fails.
func sshString(b []byte) (field, rest []byte, ok bool) {
	if len(b) < 4 {
		return nil, nil, false
	}
	n := int(binary.BigEndian.Uint32(b))
	b = b[4:]
	if n > len(b) {
		n = len(b)
	}
	return b[:n], b[n:], true
}

func putSSHString(b *bytes.Buffer, s []byte) {
	binary.Write(b, binary.BigEndian, uint32(len(s)))
	b.Write(s)
}

func clamp(b []byte, n int) []byte {
	if len(b) > n {
		return b[:n]
	}
	return b
}

// nodeBase64 is Buffer.from(s, "base64"): standard or URL-safe alphabet,
// characters outside it skipped, padding optional, decoding stops at "=".
func nodeBase64(s string) []byte {
	var clean []byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '=':
			i = len(s)
		case c == '-':
			clean = append(clean, '+')
		case c == '_':
			clean = append(clean, '/')
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '+', c == '/':
			clean = append(clean, c)
		}
	}
	if len(clean)%4 == 1 {
		clean = clean[:len(clean)-1]
	}
	out, _ := base64.RawStdEncoding.DecodeString(string(clean))
	return out
}

// --- MCP scope ---

// Endpoints an MCP-scoped session (scope='mcp') may reach. Anything else is
// 403 with reason=scope_denied. Full-scoped sessions are unrestricted.
var MCP_SCOPE_ALLOWED = []struct {
	method  string
	pattern *regexp.Regexp
}{
	{"POST", regexp.MustCompile(`^/message$`)},
	{"GET", regexp.MustCompile(`^/messages$`)},
	{"GET", regexp.MustCompile(`^/messages/pending-mentions$`)},
	{"POST", regexp.MustCompile(`^/messages/[^/]+/read$`)},
	{"POST", regexp.MustCompile(`^/messages/[^/]+/engaged$`)},
	{"POST", regexp.MustCompile(`^/messages/[^/]+/delivered$`)},
	{"GET", regexp.MustCompile(`^/users$`)},
	{"GET", regexp.MustCompile(`^/rooms$`)},
	{"POST", regexp.MustCompile(`^/rooms/dm$`)},
	{"GET", regexp.MustCompile(`^/version$`)},
	{"GET", regexp.MustCompile(`^/health$`)},
	{"GET", regexp.MustCompile(`^/events$`)},
	{"POST", regexp.MustCompile(`^/bots/heartbeat$`)},
}

func mcpScopeAllows(method, path string) bool {
	for _, a := range MCP_SCOPE_ALLOWED {
		if a.method == method && a.pattern.MatchString(path) {
			return true
		}
	}
	return false
}

// --- Bot sessions ---

func hours(n int) time.Duration { return time.Duration(n) * time.Hour }

// mcpCapAt: an mcp token's expiry never slides past created_at + MCP_SESSION_MAX_HOURS.
func mcpCapAt(session Row) (time.Time, bool) {
	created, ok := parseISO(session.Str("created_at"))
	return created.Add(hours(cfg.MCPSessionMaxHours)), ok
}

// lookupBotSession returns the live sessions row for a bearer token, or nil.
// scope=mcp expiry slides to now + MCP_SESSION_TTL_HOURS (capped), written at
// most once a day per session.
func lookupBotSession(token string) Row {
	now := time.Now()
	session := mustRow("SELECT * FROM sessions WHERE token = ? AND expires_at > ?", tokenHash(token), isoTime(now))
	if session != nil && session.Str("scope") == "mcp" {
		capAt, ok1 := mcpCapAt(session)
		expires, ok2 := parseISO(session.Str("expires_at"))
		target := now.Add(hours(cfg.MCPSessionTTLHours))
		if capAt.Before(target) {
			target = capAt
		}
		if ok1 && ok2 && target.Sub(expires) >= 24*time.Hour {
			session.Set("expires_at", isoTime(target))
			mustExec("UPDATE sessions SET expires_at = ? WHERE id = ?", session.Str("expires_at"), session.Get("id"))
		}
	}
	return session
}

func sessionScopeOf(session Row) string {
	if s, ok := session.Get("scope").(string); ok {
		return s
	}
	return "full"
}

func activeClient(fingerprint any) Row {
	return mustRow("SELECT * FROM clients WHERE fingerprint = ? AND status = 'active'", fingerprint)
}

func denyScope(w http.ResponseWriter, r *http.Request, scope string) {
	logEvent("session.denied", "ip", getClientIP(r), "reason", "scope_denied", "scope", scope, "path", r.URL.Path, "method", r.Method)
	errJSON(w, 403, "Token scope does not permit this endpoint")
}

// requireSession: a bot bearer token (header or ?token=) only.
func requireSession(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := bearerToken(r)
		if token == "" {
			logEvent("session.denied", "ip", getClientIP(r), "reason", "no_bearer", "path", r.URL.Path)
			errJSON(w, 401, "Unauthorized")
			return
		}
		session := lookupBotSession(token)
		if session == nil {
			logEvent("session.denied", "ip", getClientIP(r), "reason", "bad_bearer_or_expired", "path", r.URL.Path)
			errJSON(w, 401, "Invalid or expired session")
			return
		}
		scope := sessionScopeOf(session)
		if scope == "mcp" && !mcpScopeAllows(r.Method, r.URL.Path) {
			denyScope(w, r, scope)
			return
		}
		client := activeClient(session.Get("fingerprint"))
		if client == nil {
			logEvent("session.denied", "ip", getClientIP(r), "reason", "client_revoked", "path", r.URL.Path)
			errJSON(w, 401, "Client revoked")
			return
		}
		mustExec("UPDATE clients SET last_seen = ?, last_ip = ? WHERE fingerprint = ?", nowISO(), getClientIP(r), session.Get("fingerprint"))
		s := st(r)
		s.client, s.sessionScope = client, scope
		next(w, r)
	}
}

// --- Registration ---

var botNameRe = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

// POST /register — no auth. The body is parsed unguarded (c.req.json()), so
// malformed JSON is a 500, as in server.ts.
func handleRegister(w http.ResponseWriter, r *http.Request) {
	body, err := readJSON(r)
	if err != nil {
		errJSON(w, 400, "Invalid JSON body")
		return
	}
	if body == nil {
		panic("null is not an object (evaluating 'body.name')")
	}
	name, _ := jsGet(body, "name").(string)
	if name == "" || len(name) > 64 || !botNameRe.MatchString(name) {
		errJSON(w, 400, "Invalid name: must be 1-64 chars, alphanumeric, hyphens, dots, underscores")
		return
	}
	pk := jsGet(body, "public_key")
	if !truthy(pk) {
		errJSON(w, 400, "Only Ed25519 keys are supported (ssh-ed25519)")
		return
	}
	publicKey, ok := pk.(string)
	if !ok {
		panic("body.public_key.startsWith is not a function")
	}
	if !strings.HasPrefix(publicKey, "ssh-ed25519") {
		errJSON(w, 400, "Only Ed25519 keys are supported (ssh-ed25519)")
		return
	}
	fingerprint, err := computeFingerprint(publicKey)
	if err != nil {
		errJSON(w, 400, "Invalid public key format")
		return
	}

	if existing := mustRow("SELECT status FROM clients WHERE fingerprint = ?", fingerprint); existing != nil {
		switch existing.Str("status") {
		case "active":
			errJSON(w, 409, "Already registered")
			return
		case "pending":
			writeJSON(w, 200, obj("status", "pending", "fingerprint", fingerprint))
			return
		case "revoked":
			// Revocation is permanent: a revoked Bot comes back only under a new key.
			errJSON(w, 403, "This key was revoked. Register with a new key.")
			return
		}
	}

	mustExec(`INSERT INTO clients (name, public_key, fingerprint, source_ip, registered_at)
     VALUES (?, ?, ?, ?, ?)`, name, publicKey, fingerprint, getClientIP(r), nowISO())
	logEvent("client.pending", "fingerprint", fingerprint, "username", name, "ip", getClientIP(r))
	writeJSON(w, 201, obj(
		"status", "pending",
		"fingerprint", fingerprint,
		"message", "Registration received. Await admin approval before authenticating.",
	))
}

// --- Challenge-response auth ---

// GET /auth/challenge?fingerprint=<hex> — no auth.
func handleAuthChallenge(w http.ResponseWriter, r *http.Request) {
	if checkAuthRateLimit(w, r) {
		return
	}
	ip := getClientIP(r)
	fingerprint := r.URL.Query().Get("fingerprint")
	if fingerprint == "" {
		recordAuthFailure(r)
		errJSON(w, 400, "Missing fingerprint")
		return
	}
	client := mustRow("SELECT * FROM clients WHERE fingerprint = ?", fingerprint)
	if client == nil {
		recordAuthFailure(r)
		errJSON(w, 404, "Client not found")
		return
	}
	if client.Str("status") != "active" {
		recordAuthFailure(r)
		errJSON(w, 403, "Client not approved")
		return
	}
	logEvent("auth.challenge.requested", "fingerprint", fingerprint, "ip", ip)
	nonce := randHex(32)
	expiresAt := isoTime(time.Now().Add(time.Duration(cfg.NonceTTLSeconds) * time.Second))
	mustExec("INSERT INTO nonces (value, fingerprint, expires_at) VALUES (?, ?, ?)", nonce, fingerprint, expiresAt)
	writeJSON(w, 200, obj("nonce", nonce, "expires_in", cfg.NonceTTLSeconds))
}

// POST /auth/token[?scope=mcp] — no auth. scope=mcp narrows the token to
// MCP_SCOPE_ALLOWED and gives it MCP_SESSION_TTL_HOURS instead of
// SESSION_TTL_HOURS.
func handleAuthToken(w http.ResponseWriter, r *http.Request) {
	if checkAuthRateLimit(w, r) {
		logEvent("auth.token.denied", "fingerprint", "unknown", "ip", getClientIP(r), "reason", "rate_limit")
		return
	}
	ip := getClientIP(r)
	body, ok := parseJsonBody(w, r)
	if !ok {
		logEvent("auth.token.denied", "fingerprint", "unknown", "ip", ip, "reason", "bad_request_body")
		return
	}
	fp, nonceArg := jsGet(body, "fingerprint"), jsGet(body, "nonce")
	deny := func(status int, reason, msg string) {
		authAttemptsFailedTotal.Add(1)
		recordAuthFailure(r)
		logEvent("auth.token.denied", "fingerprint", fp, "ip", ip, "reason", reason)
		errJSON(w, status, msg)
	}

	client := activeClient(sqlArg(fp))
	if client == nil {
		deny(403, "not_approved", "Client not approved")
		return
	}
	if mustRow("SELECT * FROM nonces WHERE value = ? AND fingerprint = ? AND used = 0 AND expires_at > ?", sqlArg(nonceArg), sqlArg(fp), nowISO()) == nil {
		deny(401, "bad_nonce", "Invalid or expired nonce")
		return
	}
	nonce, _ := nonceArg.(string)
	signature, _ := jsGet(body, "signature").(string)
	if !verifySignature(client.Str("public_key"), nonce, signature) {
		deny(401, "bad_signature", "Signature verification failed")
		return
	}

	mustExec("UPDATE nonces SET used = 1 WHERE value = ?", nonce)

	token := randHex(32)
	now := time.Now()
	scope, ttl := "full", cfg.SessionTTLHours
	if r.URL.Query().Get("scope") == "mcp" {
		scope, ttl = "mcp", cfg.MCPSessionTTLHours
	}
	expiresAt := isoTime(now.Add(hours(ttl)))
	mustExec("INSERT INTO sessions (token, fingerprint, expires_at, created_at, scope) VALUES (?, ?, ?, ?, ?)",
		tokenHash(token), sqlArg(fp), expiresAt, isoTime(now), scope)

	var clientVersion any // null when the header is absent
	if v := r.Header.Values("X-SideChat-Client-Version"); len(v) > 0 {
		clientVersion = strings.Join(v, ", ")
	}
	mustExec("UPDATE clients SET last_seen = ?, last_ip = ?, last_known_version = COALESCE(?, last_known_version) WHERE fingerprint = ?",
		isoTime(now), getClientIP(r), clientVersion, sqlArg(fp))

	authAttemptsTotal.Add(1)
	logEvent("auth.token.issued", "fingerprint", fp, "username", client.Get("name"), "ip", ip, "client_version", clientVersion, "scope", scope)
	if scope == "mcp" {
		// cap_at: the date a re-mint is due (expires_at slides; see MCP_SESSION_MAX_HOURS).
		writeJSON(w, 200, obj("token", token, "expires_at", expiresAt, "cap_at", isoTime(now.Add(hours(cfg.MCPSessionMaxHours))), "scope", scope))
		return
	}
	writeJSON(w, 200, obj("token", token, "expires_at", expiresAt, "scope", scope))
}
