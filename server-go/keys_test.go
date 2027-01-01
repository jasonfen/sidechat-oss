package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"
)

func newTestKey(t *testing.T) (gossh.Signer, string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s, strings.TrimSpace(string(gossh.MarshalAuthorizedKey(s.PublicKey())))
}

func TestParseUserKey(t *testing.T) {
	s, line := newTestKey(t)
	norm, fp, comment, err := parseUserKey("  " + line + " me@laptop\n")
	if err != nil || norm != line || fp != gossh.FingerprintSHA256(s.PublicKey()) || comment != "me@laptop" {
		t.Fatalf("got %q %q %q %v", norm, fp, comment, err)
	}
	if !strings.HasPrefix(fp, "SHA256:") {
		t.Errorf("fingerprint %q isn't ssh-keygen's SHA256 form", fp)
	}
	if n, _, _, err := parseUserKey(`command="x",no-pty ` + line); err != nil || n != line {
		t.Errorf("options prefix: %q %v", n, err)
	}
	for _, bad := range []string{"", "hello", "ssh-ed25519", "ssh-ed25519 AAAAnotbase64!!", "ssh-rsa " + strings.Fields(line)[1]} {
		if _, _, _, err := parseUserKey(bad); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
	// A certificate is refused: the plain key is what links.
	cert := &gossh.Certificate{Key: s.PublicKey(), CertType: gossh.UserCert, ValidPrincipals: []string{"me"}, ValidBefore: gossh.CertTimeInfinity}
	if err := cert.SignCert(rand.Reader, s); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := parseUserKey(string(gossh.MarshalAuthorizedKey(cert))); err != errCertKey {
		t.Errorf("certificate: got %v", err)
	}
}

func TestLinkKey(t *testing.T) {
	roomsTestDB(t)
	alice, reader := int64(1), int64(2)
	_, line := newTestKey(t)
	if st, b := linkKey(alice, line+" laptop", nil, "alice"); st != 201 || b.Get("key").(Row).Str("label") != "laptop" {
		t.Fatalf("link: %d %s", st, jsonString(b))
	}
	for _, c := range []struct {
		who  int64
		line any
		want int
		msg  string
	}{
		{alice, line, 409, "already linked to this account"},
		{reader, line + " other-comment", 409, "another account"},
		{alice, "nope", 400, "Not an OpenSSH public key"},
		{alice, 42.0, 400, "public_key must be"},
		{alice, strings.Repeat("a", MAX_KEY_LINE+1), 400, "too long"},
	} {
		if st, b := linkKey(c.who, c.line, nil, "x"); st != c.want || !strings.Contains(b.Str("error"), c.msg) {
			t.Errorf("%v: got %d %s", c.line, st, jsonString(b))
		}
	}
	if st, _ := linkKey(alice, func() string { _, l := newTestKey(t); return l }(), strings.Repeat("x", 101), "alice"); st != 400 {
		t.Errorf("long label: got %d", st)
	}
	// A Bot's key can't become a User's.
	_, botLine := newTestKey(t)
	botFp, _ := computeFingerprint(botLine)
	mustExec("INSERT INTO clients (name, public_key, fingerprint, status, registered_at) VALUES ('kbot', ?, ?, 'active', ?)", botLine+" bot", botFp, nowISO())
	if st, b := linkKey(alice, botLine, nil, "alice"); st != 409 || b.Str("error") != "Key already registered" || b.Str("reason") != "bot_key" || b.Get("bot") != "kbot" {
		t.Errorf("bot key: got %d %s", st, jsonString(b))
	}

	keys := keysOf(alice)
	if len(keys) != 1 {
		t.Fatalf("keysOf(alice) = %s", jsonString(keys))
	}
	id := keys[0].Get("id")
	if unlinkKey(reader, id) != nil {
		t.Error("reader removed alice's key")
	}
	if unlinkKey(alice, id) == nil || len(keysOf(alice)) != 0 {
		t.Error("alice couldn't remove her own key")
	}
}

// The public-key handler, through a real SSH handshake: a linked key of an
// active User gets in; an unknown key, or a revoked User's, is refused.
func TestSSHPublicKeyAuth(t *testing.T) {
	roomsTestDB(t)
	cfg.DBPath = filepath.Join(t.TempDir(), "x.db")
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.SSHPort = l.Addr().(*net.TCPAddr).Port
	l.Close()
	stop := startSSH()
	defer stop()

	known, knownLine := newTestKey(t)
	revoked, revokedLine := newTestKey(t)
	unknown, _ := newTestKey(t)
	if st, _ := linkKey(int64(1), knownLine, nil, "alice"); st != 201 {
		t.Fatal("link alice")
	}
	if st, _ := linkKey(int64(2), revokedLine, nil, "reader"); st != 201 {
		t.Fatal("link reader")
	}
	mustExec("UPDATE observers SET status = 'revoked' WHERE id = 2")

	dial := func(s gossh.Signer) error {
		var c *gossh.Client
		var err error
		for i := 0; i < 50; i++ { // the server may still be starting
			c, err = gossh.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", cfg.SSHPort), &gossh.ClientConfig{
				User: "anything", Auth: []gossh.AuthMethod{gossh.PublicKeys(s), gossh.Password("pw")},
				HostKeyCallback: gossh.InsecureIgnoreHostKey(), Timeout: 2 * time.Second,
			})
			if err == nil || !strings.Contains(err.Error(), "connection refused") {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if err == nil {
			c.Close()
		}
		return err
	}
	if err := dial(known); err != nil {
		t.Errorf("known key refused: %v", err)
	}
	if err := dial(unknown); err != nil {
		t.Errorf("unknown key: want let in to the link screen, got %v", err)
	}
	if err := dial(revoked); err == nil || !strings.Contains(err.Error(), "unable to authenticate") {
		t.Errorf("revoked user's key: want refused, got %v", err)
	}
	if r := mustRow("SELECT last_used_at FROM user_keys WHERE observer_id = 1"); r.Get("last_used_at") != nil {
		t.Error("last_used_at is set only once a session starts, not at the handshake")
	}
}

// The link screen's credential check: wrong passwords and revoked accounts
// don't link, the right password links the session's key, and the third
// failure ends the session.
func TestLinkCheck(t *testing.T) {
	roomsTestDB(t)
	authRateMu.Lock()
	authRateLimit = map[string]*rateRec{}
	authRateMu.Unlock()
	h, err := bunPasswordHash("right-password", 4)
	if err != nil {
		t.Fatal(err)
	}
	mustExec("UPDATE observers SET password_hash = ?", h)
	mustExec("UPDATE observers SET status = 'revoked' WHERE username = 'reader'")
	s, line := newTestKey(t)
	fp := gossh.FingerprintSHA256(s.PublicKey())
	m := &linkModel{keyLine: line, fp: fp, ip: "192.0.2.9"}
	run := func(u, p string) linkResult { return m.check(u, p)().(linkResult) }

	if r := run("reader", "right-password"); r.owner != nil || !strings.Contains(r.err, "revoked") {
		t.Errorf("revoked account: %+v", r)
	}
	if r := run("alice", "wrong"); r.owner != nil || r.quit {
		t.Errorf("wrong password on try 2: %+v", r)
	}
	if mustRow("SELECT 1 FROM user_keys WHERE fingerprint = ?", fp) != nil {
		t.Fatal("key linked without the right password")
	}
	if r := run("alice", "right-password"); r.owner == nil || r.owner.Str("username") != "alice" {
		t.Fatalf("right password: %+v", r)
	}
	if k := mustRow("SELECT observer_id FROM user_keys WHERE fingerprint = ?", fp); k == nil || k.Int("observer_id") != 1 {
		t.Error("key not linked to alice")
	}

	m2 := &linkModel{keyLine: line, fp: fp, ip: "192.0.2.10", tries: maxLinkTries - 1}
	if r := m2.check("alice", "wrong")().(linkResult); !r.quit {
		t.Errorf("last try should disconnect: %+v", r)
	}
}
