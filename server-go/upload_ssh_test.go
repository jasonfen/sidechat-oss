package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	gossh "golang.org/x/crypto/ssh"
)

// 5.2.0: `scp file host:room` posts the file in that room, over both the
// SFTP (default) and the old scp (-O) protocol.
func TestSCPUpload(t *testing.T) {
	if _, err := exec.LookPath("scp"); err != nil {
		t.Skip("no scp client")
	}
	dial := testSSHServer(t)
	_ = dial
	cfg.FilesDir = t.TempDir()
	dir := t.TempDir()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	blk, _ := gossh.MarshalPrivateKey(priv, "")
	keyFile := filepath.Join(dir, "id")
	os.WriteFile(keyFile, pem.EncodeToMemory(blk), 0o600)
	signer, _ := gossh.NewSignerFromKey(priv)
	linkKey(1, strings.TrimSpace(string(gossh.MarshalAuthorizedKey(signer.PublicKey()))), nil, "alice")
	mustExec("INSERT OR IGNORE INTO room_members (room_id, username, role, added_by, added_at) VALUES (1, 'alice', 'member', 'boss', ?)", nowISO())
	src := filepath.Join(dir, "notes.md")
	os.WriteFile(src, []byte("# hello from scp\n"), 0o600)

	scp := func(extra ...string) (string, error) {
		args := append([]string{"-q", "-i", keyFile, "-P", fmt.Sprint(cfg.SSHPort), "-o", "StrictHostKeyChecking=no",
			"-o", "UserKnownHostsFile=/dev/null", "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes"}, extra...)
		out, err := exec.Command("scp", args...).CombinedOutput()
		return string(out), err
	}
	lastFile := func() Row {
		return mustRow(`SELECT f.filename, f.uploader, r.slug, m.content, m.sender FROM files f JOIN messages m ON m.id = f.message_id
			JOIN rooms r ON r.id = m.room_id ORDER BY f.uploaded_at DESC, f.rowid DESC LIMIT 1`)
	}
	for _, mode := range [][]string{nil, {"-O"}} {
		out, err := scp(append(mode, src, "x@127.0.0.1:general")...)
		if err != nil {
			t.Fatalf("scp %v: %v\n%s", mode, err, out)
		}
		f := lastFile()
		if f == nil || f.Str("filename") != "notes.md" || f.Str("slug") != "general" || f.Str("sender") != "alice" || decField(f.Str("content")) != "notes.md" {
			t.Fatalf("scp %v: file not posted in general: %v", mode, f)
		}
	}
	// sftp's put into a room folder, and its listing of the rooms.
	batch := filepath.Join(dir, "batch")
	os.WriteFile(batch, []byte("ls\nput "+src+" general/\n"), 0o600)
	out, err := exec.Command("sftp", "-b", batch, "-i", keyFile, "-P", fmt.Sprint(cfg.SSHPort), "-o", "StrictHostKeyChecking=no",
		"-o", "UserKnownHostsFile=/dev/null", "-o", "IdentitiesOnly=yes", "x@127.0.0.1").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "general") {
		t.Fatalf("sftp put: %v\n%s", err, out)
	}
	if n := mustRow("SELECT COUNT(*) AS n FROM files WHERE message_id IS NOT NULL").Int("n"); n != 3 {
		t.Fatalf("%d files posted after scp, scp -O and sftp put, want 3", n)
	}
	// A DM is opened on the first upload.
	mustExec("INSERT INTO observers (username, password_hash, status, created_at) VALUES ('bob', 'x', 'active', ?)", nowISO())
	if out, err := scp(src, "x@127.0.0.1:@bob"); err != nil {
		t.Fatalf("scp to @bob: %v\n%s", err, out)
	}
	if f := lastFile(); f == nil || !strings.HasPrefix(f.Str("slug"), "dm:") {
		t.Fatalf("file not posted in the DM: %v", f)
	}
	// A room alice isn't in is refused, over both protocols, and stores nothing.
	mustExec("INSERT INTO rooms (slug, name, kind, created_by, created_at) VALUES ('secret', 'secret', 'room', 'boss', ?)", nowISO())
	n := mustRow("SELECT COUNT(*) AS n FROM files").Int("n")
	for _, mode := range [][]string{nil, {"-O"}} {
		if out, err := scp(append(mode, src, "x@127.0.0.1:secret")...); err == nil {
			t.Fatalf("scp %v into a room alice isn't in worked: %s", mode, out)
		}
	}
	if m := mustRow("SELECT COUNT(*) AS n FROM files").Int("n"); m != n {
		t.Fatalf("a refused upload left %d file rows", m-n)
	}
	// An unlinked key is told how to link it.
	_, priv2, _ := ed25519.GenerateKey(rand.Reader)
	blk2, _ := gossh.MarshalPrivateKey(priv2, "")
	os.WriteFile(keyFile, pem.EncodeToMemory(blk2), 0o600)
	if out, err := scp(src, "x@127.0.0.1:general"); err == nil || !strings.Contains(out, "isn't linked") {
		t.Fatalf("unlinked key: err=%v out=%q", err, out)
	}
	os.WriteFile(keyFile, pem.EncodeToMemory(blk), 0o600)
	// Nothing can be read back.
	if out, err := scp("x@127.0.0.1:general/notes.md", filepath.Join(dir, "back")); err == nil {
		t.Fatalf("download worked: %s", out)
	}
}
