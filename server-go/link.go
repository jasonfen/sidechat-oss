package main

import (
	"fmt"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/ssh"
	gossh "golang.org/x/crypto/ssh"
)

// --- Linking a new SSH key from the SSH session itself ---
// A key that isn't linked to anyone gets this screen instead of the chat:
// sign in with a SideChat username and password once, and the key (which
// the client has just proved it holds) is linked to that account. Then the
// chat starts in the same session.

const maxLinkTries = 3

type linkModel struct {
	sess     ssh.Session
	prog     *tea.Program
	keyLine  string // the authenticated key, authorized_keys format
	fp, ip   string
	user     textinput.Model
	pass     textinput.Model
	onPass   bool
	busy     bool
	tries    int
	msg      string
	w, h     int
	finished bool // too many tries: show msg, then quit
}

// linkResult is the outcome of checking the credentials, off the UI loop.
type linkResult struct {
	owner Row    // the User, once linked
	err   string // shown to the person
	quit  bool   // stop asking (rate limit, last try)
}

func newLinkModel(s ssh.Session, pk ssh.PublicKey, fp, ip string) *linkModel {
	u := textinput.New()
	u.Prompt = "Username: "
	u.CharLimit = 64
	p := textinput.New()
	p.Prompt = "Password: "
	p.CharLimit = 256
	p.EchoMode = textinput.EchoPassword
	// Ctrl+V would read the *server's* clipboard; terminal paste still works.
	u.KeyMap.Paste.SetEnabled(false)
	p.KeyMap.Paste.SetEnabled(false)
	return &linkModel{sess: s, keyLine: strings.TrimSpace(string(gossh.MarshalAuthorizedKey(pk))), fp: fp, ip: ip, user: u, pass: p}
}

// linkDeadline ends a link screen nobody finishes.
const linkDeadline = 2 * time.Minute

type linkTimeout struct{}

func (m *linkModel) Init() tea.Cmd {
	return tea.Batch(m.user.Focus(), tea.Tick(linkDeadline, func(time.Time) tea.Msg { return linkTimeout{} }))
}

func (m *linkModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
	case kickMsg:
		return m, tea.Quit
	case linkTimeout:
		if m.busy {
			return m, nil
		}
		m.msg, m.finished = "Timed out; reconnect to try again.", true
		return m, tea.Quit
	case linkResult:
		m.busy = false
		if msg.owner != nil {
			return m.startChat(msg.owner)
		}
		m.msg = msg.err
		if msg.quit {
			m.finished = true
			return m, tea.Quit
		}
		m.pass.SetValue("")
		return m, nil
	case tea.KeyPressMsg:
		switch msg.String() {
		case "ctrl+c", "esc":
			return m, tea.Quit
		case "enter":
			if m.busy {
				return m, nil
			}
			if !m.onPass {
				if strings.TrimSpace(m.user.Value()) == "" {
					return m, nil
				}
				m.onPass = true
				m.user.Blur()
				return m, m.pass.Focus()
			}
			m.busy, m.msg = true, "Checking…"
			return m, m.check(strings.TrimSpace(m.user.Value()), m.pass.Value())
		case "shift+tab", "up":
			if m.onPass && !m.busy {
				m.onPass = false
				m.pass.Blur()
				return m, m.user.Focus()
			}
		}
	}
	var cmd tea.Cmd
	if m.onPass {
		m.pass, cmd = m.pass.Update(msg)
	} else {
		m.user, cmd = m.user.Update(msg)
	}
	return m, cmd
}

// check verifies the credentials and links the key, off the UI loop (bcrypt
// and the failed-login delay take a moment). It follows /watch/login: the
// same limiter, metrics, delay and log reasons.
func (m *linkModel) check(username, password string) tea.Cmd {
	m.tries++
	last := m.tries >= maxLinkTries
	ip := m.ip
	return func() (out tea.Msg) {
		defer func() {
			if e := recover(); e != nil {
				logError("ssh link:", e)
				out = linkResult{err: "Something went wrong; see the server log.", quit: true}
			}
		}()
		fail := func(reason, shown string) tea.Msg {
			authAttemptsFailedTotal.Add(1)
			recordAuthFailureIP(ip)
			logEvent("ssh.link.fail", "username_attempted", username, "fingerprint", m.fp, "ip", ip, "reason", reason)
			if reason != "revoked" {
				failedLoginSleep()
			}
			if last {
				shown += " Too many tries; disconnecting."
			}
			return linkResult{err: shown, quit: last}
		}
		// ponytail: behind tailscale serve every SSH client has the proxy's
		// address, so they share one limiter bucket; a per-username limit is
		// the upgrade if that ever locks people out.
		if limited, _ := authRateLimited(ip); limited {
			logEvent("ssh.link.fail", "username_attempted", username, "ip", ip, "reason", "rate_limit")
			return linkResult{err: "Too many sign-in attempts; try again in a minute.", quit: true}
		}
		o := mustRow("SELECT * FROM observers WHERE username = ?", username)
		if o == nil {
			return fail("no_such_user", "Wrong username or password.")
		}
		if o.Str("status") == "revoked" {
			return fail("revoked", "That account has been revoked.")
		}
		if !verifyPassword(password, o.Str("password_hash")) {
			return fail("bad_password", "Wrong username or password.")
		}
		authAttemptsTotal.Add(1)
		status, body := linkKey(o.Get("id"), m.keyLine, "linked over SSH", o.Str("username"))
		if status != 201 {
			reason, bot := "link_refused", body.Get("bot")
			if r := body.Str("reason"); r != "" {
				reason = r
				logError(fmt.Sprintf("ssh link refused: %v tried to link bot %v's key %s from %s", o.Get("username"), bot, m.fp, ip))
			}
			logEvent("ssh.link.fail", "username", o.Get("username"), "fingerprint", m.fp, "ip", ip, "reason", reason, "bot", bot)
			return linkResult{err: body.Str("error") + ".", quit: true}
		}
		k := body.Get("key").(Row)
		logEvent("ssh_key.added", "username", o.Get("username"), "fingerprint", k.Get("fingerprint"), "type", k.Get("type"), "added_by", o.Get("username"), "via", "ssh", "ip", ip)
		return linkResult{owner: mustRow("SELECT * FROM observers WHERE id = ?", o.Get("id"))}
	}
}

// startChat swaps this session over to the chat once the key is linked.
func (m *linkModel) startChat(owner Row) (tea.Model, tea.Cmd) {
	linkDone(m.sess)
	chat, deny := beginChat(m.sess, m.prog, owner, m.fp, m.ip)
	if chat == nil {
		m.msg, m.finished = deny, true
		return m, tea.Quit
	}
	size := tea.WindowSizeMsg{Width: m.w, Height: m.h}
	return chat, tea.Batch(chat.Init(), func() tea.Msg { return size })
}

func (m *linkModel) View() tea.View {
	v := tea.NewView("")
	v.AltScreen = !m.finished
	lines := []string{
		stTitle.Render("sidechat") + stDim.Render(" · link this SSH key"),
		"",
		"This SSH key isn't linked to a SideChat account yet.",
		stDim.Render("Key: " + m.fp),
		"",
		"Sign in once with your SideChat username and password to link it.",
		"",
		m.user.View(),
	}
	if m.onPass {
		lines = append(lines, m.pass.View())
	}
	if m.msg != "" {
		lines = append(lines, "", stErr.Render(cleanText(m.msg)))
	}
	if !m.finished {
		lines = append(lines, "", stDim.Render("Enter next · Shift-Tab back · Esc quit"))
	}
	v.SetContent(strings.Join(lines, "\n") + "\n")
	return v
}
