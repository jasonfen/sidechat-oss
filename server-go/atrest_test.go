package main

import (
	"bytes"
	"context"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// Encryption at rest end to end: a plaintext DB and file get encrypted on
// start, read back through the normal paths, refuse the wrong key or no key,
// and decrypt back with SIDECHAT_DATA_DECRYPT=1.
func TestDataEncryption(t *testing.T) {
	roomsTestDB(t)
	cfg.FilesDir = t.TempDir()
	t.Cleanup(func() { dataAEAD = nil })
	mustExec("INSERT INTO messages (id, timestamp, sender, content, mentions, room_id) VALUES (1, ?, 'alice', 'hello secret', '[]', 1), (2, ?, 'alice', 'enc1:typed by a person', '[]', 1), (-5, ?, 'alice', 'imported before id 1', '[]', 1)", nowISO(), nowISO(), nowISO())
	mustExec("UPDATE clients SET webhook_secret = 'hook-secret' WHERE name = 'bot1'")
	mustExec("INSERT INTO files (id, filename, stored_name, size, uploader, uploaded_at) VALUES ('f1', 'a.txt', 'f1.txt', 9, 'bot1', ?)", nowISO())
	os.WriteFile(cfg.FilesDir+"/f1.txt", []byte("file body"), 0o600)
	os.WriteFile(cfg.FilesDir+"/orphan.md", []byte("no row for me"), 0o600) // a failed upload's leftover

	key := func(k string) {
		t.Helper()
		t.Setenv("SIDECHAT_DATA_KEY", k)
		if err := loadDataKey(); err != nil {
			t.Fatal(err)
		}
	}
	const k1 = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=" // 32 bytes
	const k2 = "ZmVkY2JhOTg3NjU0MzIxMGZlZGNiYTk4NzY1NDMyMTA="

	// No key: nothing changes.
	if err := prepareDataEncryption(); err != nil || mustRow("SELECT content FROM messages WHERE id = 1").Str("content") != "hello secret" {
		t.Fatalf("keyless start changed data: %v", err)
	}

	mustExec("PRAGMA wal_checkpoint(TRUNCATE)") // plaintext now sits in the main file, as on a long-running server
	key(k1)
	if err := prepareDataEncryption(); err != nil {
		t.Fatal(err)
	}
	dbFile := mustRow("PRAGMA database_list").Str("file")
	raw, _ := os.ReadFile(dbFile)
	wal, _ := os.ReadFile(dbFile + "-wal")
	if len(raw) == 0 || bytes.Contains(append(raw, wal...), []byte("hello secret")) {
		t.Error("plaintext still in the database file after encrypting")
	}
	for _, r := range mustRows("SELECT content FROM messages") {
		if !strings.HasPrefix(r.Str("content"), encPrefix) || strings.Contains(r.Str("content"), "secret") {
			t.Errorf("message stored as %q", r.Str("content"))
		}
	}
	if s := mustRow("SELECT webhook_secret FROM clients WHERE name = 'bot1'").Str("webhook_secret"); !strings.HasPrefix(s, encPrefix) {
		t.Errorf("webhook secret stored as %q", s)
	}
	if b, _ := os.ReadFile(cfg.FilesDir + "/f1.txt"); !bytes.HasPrefix(b, fileMagic) || bytes.Contains(b, []byte("file body")) {
		t.Errorf("file stored as %q", b)
	}
	if b, _ := os.ReadFile(cfg.FilesDir + "/orphan.md"); !bytes.HasPrefix(b, fileMagic) {
		t.Errorf("orphan file left plaintext: %q", b)
	}
	msgs := dbRowsToMessages(mustRows("SELECT " + MSG_COLS + " FROM messages ORDER BY id"))
	if msgs[0].Get("content") != "imported before id 1" || msgs[1].Get("content") != "hello secret" || msgs[2].Get("content") != "enc1:typed by a person" {
		t.Errorf("read back %v / %v / %v", msgs[0].Get("content"), msgs[1].Get("content"), msgs[2].Get("content"))
	}
	if decField(mustRow("SELECT webhook_secret FROM clients WHERE name = 'bot1'").Str("webhook_secret")) != "hook-secret" {
		t.Error("webhook secret does not decrypt")
	}

	// A second start is a no-op, and a new post is stored encrypted.
	if n, _ := recodeData(true); n != 0 {
		t.Errorf("second pass re-encrypted %d values", n)
	}
	if encField("x") == encField("x") {
		t.Error("same plaintext gave the same ciphertext")
	}

	// Download decrypts.
	req := httptest.NewRequest("GET", "/files/f1/download", nil)
	req.SetPathValue("id", "f1")
	req = req.WithContext(context.WithValue(req.Context(), ctxKey{}, &reqState{client: mustRow("SELECT * FROM clients WHERE name = 'bot1'")}))
	rec := httptest.NewRecorder()
	handleFilesDownload(rec, req)
	if rec.Body.String() != "file body" {
		t.Errorf("download got %d %q", rec.Code, rec.Body.String())
	}

	// Wrong key and no key both refuse to start.
	key(k2)
	if err := prepareDataEncryption(); err == nil {
		t.Error("wrong key accepted")
	}
	t.Setenv("SIDECHAT_DATA_KEY", "")
	loadDataKey()
	if err := prepareDataEncryption(); err == nil {
		t.Error("encrypted DB started without a key")
	}

	// The way back.
	key(k1)
	t.Setenv("SIDECHAT_DATA_DECRYPT", "1")
	if err := prepareDataEncryption(); err != nil {
		t.Fatal(err)
	}
	if dataAEAD != nil || mustRow("SELECT content FROM messages WHERE id = 1").Str("content") != "hello secret" ||
		mustRow("SELECT content FROM messages WHERE id = 2").Str("content") != "enc1:typed by a person" {
		t.Error("decrypt switch did not restore plaintext")
	}
	if b, _ := os.ReadFile(cfg.FilesDir + "/f1.txt"); string(b) != "file body" {
		t.Errorf("file after decrypt: %q", b)
	}
	if mustRow("SELECT 1 FROM settings WHERE key = ?", dataKeyCheckKey) != nil {
		t.Error("key check left behind")
	}

	t.Setenv("SIDECHAT_DATA_KEY", "too-short")
	if loadDataKey() == nil {
		t.Error("bad key accepted")
	}
}

func TestSSHNoSHA1(t *testing.T) {
	c := sshServerConfig()
	all := strings.Join(append(append(c.KeyExchanges, c.MACs...), c.PublicKeyAuthAlgorithms...), " ")
	for _, bad := range []string{"sha1", " ssh-rsa "} {
		if strings.Contains(" "+all+" ", bad) {
			t.Errorf("offers %q: %s", bad, all)
		}
	}
	for _, good := range []string{"mlkem768x25519-sha256", "rsa-sha2-256", "ssh-ed25519", "hmac-sha2-256-etm@openssh.com"} {
		if !strings.Contains(all, good) {
			t.Errorf("missing %s", good)
		}
	}
}
