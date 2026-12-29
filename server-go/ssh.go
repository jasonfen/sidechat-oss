package main

import (
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/ssh"
	"charm.land/wish/v2"
	"charm.land/wish/v2/activeterm"
	bm "charm.land/wish/v2/bubbletea"
	"charm.land/wish/v2/logging"
	wishrecover "charm.land/wish/v2/recover"
	gossh "golang.org/x/crypto/ssh"
)

// --- SSH screen (4.1.0) ---
// A wish server in the same process: a User logs in with a public key linked
// on /keys (the SSH username is ignored) and gets the chat as a terminal
// screen (tui.go), fed by the same hub as /events. Same rules as the web
// page; admin actions and superuser mode stay web-only.

// sshPrincipal is the SSH User as the hub and room rules see them: never in
// superuser mode, and nobody once the account is revoked.
func sshPrincipal(observerID int64) Principal {
	o := mustRow("SELECT username, role FROM observers WHERE id = ? AND status = 'active'", observerID)
	if o == nil {
		return Principal{}
	}
	return Principal{Username: o.Str("username"), Admin: o.Str("role") == "admin"}
}

// keyOwner is the active User a key fingerprint is linked to, or nil and
// why not ("unknown_key", "inactive_user").
func keyOwner(fp string) (Row, string) {
	o := mustRow(`SELECT o.id, o.username, o.status FROM user_keys k JOIN observers o ON o.id = k.observer_id WHERE k.fingerprint = ?`, fp)
	if o == nil {
		return nil, "unknown_key"
	}
	if o.Str("status") != "active" {
		return nil, "inactive_user"
	}
	return o, ""
}

func addrIP(a net.Addr) string {
	if a == nil {
		return "unknown"
	}
	host, _, err := net.SplitHostPort(a.String())
	if err != nil {
		return a.String()
	}
	return strings.TrimPrefix(host, "::ffff:")
}

// sshAuth is the public-key callback. It runs for every key a client offers,
// before the client has proved it holds the key, so it only answers yes/no;
// the session re-checks the key it actually authenticated with. Unlinked
// keys are let in to the link screen; only keys of inactive Users are refused.
func sshAuth(ctx ssh.Context, key ssh.PublicKey) (ok bool) {
	defer func() {
		if e := recover(); e != nil {
			logError("ssh auth:", e)
			ok = false
		}
	}()
	fp := gossh.FingerprintSHA256(key)
	if _, reason := keyOwner(fp); reason != "" && reason != "unknown_key" {
		logEvent("ssh.denied", "fingerprint", fp, "reason", reason, "ip", addrIP(ctx.RemoteAddr()))
		return false
	}
	return true
}

// --- Live sessions, so revoking a User or removing a key ends them ---

type sshLive struct {
	observerID       int64
	username, fp, ip string
	sess             ssh.Session
	prog             *tea.Program
	start            time.Time
	reason           string // why the server ended it; guarded by sshMu
}

type sshCtxKey string

var (
	sshMu    sync.Mutex
	sshLives = map[*sshLive]bool{}
)

// kickMsg tells a session's screen to quit.
type kickMsg struct{}

// sshKick ends the live sessions of a User (observerID != 0) or of one key
// (fp != ""), telling them why. The connection is closed a moment later if
// the screen hasn't quit by then.
func sshKick(observerID int64, fp, reason string) {
	sshMu.Lock()
	var hit []*sshLive
	for l := range sshLives {
		if observerID != 0 && l.observerID == observerID || fp != "" && l.fp == fp || observerID == 0 && fp == "" {
			l.reason = reason
			hit = append(hit, l)
		}
	}
	sshMu.Unlock()
	for _, l := range hit {
		go l.prog.Send(kickMsg{})
		time.AfterFunc(3*time.Second, func() { l.sess.Close() })
	}
}

// maxSSHSessionsPerUser matches the web's per-User SSE limit; counted separately.
const maxSSHSessionsPerUser = 5

func sshLiveCountFor(observerID int64) int {
	sshMu.Lock()
	defer sshMu.Unlock()
	n := 0
	for l := range sshLives {
		if l.observerID == observerID {
			n++
		}
	}
	return n
}

func sshLiveCount() int {
	sshMu.Lock()
	defer sshMu.Unlock()
	return len(sshLives)
}

// sshProgram starts a session's screen, or returns nil (and leaves the
// reason in the context for sshAfter) when the key no longer maps to an
// active User.
func sshProgram(s ssh.Session) *tea.Program {
	ctx := s.Context()
	ip := addrIP(s.RemoteAddr())
	pk := s.PublicKey()
	if pk == nil {
		ctx.SetValue(sshCtxKey("end"), "SideChat only accepts SSH public keys.")
		return nil
	}
	fp := gossh.FingerprintSHA256(pk)
	owner, reason := keyOwner(fp)
	if reason == "unknown_key" {
		lm := newLinkModel(s, pk, fp, ip)
		lm.prog = tea.NewProgram(lm, bm.MakeOptions(s)...)
		return lm.prog
	}
	if owner == nil {
		logEvent("ssh.denied", "fingerprint", fp, "reason", reason, "ip", ip)
		ctx.SetValue(sshCtxKey("end"), inactiveKeyScreen(fp))
		return nil
	}
	// The chat model must exist before its program, and beginChat needs the
	// program, so start from an empty holder and swap the chat in on Init.
	h := &chatHolder{}
	prog := tea.NewProgram(h, bm.MakeOptions(s)...)
	chat, deny := beginChat(s, prog, owner, fp, ip)
	if chat == nil {
		ctx.SetValue(sshCtxKey("end"), deny)
		return nil
	}
	h.chat = chat
	return prog
}

// chatHolder hands over to the chat model on its first Update.
type chatHolder struct{ chat *tuiModel }

func (h *chatHolder) Init() tea.Cmd                           { return h.chat.Init() }
func (h *chatHolder) Update(msg tea.Msg) (tea.Model, tea.Cmd) { return h.chat.Update(msg) }
func (h *chatHolder) View() tea.View                          { return h.chat.View() }

// beginChat admits a User's session (the session cap), records the login,
// and starts their chat model, registered so revoking the User or removing
// the key ends it. It returns nil and the message to show when refused.
func beginChat(s ssh.Session, prog *tea.Program, owner Row, fp, ip string) (*tuiModel, string) {
	if sshLiveCountFor(owner.Int("id")) >= maxSSHSessionsPerUser {
		logEvent("ssh.denied", "fingerprint", fp, "reason", "too_many_sessions", "ip", ip)
		return nil, fmt.Sprintf("SideChat: you already have %d SSH sessions open. Close one and try again.\r\n", maxSSHSessionsPerUser)
	}
	now := nowISO()
	mustExec("UPDATE user_keys SET last_used_at = ? WHERE fingerprint = ?", now, fp)
	mustExec("UPDATE observers SET last_seen = ?, last_ip = ? WHERE id = ?", now, ip, owner.Get("id"))
	logEvent("ssh.login", "username", owner.Get("username"), "fingerprint", fp, "ip", ip)

	ctx := s.Context()
	m := newTUI(owner.Int("id"), owner.Str("username"))
	live := &sshLive{observerID: owner.Int("id"), username: owner.Str("username"), fp: fp, ip: ip, sess: s, prog: prog, start: time.Now()}
	sshMu.Lock()
	sshLives[live] = true
	sshMu.Unlock()
	ctx.SetValue(sshCtxKey("live"), live)
	go func() {
		<-ctx.Done()
		m.close()
		sshMu.Lock()
		delete(sshLives, live)
		sshMu.Unlock()
	}()
	return m, ""
}

// inactiveKeyScreen is shown when a key's User was revoked between auth and
// the session starting (auth refuses them otherwise).
func inactiveKeyScreen(fp string) string {
	return "SideChat: the account this SSH key belongs to is not active.\r\n\r\n  Key fingerprint: " + fp + "\r\n"
}

// sshAfter runs once the screen has gone: it prints why the server ended the
// session, if it did, and logs the logout.
func sshAfter(next ssh.Handler) ssh.Handler {
	return func(s ssh.Session) {
		ctx := s.Context()
		if msg, ok := ctx.Value(sshCtxKey("end")).(string); ok {
			wish.Fatal(s, msg)
			return
		}
		if l, ok := ctx.Value(sshCtxKey("live")).(*sshLive); ok {
			sshMu.Lock()
			reason := l.reason
			sshMu.Unlock()
			logEvent("ssh.logout", "username", l.username, "fingerprint", l.fp, "ip", l.ip,
				"duration_s", int64(time.Since(l.start).Seconds()), "reason", orUndefined(reason))
			if reason != "" {
				wish.Fatal(s, "SideChat: session ended: "+reason+"\r\n")
				return
			}
		}
		next(s)
	}
}

func orUndefined(s string) any {
	if s == "" {
		return undefined
	}
	return s
}

// startSSH listens on SSH_PORT (0: off). The host key is generated on first
// start next to the database and reused. A failure is logged, not fatal:
// the web server is the main service.
func startSSH() (stop func()) {
	if cfg.SSHPort == 0 {
		return func() {}
	}
	hostKey := filepath.Join(filepath.Dir(cfg.DBPath), "ssh_host_ed25519")
	srv, err := wish.NewServer(
		wish.WithHostKeyPath(hostKey),
		wish.WithPublicKeyAuth(sshAuth),
		// Middlewares run last to first: logging, active terminal, the screen,
		// then sshAfter once the screen is gone. recover keeps a panic in one
		// session from taking the server down.
		wish.WithMiddleware(wishrecover.Middleware(
			sshAfter,
			bm.MiddlewareWithProgramHandler(sshProgram),
			activeterm.Middleware(),
			logging.Middleware(),
		)),
	)
	if err != nil {
		logError("SSH disabled:", err)
		return func() {}
	}
	srv.HandshakeTimeout = 30 * time.Second
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", cfg.SSHPort))
	if err != nil {
		logError("SSH disabled:", err)
		return func() {}
	}
	go func() {
		if err := srv.Serve(ln); err != nil && err != ssh.ErrServerClosed {
			logError("SSH server:", err)
		}
	}()
	fmt.Printf("  SSH:     :%d (host key %s)\n", cfg.SSHPort, hostKey)
	return func() {
		if sshLiveCount() > 0 {
			sshKick(0, "", "SideChat is restarting")
			for i := 0; i < 40 && sshLiveCount() > 0; i++ { // up to 2 s for the goodbyes
				time.Sleep(50 * time.Millisecond)
			}
		}
		srv.Close()
	}
}
