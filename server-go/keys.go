package main

import (
	"fmt"
	"net/http"
	"strings"

	gossh "golang.org/x/crypto/ssh"
)

// --- SSH keys for Users (4.1.0) ---
// A User logs in to the SSH screen with a public key linked to their account
// here; the SSH username is ignored. One key, one User. The TypeScript server
// never reads this table, so adding it keeps a rollback to 3.0.4 safe.

const userKeysSchemaSQL = `
  CREATE TABLE IF NOT EXISTS user_keys (
    id           INTEGER PRIMARY KEY,
    observer_id  INTEGER NOT NULL,
    public_key   TEXT NOT NULL,
    fingerprint  TEXT NOT NULL UNIQUE,
    label        TEXT,
    added_by     TEXT NOT NULL,
    added_at     TEXT NOT NULL,
    last_used_at TEXT
  );
  CREATE INDEX IF NOT EXISTS user_keys_observer ON user_keys(observer_id);
`

const MAX_KEY_LINE = 16384 // an RSA-16384 key line is ~2.8 KB
const MAX_KEY_LABEL = 100

// parseUserKey reads one OpenSSH public key line (authorized_keys format,
// options allowed). It returns the key without options or comment, its
// SHA256 fingerprint as ssh-keygen prints it, and the comment.
func parseUserKey(line string) (normalized, fingerprint, comment string, err error) {
	pk, comment, _, _, err := gossh.ParseAuthorizedKey([]byte(strings.TrimSpace(line)))
	if err != nil {
		return "", "", "", err
	}
	if _, isCert := pk.(*gossh.Certificate); isCert {
		return "", "", "", errCertKey
	}
	return strings.TrimSpace(string(gossh.MarshalAuthorizedKey(pk))), gossh.FingerprintSHA256(pk), comment, nil
}

type keyErr string

func (e keyErr) Error() string { return string(e) }

const errCertKey = keyErr("certificates aren't supported; paste the plain public key")

// keyJSON is how a key appears on /keys and in the Admin Console.
func keyJSON(k Row) Row {
	typ := ""
	if f := strings.Fields(k.Str("public_key")); len(f) > 0 {
		typ = f[0]
	}
	return obj("id", k.Get("id"), "type", typ, "fingerprint", k.Get("fingerprint"), "label", k.Get("label"),
		"added_by", k.Get("added_by"), "added_at", k.Get("added_at"), "last_used_at", k.Get("last_used_at"))
}

func keysOf(observerID any) []Row {
	out := []Row{}
	for _, k := range mustRows("SELECT * FROM user_keys WHERE observer_id = ? ORDER BY id", observerID) {
		out = append(out, keyJSON(k))
	}
	return out
}

const maxKeysPerUser = 10

// linkKey links a pasted public key to a User. A key already linked to
// anyone, or one a Bot registered, is refused (409).
func linkKey(observerID any, line any, label any, addedBy string) (status int, body Row) {
	s, _ := line.(string)
	if strings.TrimSpace(s) == "" {
		return 400, obj("error", "public_key must be an OpenSSH public key line")
	}
	if len(s) > MAX_KEY_LINE {
		return 400, obj("error", "public_key is too long")
	}
	if !optString(label, MAX_KEY_LABEL, false) {
		return 400, obj("error", "label must be at most 100 chars")
	}
	normalized, fp, comment, err := parseUserKey(s)
	if err != nil {
		return 400, obj("error", "Not an OpenSSH public key: "+err.Error())
	}
	if existing := mustRow("SELECT observer_id = ? AS mine FROM user_keys WHERE fingerprint = ?", observerID, fp); existing != nil {
		if existing.Int("mine") == 1 {
			return 409, obj("error", "That key is already linked to this account")
		}
		return 409, obj("error", "That key is already linked to another account")
	}
	if mustRow("SELECT COUNT(*) AS n FROM user_keys WHERE observer_id = ?", observerID).Int("n") >= maxKeysPerUser {
		return 409, obj("error", fmt.Sprintf("An account can have at most %d SSH keys; remove one first", maxKeysPerUser))
	}
	// Bots are identified by their Ed25519 key, fingerprinted differently.
	if botFp, err := computeFingerprint(normalized); err == nil && mustRow("SELECT 1 FROM clients WHERE fingerprint = ?", botFp) != nil {
		return 409, obj("error", "That key belongs to a Bot")
	}
	lbl := label
	if nullish(lbl) || lbl == "" {
		lbl = nil
		if comment != "" {
			c := []rune(comment)
			lbl = string(c[:min(len(c), MAX_KEY_LABEL)])
		}
	}
	_, id := mustExec("INSERT INTO user_keys (observer_id, public_key, fingerprint, label, added_by, added_at) VALUES (?, ?, ?, ?, ?, ?)",
		observerID, normalized, fp, lbl, addedBy, nowISO())
	return 201, obj("key", keyJSON(mustRow("SELECT * FROM user_keys WHERE id = ?", id)))
}

// unlinkKey removes one of a User's keys and ends the SSH sessions that
// logged in with it. The returned row is nil when there's no such key.
func unlinkKey(observerID, keyID any) Row {
	k := mustRow("SELECT * FROM user_keys WHERE id = ? AND observer_id = ?", keyID, observerID)
	if k == nil {
		return nil
	}
	mustExec("DELETE FROM user_keys WHERE id = ?", k.Get("id"))
	sshKick(0, k.Str("fingerprint"), "this SSH key was removed from your account")
	return k
}

func keyIdParam(v string) (any, bool) {
	f, ok := jsParseInt(v)
	if !ok || !isFinite(f) {
		return nil, false
	}
	return sqlArg(f), true
}

// --- A User's own keys ---

type keysPageData struct {
	Nonce   string
	SSHPort int
}

var keysTmpl = mustPage("keys.html")

// GET /keys — the User's SSH keys page.
func handleKeysPage(w http.ResponseWriter, r *http.Request) {
	writeHTML(w, 200, renderPage(keysTmpl, keysPageData{Nonce: st(r).cspNonce, SSHPort: sshShownPort()}))
}

// GET /keys/data
func handleKeysData(w http.ResponseWriter, r *http.Request) {
	o := st(r).observer
	writeJSON(w, 200, obj("username", o.Get("username"), "keys", keysOf(o.Get("observer_id")), "ssh_port", sshShownPort()))
}

// POST /keys {public_key, label?}
func handleKeysAdd(w http.ResponseWriter, r *http.Request) {
	// Failed adds share the login limiter, so the form can't be used to probe
	// which keys are linked to someone.
	if checkAuthRateLimit(w, r) {
		return
	}
	body, ok := parseJsonBody(w, r)
	if !ok {
		return
	}
	o := st(r).observer
	status, resp := linkKey(o.Get("observer_id"), jsGet(body, "public_key"), jsGet(body, "label"), o.Str("username"))
	if status != 201 {
		recordAuthFailure(r)
	}
	if status == 201 {
		k := resp.Get("key").(Row)
		logEvent("ssh_key.added", "username", o.Get("username"), "fingerprint", k.Get("fingerprint"), "type", k.Get("type"), "added_by", o.Get("username"), "ip", getClientIP(r))
	}
	writeJSON(w, status, resp)
}

// DELETE /keys/:id — one of the caller's own keys.
func handleKeysDelete(w http.ResponseWriter, r *http.Request) {
	o := st(r).observer
	id, ok := keyIdParam(r.PathValue("id"))
	var k Row
	if ok {
		k = unlinkKey(o.Get("observer_id"), id)
	}
	if k == nil {
		errJSON(w, 404, "Key not found")
		return
	}
	logEvent("ssh_key.removed", "username", o.Get("username"), "fingerprint", k.Get("fingerprint"), "removed_by", o.Get("username"), "ip", getClientIP(r))
	writeJSON(w, 200, obj("removed", true, "id", k.Get("id")))
}

// --- Admin: any User's keys ---

// GET /admin/observers/key-counts — {counts: {observer_id: n}} for the
// Users table.
func handleAdminKeyCounts(w http.ResponseWriter, r *http.Request) {
	counts := obj()
	for _, c := range mustRows("SELECT observer_id, COUNT(*) AS n FROM user_keys GROUP BY observer_id ORDER BY observer_id") {
		counts.Set(c.Str("observer_id"), c.Get("n"))
	}
	writeJSON(w, 200, obj("counts", counts))
}

// adminKeyTarget is the User in /admin/observers/:id/keys, or a written 4xx.
func adminKeyTarget(w http.ResponseWriter, r *http.Request) Row {
	id, ok := observerIdParam(w, r)
	if !ok {
		return nil
	}
	o := mustRow("SELECT id, username FROM observers WHERE id = ?", id)
	if o == nil {
		errJSON(w, 404, "Observer not found")
	}
	return o
}

// GET /admin/observers/:id/keys
func handleAdminKeys(w http.ResponseWriter, r *http.Request) {
	if o := adminKeyTarget(w, r); o != nil {
		writeJSON(w, 200, obj("username", o.Get("username"), "keys", keysOf(o.Get("id"))))
	}
}

// POST /admin/observers/:id/keys {public_key, label?}
func handleAdminKeysAdd(w http.ResponseWriter, r *http.Request) {
	o := adminKeyTarget(w, r)
	if o == nil {
		return
	}
	body, ok := parseJsonBody(w, r)
	if !ok {
		return
	}
	admin := st(r).adminUsername
	status, resp := linkKey(o.Get("id"), jsGet(body, "public_key"), jsGet(body, "label"), admin)
	if status == 201 {
		k := resp.Get("key").(Row)
		logEvent("ssh_key.added", "username", o.Get("username"), "fingerprint", k.Get("fingerprint"), "type", k.Get("type"), "added_by", admin, "admin_session_id", adminSid(r), "ip", getClientIP(r))
	}
	writeJSON(w, status, resp)
}

// DELETE /admin/observers/:id/keys/:keyId
func handleAdminKeysDelete(w http.ResponseWriter, r *http.Request) {
	o := adminKeyTarget(w, r)
	if o == nil {
		return
	}
	id, ok := keyIdParam(r.PathValue("keyId"))
	var k Row
	if ok {
		k = unlinkKey(o.Get("id"), id)
	}
	if k == nil {
		errJSON(w, 404, "Key not found")
		return
	}
	admin := st(r).adminUsername
	logEvent("ssh_key.removed", "username", o.Get("username"), "fingerprint", k.Get("fingerprint"), "removed_by", admin, "admin_session_id", adminSid(r), "ip", getClientIP(r))
	writeJSON(w, 200, obj("removed", true, "id", k.Get("id")))
}

// sshShownPort is the port in the connect command on /keys: 0 when SSH is off.
func sshShownPort() int {
	if cfg.SSHPort == 0 {
		return 0
	}
	return cfg.SSHPublicPort
}
