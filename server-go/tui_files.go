package main

import (
	"bytes"
	"fmt"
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
	name   string   // the previewed file, "" in the list
	lines  []string // its rendered lines
	scroll int      // first preview line shown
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
		switch key {
		case "esc", "left", "q":
			f.name, f.lines, f.scroll = "", nil, 0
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
	if f.name != "" {
		head := stTitle.Render(cleanText(f.name)) + stDim.Render(fmt.Sprintf("  lines %d-%d of %d", f.scroll+1, min(f.scroll+bodyH-1, len(f.lines)), len(f.lines)))
		end := min(f.scroll+bodyH-1, len(f.lines))
		return append([]string{head}, f.lines[min(f.scroll, end):end]...)
	}
	r := m.curRoom()
	out := []string{stTitle.Render("Files in " + cleanText(r.Label))}
	if len(f.list) == 0 {
		return append(out, stDim.Render("No files in this room yet."))
	}
	top := max(f.sel-(bodyH-2), 0)
	for i := top; i < len(f.list) && len(out) < bodyH; i++ {
		x := f.list[i]
		meta := fmt.Sprintf("%8s  %s  %s", fmtSize(x.Size), cleanText(x.Uploader), x.When)
		l := pad(cleanText(x.Name), max(rw-ansi.StringWidth(meta)-3, 10)) + "  " + stDim.Render(meta)
		if i == f.sel {
			l = stSelected.Render(ansi.Strip(l))
		}
		out = append(out, l)
	}
	return out
}
