package main

import (
	"bytes"
	"fmt"
	"golang.org/x/image/draw"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"net/url"
	"os"
	"path"
	"strings"

	"charm.land/glamour/v2"
	"github.com/charmbracelet/x/ansi"
)

// --- The /files browser (4.9.0) ---
// /files lists the open room's attachments, newest first. Enter previews a
// text file in the body (Markdown formatted by glamour); other files show
// their download link. Esc goes back from the preview, then closes.

const previewMax = 256 << 10 // bytes of a file shown in a preview

type tuiFileRow struct {
	ID, Name, Uploader, When, Mime string
	Size                           int64
}

type tuiFiles struct {
	on     bool
	list   []tuiFileRow
	sel    int
	name   string       // the previewed file, "" in the list
	lines  []string     // its rendered lines
	scroll int          // first preview line shown
	img    image.Image  // 5.1.0: a previewed picture, drawn by Bubble Tea
	imgID  string       // its file id, so the terminal gets the picture once
	direct bool         // opened from the feed: Esc goes straight back to it
	pics   []tuiFileRow // 5.4.6: every picture of the message opened from the feed
	pic    int          // the one shown; ←/→ step through them
}

// maxPreviewPixels caps a picture's decoded size (4 bytes a pixel): a 4K
// screenshot fits; a decompression bomb doesn't.
const maxPreviewPixels = 12_000_000

var imageExts = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".gif": true}

func isImage(f tuiFileRow) bool {
	return imageExts[strings.ToLower(path.Ext(f.Name))] || f.Mime == "image/png" || f.Mime == "image/jpeg" || f.Mime == "image/gif"
}

func decodePreviewImage(data []byte) (image.Image, string) {
	c, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, "isn't a PNG, JPEG or GIF SideChat can read"
	}
	if c.Width*c.Height > maxPreviewPixels {
		return nil, fmt.Sprintf("is too big to preview (%d×%d)", c.Width, c.Height)
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "couldn't be decoded"
	}
	return img, ""
}

var textExts = map[string]bool{".md": true, ".markdown": true, ".txt": true, ".log": true, ".json": true, ".yaml": true, ".yml": true,
	".csv": true, ".toml": true, ".ini": true, ".conf": true, ".sh": true, ".py": true, ".go": true, ".js": true, ".ts": true,
	".html": true, ".css": true, ".sql": true, ".diff": true, ".patch": true, ".xml": true}

func isMarkdownName(name string) bool {
	e := strings.ToLower(path.Ext(name))
	return e == ".md" || e == ".markdown"
}

func previewable(f tuiFileRow) bool {
	return textExts[strings.ToLower(path.Ext(f.Name))] || strings.HasPrefix(f.Mime, "text/")
}

// openFiles loads the open room's files; the same rows GET /files/:id/download
// would let this User fetch, since they're attached to messages in a room they read.
func (m *tuiModel) openFiles() {
	r := m.curRoom()
	if r == nil {
		m.status = "You're not in any room yet."
		return
	}
	if !m.mayRead(r, "/files-list") {
		m.status = "You can't read " + cleanText(r.Label) + " any more."
		return
	}
	m.files = tuiFiles{on: true}
	for _, f := range mustRows(`SELECT f.id, f.filename, f.size, f.uploader, f.uploaded_at, f.mime_type FROM files f
		JOIN messages msg ON msg.id = f.message_id WHERE msg.room_id = ? ORDER BY f.uploaded_at DESC LIMIT 200`, r.ID) {
		when := ""
		if t, ok := parseISO(f.Str("uploaded_at")); ok {
			when = t.In(m.loc).Format("2 Jan 15:04")
		}
		m.files.list = append(m.files.list, tuiFileRow{ID: f.Str("id"), Name: f.Str("filename"), Size: f.Int("size"),
			Uploader: f.Str("uploader"), When: when, Mime: f.Str("mime_type")})
	}
}

func (m *tuiModel) filesKey(key string) {
	f := &m.files
	_, rw, bodyH := m.dims()
	if f.name != "" { // previewing
		last := max(len(f.lines)-bodyH, 0)
		if (key == "right" || key == "left") && len(f.pics) > 1 {
			if i := f.pic + map[string]int{"right": 1, "left": -1}[key]; i >= 0 && i < len(f.pics) {
				f.pic = i
				m.previewPicture(f.pics[i])
				return
			}
			if key == "right" {
				return
			}
		}
		switch key {
		case "esc", "left", "q":
			if f.direct {
				m.files = tuiFiles{}
				return
			}
			f.name, f.lines, f.scroll, f.img, f.imgID = "", nil, 0, nil, ""
		case "up":
			f.scroll = max(f.scroll-1, 0)
		case "down":
			f.scroll = min(f.scroll+1, last)
		case "pgup":
			f.scroll = max(f.scroll-max(bodyH-1, 1), 0)
		case "pgdown", " ":
			f.scroll = min(f.scroll+max(bodyH-1, 1), last)
		case "home":
			f.scroll = 0
		case "end":
			f.scroll = last
		}
		return
	}
	switch key {
	case "esc", "q":
		m.files = tuiFiles{}
	case "up":
		f.sel = max(f.sel-1, 0)
	case "down":
		f.sel = min(f.sel+1, max(len(f.list)-1, 0))
	case "enter", "right":
		if f.sel >= len(f.list) {
			return
		}
		row := f.list[f.sel]
		if isImage(row) {
			m.previewPicture(row)
			return
		}
		if !previewable(row) {
			m.status = "No preview for " + cleanText(row.Name) + "; download it at " + fileURL(row.ID)
			return
		}
		data, err := readStoredFile(row.ID)
		if err != nil {
			m.status = "Couldn't read " + cleanText(row.Name) + "."
			return
		}
		f.name, f.scroll = row.Name, 0
		f.lines = renderPreview(row.Name, data, rw-1)
	}
}

func fileURL(id string) string {
	base := strings.TrimRight(cfg.PublicURL, "/")
	return base + "/files/" + id + "/download"
}

// readStoredFile is a file's plaintext, as the download handler reads it.
func readStoredFile(id string) ([]byte, error) {
	row := mustRow("SELECT stored_name FROM files WHERE id = ?", id)
	if row == nil {
		return nil, os.ErrNotExist
	}
	raw, err := os.ReadFile(cfg.FilesDir + "/" + row.Str("stored_name"))
	if err != nil {
		return nil, err
	}
	return decFile(raw)
}

// renderPreview is a file's text as screen lines of at most width cells.
// Control characters are stripped before rendering, so a file can't drive the
// terminal; glamour's own styling is the only escape codes in the result.
func renderPreview(name string, data []byte, width int) []string {
	cut := len(data) > previewMax
	if cut {
		data = data[:previewMax]
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return []string{stDim.Render("This file looks binary; download it instead.")}
	}
	text := cleanText(strings.ToValidUTF8(string(data), "\uFFFD"))
	var lines []string
	if isMarkdownName(name) {
		if r, err := glamour.NewTermRenderer(glamour.WithStandardStyle("dark"), glamour.WithWordWrap(max(width-2, 20))); err == nil {
			if out, err := r.Render(text); err == nil {
				lines = strings.Split(strings.TrimRight(out, "\n"), "\n")
			}
		}
	}
	if lines == nil {
		lines = strings.Split(ansi.Wrap(text, width, ""), "\n")
	}
	if cut {
		lines = append(lines, "", stDim.Render(fmt.Sprintf("(showing the first %s; download the rest)", fmtSize(previewMax))))
	}
	return lines
}

// filesBody is the browser's view of the body area.
func (m *tuiModel) filesBody(rw, bodyH int) []string {
	f := m.files
	if f.img != nil {
		b := f.img.Bounds()
		head := stTitle.Render(cleanText(f.name)) + stDim.Render(fmt.Sprintf("  %d×%d", b.Dx(), b.Dy()))
		if len(f.pics) > 1 {
			head += stDim.Render(fmt.Sprintf("  picture %d of %d", f.pic+1, len(f.pics)))
		}
		return []string{head}
	}
	if f.name != "" {
		head := stTitle.Render(cleanText(f.name)) + stDim.Render(fmt.Sprintf("  lines %d-%d of %d", f.scroll+1, min(f.scroll+bodyH-1, len(f.lines)), len(f.lines)))
		end := min(f.scroll+bodyH-1, len(f.lines))
		return append([]string{head}, f.lines[min(f.scroll, end):end]...)
	}
	r := m.curRoom()
	out := []string{stTitle.Render("Files in " + cleanText(r.Label))}
	hint := append([]string{""}, wrapIndent(stDim.Render("Send a file here from your computer: "+scpExample(r)+"  (/scp for more)"), rw-1)...)
	if r.Role == "" { // a superuser view: they can't send here
		hint = nil
	}
	if len(f.list) == 0 {
		return append(append(out, stDim.Render("No files in this room yet.")), hint...)
	}
	rows := max(bodyH-1-len(hint), 1)
	top := max(f.sel-(rows-1), 0)
	for i := top; i < len(f.list) && len(out) < rows+1; i++ {
		x := f.list[i]
		meta := fmt.Sprintf("%8s  %s  %s", fmtSize(x.Size), cleanText(x.Uploader), x.When)
		l := pad(cleanText(x.Name), max(rw-ansi.StringWidth(meta)-3, 10)) + "  " + stDim.Render(meta)
		if i == f.sel {
			l = stSelected.Render(ansi.Strip(l))
		}
		out = append(out, l)
	}
	return append(out, hint...)
}

// scpTarget is what comes after "host:" to send into room r: its name, or
// @name for a DM.
func scpTarget(r *tuiRoom) string {
	if r == nil {
		return "general"
	}
	if strings.HasPrefix(r.Label, "@") {
		return r.Label
	}
	return r.Slug
}

// scpExample is a ready-to-run scp line for room r, with the host and port
// people connect to.
func scpExample(r *tuiRoom) string {
	host := cfg.CanonicalHost
	if u, err := url.Parse(cfg.PublicURL); host == "" && err == nil {
		host = u.Hostname()
	}
	if host == "" {
		host = "<sidechat-host>"
	}
	port := ""
	if p := cfg.SSHPublicPort; p != 0 && p != 22 {
		port = fmt.Sprintf("-P %d ", p)
	}
	return "scp " + port + "notes.md " + host + ":" + scpTarget(r)
}

// scpLines is the /scp page.
func (m *tuiModel) scpLines() []string {
	r := m.curRoom()
	return []string{
		stTitle.Render("Sending files with scp"),
		"  From your own computer, using the SSH key you sign in here with:",
		"",
		"    " + scpExample(r),
		"",
		"  The file is posted as a message from you in " + cleanText(scpLabel(r)) + ".",
		"  After the colon put a room's name (general) or @name for a DM; a DM is opened if needed.",
		"  sftp works too: each room you can post in is a folder. Nothing can be downloaded this way.",
		"",
		stDim.Render("Any key closes this."),
	}
}

func scpLabel(r *tuiRoom) string {
	if r == nil {
		return "#general"
	}
	return r.Label
}

// --- Picture previews in the feed (5.2.0) ---

const (
	thumbRows = 8  // rows a feed preview takes
	maxThumbs = 48 // previews kept per session
)

type thumbPos struct {
	line int // the layout line of its first row
	id   string
	img  image.Image
	cols int
}

// thumb is a feed-sized copy of picture f, or nil when f isn't one SideChat
// can show. Decoded once per session.
// ponytail: decoded on the first layout and never evicted; past maxThumbs
// new pictures keep just their 📎 line. Add an LRU if sessions live that long.
func (m *tuiModel) thumb(f tuiFile) image.Image {
	if f.ID == "" || !isImage(tuiFileRow{Name: f.Filename, Mime: f.Mime}) {
		return nil
	}
	if img, ok := m.thumbs[f.ID]; ok {
		return img
	}
	if len(m.thumbs) >= maxThumbs {
		return nil
	}
	var img image.Image
	if data, err := readStoredFile(f.ID); err == nil {
		if full, _ := decodePreviewImage(data); full != nil {
			img = shrink(full, 480, 240)
		}
	}
	m.thumbs[f.ID] = img
	return img
}

// shrink scales src down to fit w×h pixels, keeping its shape.
func shrink(src image.Image, w, h int) image.Image {
	b := src.Bounds()
	s := min(float64(w)/float64(b.Dx()), float64(h)/float64(b.Dy()), 1)
	dst := image.NewRGBA(image.Rect(0, 0, max(int(float64(b.Dx())*s), 1), max(int(float64(b.Dy())*s), 1)))
	draw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, b, draw.Src, nil)
	return dst
}

// thumbCols is a preview's width in cells: its shape at thumbRows high
// (a cell is about twice as tall as wide), at most 40 or the room there is.
func thumbCols(img image.Image, room int) int {
	b := img.Bounds()
	return max(min(thumbRows*2*b.Dx()/max(b.Dy(), 1), 40, room), 1)
}

// openPicture shows msg's first picture full size, over the /files list;
// ←/→ then step through the message's other pictures.
func (m *tuiModel) openPicture(msg tuiMessage) {
	var pics []tuiFileRow
	for _, f := range msg.Files {
		if row := (tuiFileRow{ID: f.ID, Name: f.Filename, Mime: f.Mime, Size: f.Size}); f.ID != "" && isImage(row) {
			pics = append(pics, row)
		}
	}
	if len(pics) == 0 {
		return
	}
	m.openFiles()
	if m.files.on {
		m.previewPicture(pics[0])
		m.files.direct, m.files.pics = true, pics
		if m.files.img == nil { // couldn't open it: stay in the chat
			m.files = tuiFiles{}
		}
	}
}

// previewPicture opens row full size in /files, or says why it can't.
func (m *tuiModel) previewPicture(row tuiFileRow) {
	data, err := readStoredFile(row.ID)
	if err != nil {
		m.status = "Couldn't read " + cleanText(row.Name) + "."
		return
	}
	img, why := decodePreviewImage(data)
	if img == nil {
		m.status = cleanText(row.Name) + " " + why + "; download it at " + fileURL(row.ID)
		return
	}
	f := &m.files
	f.name, f.scroll, f.lines, f.img, f.imgID = row.Name, 0, nil, img, row.ID
}
