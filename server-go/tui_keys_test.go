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

// 5.3.2: r replies to the selected message when nothing is typed; otherwise
// it is just a letter.
func TestPlainRReplies(t *testing.T) {
	m := tuiForKeys(t)
	mustExec("INSERT INTO messages (id, timestamp, sender, content, room_id) VALUES (960, ?, 'bot1', 'reply to me', 1)", nowISO())
	m.openRoom(m.cur)
	typeText(m, "r")
	if m.replyTo != nil || m.input.Value() != "r" {
		t.Fatalf("with nothing selected r should type: %q reply=%v", m.input.Value(), m.replyTo)
	}
	m.input.SetValue("")
	m.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	typeText(m, "r")
	if m.replyTo == nil || m.replyTo.ID != 960 || m.input.Value() != "" {
		t.Fatalf("r on a selected message should reply: %q reply=%v", m.input.Value(), m.replyTo)
	}
	typeText(m, "right")
	if m.input.Value() != "right" {
		t.Fatalf("after r starts a reply, letters type: %q", m.input.Value())
	}
}

// 5.2.0: a picture in the feed gets a small preview under its message, drawn
// at the rows the layout left for it; Enter on the message opens it full size.
func TestFeedPicturePreview(t *testing.T) {
	m := tuiForKeys(t)
	cfg.FilesDir = t.TempDir()
	var png bytes.Buffer
	pngenc.Encode(&png, image.NewRGBA(image.Rect(0, 0, 800, 400)))
	os.WriteFile(cfg.FilesDir+"/p.png", png.Bytes(), 0o600)
	now := nowISO()
	mustExec("INSERT INTO messages (id, timestamp, sender, content, room_id) VALUES (950, ?, 'bot1', 'a screenshot', 1), (951, ?, 'bot1', 'after it', 1)", now, now)
	mustExec(`INSERT INTO files (id, filename, stored_name, size, mime_type, uploader, message_id, uploaded_at) VALUES
		('f-shot', 'shot.png', 'p.png', ?, 'image/png', 'bot1', 950, ?)`, png.Len(), now)
	m.openRoom(m.cur)
	v := m.View()
	if len(v.Images) != 1 {
		t.Fatalf("want one preview in the feed, got %d", len(v.Images))
	}
	im := v.Images[0]
	leftW, _, _ := m.dims()
	if im.Key != "thumb:f-shot" || im.Height != thumbRows || im.Width != 32 || im.X != leftW+6 || im.Image.Bounds().Dx() > 480 {
		t.Fatalf("preview %+v (bounds %v)", im, im.Image.Bounds())
	}
	// The rows under the 📎 line are left blank for it, and "after it" follows.
	rows := strings.Split(ansi.Strip(v.Content), "\n")
	clip := rows[im.Y-1]
	if !strings.Contains(clip, "shot.png") || strings.TrimSpace(rows[im.Y][strings.LastIndex(rows[im.Y], "│")+len("│"):]) != "" || !strings.Contains(rows[im.Y+thumbRows], "after it") {
		t.Fatalf("y=%d rows around the preview:\n%s", im.Y, strings.Join(rows[im.Y-2:], "\n"))
	}
	// Select the picture's message and press Enter: it opens full size.
	for i, msg := range m.msgs {
		if msg.ID == 950 {
			m.sel = i
		}
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !m.files.on || m.files.imgID != "f-shot" || len(m.View().Images) != 1 || m.View().Images[0].Key != "f-shot" {
		t.Fatalf("Enter didn't open the picture (status %q)", m.status)
	}
	// Esc goes straight back to the chat, not to the /files list.
	m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if m.files.on {
		t.Fatal("Esc from a picture opened in the feed should close it")
	}
	// Scrolled far enough up, the preview leaves the screen.
	m.scroll = 1000
	for _, im := range m.View().Images {
		if im.Y+thumbRows > 1 {
			t.Fatalf("a preview above the top still drawn: %+v", im)
		}
	}
}

// 5.4.0: Files sits under the rooms in the sidebar; picking it opens /files.
func TestSidebarFiles(t *testing.T) {
	m := tuiForKeys(t)
	m.w, m.h = 120, 30
	m.Update(tea.KeyPressMsg{Code: tea.KeyLeft})
	m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	for m.roomSel != len(m.rooms) {
		m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	}
	if !strings.Contains(ansi.Strip(m.View().Content), "\nFILES ") {
		t.Fatalf("sidebar should list FILES as a heading like ROOMS")
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !m.files.on || m.roomFocus {
		t.Fatalf("Enter on Files should open the file list (on=%v focus=%v)", m.files.on, m.roomFocus)
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if m.files.on {
		t.Fatalf("Esc should close the file list")
	}
	m.w = 60 // narrow: the room list is drawn in the body
	m.Update(tea.KeyPressMsg{Code: tea.KeyLeft})
	m.roomSel = len(m.rooms)
	if !strings.Contains(ansi.Strip(m.View().Content), "Files") {
		t.Fatalf("narrow room list should list Files")
	}
}

// 5.4.3: the file list ends with an scp line for this room; /scp explains it.
func TestScpHelp(t *testing.T) {
	m := tuiForKeys(t)
	m.w, m.h = 160, 30
	oldURL, oldHost, oldPort := cfg.PublicURL, cfg.CanonicalHost, cfg.SSHPublicPort
	t.Cleanup(func() { cfg.PublicURL, cfg.CanonicalHost, cfg.SSHPublicPort = oldURL, oldHost, oldPort })
	cfg.PublicURL, cfg.CanonicalHost, cfg.SSHPublicPort = "https://chat.example.net", "", 22
	slug := m.curRoom().Slug
	m.openFiles()
	if v := ansi.Strip(m.View().Content); !strings.Contains(v, "scp notes.md chat.example.net:"+slug) || !strings.Contains(v, "/scp for more") {
		t.Fatalf("file list should end with an scp example for %s:\n%s", slug, v)
	}
	m.files = tuiFiles{}
	cfg.SSHPublicPort = 2222
	m.input.SetValue("/scp")
	m.send()
	v := ansi.Strip(m.View().Content)
	if m.info == nil || !strings.Contains(v, "scp -P 2222 notes.md chat.example.net:"+slug) || !strings.Contains(v, "@name for a DM") {
		t.Fatalf("/scp should show the example with the port:\n%s", v)
	}
	if got := scpTarget(&tuiRoom{Slug: "dm:alice:bob", Label: "@bob"}); got != "@bob" {
		t.Errorf("a DM's scp target should be @name, got %q", got)
	}
	m.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
	if m.info != nil || m.input.Value() != "" {
		t.Errorf("any key should close /scp without typing (info=%v input=%q)", m.info != nil, m.input.Value())
	}
}

// 5.4.4: on a narrow screen /scp's wrapped lines stay under their indent.
func TestScpHelpNarrow(t *testing.T) {
	m := tuiForKeys(t)
	m.w, m.h = 50, 30
	m.input.SetValue("/scp")
	m.send()
	in, seen := false, 0
	for _, l := range strings.Split(ansi.Strip(m.View().Content), "\n") {
		switch {
		case strings.HasPrefix(l, "Sending files with scp"):
			in = true
		case strings.HasPrefix(l, "Any key closes"):
			in = false
		case in && strings.TrimSpace(l) != "":
			seen++
			if !strings.HasPrefix(l, "  ") {
				t.Fatalf("a wrapped line starts at the left edge: %q", l)
			}
		}
	}
	if seen < 8 {
		t.Fatalf("expected the /scp page to wrap at 50 columns, saw %d lines", seen)
	}
	got := wrapIndent("  one two three four five six", 14)
	for _, l := range got {
		if !strings.HasPrefix(l, "  ") {
			t.Fatalf("wrapIndent lost the indent: %q", got)
		}
	}
}

// 5.4.6: Enter on a message with two pictures opens the first; → and ← step
// between them, and ← on the first goes back to the chat.
func TestFeedTwoPictures(t *testing.T) {
	m := tuiForKeys(t)
	cfg.FilesDir = t.TempDir()
	var png bytes.Buffer
	pngenc.Encode(&png, image.NewRGBA(image.Rect(0, 0, 80, 40)))
	os.WriteFile(cfg.FilesDir+"/a.png", png.Bytes(), 0o600)
	os.WriteFile(cfg.FilesDir+"/b.png", png.Bytes(), 0o600)
	now := nowISO()
	mustExec("INSERT INTO messages (id, timestamp, sender, content, room_id) VALUES (970, ?, 'bot1', 'two shots', 1)", now)
	mustExec(`INSERT INTO files (id, filename, stored_name, size, mime_type, uploader, message_id, uploaded_at) VALUES
		('f-a', 'a.png', 'a.png', ?, 'image/png', 'bot1', 970, ?), ('f-b', 'b.png', 'b.png', ?, 'image/png', 'bot1', 970, ?)`, png.Len(), now, png.Len(), now)
	m.openRoom(m.cur)
	for i, msg := range m.msgs {
		if msg.ID == 970 {
			m.sel = i
		}
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.files.imgID != "f-a" || !strings.Contains(ansi.Strip(m.View().Content), "picture 1 of 2") {
		t.Fatalf("Enter should open the first of two pictures: %q", m.files.imgID)
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	if m.files.imgID != "f-b" || !strings.Contains(ansi.Strip(m.View().Content), "picture 2 of 2") {
		t.Fatalf("→ should show the second picture: %q", m.files.imgID)
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	if m.files.imgID != "f-b" {
		t.Fatalf("→ on the last picture should stay: %q", m.files.imgID)
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyLeft})
	m.Update(tea.KeyPressMsg{Code: tea.KeyLeft})
	if m.files.on {
		t.Fatal("← on the first picture should go back to the chat")
	}
}
