package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// 5.5.0: the admin page's tabs on the SSH screen.

func adminTUI(t *testing.T) *tuiModel {
	t.Helper()
	m := tuiForKeys(t)
	mustExec("UPDATE observers SET role = 'admin' WHERE id = 1")
	mustExec("INSERT INTO clients (name, public_key, fingerprint, status, registered_at) VALUES ('newbot', 'k9', 'SHA256:ab/cd+e', 'pending', ?)", nowISO())
	m.refreshUser()
	return m
}

func screen(m *tuiModel) string { return ansi.Strip(m.View().Content) }

func press(m *tuiModel, codes ...rune) {
	for _, c := range codes {
		m.Update(tea.KeyPressMsg{Code: c})
	}
}

// pickItem moves the admin list's cursor to the item with this label.
func pickItem(t *testing.T, m *tuiModel, label string) {
	t.Helper()
	m.admin.detail = false
	for range m.adminItems() {
		press(m, tea.KeyUp)
	}
	for range m.adminItems() {
		if it, _ := m.adminPicked(); it.label == label {
			return
		}
		press(m, tea.KeyDown)
	}
	t.Fatalf("no %q in the list:\n%s", label, screen(m))
}

func auditHas(event, part string) bool {
	auditDrain()
	for _, r := range mustRows("SELECT data FROM audit_log WHERE event = ?", event) {
		if strings.Contains(r.Str("data"), part) {
			return true
		}
	}
	return false
}

func TestAdminCall(t *testing.T) {
	m := adminTUI(t)
	status := func(name string) string {
		return mustRow("SELECT status FROM clients WHERE name = ?", name).Str("status")
	}
	path := "/admin/clients/" + url.PathEscape("SHA256:ab/cd+e") + "/approve"
	if code, _ := adminCall(Principal{Username: "alice"}, 1, "100.64.0.1", "POST", path, nil); code != 403 || status("newbot") != "pending" {
		t.Fatalf("non-admin: %d, bot is %s", code, status("newbot"))
	}
	p := m.principal()
	if code, out := adminCall(p, 1, "100.64.0.1", "POST", path, nil); code != 200 || status("newbot") != "active" {
		t.Fatalf("approve: %d %s, bot is %s", code, out, status("newbot"))
	}
	if !auditHas("client.approved", `"admin_session_id":"ssh:alice"`) {
		t.Error("the approval isn't in the audit log as ssh:alice")
	}
	for _, path := range []string{"/admin/superuser", "/watch/logout"} {
		if code, _ := adminCall(p, 1, "ip", "POST", path, nil); code != 404 {
			t.Errorf("%s through adminCall: %d, want 404", path, code)
		}
	}
	if code, out := adminCall(p, 1, "ip", "POST", "/admin/observers", nil); code != 400 {
		t.Errorf("bodyless create: %d %s", code, out)
	}
}

func TestInternalCallAdmin(t *testing.T) {
	adminTUI(t)
	old := cfg
	t.Cleanup(func() { cfg = old })
	cfg.Role, cfg.InternalToken = roleBackend, strings.Repeat("x", 32)
	call := func(observer int) (int, string) {
		r := httptest.NewRequest(http.MethodPost, "/internal/call", strings.NewReader(jsonString(
			obj("op", "admin", "observer_id", observer, "ip", "100.64.0.1", "method", "GET", "path", "/admin/rooms"))))
		r.Header.Set("Authorization", "Bearer "+cfg.InternalToken)
		w := httptest.NewRecorder()
		handleInternalCall(w, r)
		return w.Code, w.Body.String()
	}
	if code, _ := call(2); code != 403 {
		t.Errorf("non-admin: %d", code)
	}
	if code, body := call(1); code != 200 || !strings.Contains(body, `"rooms"`) {
		t.Errorf("admin: %d %s", code, body)
	}
}

func TestAdminGate(t *testing.T) {
	m := tuiForKeys(t)
	if strings.Contains(screen(m), "ADMIN") {
		t.Fatal("a non-admin sees ADMIN")
	}
	press(m, tea.KeyLeft)
	for range len(m.rooms) + 3 {
		press(m, tea.KeyDown)
		if m.roomSel > len(m.rooms) {
			t.Fatal("a non-admin's cursor went past Files")
		}
	}
	press(m, tea.KeyEscape)
	typeText(m, "/admin")
	press(m, tea.KeyEnter)
	if m.admin.on || !strings.Contains(m.status, "Only admins") {
		t.Fatalf("non-admin /admin: on=%v status=%q", m.admin.on, m.status)
	}

	mustExec("UPDATE observers SET role = 'admin' WHERE id = 1")
	typeText(m, "/admin")
	press(m, tea.KeyEnter)
	if !m.admin.on || !strings.Contains(screen(m), "Bots & Users") {
		t.Fatalf("/admin didn't open the view (%q):\n%s", m.status, screen(m))
	}
	press(m, tea.KeyEscape)
	if m.admin.on {
		t.Fatal("Esc didn't close the view")
	}
	if !strings.Contains(screen(m), "ADMIN") {
		t.Fatal("no ADMIN in an admin's sidebar")
	}
	press(m, tea.KeyLeft)
	m.roomSel = len(m.rooms)
	press(m, tea.KeyDown, tea.KeyEnter)
	if !m.admin.on {
		t.Fatal("the sidebar entry didn't open the view")
	}
	mustExec("UPDATE observers SET role = 'observer' WHERE id = 1")
	typeText(m, "r")
	if m.admin.on || m.isAdmin {
		t.Fatalf("a demoted admin still has the view (%q)", m.status)
	}
}

func TestAdminPeople(t *testing.T) {
	m := adminTUI(t)
	typeText(m, "/admin")
	press(m, tea.KeyEnter)
	pickItem(t, m, "newbot")
	typeText(m, "a")
	if s := mustRow("SELECT status FROM clients WHERE name = 'newbot'").Str("status"); s != "active" {
		t.Fatalf("a: newbot is %s (%q)", s, m.status)
	}
	userStatus := func() string { return mustRow("SELECT status FROM observers WHERE username = 'reader'").Str("status") }
	pickItem(t, m, "reader")
	typeText(m, "xn")
	if userStatus() != "active" {
		t.Fatal("x then n revoked")
	}
	typeText(m, "xy")
	if userStatus() != "revoked" {
		t.Fatalf("x then y: %s (%q)", userStatus(), m.status)
	}

	typeText(m, "ncarol?")
	if m.showHelp || m.admin.ask.Value() != "carol?" {
		t.Fatalf("? in a prompt: help=%v field=%q", m.showHelp, m.admin.ask.Value())
	}
	press(m, tea.KeyBackspace, tea.KeyEnter)
	m.Update(tea.PasteMsg{Content: "hunter2hunter2"})
	if strings.Contains(screen(m), "hunter2") || m.input.Value() != "" {
		t.Fatalf("the password shows, or went to the compose box %q:\n%s", m.input.Value(), screen(m))
	}
	press(m, tea.KeyEnter)
	typeText(m, "hunter2hunter2")
	press(m, tea.KeyEnter, tea.KeyEnter)
	if mustRow("SELECT 1 FROM observers WHERE username = 'carol' AND can_post = 1") == nil {
		t.Fatalf("no carol: %q", m.status)
	}
	if strings.Contains(screen(m), "hunter2") {
		t.Fatal("the password is on screen after the form")
	}
}

func TestAdminLayout(t *testing.T) {
	m := adminTUI(t)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	typeText(m, "/admin")
	press(m, tea.KeyEnter)
	if s := screen(m); !strings.Contains(s, "PENDING BOTS") || !strings.Contains(s, "Fingerprint") {
		t.Fatalf("80 columns should show list and detail:\n%s", s)
	}
	m.Update(tea.WindowSizeMsg{Width: 60, Height: 24})
	check := func() {
		t.Helper()
		lines := strings.Split(screen(m), "\n")
		if len(lines) > 24 {
			t.Errorf("%d lines on a 24-line screen", len(lines))
		}
		for _, l := range lines {
			if ansi.StringWidth(l) > 60 {
				t.Errorf("line wider than 60: %q", l)
			}
		}
	}
	check()
	if strings.Contains(screen(m), "Fingerprint") {
		t.Error("60 columns should show the list alone")
	}
	press(m, tea.KeyEnter)
	if !strings.Contains(screen(m), "Fingerprint") {
		t.Errorf("Enter should show the detail:\n%s", screen(m))
	}
	for i := 1; i <= len(adminTabs); i++ {
		typeText(m, string(rune('0'+i)))
		check()
		if m.status != "" {
			t.Errorf("tab %d: %q", i, m.status)
		}
	}
}

func TestAdminRooms(t *testing.T) {
	m := adminTUI(t)
	typeText(m, "/admin rooms")
	press(m, tea.KeyEnter)
	if m.adminTab() != "rooms" {
		t.Fatalf("tab %s", m.adminTab())
	}
	typeText(m, "nplans")
	press(m, tea.KeyEnter, tea.KeyEnter, tea.KeyEnter)
	if mustRow("SELECT 1 FROM rooms WHERE slug = 'plans'") == nil || !auditHas("room.created", `"slug":"plans"`) {
		t.Fatalf("no #plans: %q", m.status)
	}
	id := mustRow("SELECT id FROM rooms WHERE slug = 'plans'").Int("id")
	role := func() string { return memberRole(id, "reader") }
	pickItem(t, m, "#plans")
	typeText(m, "anobody")
	press(m, tea.KeyEnter)
	if !strings.Contains(m.status, "No user or bot named nobody") {
		t.Errorf("status %q", m.status)
	}
	typeText(m, "areader")
	press(m, tea.KeyEnter)
	if role() != "member" || !auditHas("room.member_set", `"username":"reader"`) {
		t.Fatalf("add: %q (%q)", role(), m.status)
	}
	press(m, tea.KeyEnter, tea.KeyDown) // into the members: alice, reader
	typeText(m, "o")
	if role() != "reader" {
		t.Fatalf("o: %q (%q)", role(), m.status)
	}
	typeText(m, "dn")
	if role() != "reader" {
		t.Fatal("d then n removed")
	}
	typeText(m, "dy")
	if role() != "" {
		t.Fatalf("d then y: %q (%q)", role(), m.status)
	}
	typeText(m, "e")
	m.admin.ask.SetValue("Big plans")
	press(m, tea.KeyEnter)
	typeText(m, "z")
	if r := getRoom(id); r.Str("name") != "Big plans" || !truthy(r.Get("archived_at")) {
		t.Fatalf("rename/archive: %v %q", r, m.status)
	}
	var out struct{ Error string }
	if m.adminDo("PATCH", "/admin/rooms/1", map[string]any{"archived": true}, &out) || m.status != "general can't be archived" {
		t.Errorf("archiving general: %q", m.status)
	}
}

func TestAdminFilesAndAudit(t *testing.T) {
	m := adminTUI(t)
	typeText(m, "/admin files")
	press(m, tea.KeyEnter)
	typeText(m, "e")
	for _, v := range []string{"7", "70", "700"} {
		m.admin.ask.SetValue(v)
		press(m, tea.KeyEnter)
	}
	if s := getFileSettings(); s.maxFileSize != 7<<20 || s.maxUserStorage != 70<<20 || s.maxTotalStorage != 700<<20 {
		t.Fatalf("limits %+v (%q)", s, m.status)
	}
	typeText(m, "e")
	m.admin.ask.SetValue("-1")
	press(m, tea.KeyEnter, tea.KeyEnter, tea.KeyEnter)
	if m.status != "All values must be positive numbers" || getFileSettings().maxFileSize != 7<<20 {
		t.Errorf("negative limit: %q", m.status)
	}

	for range 250 {
		mustExec("INSERT INTO audit_log (ts, event, data) VALUES ('2027-01-01T00:00:00', 'filler', '{}')")
	}
	mustExec(`INSERT INTO audit_log (ts, event, data) VALUES ('2027-01-01T00:00:00', 'needle.found', '{"x":"needle"}')`)
	typeText(m, "3") // files → another tab and back to audit
	typeText(m, "4")
	if m.adminTab() != "audit" || len(m.admin.audit) != 200 {
		t.Fatalf("%s: %d events", m.adminTab(), len(m.admin.audit))
	}
	for range 100 {
		press(m, tea.KeyPgDown)
		m.View()
	}
	if len(m.admin.audit) <= 250 {
		t.Errorf("PgDn loaded %d events", len(m.admin.audit))
	}
	typeText(m, "/needle")
	press(m, tea.KeyEnter)
	if len(m.admin.audit) != 1 || !strings.Contains(screen(m), "needle.found") {
		t.Errorf("filter: %d events\n%s", len(m.admin.audit), screen(m))
	}
}

func TestAdminDelete(t *testing.T) {
	m := tuiForKeys(t)
	typeText(m, "doomed")
	press(m, tea.KeyEnter)
	m.Update(hubMsg(m.sub.take()))
	id := mustRow("SELECT id FROM messages ORDER BY id DESC LIMIT 1").Int("id")
	there := func() bool { return mustRow("SELECT 1 FROM messages WHERE id = ?", id) != nil }
	command := func(answer string) {
		press(m, tea.KeyUp)
		typeText(m, "/delete")
		press(m, tea.KeyEnter)
		typeText(m, answer)
	}
	command("")
	if !there() || !strings.Contains(m.status, "Only admins") {
		t.Fatalf("non-admin: there=%v %q", there(), m.status)
	}
	press(m, tea.KeyEscape)
	mustExec("UPDATE observers SET role = 'admin' WHERE id = 1")
	command("n")
	if !there() {
		t.Fatal("n deleted")
	}
	press(m, tea.KeyEscape)
	command("y")
	if there() || !auditHas("admin.messages.bulk_delete", `"admin_session_id":"ssh:alice"`) {
		t.Fatalf("y: there=%v %q", there(), m.status)
	}
	m.Update(hubMsg(m.sub.take()))
	if strings.Contains(screen(m), "doomed") {
		t.Error("the deleted message is still on screen")
	}
}

func TestSuperuser(t *testing.T) {
	m := tuiForKeys(t)
	mustExec("INSERT INTO rooms (id, slug, name, kind, created_by, created_at) VALUES (9, 'vault', 'Vault', 'room', 'boss', ?)", nowISO())
	mustExec("INSERT INTO messages (id, timestamp, sender, content, mentions, room_id) VALUES (900, ?, 'bot1', 'vault talk @alice', '[\"alice\"]', 9)", nowISO())
	run := func(line string) {
		typeText(m, line)
		press(m, tea.KeyEnter)
	}
	has := func() bool {
		for _, r := range m.rooms {
			if r.Slug == "vault" {
				return true
			}
		}
		return false
	}
	run("/superuser")
	if has() || m.sub.superuser.Load() || !strings.Contains(m.status, "Only admins") {
		t.Fatalf("non-admin: %q", m.status)
	}

	mustExec("UPDATE observers SET role = 'admin' WHERE id = 1")
	m.refreshUser()
	other := newTUI(1, "alice")
	defer other.close()
	run("/superuser")
	if !has() || !strings.Contains(m.status, "Superuser mode on") || !strings.Contains(screen(m), "SUPERUSER") {
		t.Fatalf("on: %q\n%s", m.status, screen(m))
	}
	if other.principal().Superuser {
		t.Error("superuser mode leaked to another session")
	}
	if !auditHas("superuser.toggled", `"on":true`) || auditHas("superuser.read", `"room":"vault"`) {
		t.Error("toggle not logged, or a read logged before any")
	}
	run("/join vault")
	if !strings.Contains(screen(m), "vault talk") || !auditHas("superuser.read", `"room":"vault","path":"/messages"`) {
		t.Fatalf("reading vault: %q\n%s", m.status, screen(m))
	}
	run("/files")
	press(m, tea.KeyEscape)
	if !auditHas("superuser.read", `"path":"/files-list"`) {
		t.Error("the files list wasn't logged")
	}
	press(m, tea.KeyUp)
	m.markAllMentionsRead()
	if mustRow("SELECT 1 FROM message_receipts WHERE message_id = 900") != nil {
		t.Error("a superuser left a receipt in a room they aren't in")
	}
	if mustRow("SELECT ssh_room FROM observers WHERE id = 1").Str("ssh_room") == "vault" {
		t.Error("the superuser view was remembered")
	}
	// Live messages from that room reach this session, not the other.
	broadcastEvent("message", obj("id", 901, "content", "x", "room", "vault"), 9)
	if got := m.sub.take(); len(got) == 0 {
		t.Error("no live events in superuser mode")
	}
	if got := other.sub.take(); len(got) != 0 {
		t.Errorf("the other session got %v", got)
	}
	run("/superuser")
	if has() || m.curRoom().Slug != "general" || strings.Contains(screen(m), "vault talk") {
		t.Fatalf("off: room %s\n%s", m.curRoom().Slug, screen(m))
	}
	run("/superuser on")
	mustExec("UPDATE observers SET role = 'observer' WHERE id = 1")
	m.Update(hubMsg{{event: "rooms", data: "{}"}})
	if has() || m.sub.superuser.Load() {
		t.Error("a demoted admin keeps superuser mode")
	}
}

// The chat page's delete button calls DELETE /admin/messages with its session.
func TestWebDeleteGate(t *testing.T) {
	roomsTestDB(t)
	mustExec("UPDATE observers SET role = 'admin' WHERE id = 1")
	mustExec("INSERT INTO messages (id, timestamp, sender, content, mentions, room_id) VALUES (5, ?, 'bot1', 'x', '[]', 1)", nowISO())
	mustExec("INSERT INTO observer_sessions (token, observer_id, created_at, expires_at) VALUES (?, 1, ?, '2099-01-01T00:00:00Z'), (?, 2, ?, '2099-01-01T00:00:00Z')",
		tokenHash("admin"), nowISO(), tokenHash("plain"), nowISO())
	h := newHandler()
	del := func(token string, header ...string) int {
		r := httptest.NewRequest("DELETE", "/admin/messages", strings.NewReader(`{"ids":[5]}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Cookie", "observer_session="+token)
		if len(header) > 0 {
			r.Header.Set("Sec-Fetch-Site", header[0])
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	there := func() bool { return mustRow("SELECT 1 FROM messages WHERE id = 5") != nil }
	if code := del("plain"); code != 403 || !there() {
		t.Fatalf("non-admin: %d, there=%v", code, there())
	}
	if code := del("admin", "cross-site"); code != 403 || !there() {
		t.Fatalf("cross-site: %d", code)
	}
	if code := del("admin", "same-origin"); code != 200 || there() {
		t.Fatalf("admin: %d, there=%v", code, there())
	}
}
