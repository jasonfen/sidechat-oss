package main

import (
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// --- Admin settings on the SSH screen (5.5.0) ---
// The web /admin page's tabs for admins. Every read and write goes through
// adminAs, so the handlers, checks and audit lines are the web page's own.
// Every server string is cleanText'ed before it is drawn.

var auditBadRe = regexp.MustCompile(`fail|denied|rejected|violation|timeout|refused`)

var adminTabs = []struct{ key, title string }{
	{"people", "Bots & Users"},
	{"rooms", "Rooms"},
	{"stats", "Stats"},
	{"audit", "Audit"},
	{"files", "File Storage"},
	{"install", "Install"},
}

type adminClient struct {
	Name         string `json:"name"`
	Fingerprint  string `json:"fingerprint"`
	CanPost      int    `json:"can_post"`
	SourceIP     string `json:"source_ip"`
	RegisteredAt string `json:"registered_at"`
	LastSeen     string `json:"last_seen"`
	LastIP       string `json:"last_ip"`
	Webhook      string `json:"webhook_url"`
	Version      string `json:"last_known_version"`
	ReplyMention *int   `json:"auto_mention_replies_to_me"`
}

type adminUser struct {
	ID           int64  `json:"id"`
	Username     string `json:"username"`
	Status       string `json:"status"`
	CanPost      int    `json:"can_post"`
	Role         string `json:"role"`
	LastSeen     string `json:"last_seen"`
	LastIP       string `json:"last_ip"`
	ReplyMention *int   `json:"auto_mention_replies_to_me"`
}

type adminKeyRow struct {
	ID          int64  `json:"id"`
	Type        string `json:"type"`
	Fingerprint string `json:"fingerprint"`
	Label       string `json:"label"`
	AddedBy     string `json:"added_by"`
	AddedAt     string `json:"added_at"`
	LastUsedAt  string `json:"last_used_at"`
}

type adminData struct {
	Clients     struct{ Pending, Active []adminClient }
	Observers   []adminUser
	InstallURLs []string `json:"installURLs"`
	FileStorage struct {
		Used      float64
		FileCount int64 `json:"fileCount"`
		Settings  struct {
			MaxFile  float64 `json:"max_file_size"`
			MaxUser  float64 `json:"max_user_storage"`
			MaxTotal float64 `json:"max_total_storage"`
		}
	} `json:"fileStorage"`
}

type adminRoom struct {
	ID       int64
	Slug     string
	Name     string
	Kind     string
	Topic    string
	Archived bool
	Members  []struct{ Username, Role string }
	Messages int `json:"message_count"`
}

func (r adminRoom) label() string {
	if r.Kind != "dm" {
		return "#" + r.Slug
	}
	var names []string
	for _, x := range r.Members {
		names = append(names, x.Username)
	}
	return strings.Join(names, " ↔ ")
}

type adminStats struct {
	Uptime     float64
	Totals     map[string]float64
	SinceStart map[string]float64 `json:"sinceStart"`
	Daily      []struct {
		Day string
		N   int
	}
	Senders []struct {
		Sender string
		N      int
	}
	Rooms []struct {
		Kind, Slug, Members string
		N                   int
	}
	Online []struct {
		Name     string
		Web, SSH int
	}
	Servers []struct {
		Role, Version, SHA string
		Uptime, MemBytes   float64
		Web, SSH           *int
		Reporting, Relay   *bool
	}
}

type adminEvent struct {
	ID        int64
	TS, Event string
	Data      map[string]any
}

// adminItem is a row of a tab's left list; obj is what it stands for.
type adminItem struct {
	group, label, sub string
	obj               any
}

type adminField struct {
	label  string
	secret bool
	value  string
}

type tuiAdmin struct {
	on     bool
	tab    int
	data   adminData
	rooms  []adminRoom
	keys   []adminKeyRow
	keysOf int64 // the user keys belongs to
	stats  adminStats
	audit  []adminEvent
	q      string // the audit filter
	more   bool   // the last audit batch was full: there may be older events
	sel    [8]int // the list cursor, per tab
	detail bool   // focus in the detail pane
	sub    int    // the row picked in the detail pane
	scroll int

	// The prompt in the compose box, while asking.
	ask    textinput.Model
	fields []adminField
	vals   []string
	done   func([]string)
}

func (a *tuiAdmin) asking() bool { return a.done != nil }

// openAdmin is /admin [tab] and the sidebar's ADMIN.
func (m *tuiModel) openAdmin(tab string) {
	if !m.refreshUser() || !m.isAdmin {
		m.status = "Only admins can open the settings."
		return
	}
	m.admin = tuiAdmin{on: true}
	for i, t := range adminTabs {
		if t.key == strings.ToLower(tab) {
			m.admin.tab = i
		}
	}
	m.adminLoad()
}

func (m *tuiModel) closeAdmin() {
	m.admin = tuiAdmin{}
	m.markShown()
}

func (m *tuiModel) adminTab() string { return adminTabs[m.admin.tab].key }

// adminDo calls the admin API; false leaves the reason in the status line.
func (m *tuiModel) adminDo(method, path string, body, out any) bool {
	status, b := adminAs(m.principal(), m.observerID, m.ip, method, path, body)
	if status >= 300 { // a name like ".." gets the mux's redirect
		var e struct{ Error string }
		json.Unmarshal(b, &e)
		if e.Error == "" {
			e.Error = fmt.Sprintf("The server answered %d.", status)
		}
		if status == 403 { // demoted or revoked
			m.refreshUser()
			m.closeAdmin()
		}
		m.status = cleanText(e.Error)
		return false
	}
	return out == nil || json.Unmarshal(b, out) == nil
}

// adminLoad reads what the current tab shows.
func (m *tuiModel) adminLoad() {
	a := &m.admin
	switch m.adminTab() {
	case "people", "files", "install":
		var d adminData
		if m.adminDo("GET", "/admin/data", nil, &d) {
			a.data, a.keysOf = d, 0
		}
	case "rooms":
		var r struct{ Rooms []adminRoom }
		if m.adminDo("GET", "/admin/rooms", nil, &r) {
			a.rooms = r.Rooms
		}
	case "stats":
		var s adminStats
		if m.adminDo("GET", "/admin/stats", nil, &s) {
			a.stats = s
		}
	case "audit":
		a.audit = nil
		m.adminAudit()
	}
	if a.on {
		m.adminLoadKeys()
	}
}

// adminAudit reads the next 200 audit events, older than those already read.
func (m *tuiModel) adminAudit() {
	a := &m.admin
	q := url.Values{"q": {a.q}}
	if n := len(a.audit); n > 0 {
		q.Set("before", strconv.FormatInt(a.audit[n-1].ID, 10))
	}
	var r struct{ Events []adminEvent }
	if m.adminDo("GET", "/admin/audit?"+q.Encode(), nil, &r) {
		a.audit, a.more = append(a.audit, r.Events...), len(r.Events) == 200
	}
}

// adminAtEnd is whether a one-page tab is scrolled to its last line.
func (m *tuiModel) adminAtEnd() bool {
	_, rw, bodyH := m.dims()
	n := 0
	for _, l := range m.adminPage(rw) {
		n += len(wrapIndent(l, max(rw, 10)))
	}
	return m.admin.scroll >= n-max(bodyH-1, 1)
}

// adminLoadKeys reads the picked User's SSH keys, once per pick.
func (m *tuiModel) adminLoadKeys() {
	a := &m.admin
	it, ok := m.adminPicked()
	u, isUser := it.obj.(adminUser)
	if !ok || !isUser || a.keysOf == u.ID {
		return
	}
	var r struct{ Keys []adminKeyRow }
	if m.adminDo("GET", fmt.Sprintf("/admin/observers/%d/keys", u.ID), nil, &r) {
		a.keys, a.keysOf = r.Keys, u.ID
	}
}

// adminItems is the current tab's list, nil for a tab that is one page.
func (m *tuiModel) adminItems() []adminItem {
	a := &m.admin
	var out []adminItem
	if m.adminTab() == "people" {
		for _, c := range a.data.Clients.Pending {
			out = append(out, adminItem{"Pending bots", c.Name, "pending", adminPending(c)})
		}
		for _, c := range a.data.Clients.Active {
			out = append(out, adminItem{"Bots", c.Name, "", c})
		}
		for _, u := range a.data.Observers {
			sub := ""
			if u.Status != "active" {
				sub = u.Status
			} else if u.Role == "admin" {
				sub = "admin"
			}
			out = append(out, adminItem{"Users", u.Username, sub, u})
		}
	}
	if m.adminTab() == "rooms" {
		for _, kind := range []struct{ kind, group string }{{"room", "Rooms"}, {"dm", "Direct messages"}} {
			for _, r := range a.rooms {
				if r.Kind != kind.kind {
					continue
				}
				sub := ""
				if r.Archived {
					sub = "archived"
				}
				out = append(out, adminItem{kind.group, r.label(), sub, r})
			}
		}
	}
	return out
}

type adminPending adminClient

func (m *tuiModel) adminPicked() (adminItem, bool) {
	items := m.adminItems()
	if len(items) == 0 {
		return adminItem{}, false
	}
	i := min(max(m.admin.sel[m.admin.tab], 0), len(items)-1)
	m.admin.sel[m.admin.tab] = i
	return items[i], true
}

// adminAsk puts a form in the compose box: Enter goes to the next field and
// submits on the last, Esc cancels.
func (m *tuiModel) adminAsk(fields []adminField, done func([]string)) {
	m.admin.fields, m.admin.vals, m.admin.done = fields, nil, done
	m.adminField()
}

func (m *tuiModel) adminField() {
	f := m.admin.fields[len(m.admin.vals)]
	in := textinput.New()
	in.KeyMap.Paste.SetEnabled(false) // as the compose box: Ctrl+V would read the server's clipboard
	in.Prompt = f.label + ": "
	in.CharLimit = 512
	in.SetWidth(max(m.w-4-ansi.StringWidth(in.Prompt), 10))
	if f.secret {
		in.EchoMode = textinput.EchoPassword
	}
	in.SetValue(f.value)
	in.Focus()
	m.admin.ask = in
}

// adminWrite makes a change and reloads the tab.
func (m *tuiModel) adminWrite(method, path string, body any, ok string) bool {
	if !m.adminDo(method, path, body, nil) {
		return false
	}
	m.adminLoad()
	m.status = ok
	return true
}

func (m *tuiModel) adminConfirm(text string, do func()) {
	m.confirm = &tuiConfirm{text + " y to confirm", do}
}

func (m *tuiModel) adminKey(k tea.KeyPressMsg) {
	a, key := &m.admin, k.String()
	if a.asking() {
		switch key {
		case "esc":
			a.done, a.vals, a.fields, a.ask = nil, nil, nil, textinput.Model{}
		case "enter":
			a.vals = append(a.vals, a.ask.Value())
			if len(a.vals) < len(a.fields) {
				m.adminField()
				return
			}
			done, vals := a.done, a.vals
			a.done, a.vals, a.fields, a.ask = nil, nil, nil, textinput.Model{}
			m.status = ""
			done(vals)
		default:
			a.ask, _ = a.ask.Update(k)
		}
		return
	}
	m.status = ""
	_, _, bodyH := m.dims()
	page := max(bodyH-2, 1)
	move := func(d int) {
		switch {
		case len(m.adminItems()) == 0:
			a.scroll = max(a.scroll+d, 0) // adminBody clamps the end
		case a.detail && m.adminSubCount() > 0:
			a.sub = min(max(a.sub+d, 0), m.adminSubCount()-1)
		case a.detail:
			a.scroll = max(a.scroll+d, 0)
		default:
			a.sel[a.tab] = min(max(a.sel[a.tab]+d, 0), len(m.adminItems())-1)
			a.sub, a.scroll = 0, 0
			m.adminLoadKeys()
		}
	}
	tab := func(i int) {
		a.tab = (i + len(adminTabs)) % len(adminTabs)
		a.detail, a.sub, a.scroll = false, 0, 0
		m.adminLoad()
	}
	switch key {
	case "q":
		m.closeAdmin()
	case "esc", "left":
		if a.detail {
			a.detail, a.scroll = false, 0
		} else {
			m.closeAdmin()
		}
	case "tab":
		tab(a.tab + 1)
	case "shift+tab":
		tab(a.tab - 1)
	case "r":
		a.sub = 0
		m.adminLoad()
	case "up":
		move(-1)
	case "down":
		move(1)
	case "pgup":
		move(-page)
	case "pgdown":
		if m.adminTab() == "audit" && a.more && m.adminAtEnd() {
			m.adminAudit()
		}
		move(page)
	case "enter", "right":
		if _, ok := m.adminPicked(); ok {
			a.detail = true
		}
	default:
		if n, err := strconv.Atoi(key); err == nil {
			if n >= 1 && n <= len(adminTabs) {
				tab(n - 1)
			}
			return
		}
		switch m.adminTab() {
		case "people":
			m.adminPeopleKey(key)
		case "rooms":
			m.adminRoomsKey(key)
		case "audit":
			if key == "/" {
				m.adminAsk([]adminField{{label: "Filter", value: a.q}}, func(v []string) {
					a.q, a.scroll = strings.TrimSpace(v[0]), 0
					m.adminLoad()
				})
			}
		case "files":
			if key == "e" {
				m.adminEditLimits()
			}
		}
	}
}

// adminSubCount is how many rows the detail pane's cursor can pick.
func (m *tuiModel) adminSubCount() int {
	it, _ := m.adminPicked()
	switch x := it.obj.(type) {
	case adminUser:
		if x.ID == m.admin.keysOf {
			return len(m.admin.keys)
		}
	case adminRoom:
		if x.Kind != "dm" {
			return len(x.Members)
		}
	}
	return 0
}

func (m *tuiModel) adminPeopleKey(key string) {
	if key == "n" {
		m.adminNewUser()
		return
	}
	it, ok := m.adminPicked()
	if !ok {
		return
	}
	switch x := it.obj.(type) {
	case adminPending:
		path := "/admin/clients/" + url.PathEscape(x.Fingerprint)
		name := cleanText(x.Name)
		switch key {
		case "a":
			m.adminWrite("POST", path+"/approve", nil, "Approved "+name)
		case "x":
			m.adminConfirm("Reject "+name+"?", func() { m.adminWrite("POST", path+"/reject", nil, "Rejected "+name) })
		}
	case adminClient:
		path := "/admin/clients/" + url.PathEscape(x.Fingerprint)
		name := cleanText(x.Name)
		switch {
		case key == "x":
			m.adminConfirm("Revoke "+name+"? This is permanent.", func() { m.adminWrite("POST", path+"/revoke", nil, "Revoked "+name) })
		case key == "w" && x.Webhook != "":
			m.adminConfirm("Clear "+name+"'s webhook?", func() { m.adminWrite("POST", path+"/clear-webhook", nil, "Webhook cleared") })
		case key == "m":
			m.adminWrite("POST", path+"/reply-mention", nil, "Reply = mention changed")
		}
	case adminUser:
		path := fmt.Sprintf("/admin/observers/%d", x.ID)
		name := cleanText(x.Username)
		active := x.Status == "active"
		switch {
		case key == "p" && active && x.Role == "admin":
			m.adminConfirm("Demote "+name+"?", func() { m.adminWrite("POST", path+"/demote", nil, name+" is no longer an admin") })
		case key == "p" && active:
			m.adminWrite("POST", path+"/promote", nil, name+" is now an admin")
		case key == "x" && active:
			m.adminConfirm("Revoke "+name+"?", func() { m.adminWrite("POST", path+"/revoke", nil, "Revoked "+name) })
		case key == "m":
			m.adminWrite("POST", path+"/reply-mention", nil, "Reply = mention changed")
		case key == "d" && m.admin.detail && m.admin.sub < m.adminSubCount():
			id := m.admin.keys[m.admin.sub].ID
			m.adminConfirm("Remove this key? SSH sessions using it end now.", func() {
				if m.adminWrite("DELETE", fmt.Sprintf("%s/keys/%d", path, id), nil, "Key removed") {
					m.admin.sub = 0
				}
			})
		}
	}
}

func (m *tuiModel) adminNewUser() {
	m.adminAsk([]adminField{{label: "Username"}, {label: "Password", secret: true}, {label: "Confirm password", secret: true}, {label: "Can post? [Y/n]"}},
		func(v []string) {
			canPost := !strings.HasPrefix(strings.ToLower(strings.TrimSpace(v[3])), "n")
			name := strings.TrimSpace(v[0])
			m.adminWrite("POST", "/admin/observers",
				map[string]any{"username": name, "password": v[1], "confirm_password": v[2], "can_post": canPost}, "Created "+cleanText(name))
		})
}

func (m *tuiModel) adminRoomsKey(key string) {
	if key == "n" {
		m.adminAsk([]adminField{{label: "Slug"}, {label: "Name (optional)"}, {label: "Topic (optional)"}}, func(v []string) {
			body := map[string]any{"slug": strings.TrimSpace(v[0])}
			for i, k := range []string{"name", "topic"} {
				if s := strings.TrimSpace(v[i+1]); s != "" {
					body[k] = s
				}
			}
			m.adminWrite("POST", "/admin/rooms", body, "Created #"+cleanText(strings.TrimSpace(v[0])))
		})
		return
	}
	it, ok := m.adminPicked()
	r, isRoom := it.obj.(adminRoom)
	if !ok || !isRoom || r.Kind == "dm" {
		return
	}
	path := fmt.Sprintf("/admin/rooms/%d", r.ID)
	member := func(name string) string { return path + "/members/" + url.PathEscape(name) }
	switch key {
	case "e":
		m.adminAsk([]adminField{{label: "Name", value: r.Name}}, func(v []string) {
			m.adminWrite("PATCH", path, map[string]any{"name": v[0]}, "Renamed")
		})
	case "t":
		m.adminAsk([]adminField{{label: "Topic (empty clears)", value: r.Topic}}, func(v []string) {
			var topic any
			if v[0] != "" {
				topic = v[0]
			}
			m.adminWrite("PATCH", path, map[string]any{"topic": topic}, "Topic set")
		})
	case "z":
		if r.ID != GENERAL_ROOM_ID {
			done := "Archived"
			if r.Archived {
				done = "Unarchived"
			}
			m.adminWrite("PATCH", path, map[string]any{"archived": !r.Archived}, done)
		}
	case "a":
		m.adminAsk([]adminField{{label: "Add user or bot"}}, func(v []string) {
			name := strings.TrimPrefix(strings.TrimSpace(v[0]), "@")
			if name != "" {
				m.adminWrite("PUT", member(name), map[string]any{"role": "member"}, "Added "+cleanText(name))
			}
		})
	case "o", "d":
		if !m.admin.detail || m.admin.sub >= len(r.Members) {
			return
		}
		x := r.Members[m.admin.sub]
		name := cleanText(x.Username)
		if key == "o" {
			role := "reader"
			if x.Role == "reader" {
				role = "member"
			}
			m.adminWrite("PUT", member(x.Username), map[string]any{"role": role}, name+" is now a "+role)
			return
		}
		m.adminConfirm("Remove "+name+" from "+cleanText(r.label())+"?", func() {
			if m.adminWrite("DELETE", member(x.Username), nil, "Removed "+name) {
				m.admin.sub = max(m.admin.sub-1, 0)
			}
		})
	}
}

func (m *tuiModel) adminEditLimits() {
	s := m.admin.data.FileStorage.Settings
	var fields []adminField
	for _, f := range []struct {
		label string
		v     float64
	}{{"Largest file, MB", s.MaxFile}, {"Per User or Bot, MB", s.MaxUser}, {"All files, MB", s.MaxTotal}} {
		fields = append(fields, adminField{label: f.label, value: strconv.Itoa(int(math.Round(f.v / (1 << 20))))})
	}
	m.adminAsk(fields, func(v []string) {
		var n [3]int64
		for i := range n {
			var err error
			if n[i], err = strconv.ParseInt(strings.TrimSpace(v[i]), 10, 32); err != nil || n[i] <= 0 {
				m.status = "All values must be positive numbers"
				return
			}
		}
		m.adminWrite("POST", "/admin/settings/files",
			map[string]any{"max_file_size": n[0] << 20, "max_user_storage": n[1] << 20, "max_total_storage": n[2] << 20}, "File settings saved")
	})
}

// deleteCommand is /delete [id …]: the ids given, else the selected message.
func (m *tuiModel) deleteCommand(arg string) {
	if !m.refreshUser() || !m.isAdmin {
		m.status = "Only admins can delete messages."
		return
	}
	var ids []int64
	for _, f := range strings.Fields(arg) {
		id, err := strconv.ParseInt(strings.TrimPrefix(f, "#"), 10, 64)
		if err != nil || id <= 0 {
			m.status = "Usage: /delete [id …], or select a message first."
			return
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 && m.sel >= 0 && m.sel < len(m.msgs) {
		ids = []int64{m.msgs[m.sel].ID}
	}
	if len(ids) == 0 {
		m.status = "Usage: /delete [id …], or select a message first."
		return
	}
	m.confirm = &tuiConfirm{fmt.Sprintf("Delete %d message(s)? y to delete", len(ids)), func() {
		var r struct{ Deleted int }
		if m.adminDo("DELETE", "/admin/messages", map[string]any{"ids": ids}, &r) {
			m.sel, m.status = -1, fmt.Sprintf("Deleted %d message(s)", r.Deleted)
		}
	}}
}

// --- Drawing ---

func ago(iso string) string {
	t, ok := parseISO(iso)
	if !ok {
		return "never"
	}
	switch d := time.Since(t); {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", max(int(d.Seconds()), 0))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

func dur(s float64) string {
	d := time.Duration(s) * time.Second
	switch {
	case d >= 24*time.Hour:
		return fmt.Sprintf("%dd %dh", int(d.Hours()/24), int(d.Hours())%24)
	case d >= time.Hour:
		return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dm", int(d.Minutes()))
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func (m *tuiModel) adminHelp() string {
	a := &m.admin
	if a.asking() {
		return "Enter next · Esc cancel"
	}
	keys := ""
	if it, ok := m.adminPicked(); ok {
		switch x := it.obj.(type) {
		case adminPending:
			keys = "a approve · x reject · "
		case adminClient:
			keys = "x revoke · m reply=mention · "
			if x.Webhook != "" {
				keys += "w clear webhook · "
			}
		case adminRoom:
			if x.Kind == "dm" {
				break
			}
			keys = "e rename · t topic · a add member · "
			if x.ID != GENERAL_ROOM_ID {
				keys += "z archive · "
			}
			if a.detail {
				keys = "o member/reader · d remove · " + keys
			}
		case adminUser:
			keys = "p promote/demote · x revoke · m reply=mention · "
			if a.detail {
				keys = "d remove key · " + keys
			}
		}
	}
	if m.adminTab() == "people" {
		keys += "n new user · "
	}
	switch m.adminTab() {
	case "rooms":
		keys += "n new room · "
	case "audit":
		keys += "/ filter · PgDn older · "
	case "files":
		keys += "e edit limits · "
	}
	return keys + "Tab next · r reload · Esc back · q close"
}

// adminBody is the view in place of the chat: the tab bar, then a list and a
// detail pane (one at a time under 70 columns), or a single page.
func (m *tuiModel) adminBody(rw, bodyH int) []string {
	a := &m.admin
	bar := ""
	if rw < 64 {
		bar = stSelected.Render(adminTabs[a.tab].title) + stDim.Render(fmt.Sprintf(" (%d/%d)  Tab: next", a.tab+1, len(adminTabs)))
	} else {
		for i, t := range adminTabs {
			st := stDim
			if i == a.tab {
				st = stSelected
			}
			bar += st.Render(t.title) + "  "
		}
	}
	rows := max(bodyH-1, 1)
	items := m.adminItems()
	if items == nil && m.adminTab() != "people" && m.adminTab() != "rooms" {
		return append([]string{bar}, m.adminScroll(m.adminPage(rw), rw, rows, -1)...)
	}
	if len(items) == 0 {
		return []string{bar, stDim.Render("Nothing here. n adds one.")}
	}
	picked, _ := m.adminPicked()
	listW := 24
	if rw < 70 {
		if a.detail {
			lines, cur := m.adminDetail(picked)
			return append([]string{bar}, m.adminScroll(lines, rw, rows, cur)...)
		}
		listW = rw
	}
	var list []string
	group, curLine := "", 0
	for i, it := range items {
		if it.group != group {
			group = it.group
			list = append(list, stDim.Render(strings.ToUpper(group)))
		}
		l := "  " + cleanText(it.label)
		if it.sub != "" {
			l += stDim.Render(" " + cleanText(it.sub))
		}
		l = pad(l, listW)
		if i == a.sel[a.tab] {
			curLine = len(list)
			if a.detail {
				l = stTitle.Render("▸ ") + ansi.TruncateLeft(l, 2, "")
			} else {
				l = stSelected.Render(ansi.Strip(l))
			}
		}
		list = append(list, l)
	}
	top := max(curLine-(rows-1), 0)
	list = list[top:min(top+rows, len(list))]
	if rw < 70 {
		return append([]string{bar}, list...)
	}
	lines, cur := m.adminDetail(picked)
	right := m.adminScroll(lines, rw-listW-3, rows, cur)
	out := []string{bar}
	for i := 0; i < rows; i++ {
		l, r := "", ""
		if i < len(list) {
			l = list[i]
		}
		if i < len(right) {
			r = right[i]
		}
		out = append(out, pad(l, listW)+stDim.Render(" │ ")+r)
	}
	return out
}

// adminScroll wraps lines to w and returns the rows on screen: from a.scroll,
// or far enough to keep line cur (if not -1) visible.
func (m *tuiModel) adminScroll(lines []string, w, rows, cur int) []string {
	var out []string
	at := -1
	for i, l := range lines {
		if i == cur {
			at = len(out)
		}
		out = append(out, wrapIndent(l, max(w, 10))...)
	}
	last := max(len(out)-rows, 0)
	m.admin.scroll = min(m.admin.scroll, last)
	top := m.admin.scroll
	if at >= 0 {
		top = min(max(at-rows+1, 0), last)
	}
	return out[top:min(top+rows, len(out))]
}

// adminDetail is the picked item's settings, and the line the detail cursor
// is on (-1: none).
func (m *tuiModel) adminDetail(it adminItem) (out []string, cur int) {
	a := &m.admin
	cur = -1
	kv := func(k, v string) { out = append(out, stDim.Render(pad(k, 16))+v) }
	text := func(s, none string) string {
		if s == "" {
			return stDim.Render(none)
		}
		return cleanText(s)
	}
	reply := func(v *int) string {
		if v != nil && *v == 0 {
			return "off"
		}
		return "on"
	}
	switch x := it.obj.(type) {
	case adminRoom:
		title := cleanText(x.Name)
		if x.Kind == "dm" {
			title = cleanText(x.label())
		}
		if x.Archived {
			title += " (archived)"
		}
		out = append(out, stTitle.Render(title))
		if x.Kind == "dm" {
			out = append(out, stDim.Render(fmt.Sprintf("Direct message · %d messages", x.Messages)), "",
				stDim.Render("A DM's members are fixed: there is nothing to change here."))
			break
		}
		out = append(out, stDim.Render(fmt.Sprintf("#%s · %d messages", cleanText(x.Slug), x.Messages)))
		kv("Topic", text(x.Topic, "none"))
		out = append(out, "", stTitle.Render(fmt.Sprintf("Members (%d)", len(x.Members))))
		for i, u := range x.Members {
			l := pad(cleanText(u.Username), 20) + " " + cleanText(u.Role)
			if a.detail && i == a.sub {
				cur, l = len(out), stSelected.Render(l)
			}
			out = append(out, l)
		}
	case adminPending:
		out = append(out, stTitle.Render(cleanText(x.Name)), stDim.Render("Bot asking to join"))
		kv("Fingerprint", cleanText(x.Fingerprint))
		kv("Source IP", text(x.SourceIP, "unknown"))
		kv("Registered", ago(x.RegisteredAt))
	case adminClient:
		out = append(out, stTitle.Render(cleanText(x.Name)), stDim.Render("Bot"))
		kv("Fingerprint", cleanText(x.Fingerprint))
		kv("Can post", yesNo(x.CanPost != 0))
		kv("Last seen", ago(x.LastSeen))
		kv("Last IP", text(x.LastIP, "none"))
		kv("Client version", text(x.Version, "unknown"))
		kv("Webhook", text(x.Webhook, "none"))
		kv("Reply = mention", reply(x.ReplyMention))
	case adminUser:
		role := "User"
		if x.Role == "admin" {
			role = "Admin"
		}
		out = append(out, stTitle.Render(cleanText(x.Username)), stDim.Render(role+" · "+cleanText(x.Status)))
		kv("Can post", yesNo(x.CanPost != 0))
		kv("Last seen", ago(x.LastSeen))
		kv("Last IP", text(x.LastIP, "none"))
		kv("Reply = mention", reply(x.ReplyMention))
		out = append(out, "", stTitle.Render("SSH keys"))
		if x.ID != a.keysOf || len(a.keys) == 0 {
			out = append(out, stDim.Render("No SSH keys"))
			break
		}
		for i, k := range a.keys {
			l := cleanText(k.Type + " " + k.Fingerprint)
			if a.detail && i == a.sub {
				cur, l = len(out), stSelected.Render(l)
			}
			out = append(out, l, stDim.Render(fmt.Sprintf("  %s added %s by %s, used %s", cleanText(k.Label), ago(k.AddedAt), cleanText(k.AddedBy), ago(k.LastUsedAt))))
		}
	}
	return out, cur
}

// adminPage is a one-page tab: Stats, Audit, File Storage or Install.
func (m *tuiModel) adminPage(rw int) (out []string) {
	a := &m.admin
	switch m.adminTab() {
	case "stats":
		return statsLines(a.stats)
	case "audit":
		for _, e := range a.audit {
			keys := make([]string, 0, len(e.Data))
			for k := range e.Data {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			event := cleanText(e.Event)
			if auditBadRe.MatchString(e.Event) {
				event = stErr.Render(event)
			}
			l := stDim.Render(cleanText(strings.Replace(e.TS, "T", " ", 1))) + " " + event
			for _, k := range keys {
				v, ok := e.Data[k].(string)
				if !ok {
					v = jsonString(e.Data[k])
				}
				l += " " + stDim.Render(cleanText(k)+"=") + strings.ReplaceAll(cleanText(v), "\n", " ")
			}
			out = append(out, l)
		}
		if a.q != "" {
			if len(out) == 0 {
				out = []string{"No events match."}
			}
			out = append([]string{stDim.Render("Filter: " + cleanText(a.q))}, out...)
		} else if len(out) == 0 {
			out = []string{stDim.Render("No events yet.")}
		}
	case "files":
		f := a.data.FileStorage
		pct := 0.0
		if f.Settings.MaxTotal > 0 {
			pct = f.Used / f.Settings.MaxTotal * 100
		}
		out = []string{
			fmt.Sprintf("%s used of %s (%.1f%%), %d file(s)", fmtSize(int64(f.Used)), fmtSize(int64(f.Settings.MaxTotal)), pct, f.FileCount),
			"",
			"Largest file      " + fmtSize(int64(f.Settings.MaxFile)),
			"Per User or Bot   " + fmtSize(int64(f.Settings.MaxUser)),
			"All files         " + fmtSize(int64(f.Settings.MaxTotal)),
		}
	case "install":
		out = []string{"Run on a Bot's machine:", ""}
		for _, u := range a.data.InstallURLs {
			u = cleanText(u)
			out = append(out, "curl -fsSL "+u+"/install/client.sh | bash -s -- "+u)
		}
		if len(a.data.InstallURLs) == 0 {
			out = []string{stDim.Render("No network interfaces detected")}
		}
	}
	return out
}

func statsLines(s adminStats) []string {
	t, c := s.Totals, s.SinceStart
	out := []string{
		stTitle.Render("Totals"),
		fmt.Sprintf("  Messages %.0f · Rooms %.0f · DMs %.0f · Bots %.0f (%.0f pending) · Users %.0f", t["messages"], t["rooms"], t["dms"], t["bots"], t["pendingBots"], t["users"]),
		fmt.Sprintf("  Files %.0f (%s) · Database %s · Up %s", t["files"], fmtSize(int64(t["fileBytes"])), fmtSize(int64(t["dbBytes"])), dur(s.Uptime)),
		"", stTitle.Render("Servers"),
	}
	for _, x := range s.Servers {
		l := fmt.Sprintf("  %s %s up %s", cleanText(x.Role), cleanText(x.Version+" "+x.SHA), dur(x.Uptime))
		if x.MemBytes > 0 {
			l += ", " + fmtSize(int64(x.MemBytes))
		}
		if x.Web != nil {
			l += fmt.Sprintf(", web %d", *x.Web)
		}
		if x.SSH != nil {
			l += fmt.Sprintf(", ssh %d", *x.SSH)
		}
		if x.Reporting != nil && !*x.Reporting {
			l += " " + stErr.Render("not reporting")
		} else if x.Relay != nil && !*x.Relay {
			l += " " + stErr.Render("reconnecting to the backend")
		}
		out = append(out, l)
	}

	// 30 UTC days, today last; days with no messages are 0.
	counts := map[string]int{}
	for _, d := range s.Daily {
		counts[d.Day] = d.N
	}
	var days []int
	for i := 29; i >= 0; i-- {
		days = append(days, counts[time.Now().UTC().AddDate(0, 0, -i).Format("2006-01-02")])
	}
	top := slices.Max(days)
	spark, total := "", 0
	for _, n := range days {
		total += n
		if n == 0 {
			spark += " "
		} else {
			spark += string([]rune("▁▂▃▄▅▆▇█")[(n*8-1)/top])
		}
	}
	out = append(out, "", stTitle.Render("Messages per day, 30 days")+stDim.Render(fmt.Sprintf(" %d in all, most %d", total, top)), "  "+spark)

	out = append(out, "", stTitle.Render("Top senders"))
	for _, x := range s.Senders {
		out = append(out, fmt.Sprintf("  %6d  %s", x.N, cleanText(x.Sender)))
	}
	out = append(out, "", stTitle.Render("Busiest rooms"))
	for _, x := range s.Rooms {
		name := "#" + x.Slug
		if x.Kind == "dm" {
			name = x.Members + " (DM)"
		}
		out = append(out, fmt.Sprintf("  %6d  %s", x.N, cleanText(name)))
	}
	out = append(out, "", stTitle.Render("Connected now"))
	for _, x := range s.Online {
		out = append(out, fmt.Sprintf("  %s: web %d, ssh %d", cleanText(x.Name), x.Web, x.SSH))
	}
	return append(out, "", stTitle.Render("Since start"),
		fmt.Sprintf("  Messages %.0f · Sign-ins %.0f ok, %.0f failed", c["messagesPosted"], c["signInsOK"], c["signInsFailed"]),
		fmt.Sprintf("  Uploads %.0f · Webhooks %.0f delivered, %.0f failed", c["uploads"], c["webhooksOK"], c["webhooksFailed"]))
}
