package main

import (
	"fmt"
	"github.com/charmbracelet/colorprofile"
	"net"
	"os"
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
	"charm.land/wish/v2/scp"
	gossh "golang.org/x/crypto/ssh"
)

// --- SSH screen (4.1.0) ---
// A wish server in the same process: a User logs in with a public key linked
// on /keys (the SSH username is ignored) and gets the chat as a terminal
// screen (tui.go), fed by the same hub as /events. Same rules as the web
// page, and admins get the admin page's tabs (tui_admin.go) and superuser
// mode (/superuser).

// sshPrincipal is the SSH User without superuser mode (sseClient.sshPrincipal
// adds a session's), and nobody once the account is revoked.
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
	m                *tuiModel
	once             sync.Once
	ended            chan struct{}
}

// end tears the chat down once: when its session's program has gone
// (sshAfter), or when the connection drops first.
func (l *sshLive) end() {
	l.once.Do(func() {
		l.m.close()
		sshMu.Lock()
		delete(sshLives, l)
		sshMu.Unlock()
		close(l.ended)
	})
}

// State is kept per session, not in the connection's context: one SSH
// connection can carry several sessions (ControlMaster), which share it.
var (
	sshMu    sync.Mutex
	sshLives = map[*sshLive]bool{}
	sshEnds  = map[ssh.Session]string{}     // why a session was refused, for sshAfter
	sshLinks = map[ssh.Session]*linkModel{} // open link screens
)

// maxLinkScreens caps link screens across the server: anyone who can reach
// the port can open one with a fresh key.
const maxLinkScreens = 20

func setEnd(s ssh.Session, msg string) {
	sshMu.Lock()
	sshEnds[s] = msg
	sshMu.Unlock()
}

// linkDone stops counting a session's link screen (linked, or gone).
func linkDone(s ssh.Session) {
	sshMu.Lock()
	delete(sshLinks, s)
	sshMu.Unlock()
}

func liveFor(s ssh.Session) *sshLive {
	sshMu.Lock()
	defer sshMu.Unlock()
	for l := range sshLives {
		if l.sess == s {
			return l
		}
	}
	return nil
}

// kickMsg tells a session's screen to quit.
type kickMsg struct{}

// sshKick ends the live sessions of a User (observerID != 0) or of one key
// (fp != ""), telling them why. The connection is closed a moment later if
// the screen hasn't quit by then.
func sshKick(observerID int64, fp, reason string) {
	if observerID != 0 || fp != "" { // a split frontend holds the sessions; a restart's kick-all stays local
		relay(relayEnv{Kind: "kick", ObserverID: observerID, FP: fp, Reason: reason})
	}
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
	ip := addrIP(s.RemoteAddr())
	pk := s.PublicKey()
	if pk == nil {
		setEnd(s, "SideChat only accepts SSH public keys.")
		return nil
	}
	fp := gossh.FingerprintSHA256(pk)
	owner, reason := keyOwner(fp)
	if reason == "unknown_key" {
		lm := newLinkModel(s, pk, fp, ip)
		sshMu.Lock()
		full := len(sshLinks) >= maxLinkScreens
		if !full {
			sshLinks[s] = lm
		}
		sshMu.Unlock()
		if full {
			logEvent("ssh.denied", "fingerprint", fp, "reason", "link_screens_full", "ip", ip)
			setEnd(s, "SideChat: too many people are linking keys right now; try again in a minute.\r\n")
			return nil
		}
		lm.prog = tea.NewProgram(lm, sshProgramOptions(s)...)
		return lm.prog
	}
	if owner == nil {
		logEvent("ssh.denied", "fingerprint", fp, "reason", reason, "ip", ip)
		setEnd(s, inactiveKeyScreen(fp))
		return nil
	}
	// The chat model must exist before its program, and beginChat needs the
	// program, so start from an empty holder and swap the chat in on Init.
	h := &chatHolder{}
	prog := tea.NewProgram(h, sshProgramOptions(s)...)
	chat, deny := beginChat(s, prog, owner, fp, ip)
	if chat == nil {
		setEnd(s, deny)
		return nil
	}
	h.chat = chat
	go sshKeepAlive(s)
	return prog
}

// 4.9.1: the server pings each chat session's connection. The traffic keeps
// idle NAT and proxy mappings open, and a client that stops answering (a
// laptop asleep, a dropped network) is disconnected after sshKeepAliveMisses
// pings instead of holding a session slot until TCP gives up.
var (
	sshKeepAliveEvery  = 30 * time.Second
	sshKeepAliveWait   = 15 * time.Second
	sshKeepAliveMisses = 3
)

func sshKeepAlive(s ssh.Session) {
	conn, ok := s.Context().Value(ssh.ContextKeyConn).(gossh.Conn)
	if !ok {
		return
	}
	t := time.NewTicker(sshKeepAliveEvery)
	defer t.Stop()
	missed := 0
	for {
		select {
		case <-s.Context().Done():
			return
		case <-t.C:
		}
		reply := make(chan error, 1)
		go func() { _, _, err := conn.SendRequest("keepalive@openssh.com", true, nil); reply <- err }()
		select {
		case err := <-reply:
			if err != nil {
				return // the connection is already gone
			}
			missed = 0 // any answer counts; OpenSSH replies "unsupported"
		case <-time.After(sshKeepAliveWait):
			if missed++; missed >= sshKeepAliveMisses {
				logEvent("ssh.keepalive_timeout", "user", s.User(), "ip", addrIP(s.RemoteAddr()))
				conn.Close()
				return
			}
		case <-s.Context().Done():
			return
		}
	}
}

// sshProgramOptions draws every session in full colour, as
// terminal-space-program does: SSH seldom forwards COLORTERM, so detecting
// from the client's TERM gives most people 256 colours. It must follow
// MakeOptions, which sets a detected profile of its own.
func sshProgramOptions(s ssh.Session) []tea.ProgramOption {
	return append(bm.MakeOptions(s), tea.WithColorProfile(colorprofile.TrueColor))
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

	m := newTUI(owner.Int("id"), owner.Str("username"))
	m.ip = ip
	for _, e := range s.Environ() { // a client with `SendEnv TZ` tells us its zone
		if tz, ok := strings.CutPrefix(e, "TZ="); ok {
			m.loadPrefs(tz)
		}
	}
	live := &sshLive{observerID: owner.Int("id"), username: owner.Str("username"), fp: fp, ip: ip, sess: s, prog: prog, start: time.Now(), m: m, ended: make(chan struct{})}
	sshMu.Lock()
	sshLives[live] = true
	sshMu.Unlock()
	go func() { // fallback: the connection dropped before sshAfter ran
		select {
		case <-s.Context().Done():
			live.end()
		case <-live.ended:
		}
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
		linkDone(s)
		sshMu.Lock()
		msg, refused := sshEnds[s]
		delete(sshEnds, s)
		sshMu.Unlock()
		if refused {
			wish.Fatal(s, msg)
			return
		}
		if l := liveFor(s); l != nil {
			l.end()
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

// sshHostFP is the host key's SHA256 fingerprint, shown on /keys so people
// can check it before typing a password into the first connect.
var sshHostFP string

func hostKeyPath() string { return filepath.Join(filepath.Dir(cfg.DBPath), "ssh_host_ed25519") }

func loadHostFP() {
	if pem, err := os.ReadFile(hostKeyPath()); err == nil {
		if signer, err := gossh.ParsePrivateKey(pem); err == nil {
			sshHostFP = gossh.FingerprintSHA256(signer.PublicKey())
		}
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
	hostKey := hostKeyPath()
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
			scp.Middleware(nil, scpUploads{}), // before activeterm: scp has no terminal
			logging.Middleware(),
		)),
		wish.WithSubsystem("sftp", sftpSubsystem),
	)
	if err != nil {
		logError("SSH disabled:", err)
		return func() {}
	}
	srv.HandshakeTimeout = 30 * time.Second
	srv.ServerConfigCallback = func(ssh.Context) *gossh.ServerConfig { return sshServerConfig() }
	// Only with a proxy that is the sole way in: whatever reaches the port
	// directly could otherwise claim any source address.
	srv.EnableProxyProtocol = cfg.SSHProxyProtocol
	loadHostFP()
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
	proxy := ""
	if cfg.SSHProxyProtocol {
		proxy = ", PROXY protocol on"
	}
	fmt.Printf("  SSH:     :%d (host key %s %s%s)\n", cfg.SSHPort, hostKey, sshHostFP, proxy)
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

// sshServerConfig is x/crypto's default set minus everything SHA-1: the
// group14-sha1 key exchange, hmac-sha1 MACs and ssh-rsa signatures
// (rsa-sha2-256/512 keys still work). OpenSSH has defaulted to the
// remaining ones for years.
func sshServerConfig() *gossh.ServerConfig {
	noSHA1 := func(list []string) []string {
		var out []string
		for _, a := range list {
			if !strings.Contains(a, "sha1") && a != gossh.KeyAlgoRSA && a != gossh.CertAlgoRSAv01 {
				out = append(out, a)
			}
		}
		return out
	}
	algs := gossh.SupportedAlgorithms()
	c := &gossh.ServerConfig{PublicKeyAuthAlgorithms: noSHA1(algs.PublicKeyAuths)}
	c.KeyExchanges, c.MACs = noSHA1(algs.KeyExchanges), noSHA1(algs.MACs)
	return c
}
