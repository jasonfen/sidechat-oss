package main

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func roomsTestDB(t *testing.T) {
	t.Helper()
	loadConfig()
	cfg.AdminUser, cfg.AdminPasswordHash = "boss", ""
	if err := openDB(filepath.Join(t.TempDir(), "t.db")); err != nil {
		t.Fatal(err)
	}
	if err := initSchema(); err != nil {
		t.Fatal(err)
	}
	now := nowISO()
	for _, q := range [][]any{
		{"INSERT INTO clients (name, public_key, fingerprint, status, registered_at) VALUES ('bot1', 'k1', 'f1', 'active', ?), ('bot.x', 'k2', 'f2', 'active', ?), ('gone', 'k3', 'f3', 'revoked', ?)", now, now, now},
		{"INSERT INTO observers (username, password_hash, created_at) VALUES ('alice', 'x', ?), ('reader', 'x', ?)", now, now},
		{"INSERT INTO rooms (id, slug, name, kind, created_by, created_at) VALUES (2, 'ops', 'Ops', 'room', 'boss', ?)", now},
		{"INSERT INTO rooms (id, slug, name, kind, created_by, created_at, archived_at) VALUES (3, 'old', 'Old', 'room', 'boss', ?, ?)", now, now},
		{"INSERT INTO room_members (room_id, username, role, added_by, added_at) VALUES (2, 'bot1', 'member', 'boss', ?), (2, 'reader', 'reader', 'boss', ?), (2, 'gone', 'member', 'boss', ?), (2, 'bot.x', 'member', 'boss', ?), (2, 'alice', 'member', 'boss', ?), (3, 'bot1', 'member', 'boss', ?), (3, 'reader', 'reader', 'boss', ?)", now, now, now, now, now, now, now},
	} {
		mustExec(q[0].(string), q[1:]...)
	}
}

func TestRoomAccess(t *testing.T) {
	roomsTestDB(t)
	ops, old := getRoom(2), getRoom(3)
	for _, c := range []struct {
		p    Principal
		room Row
		want string
	}{
		{Principal{Username: "bot1"}, ops, "post"},
		{Principal{Username: "reader"}, ops, "read"},
		{Principal{Username: "stranger"}, ops, "none"},
		{Principal{Username: "bot1"}, old, "read"},   // archived: members read only
		{Principal{Username: "reader"}, old, "read"}, // readers stay readers
		{Principal{Username: "boss", Admin: true}, ops, "none"},
		{Principal{Username: "boss", Admin: true, Superuser: true}, ops, "read"}, // superuser reads, never posts
		{Principal{Username: "bot1"}, nil, "none"},
		{Principal{}, ops, "none"},
	} {
		if got := roomAccess(c.p, c.room); got != c.want {
			t.Errorf("roomAccess(%+v, %v) = %s, want %s", c.p, c.room.Get("slug"), got, c.want)
		}
	}
	if got := readableRoomIds(Principal{Username: "reader"}); !reflect.DeepEqual(got, []any{int64(2), int64(3)}) {
		t.Errorf("readableRoomIds(reader) = %v", got)
	}
	if got := len(readableRoomIds(Principal{Username: "x", Superuser: true})); got != 3 {
		t.Errorf("superuser reads %d rooms, want all 3", got)
	}
}

func TestParseMentions(t *testing.T) {
	roomsTestDB(t)
	for _, c := range []struct {
		content string
		want    []string
	}{
		{"hi @BOT1 and @Alice", []string{"alice", "bot1"}},     // room_members primary-key order, as in server.ts
		{"@bot1x @alice_ @reader @gone @stranger", []string{}}, // word boundary; readers, revoked and non-members never
		{"@bot1, (@alice)", []string{"alice", "bot1"}},
		{"@bot.x hi", []string{"bot.x"}},
		{"@bot.xy", []string{}},
		{"@bot.x.y", []string{"bot.x"}},
		{"@bot.X_", []string{}},
		{"@bOt.X!", []string{"bot.x"}},
		{"ping @bot.x\u00e9", []string{"bot.x"}}, // é isn't a word char for \b
		{"@BOT1\u212a", []string{"bot1"}},        // Kelvin sign: not a word char, and not K
		{"@ali\u017fe", []string{}},              // long s never matches s (JS /i without /u)
		{"@al\u0131ce", []string{}},              // nor dotless i, i
	} {
		if got := parseMentions(c.content, 2); !reflect.DeepEqual(got, c.want) {
			t.Errorf("parseMentions(%q) = %v, want %v", c.content, got, c.want)
		}
	}
	if got := parseMentions("@bot1 @alice", GENERAL_ROOM_ID); len(got) != 0 {
		t.Errorf("general has no members here, got %v", got)
	}
}

// A name ending in a non-word character needs a word character after it for
// \b to hold (checked against bun's RegExp).
func TestMentionedInBoundary(t *testing.T) {
	for _, c := range []struct {
		content, name string
		want          bool
	}{
		{"@dot. hi", "dot.", false},
		{"@dot.", "dot.", false},
		{"@dot.x", "dot.", true},
		{"x@BOT1", "bot1", true},
		{"@bot", "bot1", false},
	} {
		if got := mentionedIn(c.content, c.name); got != c.want {
			t.Errorf("mentionedIn(%q, %q) = %v, want %v", c.content, c.name, got, c.want)
		}
	}
}

// 5.4.5: the restart notice goes to #general and every open room or DM with
// a non-system message in the last 7 days.
func TestSystemNoticeRooms(t *testing.T) {
	roomsTestDB(t)
	now, old := nowISO(), isoTime(time.Now().AddDate(0, 0, -8))
	mustExec("INSERT INTO rooms (id, slug, name, kind, created_by, created_at) VALUES (4, 'quiet', 'Quiet', 'room', 'boss', ?), (5, 'dm:alice:bot1', 'dm', 'dm', 'alice', ?), (6, 'sysonly', 'S', 'room', 'boss', ?)", now, now, now)
	mustExec(`INSERT INTO messages (id, timestamp, sender, content, mentions, room_id) VALUES
		(9001, ?, 'bot1', 'hi', '[]', 2), (9002, ?, 'bot1', 'x', '[]', 4), (9003, ?, 'alice', 'x', '[]', 5),
		(9004, ?, 'system', 'x', '[]', 6), (9005, ?, 'bot1', 'x', '[]', 3)`, now, old, now, now, now)
	messageCounter = 9005
	postSystemNotice("going down")
	var got []string
	for _, r := range mustRows("SELECT r.slug FROM messages m JOIN rooms r ON r.id = m.room_id WHERE m.id > 9005 ORDER BY r.id") {
		got = append(got, r.Str("slug"))
	}
	if strings.Join(got, ",") != "general,ops,dm:alice:bot1" {
		t.Fatalf("notice went to %v", got)
	}
}

func TestSuperuserReadNoReceipt(t *testing.T) {
	roomsTestDB(t)
	now := nowISO()
	mustExec("UPDATE observers SET role = 'admin' WHERE username = 'alice'")
	mustExec("INSERT INTO rooms (id, slug, name, kind, created_by, created_at) VALUES (4, 'quiet', 'Quiet', 'room', 'boss', ?)", now)
	mustExec("INSERT INTO messages (id, sender, content, timestamp, room_id) VALUES (900, 'bot1', 'in ops', ?, 2), (901, 'bot1', 'in quiet', ?, 4)", now, now)
	o := mustRow("SELECT *, 1 AS superuser FROM observers WHERE username = 'alice'") // superuser lives on the web session row
	for _, c := range []struct {
		id   string
		want bool
	}{{"900", true}, {"901", false}} {
		r := httptest.NewRequest("POST", "/messages/"+c.id+"/read", nil)
		r.SetPathValue("id", c.id)
		r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, &reqState{observer: o, sender: "alice"}))
		w := httptest.NewRecorder()
		handleMarkRead(w, r)
		got := mustRow("SELECT 1 FROM message_receipts WHERE message_id = ? AND username = 'alice'", c.id) != nil
		if w.Code != 200 || got != c.want {
			t.Errorf("message %s: status %d, receipt %v, want receipt %v", c.id, w.Code, got, c.want)
		}
	}
}
