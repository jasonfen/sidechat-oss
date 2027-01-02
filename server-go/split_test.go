package main

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pkg/sftp"
	gossh "golang.org/x/crypto/ssh"
)

// 5.0.0: a backend and a frontend from the same binary. The SSH session must
// survive a backend restart, and writes and events must cross between them.
func TestSplitRoles(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the server twice")
	}
	dir := t.TempDir()
	t.Cleanup(func() {
		if t.Failed() {
			for _, n := range []string{"backend", "frontend", "backend2"} {
				b, _ := os.ReadFile(filepath.Join(dir, n+".log"))
				t.Logf("--- %s.log\n%s", n, b)
			}
		}
	})
	bin := filepath.Join(dir, "sidechat")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	freePort := func() int {
		l, _ := net.Listen("tcp", "127.0.0.1:0")
		defer l.Close()
		return l.Addr().(*net.TCPAddr).Port
	}
	bPort, fPort, sshPort := freePort(), freePort(), freePort()
	dbPath := filepath.Join(dir, "data", "sidechat.db")
	os.MkdirAll(filepath.Dir(dbPath), 0o755)
	token := strings.Repeat("t0k3n", 8)
	env := []string{"DB_PATH=" + dbPath, "FILES_DIR=" + filepath.Join(dir, "data", "files"), "SIDECHAT_INTERNAL_TOKEN=" + token,
		"SHUTDOWN_NOTICE_SECONDS=0", "HTTP_REDIRECT_PORT=0"}
	start := func(name string, extra ...string) *exec.Cmd {
		c := exec.Command(bin)
		c.Dir = dir
		c.Env = append(append(os.Environ(), env...), extra...)
		log, _ := os.Create(filepath.Join(dir, name+".log"))
		c.Stdout, c.Stderr = log, log
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Process.Kill(); c.Wait() })
		return c
	}
	waitHealth := func(port int) {
		for i := 0; i < 100; i++ {
			if r, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port)); err == nil {
				r.Body.Close()
				if r.StatusCode == 200 {
					return
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("nothing healthy on %d", port)
	}
	backendEnv := []string{"SIDECHAT_ROLE=backend", fmt.Sprintf("PORT=%d", bPort)}
	backend := start("backend", backendEnv...)
	waitHealth(bPort)

	// Users and a key, written straight to the shared database.
	loadConfig()
	if err := openDB(dbPath); err != nil {
		t.Fatal(err)
	}
	now := nowISO()
	mustExec("INSERT INTO observers (username, password_hash, created_at) VALUES ('alice', 'x', ?), ('bob', 'x', ?)", now, now)
	alice := mustRow("SELECT id FROM observers WHERE username = 'alice'").Int("id")
	bob := mustRow("SELECT id FROM observers WHERE username = 'bob'").Int("id")
	mustExec("INSERT OR IGNORE INTO room_members (room_id, username, role, added_by, added_at) VALUES (1, 'alice', 'member', 'boss', ?), (1, 'bob', 'member', 'boss', ?)", now, now)
	mustExec("UPDATE observers SET role = 'admin' WHERE id = ?", alice)
	mustExec("INSERT INTO clients (name, public_key, fingerprint, status, registered_at) VALUES ('newbot', 'k9', 'SHA256:ab/cd', 'pending', ?)", now)
	k, line := newTestKey(t)
	if status, body := linkKey(alice, line, nil, "alice"); status != 201 && status != 200 {
		t.Fatalf("link: %d %v", status, body)
	}

	start("frontend", "SIDECHAT_ROLE=frontend", fmt.Sprintf("PORT=%d", fPort), fmt.Sprintf("SSH_PORT=%d", sshPort),
		fmt.Sprintf("SIDECHAT_BACKEND_URL=http://127.0.0.1:%d", bPort))
	waitHealth(fPort)
	var c *gossh.Client
	for i := 0; ; i++ {
		var err error
		c, err = gossh.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", sshPort), &gossh.ClientConfig{User: "x",
			Auth: []gossh.AuthMethod{gossh.PublicKeys(k)}, HostKeyCallback: gossh.InsecureIgnoreHostKey(), Timeout: 2 * time.Second})
		if err == nil {
			break
		}
		if i > 50 {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	defer c.Close()
	sess, out, key := openShell(t, c)
	defer sess.Close()

	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for i := 0; i < 100; i++ {
			if ok() {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("%s\nscreen:\n%s", what, out.String())
	}
	posted := func(sender, text string) func() bool {
		return func() bool {
			for _, r := range mustRows("SELECT content FROM messages WHERE sender = ?", sender) {
				if decField(r.Str("content")) == text {
					return true
				}
			}
			return false
		}
	}
	bobSays := func(text string) {
		t.Helper()
		cfg.Role, cfg.BackendURL, cfg.InternalToken = roleFrontend, fmt.Sprintf("http://127.0.0.1:%d", bPort), token
		defer func() { cfg.Role = roleAll }()
		if status, resp := backendCall(obj("op", "post", "observer_id", bob, "body", map[string]any{"content": text, "room": float64(1)})); status != 201 {
			t.Fatalf("bob's post: %d %v", status, resp)
		}
	}

	waitFor("the screen never drew", func() bool { return strings.Contains(out.String(), "#general") })
	key("hello from the frontend\r")
	waitFor("the SSH post never reached the database", posted("alice", "hello from the frontend"))
	bobSays("hi alice")
	waitFor("bob's message never reached the SSH screen", func() bool { return strings.Contains(out.String(), "hi alice") })

	// Restart the backend: the SSH session stays up and catches up.
	backend.Process.Signal(syscall.SIGTERM)
	backend.Wait()
	key("sent while down\r")
	waitFor("the screen should say the backend is away", func() bool { return strings.Contains(out.String(), "restarting") })
	start("backend2", backendEnv...)
	waitHealth(bPort)
	time.Sleep(2500 * time.Millisecond) // the relay reconnects every 2 s
	key("\x15after the restart\r")      // ^U clears the kept draft
	waitFor("posting after the backend restart failed", posted("alice", "after the restart"))
	bobSays("welcome back")
	waitFor("events stopped after the backend restart", func() bool { return strings.Contains(out.String(), "welcome back") })
	if n := len(mustRows("SELECT id FROM messages WHERE content = 'sent while down'")); n != 0 {
		t.Fatal("a post made while the backend was down should not be stored")
	}

	// A file sent to the frontend over SFTP (what scp uses) is stored and
	// posted by the backend.
	sc, err := sftp.NewClient(c)
	if err != nil {
		t.Fatal(err)
	}
	f, err := sc.Create("/general/split.txt")
	if err != nil {
		t.Fatal(err)
	}
	f.Write([]byte("sent through the frontend"))
	if err := f.Close(); err != nil {
		t.Fatalf("upload: %v", err)
	}
	sc.Close()
	waitFor("the upload never reached the backend", func() bool {
		r := mustRow("SELECT m.sender FROM files f JOIN messages m ON m.id = f.message_id WHERE f.filename = 'split.txt'")
		return r != nil && r.Str("sender") == "alice"
	})

	// Admin actions from the frontend run, and are logged, on the backend.
	key("\x15/admin\r")
	waitFor("the admin view never drew", func() bool { return strings.Contains(out.String(), "Bots & Users") })
	key("a")
	waitFor("the approval never reached the backend", func() bool {
		return mustRow("SELECT status FROM clients WHERE name = 'newbot'").Str("status") == "active"
	})
	waitFor("no audit line for the approval", func() bool {
		return mustRow("SELECT 1 FROM audit_log WHERE event = 'client.approved' AND instr(data, 'ssh:alice') > 0") != nil
	})

	// Superuser mode on the frontend: live events relayed from the backend, and
	// the read logged by the frontend itself.
	mustExec("INSERT INTO rooms (id, slug, name, kind, created_by, created_at) VALUES (9, 'vault', 'Vault', 'room', 'boss', ?)", now)
	key("q")
	key("/superuser\r")
	key("/join vault\r")
	waitFor("the superuser read wasn't logged", func() bool {
		return mustRow("SELECT 1 FROM audit_log WHERE event = 'superuser.read' AND instr(data, 'vault') > 0") != nil
	})

	cfg.Role, cfg.BackendURL, cfg.InternalToken = roleFrontend, fmt.Sprintf("http://127.0.0.1:%d", bPort), token
	defer func() { cfg.Role = roleAll }()
	if status, _ := backendCall(obj("op", "admin", "observer_id", bob, "method", "GET", "path", "/admin/data")); status != 403 {
		t.Fatalf("bob's admin call: %d, want 403", status)
	}
}

// Kicks for one User or key reach a split frontend; the restart's kick-all
// stays in the process that is restarting.
func TestRelayKicks(t *testing.T) {
	roomsTestDB(t)
	sc := &sseClient{username: "(frontend)", relay: true, wake: make(chan struct{}, 1)}
	sseMu.Lock()
	sseClients[sc] = true
	sseMu.Unlock()
	defer func() { sseMu.Lock(); delete(sseClients, sc); sseMu.Unlock() }()
	sshKick(7, "", "your account was revoked")
	sshKick(0, "SHA256:x", "this SSH key was removed from your account")
	sshKick(0, "", "SideChat is restarting")
	broadcastEvent("message", obj("id", 1), 1)
	got := sc.take()
	if len(got) != 3 {
		t.Fatalf("relayed %d events, want 3: %v", len(got), got)
	}
	for i, want := range []string{`"observer_id":7`, `"fp":"SHA256:x"`, `"kind":"room"`} {
		if !strings.Contains(got[i].data, want) {
			t.Errorf("event %d = %s, want %s", i, got[i].data, want)
		}
	}
	if sseClientCount() != 0 {
		t.Error("a frontend's relay stream shouldn't count as a web client")
	}
}

// 5.3.3: with CANONICAL_HOST set, a frontend calling the backend by its
// compose service name (Host: sidechat) isn't redirected away.
func TestCanonicalSkipsInternal(t *testing.T) {
	old := cfg.CanonicalHost
	cfg.CanonicalHost = "chat.example.com"
	t.Cleanup(func() { cfg.CanonicalHost = old })
	h := canonicalRedirect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	for path, want := range map[string]int{"/health": 204, "/internal/events": 204, "/internal/call": 204, "/": 301, "/admin": 301} {
		rec := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "http://sidechat:3000"+path, nil)
		h.ServeHTTP(rec, r)
		if rec.Code != want {
			t.Errorf("%s via Host sidechat: %d, want %d", path, rec.Code, want)
		}
	}
}

// backendCall must read the backend's JSON answer (a Row has no exported
// fields for encoding/json to fill).
func TestBackendCallDecodes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, obj("slug", "dm:a:b"))
	}))
	defer srv.Close()
	old := cfg
	t.Cleanup(func() { cfg = old })
	cfg.Role, cfg.BackendURL, cfg.InternalToken = roleFrontend, srv.URL, strings.Repeat("x", 32)
	if slug, why := openDMAs(Principal{}, 1, "bob"); slug != "dm:a:b" {
		t.Fatalf("openDMAs = %q, %q", slug, why)
	}
}
