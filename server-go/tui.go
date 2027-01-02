package main

import (
	"encoding/json"
	"fmt"
	"image"
	"math"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// --- The SSH screen (4.1.0) ---
// One Bubble Tea model per SSH session: rooms on the left, the open room's
// messages, a compose line. It reads the DB directly and listens on the same
// hub as /events, with the same room filtering. Bubble Tea v2 picks the
// colour profile per session, so the package-level styles are safe to share.

// The palette follows terminal-space-program's: named colours in 24-bit hex,
// and every SSH session is drawn in full colour (see sshProgram).
var (
	cAmber = lipgloss.Color("#FFAF00") // titles, my name, unread
	cCyan  = lipgloss.Color("#5FD7FF") // @mentions of others
	cBlue  = lipgloss.Color("#5FAFFF") // other people's names
	cRed   = lipgloss.Color("#FF5F5F") // errors, the bell
	cGray  = lipgloss.Color("#808080") // secondary text
	cLine  = lipgloss.Color("#585858") // borders
	cGreen = lipgloss.Color("#5FFF5F") // receipt: read
	cGold  = lipgloss.Color("#FFFF5F") // receipt: working
	cSky   = lipgloss.Color("#87AFFF") // receipt: delivered
)

var (
	stDim       = lipgloss.NewStyle().Foreground(cGray)
	stTitle     = lipgloss.NewStyle().Foreground(cAmber).Bold(true)
	stNick      = lipgloss.NewStyle().Foreground(cBlue)
	stMe        = lipgloss.NewStyle().Foreground(cAmber)
	stMention   = lipgloss.NewStyle().Foreground(cCyan)
	stMentionMe = lipgloss.NewStyle().Foreground(lipgloss.Color("#000000")).Background(cAmber).Bold(true)
	stSelected  = lipgloss.NewStyle().Reverse(true)
	stErr       = lipgloss.NewStyle().Foreground(cRed)
	stUnread    = lipgloss.NewStyle().Foreground(cAmber).Bold(true)
	stBell      = lipgloss.NewStyle().Foreground(cRed).Bold(true)
	stRead      = lipgloss.NewStyle().Foreground(cGreen).Bold(true)
	stWorking   = lipgloss.NewStyle().Foreground(cGold).Bold(true)
	stDelivered = lipgloss.NewStyle().Foreground(cSky).Bold(true)
	stBar       = lipgloss.NewStyle().Foreground(cAmber)
	stBox       = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(cLine)
)

const tuiPage = 50 // messages per history page

type tuiFile struct {
	ID       string `json:"id"`
	Filename string `json:"filename"`
	Size     int64  `json:"size"`
	Mime     string `json:"mime_type"`
}

// tuiMessage is the API's message object, as GET /messages and the
// "message" event carry it.
type tuiMessage struct {
	ID        int64     `json:"id"`
	Timestamp string    `json:"timestamp"`
	Sender    string    `json:"sender"`
	Content   string    `json:"content"`
	Mentions  []string  `json:"mentions"`
	Files     []tuiFile `json:"files"`
	ReplyToID *int64    `json:"reply_to_id"`
	Room      string    `json:"room"`
	ReadBy    []string  `json:"readBy"`
	EngagedBy []string  `json:"engagedBy"`
	Delivered []string  `json:"deliveredTo"`
}

type tuiRoom struct {
	ID                         int64
	Slug, Label, Access, Topic string
	Archived                   bool
	Role                       string
}

type hubMsg []sseEvent

type tuiModel struct {
	observerID int64
	me         string
	canPost    bool
	isAdmin    bool
	ip         string // the client's address, for the audit log
	admin      tuiAdmin
	confirm    *tuiConfirm // a y/n question in the footer
	sub        *sseClient
	done       chan struct{}

	rooms    []tuiRoom
	cur      int
	unread   map[string]int // room slug → messages that arrived while it wasn't open
	msgs     []tuiMessage   // the open room's, oldest first
	hasOlder bool
	members  []string // the open room's, for @ completion
	readDone map[int64]bool
	bell     int // this User's mentions with no read receipt

	scroll  int // lines up from the bottom
	sel     int // selected message index, -1 for none
	replyTo *tuiMessage
	input   textarea.Model
	dmMode  bool
	// 4.9.0: ← from an empty compose box moves to the room list.
	roomFocus bool
	roomSel   int
	files     tuiFiles               // the /files browser and its preview
	thumbs    map[string]image.Image // 5.2.0: feed previews by file id (nil: none)
	thumbAt   []thumbPos             // where the last layout put them
	saved     string                 // the compose text while the DM prompt is up
	comp      struct {               // Tab completion in progress
		active    bool
		pos, idx  int
		base, was string
	}
	status      string
	confirmQuit bool     // Esc asked "quit?"; Esc or y again quits
	showHelp    bool     // the ? overlay
	info        []string // a page of text such as /scp's, closed by any key
	loc         *time.Location
	bellOn      bool
	lastRoom    string // the room to open first: the one left open last time, else general
	w, h        int
}

// newCompose is the compose box: Enter sends, Shift+Enter (in terminals that
// report it), Alt+Enter or Ctrl+J start a new line, and it grows to 6 lines.
func newCompose() textarea.Model {
	in := textarea.New()
	in.KeyMap.Paste.SetEnabled(false) // Ctrl+V would read the server's clipboard; terminal paste still works
	in.KeyMap.InsertNewline.SetKeys("shift+enter", "alt+enter", "ctrl+j")
	in.ShowLineNumbers = false
	in.Prompt = "> "
	in.CharLimit = 4096
	in.DynamicHeight, in.MinHeight, in.MaxHeight = true, 1, 6
	s := in.Styles()
	s.Focused.CursorLine = lipgloss.NewStyle()
	s.Focused.EndOfBuffer = lipgloss.NewStyle()
	in.SetStyles(s)
	in.SetHeight(1)
	return in
}

func newTUI(observerID int64, username string) *tuiModel {
	in := newCompose()
	m := &tuiModel{observerID: observerID, me: username, input: in, sel: -1,
		unread: map[string]int{}, readDone: map[int64]bool{}, thumbs: map[string]image.Image{}, done: make(chan struct{})}
	m.sub = &sseClient{username: username, observerID: observerID, wake: make(chan struct{}, 1)}
	sseMu.Lock()
	sseClients[m.sub] = true
	sseMu.Unlock()
	m.refreshUser()
	m.loadPrefs("")
	m.loadRooms(m.lastRoom)
	if r := m.curRoom(); r != nil && r.Slug != m.lastRoom { // left, or gone since
		m.loadRooms("general")
	}
	m.recountBell()
	return m
}

// loadPrefs reads the User's SSH screen settings. The time zone is the saved
// one, else the TZ the client sent (SendEnv TZ), else the server's
// DEFAULT_TZ, else UTC.
func (m *tuiModel) loadPrefs(clientTZ string) {
	m.loc, m.bellOn, m.lastRoom = time.UTC, true, "general"
	o := mustRow("SELECT tz, ssh_bell, ssh_room FROM observers WHERE id = ?", m.observerID)
	if o == nil {
		return
	}
	m.bellOn = o.Int("ssh_bell") != 0
	if r := o.Str("ssh_room"); r != "" {
		m.lastRoom = r
	}
	for _, name := range []string{o.Str("tz"), clientTZ, os.Getenv("DEFAULT_TZ")} {
		if name == "" {
			continue
		}
		if loc, err := time.LoadLocation(name); err == nil {
			m.loc = loc
			return
		}
	}
}

// close unhooks the session from the hub; the SSH layer calls it when the
// connection ends.
func (m *tuiModel) close() {
	sseMu.Lock()
	delete(sseClients, m.sub)
	sseMu.Unlock()
	close(m.done)
}

// principal includes this session's superuser mode.
func (m *tuiModel) principal() Principal { return m.sub.sshPrincipal() }

// mayRead checks room r before its history is read, and logs a superuser's
// read of a room they aren't in, as the web page's list reads do (path is the
// web request's).
func (m *tuiModel) mayRead(r *tuiRoom, path string) bool {
	p, room := m.principal(), getRoom(r.ID)
	if roomAccess(p, room) == "none" {
		return false
	}
	auditSuperuserRead(p, room, path)
	return true
}

// superuserCommand is /superuser [on|off]: for this session only.
func (m *tuiModel) superuserCommand(arg string) {
	if !m.refreshUser() || !m.isAdmin {
		m.status = "Only admins can use superuser mode."
		return
	}
	on := !m.sub.superuser.Load()
	switch strings.ToLower(arg) {
	case "on":
		on = true
	case "off":
		on = false
	case "":
	default:
		m.status = "Usage: /superuser [on|off]"
		return
	}
	m.sub.superuser.Store(on)
	logEvent("superuser.toggled", "admin", m.me, "on", on, "admin_session_id", "ssh:"+m.me)
	prefer := ""
	if r := m.curRoom(); !on && r != nil && r.Role == "" {
		prefer = "general"
	}
	m.loadRooms(prefer)
	m.status = "Superuser mode off."
	if on {
		m.status = "Superuser mode on: reads of rooms you aren't in are logged."
	}
}

// wait delivers the next batch of hub events to Update.
func (m *tuiModel) wait() tea.Cmd {
	return func() tea.Msg {
		select {
		case <-m.sub.wake:
			return hubMsg(m.sub.take())
		case <-m.done:
			return nil
		}
	}
}

func (m *tuiModel) Init() tea.Cmd { return tea.Batch(m.input.Focus(), m.wait()) }

// --- Loading ---

// tuiConfirm is a question answered by y (do runs) or anything else.
type tuiConfirm struct {
	text string
	do   func()
}

// refreshUser re-reads can_post and the role; false once the account isn't active.
func (m *tuiModel) refreshUser() bool {
	o := mustRow("SELECT can_post, role FROM observers WHERE id = ? AND status = 'active'", m.observerID)
	m.canPost = o != nil && o.Int("can_post") == 1
	m.isAdmin = o != nil && o.Str("role") == "admin"
	if !m.isAdmin && m.sub != nil {
		m.sub.superuser.Store(false)
	}
	return o != nil
}

func (m *tuiModel) curRoom() *tuiRoom {
	if m.cur < len(m.rooms) {
		return &m.rooms[m.cur]
	}
	return nil
}

// loadRooms reads the rooms this User can read, as GET /rooms does, and
// opens prefer (a slug) if it's there, else keeps the open room, else the
// first.
func (m *tuiModel) loadRooms(prefer string) {
	p := m.principal()
	open := ""
	if r := m.curRoom(); r != nil {
		open = r.Slug
	}
	m.rooms = nil
	if ids := readableRoomIds(p); len(ids) > 0 {
		for _, room := range mustRows("SELECT * FROM rooms WHERE id IN ("+placeholders(len(ids))+") ORDER BY kind, slug", ids...) {
			j := roomJson(room, p)
			label := "#" + j.Str("slug")
			if j.Str("kind") == "dm" {
				label = "@" + j.Str("name")
			}
			m.rooms = append(m.rooms, tuiRoom{ID: j.Int("id"), Slug: j.Str("slug"), Label: label, Access: j.Str("access"),
				Topic: j.Str("topic"), Archived: j.Get("archived") == true, Role: j.Str("role")})
		}
	}
	want := prefer
	if want == "" {
		want = open
	}
	m.cur = 0
	for i, r := range m.rooms {
		if r.Slug == want {
			m.cur = i
		}
	}
	if r := m.curRoom(); r == nil || r.Slug != open || prefer != "" {
		m.openRoom(m.cur)
	}
}

func (m *tuiModel) openRoom(i int) {
	m.cur, m.msgs, m.members, m.hasOlder = i, nil, nil, false
	m.scroll, m.sel, m.replyTo = 0, -1, nil
	r := m.curRoom()
	if r == nil {
		return
	}
	delete(m.unread, r.Slug)
	if m.observerID > 0 && r.Slug != m.lastRoom && r.Role != "" { // a superuser view isn't remembered
		m.lastRoom = r.Slug
		mustExec("UPDATE observers SET ssh_room = ? WHERE id = ?", r.Slug, m.observerID)
	}
	if !m.mayRead(r, "/messages") {
		return
	}
	m.msgs, m.hasOlder = loadMessagePage(r.ID, math.MaxInt64)
	active := activePrincipalNames()
	for _, u := range mustRows("SELECT username FROM room_members WHERE room_id = ? ORDER BY username", r.ID) {
		if n := u.Str("username"); active[n] {
			m.members = append(m.members, n)
		}
	}
}

// loadMessagePage is up to tuiPage messages of a room older than before,
// oldest first, and whether there are more.
func loadMessagePage(roomID, before int64) ([]tuiMessage, bool) {
	rows := mustRows("SELECT "+MSG_COLS+" FROM messages WHERE room_id = ? AND id < ? ORDER BY id DESC LIMIT ?", roomID, before, tuiPage+1)
	more := len(rows) > tuiPage
	if more {
		rows = rows[:tuiPage]
	}
	for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
		rows[i], rows[j] = rows[j], rows[i]
	}
	var out []tuiMessage
	json.Unmarshal(marshal(withReceipts(dbRowsToMessages(rows))), &out)
	return out, more
}

func (m *tuiModel) loadOlder() {
	r := m.curRoom()
	if r == nil || !m.hasOlder || len(m.msgs) == 0 || !m.mayRead(r, "/messages") {
		return
	}
	older, more := loadMessagePage(r.ID, m.msgs[0].ID)
	m.msgs, m.hasOlder = append(older, m.msgs...), more
	if m.sel >= 0 {
		m.sel += len(older)
	}
}

// recountBell: mentions of this User, in rooms they can read, with no read
// receipt. ponytail: json_each over the readable rooms on every recount;
// index mentions if the table gets big.
func (m *tuiModel) recountBell() {
	ids := readableRoomIds(sshPrincipal(m.observerID)) // own rooms, superuser or not
	if len(ids) == 0 {
		m.bell = 0
		return
	}
	args := append([]any{m.me, m.me}, ids...)
	args = append(args, m.me)
	m.bell = int(mustRow(`SELECT COUNT(DISTINCT m.id) AS n FROM messages m, json_each(m.mentions) je
     WHERE je.value = ? AND m.sender != ? AND m.room_id IN (`+placeholders(len(ids))+`)
       AND NOT EXISTS (SELECT 1 FROM message_receipts r WHERE r.message_id = m.id AND r.username = ? AND r.kind = 'read')`, args...).Int("n"))
}

// markAllMentionsRead clears the bell: every unread mention of me in the
// rooms I can read gets a read receipt.
func (m *tuiModel) markAllMentionsRead() {
	ids := readableRoomIds(sshPrincipal(m.observerID)) // no receipts in rooms they aren't in
	if len(ids) == 0 {
		return
	}
	args := append([]any{m.me, m.me}, ids...)
	args = append(args, m.me)
	rows := mustRows(`SELECT DISTINCT m.id, m.room_id FROM messages m, json_each(m.mentions) je
     WHERE je.value = ? AND m.sender != ? AND m.room_id IN (`+placeholders(len(ids))+`)
       AND NOT EXISTS (SELECT 1 FROM message_receipts r WHERE r.message_id = m.id AND r.username = ? AND r.kind = 'read')
     ORDER BY m.id`, args...)
	done := 0
	for _, row := range rows {
		if markReadAs(m.observerID, m.me, row.Int("id"), row.Int("room_id")) {
			m.readDone[row.Int("id")] = true
			done++
		}
	}
	m.recountBell()
	m.status = fmt.Sprintf("Marked %d mentions read", done)
}

// --- Pure logic (tui_test.go) ---

// addReceipt records a live receipt event on a message (once per name).
func (msg *tuiMessage) addReceipt(kind, who string) {
	list := map[string]*[]string{"read": &msg.ReadBy, "engaged": &msg.EngagedBy, "delivered": &msg.Delivered}[kind]
	if list != nil && who != "" && !slices.Contains(*list, who) {
		*list = append(*list, who)
	}
}

// receiptStates puts each recipient in their furthest state: read, then
// working (engaged: a bot has picked the message up), then delivered. The
// sender's own receipts don't count, and nor do the viewer's: the screen
// marks every message read as it comes into view, so they'd always be there.
func receiptStates(msg tuiMessage, me string) (read, working, delivered []string) {
	seen := map[string]bool{msg.Sender: true, me: true}
	take := func(names []string) (out []string) {
		for _, n := range names {
			if !seen[n] {
				seen[n] = true
				out = append(out, n)
			}
		}
		return out
	}
	read = take(msg.ReadBy)
	working = take(msg.EngagedBy)
	delivered = take(msg.Delivered)
	return
}

// receiptBadge: ✓ read, ◐ working, ↓ delivered, each with a count.
func receiptBadge(msg tuiMessage, me string) string {
	read, working, delivered := receiptStates(msg, me)
	var parts []string
	if len(read) > 0 {
		parts = append(parts, stRead.Render(fmt.Sprintf("✓%d", len(read))))
	}
	if len(working) > 0 {
		parts = append(parts, stWorking.Render(fmt.Sprintf("◐%d", len(working))))
	}
	if len(delivered) > 0 {
		parts = append(parts, stDelivered.Render(fmt.Sprintf("↓%d", len(delivered))))
	}
	return strings.Join(parts, " ")
}

// receiptDetail names who is in each state, for the selected message.
func receiptDetail(msg tuiMessage, me string) string {
	read, working, delivered := receiptStates(msg, me)
	out := stDim.Render(fmt.Sprintf("#%d", msg.ID))
	any := false
	for _, s := range []struct {
		label string
		st    lipgloss.Style
		names []string
	}{{"✓ read", stRead, read}, {"◐ working", stWorking, working}, {"↓ delivered", stDelivered, delivered}} {
		if len(s.names) > 0 {
			out += stDim.Render(" · ") + s.st.Render(s.label) + ": " + cleanText(strings.Join(s.names, ", "))
			any = true
		}
	}
	if !any {
		out += stDim.Render(" · no receipts yet")
	}
	return out + stDim.Render(" · r reply · Esc deselect")
}

// cleanText drops control characters (C0, DEL, C1) and bidi overrides, so a
// message can't move the cursor, set the title or reorder the screen. Tabs
// become spaces; newlines stay, the layout splits on them.
func cleanText(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n':
			return r
		case r == '\t':
			return ' '
		case r < 0x20 || r == 0x7f || r >= 0x80 && r < 0xa0:
			return -1
		case r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069:
			return -1
		}
		return r
	}, s)
}

// noteIncoming files a live message: appended if its room is open (true),
// else counted unread for its room unless this User sent it.
func (m *tuiModel) noteIncoming(msg tuiMessage) bool {
	if r := m.curRoom(); r != nil && r.Slug == msg.Room {
		if n := len(m.msgs); n == 0 || msg.ID > m.msgs[n-1].ID {
			m.msgs = append(m.msgs, msg)
		}
		return true
	}
	if msg.Sender != m.me {
		m.unread[msg.Room]++
	}
	return false
}

// messagesToMark: the shown messages from someone else not yet marked read
// by this session. Like the web page, everything in view counts as read.
func messagesToMark(shown []tuiMessage, me string, done map[int64]bool) []int64 {
	var ids []int64
	for _, msg := range shown {
		if msg.Sender != me && !done[msg.ID] {
			ids = append(ids, msg.ID)
		}
	}
	return ids
}

// completeMention completes the @word at pos (a rune index) to the nth
// member whose name starts with what's typed after the @ (case-insensitive),
// skipping me. ok is false when the cursor isn't on an @word or nothing
// matches.
func completeMention(value string, pos int, members []string, me string, n int) (out string, newPos int, ok bool) {
	rs := []rune(value)
	pos = min(max(pos, 0), len(rs))
	start := pos
	for start > 0 && !unicode.IsSpace(rs[start-1]) {
		start--
	}
	if start >= len(rs) || rs[start] != '@' {
		return value, pos, false
	}
	prefix := strings.ToLower(string(rs[start+1 : pos]))
	var cands []string
	for _, u := range members {
		if u != me && strings.HasPrefix(strings.ToLower(u), prefix) {
			cands = append(cands, u)
		}
	}
	if len(cands) == 0 {
		return value, pos, false
	}
	end := pos
	for end < len(rs) && !unicode.IsSpace(rs[end]) {
		end++
	}
	pick := "@" + cands[n%len(cands)] + " "
	out = string(rs[:start]) + pick + strings.TrimLeft(string(rs[end:]), " ")
	return out, start + len([]rune(pick)), true
}

// --- Layout ---

func fmtSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// highlightMentions styles each @name the message mentions; mentions of me
// stand out.
func highlightMentions(text string, mentions []string, me string) string {
	if len(mentions) == 0 {
		return text
	}
	alts := make([]string, len(mentions))
	for i, u := range mentions {
		alts[i] = regexp.QuoteMeta(u)
	}
	re := regexp.MustCompile(`(?i)@(` + strings.Join(alts, "|") + `)\b`)
	return re.ReplaceAllStringFunc(text, func(s string) string {
		if strings.EqualFold(s[1:], me) {
			return stMentionMe.Render(s)
		}
		return stMention.Render(s)
	})
}

// dims: rooms pane width (0 when the terminal is narrow), message pane
// width, message pane height.
func (m *tuiModel) dims() (leftW, rightW, bodyH int) {
	if m.w >= 70 {
		leftW = 24
	}
	rightW = m.w
	if leftW > 0 {
		rightW = m.w - leftW - 3
	}
	input := m.input.Height()
	if m.admin.on { // the admin view takes the sidebar's place
		leftW, rightW, input = 0, m.w, 1
	}
	bodyH = m.h - 4 - input // title, the compose box and its border, footer
	if m.replyTo != nil && !m.admin.on {
		bodyH--
	}
	return leftW, max(rightW, 10), max(bodyH, 1)
}

// layout renders the open room's messages as screen lines of at most
// width cells; owner[i] is the message index of line i (-1: a date line).
func (m *tuiModel) layout(width int) (lines []string, owner []int) {
	m.thumbAt = m.thumbAt[:0]
	day := ""
	for i, msg := range m.msgs {
		t, _ := parseISO(msg.Timestamp)
		t = t.In(m.loc)
		if d := t.Format("Mon 2 Jan 2006"); d != day {
			day = d
			lines, owner = append(lines, stDim.Render("── "+d+" ──")), append(owner, -1)
		}
		ts := t.Format("15:04")
		if i == m.sel {
			ts = stSelected.Render(ts)
		} else {
			ts = stDim.Render(ts)
		}
		nick := stNick
		if msg.Sender == m.me {
			nick = stMe
		}
		head := ts + " " + nick.Render(cleanText(msg.Sender)) + " "
		if msg.ReplyToID != nil {
			head += stDim.Render(fmt.Sprintf("↳ #%d", *msg.ReplyToID)) + " "
		}
		paras := strings.Split(highlightMentions(cleanText(msg.Content), msg.Mentions, m.me), "\n")
		paras[0] = head + paras[0]
		for _, f := range msg.Files {
			paras = append(paras, stDim.Render("📎 "+cleanText(f.Filename)+" ("+fmtSize(f.Size)+")"))
		}
		if b := receiptBadge(msg, m.me); b != "" {
			paras[len(paras)-1] += "  " + b
		}
		// A bar down the left marks messages that mention me.
		bar := " "
		if msg.Sender != m.me && slices.Contains(msg.Mentions, m.me) {
			bar = stBar.Render("▌")
		}
		for j, p := range paras {
			for k, l := range strings.Split(ansi.Wrap(p, width-3, ""), "\n") {
				if j > 0 || k > 0 {
					l = "  " + l // continuation lines hang under the time
				}
				lines, owner = append(lines, bar+l), append(owner, i)
			}
		}
		// Pictures get a small preview under the message: blank rows here,
		// drawn over by View.
		for _, f := range msg.Files {
			if img := m.thumb(f); img != nil {
				m.thumbAt = append(m.thumbAt, thumbPos{line: len(lines), id: f.ID, img: img, cols: thumbCols(img, width-3)})
				for range thumbRows {
					lines, owner = append(lines, bar), append(owner, i)
				}
			}
		}
	}
	return lines, owner
}

// window is the slice of layout lines on screen, given scroll.
func window(total, bodyH, scroll int) (top, bottom int) {
	bottom = max(total-scroll, 0)
	return max(bottom-bodyH, 0), bottom
}

// shown is the messages with at least one line on screen.
func (m *tuiModel) shown() []tuiMessage {
	if m.w == 0 {
		return nil
	}
	_, rw, bodyH := m.dims()
	_, owner := m.layout(rw)
	top, bottom := window(len(owner), bodyH, m.scroll)
	seen := map[int]bool{}
	var out []tuiMessage
	for _, i := range owner[top:bottom] {
		if i >= 0 && !seen[i] {
			seen[i] = true
			out = append(out, m.msgs[i])
		}
	}
	return out
}

// markShown marks read the messages now on screen, as the web page marks
// what scrolls into view.
func (m *tuiModel) markShown() {
	r := m.curRoom()
	// Nothing is read behind the admin view, and a superuser leaves no
	// receipts in a room they aren't in.
	if r == nil || m.admin.on || r.Role == "" {
		return
	}
	ids := messagesToMark(m.shown(), m.me, m.readDone)
	for _, id := range ids {
		if markReadAs(m.observerID, m.me, id, r.ID) {
			m.readDone[id] = true
		}
	}
	if len(ids) > 0 {
		m.recountBell()
	}
}

// keepSelectionVisible scrolls so the selected message is on screen.
func (m *tuiModel) keepSelectionVisible() {
	if m.sel < 0 {
		return
	}
	_, rw, bodyH := m.dims()
	_, owner := m.layout(rw)
	first, last := -1, -1
	for i, o := range owner {
		if o == m.sel {
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	if first < 0 {
		return
	}
	top, bottom := window(len(owner), bodyH, m.scroll)
	if first < top {
		m.scroll = max(len(owner)-bodyH-first, 0)
	} else if last >= bottom {
		m.scroll = max(len(owner)-last-1, 0)
	}
}

// --- Update ---

func (m *tuiModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	if !m.safely(func() { cmd = m.update(msg) }) {
		m.status = "Something went wrong; see the server log."
	}
	return m, cmd
}

// safely runs fn, turning a DB panic into false so one bad query doesn't end
// the session.
func (m *tuiModel) safely(fn func()) (ok bool) {
	defer func() {
		if e := recover(); e != nil {
			logError("ssh screen:", e)
			ok = false
		}
	}()
	fn()
	return true
}

func (m *tuiModel) update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
		m.input.SetWidth(max(m.w-2, 10))
		m.markShown()
		return nil
	case kickMsg:
		return tea.Quit
	case hubMsg:
		if m.onHub(msg) && m.bellOn {
			return tea.Batch(m.wait(), tea.Raw("\a"))
		}
		return m.wait()
	case tea.KeyPressMsg:
		if cmd, handled := m.onKey(msg); handled {
			return cmd
		}
	}
	var cmd tea.Cmd
	if m.admin.on { // pastes go to the prompt, never to the compose box
		if m.admin.asking() {
			m.admin.ask, cmd = m.admin.ask.Update(msg)
		}
		return cmd
	}
	m.input, cmd = m.input.Update(msg)
	return cmd
}

// onHub applies a batch of hub events; it reports whether one is a new
// Message from someone else that mentions me (the bell).
func (m *tuiModel) onHub(events hubMsg) (mentioned bool) {
	recount := false
	for _, ev := range events {
		switch ev.event {
		case "message":
			var msg tuiMessage
			if json.Unmarshal([]byte(ev.data), &msg) != nil {
				continue
			}
			_, rw, _ := m.dims()
			before := 0
			if m.scroll > 0 {
				before = len(m.layoutLines(rw))
			}
			if m.noteIncoming(msg) && m.scroll > 0 {
				m.scroll += len(m.layoutLines(rw)) - before // keep the view still while scrolled up
			}
			for _, u := range msg.Mentions {
				if u == m.me && msg.Sender != m.me {
					recount, mentioned = true, true
				}
			}
		case "rooms":
			m.refreshUser()
			m.loadRooms("")
		case "resync": // a split frontend reconnected to the backend: events may be missing
			m.refreshUser()
			m.loadRooms("")
			m.openRoom(m.cur)
			recount = true
		case "deleted":
			var d struct{ IDs []int64 }
			json.Unmarshal([]byte(ev.data), &d)
			gone := map[int64]bool{}
			for _, id := range d.IDs {
				gone[id] = true
			}
			kept := m.msgs[:0]
			for _, x := range m.msgs {
				if !gone[x.ID] {
					kept = append(kept, x)
				}
			}
			m.msgs = kept
			if m.replyTo != nil && gone[m.replyTo.ID] {
				m.replyTo = nil
			}
			m.sel = min(m.sel, len(m.msgs)-1)
			recount = true
		case "read", "engaged", "delivered":
			var d struct {
				ID                   int64
				Reader, Engager, Bot string
			}
			json.Unmarshal([]byte(ev.data), &d)
			who := d.Reader + d.Engager + d.Bot // exactly one is set
			for i := range m.msgs {
				if m.msgs[i].ID == d.ID {
					m.msgs[i].addReceipt(ev.event, who)
				}
			}
			recount = recount || ev.event == "read" && who == m.me
		}
	}
	m.markShown()
	if recount {
		m.recountBell()
	}
	return mentioned
}

func (m *tuiModel) layoutLines(width int) []string {
	lines, _ := m.layout(width)
	return lines
}

// onKey handles the screen's own keys; anything else goes to the input.
func (m *tuiModel) onKey(k tea.KeyPressMsg) (tea.Cmd, bool) {
	key := k.String()
	if m.showHelp || m.info != nil {
		m.showHelp, m.info = false, nil
		return nil, true
	}
	if (key == "?" && m.input.Value() == "" && !m.dmMode && !m.admin.asking()) || key == "f1" {
		m.showHelp = true
		return nil, true
	}
	if m.confirmQuit {
		m.confirmQuit, m.status = false, ""
		if key == "esc" || key == "y" || key == "Y" {
			return tea.Quit, true
		}
		return nil, true // any other key stays
	}
	if c := m.confirm; c != nil {
		m.confirm, m.status = nil, ""
		if key == "y" || key == "Y" {
			c.do()
		}
		return nil, true
	}
	if key == "ctrl+c" {
		return tea.Quit, true
	}
	if m.admin.on {
		m.adminKey(k)
		return nil, true
	}
	if m.files.on {
		m.filesKey(key)
		return nil, true
	}
	if m.roomFocus {
		n := len(m.rooms) + 1 // the rooms, then Files, then an admin's Admin
		if m.isAdmin {
			n++
		}
		switch key {
		case "up":
			m.roomSel = (m.roomSel + n - 1) % max(n, 1)
		case "down":
			m.roomSel = (m.roomSel + 1) % max(n, 1)
		case "enter", "right":
			m.roomFocus = false
			if key == "enter" && m.roomSel == len(m.rooms) {
				m.openFiles()
			} else if key == "enter" && m.roomSel == len(m.rooms)+1 {
				m.openAdmin("")
			} else if key == "enter" && m.roomSel < len(m.rooms) {
				m.openRoom(m.roomSel)
				m.markShown()
			}
		case "esc", "left":
			m.roomFocus = false
		default: // typing goes back to the compose box
			m.roomFocus = false
			return nil, false
		}
		return nil, true
	}
	if key != "tab" {
		m.comp.active = false
	}
	if key != "enter" {
		m.status = ""
	}
	_, rw, bodyH := m.dims()
	switch key {
	case "ctrl+c":
		return tea.Quit, true
	case "esc":
		switch {
		case m.dmMode:
			m.endDM()
		case m.replyTo != nil:
			m.replyTo = nil
		case m.sel >= 0:
			m.sel, m.scroll = -1, 0
		default:
			m.confirmQuit, m.status = true, "Quit SideChat? Esc or y to quit, any other key to stay"
		}
		return nil, true
	case "ctrl+n", "alt+down", "ctrl+p", "alt+up":
		if n := len(m.rooms); n > 0 && !m.dmMode {
			d := 1
			if key == "ctrl+p" || key == "alt+up" {
				d = n - 1
			}
			m.openRoom((m.cur + d) % n)
			m.markShown()
		}
		return nil, true
	case "left":
		if m.input.Value() != "" || m.dmMode || len(m.rooms) == 0 {
			return nil, false
		}
		m.roomFocus, m.roomSel = true, m.cur
		return nil, true
	case "up":
		if m.input.LineCount() > 1 && m.input.Line() > 0 {
			return nil, false // move within a multi-line message
		}
		if len(m.msgs) == 0 {
			return nil, true
		}
		switch {
		case m.sel < 0:
			m.sel = len(m.msgs) - 1
		case m.sel == 0 && m.hasOlder:
			m.loadOlder()
			m.sel--
		case m.sel > 0:
			m.sel--
		}
		m.keepSelectionVisible()
		m.markShown()
		return nil, true
	case "down":
		if m.input.LineCount() > 1 && m.input.Line() < m.input.LineCount()-1 {
			return nil, false
		}
		if m.sel >= 0 {
			m.sel++
			if m.sel >= len(m.msgs) {
				m.sel, m.scroll = -1, 0
			}
			m.keepSelectionVisible()
			m.markShown()
		}
		return nil, true
	case "pgup":
		total := len(m.layoutLines(rw))
		m.scroll += max(bodyH-1, 1)
		if m.scroll > total-bodyH {
			if m.hasOlder {
				m.loadOlder()
				total = len(m.layoutLines(rw))
			}
			m.scroll = min(m.scroll, max(total-bodyH, 0))
		}
		m.markShown()
		return nil, true
	case "pgdown":
		m.scroll = max(m.scroll-max(bodyH-1, 1), 0)
		m.markShown()
		return nil, true
	case "ctrl+x": // not ^A: that's the input's line-start key
		m.markAllMentionsRead()
		return nil, true
	case "ctrl+r":
		if m.sel >= 0 && m.sel < len(m.msgs) {
			x := m.msgs[m.sel]
			m.replyTo = &x
		} else if n := len(m.msgs); n > 0 {
			x := m.msgs[n-1]
			m.replyTo = &x
		}
		return nil, true
	case "r": // plain r replies while a message is selected and nothing is typed
		if m.sel >= 0 && m.sel < len(m.msgs) && !m.dmMode && m.input.Value() == "" {
			x := m.msgs[m.sel]
			m.replyTo, m.sel = &x, -1 // back to typing: the next r is a letter
			return nil, true
		}
		return nil, false
	case "ctrl+d", "ctrl+o":
		if !m.dmMode {
			m.dmMode, m.saved = true, m.input.Value()
			m.input.SetValue("")
			m.setPrompt("DM with @")
		}
		return nil, true
	case "tab":
		m.complete()
		return nil, true
	case "enter":
		if m.dmMode {
			m.openDM()
			return nil, true
		}
		if strings.TrimSpace(m.input.Value()) == "" && m.sel >= 0 && m.sel < len(m.msgs) {
			m.openPicture(m.msgs[m.sel]) // Enter on a selected message with a picture
			return nil, true
		}
		return m.send(), true
	}
	return nil, false
}

// complete is Tab: complete the @word at the cursor; Tab again cycles.
func (m *tuiModel) complete() {
	if !m.comp.active || m.input.Value() != m.comp.was {
		m.comp.base, m.comp.pos, m.comp.idx = m.input.Value(), m.cursorPos(), 0
	} else {
		m.comp.idx++
	}
	out, p, ok := completeMention(m.comp.base, m.comp.pos, m.members, m.me, m.comp.idx)
	if !ok {
		m.comp.active = false
		return
	}
	m.input.SetValue(out)
	m.setCursor(p)
	m.comp.active, m.comp.was = true, out
}

// cursorPos is the cursor as a rune offset into the whole compose text.
func (m *tuiModel) cursorPos() int {
	lines := strings.Split(m.input.Value(), "\n")
	p := 0
	for i := 0; i < m.input.Line() && i < len(lines); i++ {
		p += len([]rune(lines[i])) + 1
	}
	return p + m.input.Column()
}

// setCursor puts the cursor at rune offset p of the compose text.
func (m *tuiModel) setCursor(p int) {
	rs := []rune(m.input.Value())
	row, col := 0, 0
	for _, r := range rs[:min(max(p, 0), len(rs))] {
		if r == '\n' {
			row, col = row+1, 0
		} else {
			col++
		}
	}
	m.input.MoveToBegin()
	for m.input.Line() < row {
		was := m.input.Line()
		m.input.CursorDown()
		if m.input.Line() == was && m.input.Column() == 0 {
			break
		}
	}
	m.input.SetCursorColumn(col)
}

// setPrompt changes the compose prompt; SetWidth re-measures it.
func (m *tuiModel) setPrompt(p string) {
	m.input.Prompt = p
	m.input.SetWidth(max(m.w-2, 10))
}

func (m *tuiModel) endDM() {
	m.dmMode = false
	m.setPrompt("> ")
	m.input.SetValue(m.saved)
}

// openDM is POST /rooms/dm from the prompt.
func (m *tuiModel) openDM() {
	name := strings.TrimPrefix(strings.TrimSpace(m.input.Value()), "@")
	if name == "" {
		m.endDM()
		return
	}
	if m.dmTo(name) {
		m.endDM()
		m.markShown()
	}
}

// dmTo opens (creating if needed) the DM with name; false leaves the reason
// in the status line.
func (m *tuiModel) dmTo(name string) bool {
	if !m.refreshUser() {
		m.status = "Your account is no longer active."
		return false
	}
	if !m.canPost {
		m.status = "Your account can't post, so it can't start a DM."
		return false
	}
	slug, errMsg := openDMAs(m.principal(), m.observerID, name)
	if slug == "" {
		m.status = errMsg
		return false
	}
	m.loadRooms(slug)
	return true
}

// tuiCommands are the slash commands; "//" at the start sends a literal "/".
var tuiCommands = []struct{ name, args, help string }{
	{"/help", "", "keys and commands (also ?)"},
	{"/join", "#room", "open one of your rooms"},
	{"/msg", "@user [text]", "open a DM, sending text if given"},
	{"/who", "", "who is in this room"},
	{"/files", "", "browse this room's files; Enter previews text, Markdown and pictures"},
	{"/scp", "", "how to send a file into this room or a DM with scp"},
	{"/read", "", "mark all your mentions read (also ^X)"},
	{"/tz", "[Area/City]", "show or set your time zone"},
	{"/bell", "[on|off]", "bell when you're mentioned"},
	{"/superuser", "[on|off]", "admins: read every room and DM (logged), this session only"},
	{"/delete", "[id …]", "admins: delete the selected message, or those ids"},
	{"/admin", "[tab]", "admins: the settings (also /settings): people, rooms, stats, audit, files, install"},
	{"/quit", "", "leave SideChat"},
}

func (m *tuiModel) command(line string) tea.Cmd {
	name, arg, _ := strings.Cut(line, " ")
	arg = strings.TrimSpace(arg)
	m.input.SetValue("")
	switch strings.ToLower(name) {
	case "/help", "/?":
		m.showHelp = true
	case "/join":
		want := strings.ToLower(strings.TrimPrefix(arg, "#"))
		for i, r := range m.rooms {
			if want != "" && (strings.ToLower(r.Slug) == want || strings.ToLower(strings.TrimPrefix(r.Label, "#")) == want) {
				m.openRoom(i)
				m.markShown()
				return nil
			}
		}
		m.status = "You're not in a room called " + cleanText(arg) + "."
	case "/msg":
		target, text, _ := strings.Cut(arg, " ")
		target = strings.TrimPrefix(target, "@")
		if target == "" {
			m.status = "Usage: /msg @user [text]"
			return nil
		}
		if m.dmTo(target) {
			m.markShown()
			if text = strings.TrimSpace(text); text != "" {
				m.postText(text)
			}
		}
	case "/who":
		m.status = "In this room: " + cleanText(strings.Join(m.members, ", "))
	case "/files":
		m.openFiles()
	case "/scp":
		m.info = m.scpLines()
	case "/read":
		m.markAllMentionsRead()
	case "/tz":
		if arg == "" {
			m.status = "Times are in " + m.loc.String() + ". /tz Area/City changes it, for example /tz Europe/London."
			return nil
		}
		loc, err := time.LoadLocation(arg)
		if err != nil || arg == "Local" {
			m.status = "Unknown time zone " + cleanText(arg) + "; use a name like America/New_York or UTC."
			return nil
		}
		mustExec("UPDATE observers SET tz = ? WHERE id = ?", loc.String(), m.observerID)
		m.loc = loc
		m.status = "Times are now in " + loc.String() + "."
	case "/bell":
		switch strings.ToLower(arg) {
		case "on", "off":
			m.bellOn = strings.ToLower(arg) == "on"
			v := 0
			if m.bellOn {
				v = 1
			}
			mustExec("UPDATE observers SET ssh_bell = ? WHERE id = ?", v, m.observerID)
		case "":
		default:
			m.status = "Usage: /bell on|off"
			return nil
		}
		m.status = map[bool]string{true: "The bell rings when you're mentioned.", false: "The bell is off."}[m.bellOn]
	case "/superuser":
		m.superuserCommand(arg)
	case "/delete":
		m.deleteCommand(arg)
	case "/admin", "/settings":
		m.openAdmin(arg)
	case "/quit", "/exit":
		return tea.Quit
	default:
		m.status = "Unknown command " + cleanText(name) + ". /help lists them; start with // to send a slash."
	}
	return nil
}

// helpLines is the ? overlay.
func helpLines(admin bool) []string {
	keys := [][2]string{
		{"← then ↑ ↓", "pick a room or Files (from an empty compose box); Enter opens"},
		{"^N / ^P", "next / previous room"},
		{"↑ ↓", "select a message (shows its receipts)"},
		{"^R (or r)", "reply to the selected message (r when nothing is typed)"},
		{"Enter", "on a selected message with a picture: open it full size (←→ for its other pictures)"},
		{"PgUp / PgDn", "scroll"},
		{"Tab", "complete an @name"},
		{"⇧Enter", "new line (or Alt+Enter, ^J)"},
		{"^D", "start a DM (also ^O)"},
		{"^X", "mark all your mentions read"},
		{"Esc", "back out; on its own, quit (asks first)"},
	}
	if admin {
		keys = append(keys, [2]string{"ADMIN", "below FILES: Tab or 1-6 tabs, ↑↓ pick, Enter details, r reload, q close"})
	}
	out := []string{stTitle.Render("Keys")}
	for _, k := range keys {
		out = append(out, fmt.Sprintf("  %-12s %s", k[0], k[1]))
	}
	out = append(out, "", stTitle.Render("Commands"))
	for _, c := range tuiCommands {
		if !admin && strings.HasPrefix(c.help, "admins:") {
			continue
		}
		out = append(out, fmt.Sprintf("  %-22s %s", c.name+" "+c.args, c.help))
	}
	out = append(out, "", stTitle.Render("Receipts"), "  "+stRead.Render("✓ read")+" · "+stWorking.Render("◐ working")+" · "+stDelivered.Render("↓ delivered"), "", stDim.Render("Any key closes this."))
	return out
}

// readOnly is why this User can't post in the open room, or "".
func (m *tuiModel) readOnly() string {
	r := m.curRoom()
	switch {
	case r == nil:
		return "You're not in any room yet."
	case !m.canPost:
		return "Your account can't post (read-only)."
	case r.Access == "post":
		return ""
	case r.Archived:
		return r.Label + " is archived (read-only)."
	case r.Role == "":
		return "Superuser view: you aren't in " + cleanText(r.Label) + " (read-only)."
	}
	return "You're a reader in " + r.Label + " (read-only)."
}

// send is POST /message for the compose line.
func (m *tuiModel) send() tea.Cmd {
	text := strings.TrimSpace(m.input.Value())
	if strings.HasPrefix(text, "/") && !strings.HasPrefix(text, "//") {
		return m.command(text)
	}
	text = strings.TrimPrefix(text, "/") // "//x" sends "/x"
	m.postText(text)
	return nil
}

func (m *tuiModel) postText(text string) {
	r := m.curRoom()
	if text == "" || r == nil {
		return
	}
	if !m.refreshUser() {
		m.status = "Your account is no longer active."
		return
	}
	if why := m.readOnly(); why != "" {
		m.status = why
		return
	}
	body := map[string]any{"content": text, "room": float64(r.ID)}
	if m.replyTo != nil {
		body["reply_to_id"] = float64(m.replyTo.ID)
	}
	status, resp := postAs(m.principal(), m.observerID, body)
	if status != 201 {
		m.status = resp.Str("error")
		return
	}
	m.input.SetValue("")
	m.replyTo, m.sel, m.scroll = nil, -1, 0
}

// --- View ---

func pad(s string, w int) string {
	s = ansi.Truncate(s, w, "")
	return s + strings.Repeat(" ", max(w-ansi.StringWidth(s), 0))
}

func (m *tuiModel) View() tea.View {
	v := tea.NewView("")
	v.AltScreen = true
	v.WindowTitle = "sidechat"
	if m.bell > 0 {
		v.WindowTitle = fmt.Sprintf("sidechat (%d)", m.bell)
	}
	if m.w == 0 {
		return v
	}
	leftW, rw, bodyH := m.dims()

	title := "sidechat · " + cleanText(m.me)
	superuser := m.sub != nil && m.sub.superuser.Load()
	if superuser {
		title = "sidechat · " + stBell.Render("SUPERUSER") + stTitle.Render(" · "+cleanText(m.me))
	}
	if r := m.curRoom(); r != nil {
		title += " · " + cleanText(r.Label)
		if r.Topic != "" {
			title += stDim.Render(" — " + cleanText(r.Topic))
		}
	}
	bell := ""
	if m.bell > 0 {
		bell = stBell.Render(fmt.Sprintf("🔔 %d", m.bell))
	}
	out := []string{pad(stTitle.Render(title), m.w-ansi.StringWidth(bell)) + bell}

	lines, _ := m.layout(rw)
	top, bottom := window(len(lines), bodyH, m.scroll)
	body := lines[top:bottom]
	if m.files.on {
		body = m.filesBody(rw, bodyH)
		for len(body) < bodyH { // top-aligned
			body = append(body, "")
		}
	}
	if m.admin.on {
		body = m.adminBody(rw, bodyH)
		for len(body) < bodyH {
			body = append(body, "")
		}
	}
	if m.roomFocus && leftW == 0 { // no sidebar on a narrow screen: list the rooms in the body
		body = []string{stTitle.Render("Rooms")}
		for i, r := range m.rooms {
			l := "  " + cleanText(r.Label)
			if i == m.roomSel {
				l = stSelected.Render(l)
			}
			body = append(body, l)
		}
		files := stTitle.Render("Files")
		if m.roomSel == len(m.rooms) {
			files = stSelected.Render("Files")
		}
		body = append(body, "", files)
		if m.isAdmin {
			admin := stTitle.Render("Admin")
			if m.roomSel == len(m.rooms)+1 {
				admin = stSelected.Render("Admin")
			}
			body = append(body, admin)
		}
		if len(body) > bodyH {
			body = body[:bodyH]
		}
		for len(body) < bodyH {
			body = append(body, "")
		}
	}
	if m.showHelp || m.info != nil {
		page := m.info
		if m.showHelp {
			page = helpLines(m.isAdmin)
		}
		body = nil
		for _, l := range page { // wrap, so narrow terminals see it all
			body = append(body, wrapIndent(l, rw-1)...)
		}
		if len(body) > bodyH {
			body = body[:bodyH]
		}
		for len(body) < bodyH { // top-aligned
			body = append(body, "")
		}
	}
	for len(body) < bodyH {
		body = append([]string{""}, body...)
	}
	var left []string
	if leftW > 0 {
		head := stDim.Render("ROOMS")
		if superuser {
			head += " " + stBell.Render("(superuser)")
		}
		left = append(left, head)
		for i, r := range m.rooms {
			label := cleanText(r.Label)
			if r.Role == "" {
				label += stBell.Render(" (su)")
			} else if r.Access != "post" {
				label += stDim.Render(" (ro)")
			}
			mark := "  "
			if i == m.cur {
				mark = stTitle.Render("▸ ")
			}
			n := ""
			if c := m.unread[r.Slug]; c > 0 {
				n = stUnread.Render(fmt.Sprintf(" %d", c))
			}
			row := pad(label, leftW-2-ansi.StringWidth(n)) + n
			if m.roomFocus && i == m.roomSel {
				row = stSelected.Render(ansi.Strip(row))
			}
			left = append(left, mark+row)
		}
		files := stDim.Render("FILES") // a heading like ROOMS, but it opens /files
		switch {
		case m.roomFocus && m.roomSel == len(m.rooms):
			files = stSelected.Render(pad("FILES", leftW))
		case m.files.on:
			files = stTitle.Render("FILES")
		}
		left = append(left, "", files)
		if m.isAdmin {
			admin := stDim.Render("ADMIN")
			if m.roomFocus && m.roomSel == len(m.rooms)+1 {
				admin = stSelected.Render(pad("ADMIN", leftW))
			}
			left = append(left, admin)
		}
	}
	for i, l := range body {
		if leftW > 0 {
			ll := ""
			if i < len(left) {
				ll = left[i]
			}
			l = pad(ll, leftW) + stDim.Render(" │ ") + l
		}
		out = append(out, pad(l, m.w))
	}

	if m.replyTo != nil && !m.admin.on {
		preview := strings.ReplaceAll(cleanText(m.replyTo.Content), "\n", " ")
		out = append(out, pad(stDim.Render(fmt.Sprintf("↳ replying to #%d %s: ", m.replyTo.ID, cleanText(m.replyTo.Sender)))+preview, m.w-12)+stDim.Render(" (esc: drop)"))
	}
	compose := m.input.View()
	if why := m.readOnly(); why != "" && !m.dmMode {
		compose = stDim.Render(why)
	}
	if m.admin.on {
		compose = stDim.Render("Admin settings · q closes")
		if m.admin.asking() {
			compose = m.admin.ask.View()
		}
	}
	out = append(out, strings.Split(stBox.Width(m.w).Render(compose), "\n")...)

	help := "? help · ← rooms · ↑↓ select · r reply · ⇧Enter new line · ^D DM · /cmd · Esc quit"
	switch {
	case m.admin.on:
		help = m.adminHelp()
	case m.files.on && m.files.img != nil && len(m.files.pics) > 1:
		help = "←→ other pictures · Esc back to the chat"
	case m.files.on && m.files.img != nil && m.files.direct:
		help = "Esc back to the chat"
	case m.files.on && m.files.img != nil:
		help = "Esc back to the list"
	case m.files.on && m.files.name != "":
		help = "↑↓ PgUp/PgDn scroll · Esc back to the list"
	case m.files.on:
		help = "↑↓ pick · Enter preview · Esc close"
	case m.roomFocus:
		help = "↑↓ pick a room or Files · Enter open · → or Esc back to typing"
		if m.isAdmin {
			help = "↑↓ pick a room, Files or Admin · Enter open · → or Esc back to typing"
		}
	case m.dmMode:
		help = "type a username · Enter open DM · Esc cancel"
	case m.scroll > 0:
		help = fmt.Sprintf("scrolled up %d lines · PgDn newer · ", m.scroll) + help
	}
	foot := stDim.Render(help)
	if m.sel >= 0 && m.sel < len(m.msgs) && !m.dmMode && !m.admin.on {
		foot = receiptDetail(m.msgs[m.sel], m.me)
	}
	if m.status != "" {
		foot = stErr.Render(m.status)
	}
	if m.confirm != nil {
		foot = stErr.Render(m.confirm.text)
	}
	out = append(out, pad(foot, m.w))
	v.SetContent(strings.Join(out, "\n"))
	if !m.files.on && !m.admin.on && !m.showHelp && m.info == nil && !(m.roomFocus && leftW == 0) {
		x := 3 // the mention bar and the hanging indent
		if leftW > 0 {
			x += leftW + 3
		}
		padTop := bodyH - (bottom - top)
		clip := image.Rect(x, 1, m.w, 1+bodyH)
		for _, t := range m.thumbAt {
			if y := 1 + padTop + t.line - top; y+thumbRows > 1 && y < 1+bodyH {
				v.Images = append(v.Images, tea.Image{Image: t.img, Key: "thumb:" + t.id, X: x, Y: y, Width: t.cols, Height: thumbRows, Clip: &clip})
			}
		}
	}
	if m.files.on && m.files.img != nil && bodyH > 1 {
		x := 0
		if leftW > 0 {
			x = leftW + 3 // the sidebar and " │ "
		}
		// Bubble Tea picks kitty graphics, sixel or iTerm2 images when the
		// terminal answers for them, and colored half-blocks otherwise.
		v.Images = []tea.Image{{Image: m.files.img, Key: m.files.imgID, X: x, Y: 2, Width: rw, Height: bodyH - 1}}
	}
	return v
}

// wrapIndent wraps l to width w, starting each continuation line under the
// first line's text rather than at the left edge.
func wrapIndent(l string, w int) []string {
	plain := ansi.Strip(l)
	n := len(plain) - len(strings.TrimLeft(plain, " "))
	if n == 0 || n >= w-10 {
		return strings.Split(ansi.Wrap(l, w, ""), "\n")
	}
	lines := strings.Split(ansi.Wrap(strings.TrimLeft(l, " "), w-n, ""), "\n")
	for i := range lines {
		lines[i] = strings.Repeat(" ", n) + lines[i]
	}
	return lines
}
