package main

import (
	tea "charm.land/bubbletea/v2"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestCleanText(t *testing.T) {
	for in, want := range map[string]string{
		"plain":                         "plain",
		"\x1b[2J\x1b]0;pwned\x07title":  "[2J]0;pwnedtitle",
		"a\tb\nc\r\x00d\x7f\u0085e":     "a b\ncde",
		"bidi \u202eevil\u202c \u2066x": "bidi evil x",
		"wide 漢字 and 🙂 stay":            "wide 漢字 and 🙂 stay",
	} {
		if got := cleanText(in); got != want {
			t.Errorf("cleanText(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNoteIncomingUnread(t *testing.T) {
	m := &tuiModel{me: "alice", unread: map[string]int{}, rooms: []tuiRoom{{Slug: "general"}, {Slug: "ops"}}}
	m.msgs = []tuiMessage{{ID: 5, Room: "general"}}
	if !m.noteIncoming(tuiMessage{ID: 6, Room: "general", Sender: "bob"}) || len(m.msgs) != 2 {
		t.Error("a message in the open room is shown")
	}
	if m.noteIncoming(tuiMessage{ID: 6, Room: "general"}); len(m.msgs) != 2 {
		t.Error("a repeat of a shown message is dropped")
	}
	m.noteIncoming(tuiMessage{ID: 7, Room: "ops", Sender: "bob"})
	m.noteIncoming(tuiMessage{ID: 8, Room: "ops", Sender: "bob"})
	m.noteIncoming(tuiMessage{ID: 9, Room: "ops", Sender: "alice"}) // my own post from another session
	if m.unread["ops"] != 2 || m.unread["general"] != 0 {
		t.Errorf("unread = %v, want ops:2", m.unread)
	}
}

func TestMessagesToMark(t *testing.T) {
	shown := []tuiMessage{
		{ID: 1, Sender: "bob", Mentions: []string{"alice"}},
		{ID: 2, Sender: "bob", Mentions: []string{"carol"}},
		{ID: 3, Sender: "alice", Mentions: []string{"alice"}},
		{ID: 4, Sender: "bob", Mentions: []string{"carol", "alice"}},
		{ID: 5, Sender: "bob", Mentions: []string{"alice"}},
	}
	if got := messagesToMark(shown, "alice", map[int64]bool{5: true}); !reflect.DeepEqual(got, []int64{1, 2, 4}) {
		t.Errorf("got %v, want [1 2 4]", got)
	}
}

func TestCompleteMention(t *testing.T) {
	members := []string{"alice", "albert", "bob"}
	for _, c := range []struct {
		value   string
		pos, n  int
		want    string
		wantPos int
		ok      bool
	}{
		{"hi @al", 6, 0, "hi @albert ", 11, true}, // alice is me
		{"hi @al", 6, 1, "hi @albert ", 11, true}, // only one candidate: cycling stays
		{"@B", 2, 0, "@bob ", 5, true},
		{"@ there", 1, 1, "@bob there", 5, true}, // bare @: every member, cycled
		{"@alb and more", 3, 0, "@albert and more", 8, true},
		{"no at", 5, 0, "no at", 5, false},
		{"@zed", 4, 0, "@zed", 4, false},
	} {
		got, pos, ok := completeMention(c.value, c.pos, members, "alice", c.n)
		if got != c.want || pos != c.wantPos || ok != c.ok {
			t.Errorf("completeMention(%q, %d, n=%d) = %q, %d, %v; want %q, %d, %v", c.value, c.pos, c.n, got, pos, ok, c.want, c.wantPos, c.ok)
		}
	}
}

// Mentions on screen in the open room get a read receipt and leave the bell;
// ones in another room stay.
func TestMarkShownMentions(t *testing.T) {
	roomsTestDB(t)
	mustExec("INSERT INTO room_members (room_id, username, role, added_by, added_at) VALUES (1, 'alice', 'member', 'boss', ?)", nowISO())
	ts := nowISO()
	mustExec(`INSERT INTO messages (id, timestamp, sender, content, mentions, room_id) VALUES
	  (1, ?, 'bot1', 'hey @alice', '["alice"]', 2), (2, ?, 'bot1', 'plain', '[]', 2), (3, ?, 'bot1', 'general @alice', '["alice"]', 1)`, ts, ts, ts)
	m := newTUI(1, "alice")
	defer m.close()
	if m.curRoom().Slug != "general" || m.bell != 2 {
		t.Fatalf("start: room %s bell %d", m.curRoom().Slug, m.bell)
	}
	m.w, m.h = 100, 30
	for i, r := range m.rooms {
		if r.Slug == "ops" {
			m.openRoom(i)
		}
	}
	m.markShown()
	if m.bell != 1 {
		t.Errorf("bell = %d after reading ops, want 1 (general's mention is still unread)", m.bell)
	}
	if mustRow("SELECT 1 FROM message_receipts WHERE message_id = 1 AND username = 'alice' AND kind = 'read'") == nil {
		t.Error("no read receipt for the shown mention")
	}
	if mustRow("SELECT 1 FROM message_receipts WHERE message_id = 3") != nil {
		t.Error("a mention in a room that isn't open was marked read")
	}
	m.markAllMentionsRead()
	if m.bell != 0 || mustRow("SELECT 1 FROM message_receipts WHERE message_id = 3 AND username = 'alice' AND kind = 'read'") == nil {
		t.Errorf("after ^X: bell = %d, want 0, and general's mention marked read", m.bell)
	}
	lines, _ := m.layout(80)
	if !strings.Contains(strings.Join(lines, "\n"), "hey ") {
		t.Errorf("layout lost the message text: %q", lines)
	}
}

func TestReceiptStates(t *testing.T) {
	msg := tuiMessage{Sender: "alice", ReadBy: []string{"bob", "alice"}, EngagedBy: []string{"bob", "bot1"}, Delivered: []string{"bot1", "bot2"}}
	read, working, delivered := receiptStates(msg, "carol")
	if !reflect.DeepEqual(read, []string{"bob"}) || !reflect.DeepEqual(working, []string{"bot1"}) || !reflect.DeepEqual(delivered, []string{"bot2"}) {
		t.Fatalf("got read=%v working=%v delivered=%v", read, working, delivered)
	}
	msg.addReceipt("read", "bot2")
	msg.addReceipt("read", "bot2")
	if _, _, d := receiptStates(msg, "carol"); len(d) != 0 || len(msg.ReadBy) != 3 {
		t.Fatalf("addReceipt: ReadBy=%v delivered=%v", msg.ReadBy, d)
	}
	if r, _, _ := receiptStates(msg, "bob"); len(r) != 1 || r[0] != "bot2" { // the viewer's own read isn't shown
		t.Fatalf("viewer bob: read=%v", r)
	}
}

func TestEscConfirmsQuit(t *testing.T) {
	m := &tuiModel{me: "alice", unread: map[string]int{}, sel: -1}
	esc := tea.KeyPressMsg{Code: tea.KeyEscape}
	if cmd, _ := m.onKey(esc); cmd != nil || !m.confirmQuit {
		t.Fatal("first Esc should ask, not quit")
	}
	if cmd, _ := m.onKey(tea.KeyPressMsg{Code: 'n', Text: "n"}); cmd != nil || m.confirmQuit {
		t.Fatal("another key should cancel the prompt")
	}
	m.onKey(esc)
	if cmd, _ := m.onKey(esc); cmd == nil {
		t.Fatal("second Esc should quit")
	}
	m.confirmQuit = false
	m.onKey(esc)
	if cmd, _ := m.onKey(tea.KeyPressMsg{Code: 'y', Text: "y"}); cmd == nil {
		t.Fatal("y should quit")
	}
}

func TestSlashCommands(t *testing.T) {
	roomsTestDB(t)
	m := newTUI(1, "alice")
	defer m.close()
	run := func(line string) tea.Cmd { m.input.SetValue(line); return m.send() }

	run("/tz Europe/London")
	if m.loc.String() != "Europe/London" || mustRow("SELECT tz FROM observers WHERE id = 1").Str("tz") != "Europe/London" {
		t.Fatalf("/tz: loc=%v status=%q", m.loc, m.status)
	}
	run("/tz Not/AZone")
	if m.loc.String() != "Europe/London" || !strings.Contains(m.status, "Unknown time zone") {
		t.Fatalf("bad /tz changed things: %v %q", m.loc, m.status)
	}
	run("/bell off")
	if m.bellOn || mustRow("SELECT ssh_bell FROM observers WHERE id = 1").Int("ssh_bell") != 0 {
		t.Fatal("/bell off didn't stick")
	}
	m2 := newTUI(1, "alice") // a new session picks the settings up
	defer m2.close()
	if m2.bellOn || m2.loc.String() != "Europe/London" {
		t.Fatalf("prefs not loaded: bell=%v loc=%v", m2.bellOn, m2.loc)
	}
	run("/join #ops")
	if m.curRoom().Slug != "ops" {
		t.Fatalf("/join: in %q", m.curRoom().Slug)
	}
	run("/frobnicate")
	if !strings.Contains(m.status, "Unknown command") {
		t.Fatalf("unknown command: %q", m.status)
	}
	run("/help")
	if !m.showHelp {
		t.Fatal("/help didn't open the overlay")
	}
	if cmd := run("/quit"); cmd == nil {
		t.Fatal("/quit didn't quit")
	}
	if m.input.Value() != "" {
		t.Fatal("a command should clear the compose line")
	}
}

func TestHubMentionRingsBell(t *testing.T) {
	roomsTestDB(t)
	m := newTUI(1, "alice")
	defer m.close()
	mention := `{"id":99,"timestamp":"2026-12-29T10:00:00.000Z","sender":"bot1","content":"@alice hi","mentions":["alice"],"room":"general"}`
	if !m.onHub(hubMsg{{event: "message", data: mention}}) {
		t.Fatal("a mention from someone else should ring")
	}
	own := `{"id":100,"timestamp":"2026-12-29T10:00:00.000Z","sender":"alice","content":"hi","mentions":[],"room":"general"}`
	if m.onHub(hubMsg{{event: "message", data: own}}) {
		t.Fatal("my own message shouldn't ring")
	}
}

func TestDefaultTZ(t *testing.T) {
	roomsTestDB(t)
	id := mustRow("SELECT id FROM observers WHERE username = 'alice'").Int("id")
	m := &tuiModel{observerID: id}
	t.Setenv("DEFAULT_TZ", "America/New_York")
	if m.loadPrefs(""); m.loc.String() != "America/New_York" {
		t.Fatalf("default: got %s", m.loc)
	}
	if m.loadPrefs("Europe/London"); m.loc.String() != "Europe/London" {
		t.Fatalf("client TZ should win: got %s", m.loc)
	}
	mustExec("UPDATE observers SET tz = 'Asia/Tokyo' WHERE id = ?", id)
	if m.loadPrefs("Europe/London"); m.loc.String() != "Asia/Tokyo" {
		t.Fatalf("saved /tz should win: got %s", m.loc)
	}
	t.Setenv("DEFAULT_TZ", "")
	mustExec("UPDATE observers SET tz = NULL WHERE id = ?", id)
	if m.loadPrefs(""); m.loc != time.UTC {
		t.Fatalf("unset: got %s", m.loc)
	}
}
