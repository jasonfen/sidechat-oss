package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	gossh "golang.org/x/crypto/ssh"
)

// Regression tests for the 2026-12-29 review's confirmed bugs.

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func testSSHServer(t *testing.T) func(signers ...gossh.Signer) *gossh.Client {
	roomsTestDB(t)
	cfg.DBPath = filepath.Join(t.TempDir(), "x.db")
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	cfg.SSHPort = l.Addr().(*net.TCPAddr).Port
	l.Close()
	stop := startSSH()
	t.Cleanup(stop)
	return func(signers ...gossh.Signer) *gossh.Client {
		for i := 0; ; i++ {
			c, err := gossh.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", cfg.SSHPort), &gossh.ClientConfig{
				User: "x", Auth: []gossh.AuthMethod{gossh.PublicKeys(signers...)},
				HostKeyCallback: func(_ string, _ net.Addr, key gossh.PublicKey) error {
					lastHostFP = gossh.FingerprintSHA256(key)
					return nil
				}, Timeout: 2 * time.Second})
			if err == nil {
				return c
			}
			if i > 50 {
				t.Fatal(err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

func openShell(t *testing.T, c *gossh.Client) (*gossh.Session, *syncBuf, func(string)) {
	s, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	out := &syncBuf{}
	s.Stdout, s.Stderr = out, out
	in, _ := s.StdinPipe()
	if err := s.RequestPty("xterm-256color", 24, 100, gossh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	if err := s.Shell(); err != nil {
		t.Fatal(err)
	}
	return s, out, func(k string) { in.Write([]byte(k)) }
}

var lastHostFP string // the host key the last test client was shown

func hubCount() int { sseMu.Lock(); defer sseMu.Unlock(); return len(sseClients) }

// Several sessions on one connection (ControlMaster): quitting each must free
// its slot and hub subscription without waiting for the connection to close.
func TestSSHSessionsOnOneConnection(t *testing.T) {
	sshHostFP = ""
	dial := testSSHServer(t)
	k, line := newTestKey(t)
	linkKey(int64(1), line, nil, "alice")
	c := dial(k)
	defer c.Close()
	if sshHostFP == "" || sshHostFP != lastHostFP {
		t.Fatalf("host key fingerprint %q, client saw %q", sshHostFP, lastHostFP)
	}
	for i := 1; i <= 6; i++ {
		s, out, key := openShell(t, c)
		time.Sleep(300 * time.Millisecond)
		if strings.Contains(out.String(), "already have") {
			t.Fatalf("session %d refused as over the cap", i)
		}
		key("\x03")
		done := make(chan struct{})
		go func() { s.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatalf("session %d didn't end", i)
		}
		time.Sleep(50 * time.Millisecond)
		if n := sshLiveCountFor(1); n != 0 {
			t.Fatalf("after session %d: %d live sessions left", i, n)
		}
	}
	if n := hubCount(); n != 0 {
		t.Fatalf("%d hub subscriptions left", n)
	}
}

// Link screens are capped across the server.
func TestLinkScreensCapped(t *testing.T) {
	dial := testSSHServer(t)
	k, _ := newTestKey(t)
	c := dial(k)
	defer c.Close()
	var outs []*syncBuf
	for i := 0; i <= maxLinkScreens; i++ {
		_, out, _ := openShell(t, c)
		outs = append(outs, out)
	}
	refused := 0
	for i := 0; i < 50 && refused == 0; i++ { // sessions start concurrently: any one of them may be the extra
		time.Sleep(100 * time.Millisecond)
		for _, o := range outs {
			if strings.Contains(o.String(), "too many people are linking") {
				refused++
			}
		}
	}
	if refused != 1 {
		t.Fatalf("%d of %d link screens refused, want 1", refused, maxLinkScreens+1)
	}
	sshMu.Lock()
	n := len(sshLinks)
	sshMu.Unlock()
	if n != maxLinkScreens {
		t.Fatalf("tracked link screens = %d, want %d", n, maxLinkScreens)
	}
}

// The link screen times out.
func TestLinkScreenTimesOut(t *testing.T) {
	m := &linkModel{}
	if _, cmd := m.Update(linkTimeout{}); cmd == nil || !m.finished {
		t.Fatal("timeout should end the link screen")
	}
	m = &linkModel{busy: true}
	if _, cmd := m.Update(linkTimeout{}); cmd != nil || m.finished {
		t.Fatal("a check in progress shouldn't be cut off")
	}
}

// Ctrl+V must not run the server-side clipboard read.
func TestCtrlVDoesNotReadServerClipboard(t *testing.T) {
	roomsTestDB(t)
	m := newTUI(1, "alice")
	defer m.close()
	m.Init()
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	if _, cmd := m.Update(tea.KeyPressMsg{Code: 'v', Mod: tea.ModCtrl}); cmd != nil {
		if msg := cmd(); msg != nil && strings.Contains(fmt.Sprintf("%T", msg), "paste") {
			t.Fatalf("ctrl+v ran a clipboard read: %T", msg)
		}
	}
	lm := newLinkModel(nil, mustTestPub(t), "fp", "ip")
	if lm.user.KeyMap.Paste.Enabled() || lm.pass.KeyMap.Paste.Enabled() {
		t.Fatal("link inputs still bind ctrl+v")
	}
}

func mustTestPub(t *testing.T) gossh.PublicKey {
	s, _ := newTestKey(t)
	return s.PublicKey()
}

// Revoking a User deletes their SSH keys, so re-creating the name later
// doesn't revive them.
func TestRevokeDeletesKeys(t *testing.T) {
	roomsTestDB(t)
	_, line := newTestKey(t)
	if status, _ := linkKey(int64(1), line, nil, "alice"); status != 201 {
		t.Fatal("link failed")
	}
	r := httptest.NewRequest("POST", "/admin/observers/1/revoke", nil)
	r.SetPathValue("id", "1")
	r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, &reqState{adminUsername: "boss"}))
	w := httptest.NewRecorder()
	handleObserverRevoke(w, r)
	if w.Code != 200 {
		t.Fatalf("revoke: %d %s", w.Code, w.Body.String())
	}
	if n := mustRow("SELECT COUNT(*) AS n FROM user_keys WHERE observer_id = 1").Int("n"); n != 0 {
		t.Fatalf("%d keys left after revoke", n)
	}
}

// 4.9.1: the server pings a chat session's connection, and drops a client
// that stops answering.
func TestSSHKeepAlive(t *testing.T) {
	ev, wait, misses := sshKeepAliveEvery, sshKeepAliveWait, sshKeepAliveMisses
	sshKeepAliveEvery, sshKeepAliveWait, sshKeepAliveMisses = 100*time.Millisecond, 100*time.Millisecond, 3
	t.Cleanup(func() { sshKeepAliveEvery, sshKeepAliveWait, sshKeepAliveMisses = ev, wait, misses })
	testSSHServer(t)
	k, line := newTestKey(t)
	linkKey(int64(1), line, nil, "alice")

	dial := func(answer bool) (gossh.Conn, chan int) {
		nc, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", cfg.SSHPort))
		if err != nil {
			t.Fatal(err)
		}
		conn, chans, reqs, err := gossh.NewClientConn(nc, "x", &gossh.ClientConfig{User: "x",
			Auth: []gossh.AuthMethod{gossh.PublicKeys(k)}, HostKeyCallback: gossh.InsecureIgnoreHostKey()})
		if err != nil {
			t.Fatal(err)
		}
		pings := make(chan int, 100)
		go func() {
			n := 0
			for r := range reqs {
				if r.Type == "keepalive@openssh.com" {
					n++
					pings <- n
					if answer {
						r.Reply(false, nil) // what OpenSSH does
					}
				}
			}
			close(pings)
		}()
		c := gossh.NewClient(conn, chans, nil)
		s, _ := c.NewSession()
		s.RequestPty("xterm-256color", 24, 100, gossh.TerminalModes{})
		s.Shell()
		return conn, pings
	}

	live, pings := dial(true)
	defer live.Close()
	for i := 0; i < 5; i++ {
		select {
		case <-pings:
		case <-time.After(2 * time.Second):
			t.Fatalf("only %d pings arrived", i)
		}
	}

	dead, deadPings := dial(false)
	defer dead.Close()
	closed := make(chan struct{})
	go func() { dead.Wait(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("a client that never answers pings should be disconnected")
	}
	// One ping on the wire: x/crypto sends the next only after a reply, and
	// the misses are counted by time.
	if n := len(deadPings); n < 1 {
		t.Fatal("the silent client was never pinged")
	}
	select {
	case _, ok := <-pings:
		if !ok {
			t.Fatal("the answering client was disconnected too")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the answering client stopped getting pings")
	}
}
