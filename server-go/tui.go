package main

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// --- The SSH screen (4.1.0) ---
// One Bubble Tea model per SSH session: rooms on the left, the open room's
// messages, a compose line. It reads the DB directly and listens on the same
// hub as /events, with the same room filtering. Bubble Tea v2 picks the
// colour profile per session, so the package-level styles are safe to share.

var (
	stDim       = lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	stTitle     = lipgloss.NewStyle().Foreground(lipgloss.Color("214")).Bold(true)
	stNick      = lipgloss.NewStyle().Foreground(lipgloss.Color("75"))
	stMe        = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
	stMention   = lipgloss.NewStyle().Foreground(lipgloss.Color("81"))
	stMentionMe = lipgloss.NewStyle().Foreground(lipgloss.Color("0")).Background(lipgloss.Color("214")).Bold(true)
	stSelected  = lipgloss.NewStyle().Reverse(true)
	stErr       = lipgloss.NewStyle().Foreground(lipgloss.Color("203"))
	stUnread    = lipgloss.NewStyle().Foreground(lipgloss.Color("214")).Bold(true)
	stBell      = lipgloss.NewStyle().Foreground(lipgloss.Color("203")).Bold(true)
	stRead      = lipgloss.NewStyle().Foreground(lipgloss.Color("71"))
	stWorking   = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
	stBar       = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
	stBox       = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("240"))
)

const tuiPage = 50 // messages per history page

type tuiFile struct {
	Filename string `json:"filename"`
	Size     int64  `json:"size"`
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
	input   textinput.Model
	dmMode  bool
	saved   string   // the compose text while the DM prompt is up
	comp    struct { // Tab completion in progress
		active    bool
		pos, idx  int
		base, was string
	}
	status      string
	confirmQuit bool // Esc asked "quit?"; Esc or y again quits
	w, h        int
}

func newTUI(observerID int64, username string) *tuiModel {
	in := textinput.New()
	in.Prompt = "> "
	in.CharLimit = 4096
	m := &tuiModel{observerID: observerID, me: username, input: in, sel: -1,
		unread: map[string]int{}, readDone: map[int64]bool{}, done: make(chan struct{})}
	m.sub = &sseClient{username: username, observerID: observerID, wake: make(chan struct{}, 1)}
	sseMu.Lock()
	sseClients[m.sub] = true
	sseMu.Unlock()
	m.refreshUser()
	m.loadRooms("general")
	m.recountBell()
	return m
}

// close unhooks the session from the hub; the SSH layer calls it when the
// connection ends.
func (m *tuiModel) close() {
	sseMu.Lock()
	delete(sseClients, m.sub)
	sseMu.Unlock()
	close(m.done)
}

func (m *tuiModel) principal() Principal { return sshPrincipal(m.observerID) }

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

// refreshUser re-reads can_post; false once the account isn't active.
func (m *tuiModel) refreshUser() bool {
	o := mustRow("SELECT can_post FROM observers WHERE id = ? AND status = 'active'", m.observerID)
	m.canPost = o != nil && o.Int("can_post") == 1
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
	if r == nil || !m.hasOlder || len(m.msgs) == 0 {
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
	ids := readableRoomIds(m.principal())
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
	ids := readableRoomIds(m.principal())
	if len(ids) == 0 {
		return
	}
	args := append([]any{m.me, m.me}, ids...)
	args = append(args, m.me)
	rows := mustRows(`SELECT DISTINCT m.id, m.room_id FROM messages m, json_each(m.mentions) je
     WHERE je.value = ? AND m.sender != ? AND m.room_id IN (`+placeholders(len(ids))+`)
       AND NOT EXISTS (SELECT 1 FROM message_receipts r WHERE r.message_id = m.id AND r.username = ? AND r.kind = 'read')
     ORDER BY m.id`, args...)
	now := serverNow()
	for _, row := range rows {
		m.readDone[row.Int("id")] = true
		addReceipt("read", row.Int("id"), m.me, now, row.Int("room_id"), readEvent, nil)
	}
	m.recountBell()
	m.status = fmt.Sprintf("Marked %d mentions read", len(rows))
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
// sender's own receipts don't count.
func receiptStates(msg tuiMessage) (read, working, delivered []string) {
	seen := map[string]bool{msg.Sender: true}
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
func receiptBadge(msg tuiMessage) string {
	read, working, delivered := receiptStates(msg)
	var parts []string
	if len(read) > 0 {
		parts = append(parts, stRead.Render(fmt.Sprintf("✓%d", len(read))))
	}
	if len(working) > 0 {
		parts = append(parts, stWorking.Render(fmt.Sprintf("◐%d", len(working))))
	}
	if len(delivered) > 0 {
		parts = append(parts, stDim.Render(fmt.Sprintf("↓%d", len(delivered))))
	}
	return strings.Join(parts, " ")
}

// receiptDetail names who is in each state, for the selected message.
func receiptDetail(msg tuiMessage) string {
	read, working, delivered := receiptStates(msg)
	out := fmt.Sprintf("#%d", msg.ID)
	for _, s := range []struct {
		label string
		names []string
	}{{"✓ read", read}, {"◐ working", working}, {"↓ delivered", delivered}} {
		if len(s.names) > 0 {
			out += " · " + s.label + ": " + cleanText(strings.Join(s.names, ", "))
		}
	}
	if out == fmt.Sprintf("#%d", msg.ID) {
		out += " · no receipts yet"
	}
	return out + " · ^R reply · Esc deselect"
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
	bodyH = m.h - 5 // title, the 3-line compose box, footer
	if m.replyTo != nil {
		bodyH--
	}
	return leftW, max(rightW, 10), max(bodyH, 1)
}

// layout renders the open room's messages as screen lines of at most
// width cells; owner[i] is the message index of line i (-1: a date line).
func (m *tuiModel) layout(width int) (lines []string, owner []int) {
	day := ""
	for i, msg := range m.msgs {
		t, _ := parseISO(msg.Timestamp)
		t = t.Local()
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
		if b := receiptBadge(msg); b != "" {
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
	if r == nil {
		return
	}
	ids := messagesToMark(m.shown(), m.me, m.readDone)
	for _, id := range ids {
		m.readDone[id] = true
		addReceipt("read", id, m.me, serverNow(), r.ID, readEvent, nil)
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
		m.input.SetWidth(max(m.w-4, 10))
		m.markShown()
		return nil
	case kickMsg:
		return tea.Quit
	case hubMsg:
		m.onHub(msg)
		return m.wait()
	case tea.KeyPressMsg:
		if cmd, handled := m.onKey(msg); handled {
			return cmd
		}
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return cmd
}

func (m *tuiModel) onHub(events hubMsg) {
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
				recount = recount || u == m.me && msg.Sender != m.me
			}
		case "rooms":
			m.refreshUser()
			m.loadRooms("")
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
}

func (m *tuiModel) layoutLines(width int) []string {
	lines, _ := m.layout(width)
	return lines
}

// onKey handles the screen's own keys; anything else goes to the input.
func (m *tuiModel) onKey(k tea.KeyPressMsg) (tea.Cmd, bool) {
	key := k.String()
	if m.confirmQuit {
		m.confirmQuit, m.status = false, ""
		if key == "esc" || key == "y" || key == "Y" {
			return tea.Quit, true
		}
		return nil, true // any other key stays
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
	case "up":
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
	case "ctrl+o":
		if !m.dmMode {
			m.dmMode, m.saved = true, m.input.Value()
			m.input.SetValue("")
			m.input.Prompt = "DM with @"
		}
		return nil, true
	case "tab":
		m.complete()
		return nil, true
	case "enter":
		if m.dmMode {
			m.openDM()
		} else {
			m.send()
		}
		return nil, true
	}
	return nil, false
}

// complete is Tab: complete the @word at the cursor; Tab again cycles.
func (m *tuiModel) complete() {
	if !m.comp.active || m.input.Value() != m.comp.was {
		m.comp.base, m.comp.pos, m.comp.idx = m.input.Value(), m.input.Position(), 0
	} else {
		m.comp.idx++
	}
	out, p, ok := completeMention(m.comp.base, m.comp.pos, m.members, m.me, m.comp.idx)
	if !ok {
		m.comp.active = false
		return
	}
	m.input.SetValue(out)
	m.input.SetCursor(p)
	m.comp.active, m.comp.was = true, out
}

func (m *tuiModel) endDM() {
	m.dmMode = false
	m.input.Prompt = "> "
	m.input.SetValue(m.saved)
	m.input.CursorEnd()
}

// openDM is POST /rooms/dm from the prompt.
func (m *tuiModel) openDM() {
	name := strings.TrimPrefix(strings.TrimSpace(m.input.Value()), "@")
	if name == "" {
		m.endDM()
		return
	}
	if !m.refreshUser() {
		m.status = "Your account is no longer active."
		return
	}
	if !m.canPost {
		m.status = "Your account can't post, so it can't start a DM."
		return
	}
	room, _, errMsg := resolveRoomRef(m.principal(), "@"+name, true)
	if room == nil {
		m.status = errMsg
		return
	}
	m.endDM()
	m.loadRooms(room.Str("slug"))
	m.markShown()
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
	}
	return "You're a reader in " + r.Label + " (read-only)."
}

// send is POST /message for the compose line.
func (m *tuiModel) send() {
	text := strings.TrimSpace(m.input.Value())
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
	status, resp := postMessage(m.principal(), m.me, body)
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
	if m.w == 0 {
		return v
	}
	leftW, rw, bodyH := m.dims()

	title := "sidechat · " + cleanText(m.me)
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
	for len(body) < bodyH {
		body = append([]string{""}, body...)
	}
	var left []string
	if leftW > 0 {
		left = append(left, stDim.Render("ROOMS"))
		for i, r := range m.rooms {
			label := cleanText(r.Label)
			if r.Access != "post" {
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
			left = append(left, mark+pad(label, leftW-2-ansi.StringWidth(n))+n)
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

	if m.replyTo != nil {
		preview := strings.ReplaceAll(cleanText(m.replyTo.Content), "\n", " ")
		out = append(out, pad(stDim.Render(fmt.Sprintf("↳ replying to #%d %s: ", m.replyTo.ID, cleanText(m.replyTo.Sender)))+preview, m.w-12)+stDim.Render(" (esc: drop)"))
	}
	compose := m.input.View()
	if why := m.readOnly(); why != "" && !m.dmMode {
		compose = stDim.Render(why)
	}
	out = append(out, strings.Split(stBox.Width(m.w).Render(compose), "\n")...)

	help := "^N/^P room · ↑↓ select · ^R reply · PgUp/PgDn scroll · Tab @name · ^O DM · ^X mentions read · Esc quit"
	if m.dmMode {
		help = "type a username · Enter open DM · Esc cancel"
	} else if m.scroll > 0 {
		help = fmt.Sprintf("scrolled up %d lines · PgDn newer · ", m.scroll) + help
	}
	foot := stDim.Render(help)
	if m.sel >= 0 && m.sel < len(m.msgs) && !m.dmMode {
		foot = stDim.Render(receiptDetail(m.msgs[m.sel]))
	}
	if m.status != "" {
		foot = stErr.Render(m.status)
	}
	out = append(out, pad(foot, m.w))
	v.SetContent(strings.Join(out, "\n"))
	return v
}
