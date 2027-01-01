package main

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	pngenc "image/png"
	"os"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// 4.9.0: new lines in the compose box, the room list by arrow keys, Ctrl+D
// for DMs, and the /files browser.

func tuiForKeys(t *testing.T) *tuiModel {
	t.Helper()
	roomsTestDB(t)
	mustExec("INSERT OR IGNORE INTO room_members (room_id, username, role, added_by, added_at) VALUES (1, 'alice', 'member', 'boss', ?)", nowISO())
	m := newTUI(1, "alice")
	t.Cleanup(m.close)
	m.Init()
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	return m
}

func typeText(m *tuiModel, s string) {
	for _, r := range s {
		m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
}

func TestComposeNewLines(t *testing.T) {
	m := tuiForKeys(t)
	typeText(m, "one")
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModShift})
	typeText(m, "two")
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModAlt})
	typeText(m, "three")
	m.Update(tea.KeyPressMsg{Code: 'j', Mod: tea.ModCtrl})
	typeText(m, "four")
	if got := m.input.Value(); got != "one\ntwo\nthree\nfour" {
		t.Fatalf("compose = %q", got)
	}
	if m.input.Height() != 4 {
		t.Errorf("the box should grow to 4 lines, is %d", m.input.Height())
	}
	if _, _, bodyH := m.dims(); bodyH != 30-4-4 {
		t.Errorf("body height %d doesn't leave room for the taller box", bodyH)
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	row := mustRow("SELECT content FROM messages ORDER BY id DESC LIMIT 1")
	if row == nil || decField(row.Str("content")) != "one\ntwo\nthree\nfour" {
		t.Fatalf("Enter should send the whole message, got %v (status %q)", row, m.status)
	}
	if m.input.Value() != "" {
		t.Error("the box should clear after sending")
	}
}

func TestRoomListByArrowKeys(t *testing.T) {
	m := tuiForKeys(t)
	if len(m.rooms) < 2 || m.curRoom().Slug != "general" {
		t.Fatalf("setup: rooms %v", m.rooms)
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyLeft})
	if !m.roomFocus || m.roomSel != m.cur {
		t.Fatal("← from an empty box should move to the room list")
	}
	if !strings.Contains(ansi.Strip(m.View().Content), "Enter open") {
		t.Error("the footer should say how to use the room list")
	}
	want := (m.cur + 1) % len(m.rooms)
	m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.roomFocus || m.cur != want {
		t.Fatalf("Enter should open room %d and leave the list; cur=%d focus=%v", want, m.cur, m.roomFocus)
	}
	// Typing in the list goes back to the compose box, with the key.
	m.Update(tea.KeyPressMsg{Code: tea.KeyLeft})
	typeText(m, "h")
	if m.roomFocus || m.input.Value() != "h" {
		t.Fatalf("typing should leave the list: focus=%v value=%q", m.roomFocus, m.input.Value())
	}
	// With text in the box, ← moves the cursor instead.
	m.Update(tea.KeyPressMsg{Code: tea.KeyLeft})
	if m.roomFocus {
		t.Fatal("← with text in the box shouldn't open the room list")
	}
}

func TestCtrlDStartsDM(t *testing.T) {
	m := tuiForKeys(t)
	typeText(m, "draft")
	m.Update(tea.KeyPressMsg{Code: 'd', Mod: tea.ModCtrl})
	if !m.dmMode || m.input.Prompt != "DM with @" || m.input.Value() != "" {
		t.Fatalf("^D: dm=%v prompt=%q value=%q", m.dmMode, m.input.Prompt, m.input.Value())
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if m.dmMode || m.input.Value() != "draft" {
		t.Fatal("Esc should cancel the DM prompt and restore the draft")
	}
}

func TestFilesBrowser(t *testing.T) {
	m := tuiForKeys(t)
	cfg.FilesDir = t.TempDir()
	now := nowISO()
	mustExec("INSERT INTO messages (id, timestamp, sender, content, room_id) VALUES (900, ?, 'bot1', 'files', 1)", now)
	os.WriteFile(cfg.FilesDir+"/a.md", []byte("# Plan\n\n- first \x1b[2Jstep\n"), 0o600)
	os.WriteFile(cfg.FilesDir+"/b.png", []byte("\x89PNG"), 0o600)
	mustExec(`INSERT INTO files (id, filename, stored_name, size, mime_type, uploader, message_id, uploaded_at) VALUES
		('f-md', 'plan.md', 'a.md', 30, 'text/markdown', 'bot1', 900, ?), ('f-png', 'shot.png', 'b.png', 4, 'image/png', 'bot1', 900, ?)`, now, now)

	m.input.SetValue("/files")
	m.send()
	if !m.files.on || len(m.files.list) != 2 {
		t.Fatalf("/files: on=%v list=%v status=%q", m.files.on, m.files.list, m.status)
	}
	sel := func(name string) {
		for i, f := range m.files.list {
			if f.Name == name {
				m.files.sel = i
			}
		}
	}
	sel("shot.png")
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.files.name != "" || !strings.Contains(m.status, "/files/f-png/download") {
		t.Fatalf("a PNG should show its download link: %q", m.status)
	}
	sel("plan.md")
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	text := ansi.Strip(strings.Join(m.files.lines, "\n"))
	if m.files.name != "plan.md" || !strings.Contains(text, "Plan") || !strings.Contains(text, "first") {
		t.Fatalf("Markdown preview: name=%q text=%q", m.files.name, text)
	}
	if strings.Contains(strings.Join(m.files.lines, ""), "\x1b[2J") {
		t.Fatal("a file's own escape codes must not reach the terminal")
	}
	if !strings.Contains(ansi.Strip(m.View().Content), "plan.md") {
		t.Error("the preview should be on screen")
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if !m.files.on || m.files.name != "" {
		t.Fatal("Esc should go back to the list")
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if m.files.on || m.confirmQuit {
		t.Fatal("a second Esc should close the browser, not ask to quit")
	}
}

// 4.9.1: a new SSH session opens the room the last one had open.
func TestSSHReopensLastRoom(t *testing.T) {
	m := tuiForKeys(t)
	m.input.SetValue("/join #ops")
	m.send()
	m2 := newTUI(1, "alice")
	defer m2.close()
	if m2.curRoom().Slug != "ops" {
		t.Fatalf("reopened %q, want ops", m2.curRoom().Slug)
	}
	mustExec("UPDATE observers SET ssh_room = 'old' WHERE id = 1") // a room alice can't read
	m3 := newTUI(1, "alice")
	defer m3.close()
	if m3.curRoom().Slug != "general" {
		t.Fatalf("an unreadable saved room should fall back to general, got %q", m3.curRoom().Slug)
	}
}

// 5.1.0: pictures in /files are previewed as a Bubble Tea image in the body.
func TestFilesImagePreview(t *testing.T) {
	m := tuiForKeys(t)
	cfg.FilesDir = t.TempDir()
	now := nowISO()
	mustExec("INSERT INTO messages (id, timestamp, sender, content, room_id) VALUES (901, ?, 'bot1', 'pics', 1)", now)
	var png bytes.Buffer
	pic := image.NewRGBA(image.Rect(0, 0, 40, 20))
	pic.Set(1, 1, color.RGBA{255, 0, 0, 255})
	pngenc.Encode(&png, pic)
	os.WriteFile(cfg.FilesDir+"/p.png", png.Bytes(), 0o600)
	os.WriteFile(cfg.FilesDir+"/bad.png", []byte("not a png"), 0o600)
	mustExec(`INSERT INTO files (id, filename, stored_name, size, mime_type, uploader, message_id, uploaded_at) VALUES
		('f-pic', 'shot.png', 'p.png', ?, 'image/png', 'bot1', 901, ?), ('f-bad', 'broken.png', 'bad.png', 9, 'image/png', 'bot1', 901, ?)`, png.Len(), now, now)
	m.input.SetValue("/files")
	m.send()
	pick := func(name string) {
		for i, f := range m.files.list {
			if f.Name == name {
				m.files.sel = i
			}
		}
		m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	}
	pick("broken.png")
	if m.files.img != nil || !strings.Contains(m.status, "/files/f-bad/download") {
		t.Fatalf("an unreadable picture should fall back to its link: %q", m.status)
	}
	pick("shot.png")
	v := m.View()
	if m.files.img == nil || len(v.Images) != 1 {
		t.Fatalf("no image in the view (status %q)", m.status)
	}
	leftW, rw, bodyH := m.dims()
	im := v.Images[0]
	if im.X != leftW+3 || im.Y != 2 || im.Width != rw || im.Height != bodyH-1 || im.Key != "f-pic" {
		t.Fatalf("image box %+v, want x=%d y=2 w=%d h=%d", im, leftW+3, rw, bodyH-1)
	}
	if !strings.Contains(ansi.Strip(v.Content), "40×20") {
		t.Error("the header should give the picture's size")
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if m.files.img != nil || len(m.View().Images) != 0 {
		t.Fatal("Esc should drop the picture")
	}
	if _, why := decodePreviewImage(hugePNGHeader()); !strings.Contains(why, "too big") {
		t.Fatalf("a huge picture should be refused before decoding, got %q", why)
	}
}

// hugePNGHeader is a PNG whose header claims 20000×20000 pixels.
func hugePNGHeader() []byte {
	var b bytes.Buffer
	pngenc.Encode(&b, image.NewGray(image.Rect(0, 0, 1, 1)))
	raw := b.Bytes()
	binary.BigEndian.PutUint32(raw[16:], 20000) // IHDR width
	binary.BigEndian.PutUint32(raw[20:], 20000) // IHDR height
	binary.BigEndian.PutUint32(raw[29:], crc32.ChecksumIEEE(raw[12:29]))
	return raw
}
