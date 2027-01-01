package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"strconv"
	"strings"
)

// --- File transfer settings ---

// Defaults, overridable via POST /admin/settings/files.
var FILE_DEFAULTS = struct{ maxFileSize, maxUserStorage, maxTotalStorage float64 }{
	50 * 1024 * 1024,       // 50 MB per file
	500 * 1024 * 1024,      // 500 MB per user
	5 * 1024 * 1024 * 1024, // 5 GB global
}

// getSetting is parseInt(row.value, 10), so a stored "true" reads as NaN.
func getSetting(key string, fallback float64) float64 {
	row := mustRow("SELECT value FROM settings WHERE key = ?", key)
	if row == nil {
		return fallback
	}
	if f, ok := jsParseInt(row.Str("value")); ok {
		return f
	}
	return math.NaN()
}

func setSetting(key string, value any) {
	v := jsTemplateString(value)
	mustExec("INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = ?", key, v, v)
}

type fileLimits struct{ maxFileSize, maxUserStorage, maxTotalStorage float64 }

func getFileSettings() fileLimits {
	return fileLimits{
		getSetting("max_file_size", FILE_DEFAULTS.maxFileSize),
		getSetting("max_user_storage", FILE_DEFAULTS.maxUserStorage),
		getSetting("max_total_storage", FILE_DEFAULTS.maxTotalStorage),
	}
}

func (l fileLimits) json() Row {
	return obj("max_file_size", jsNum(l.maxFileSize), "max_user_storage", jsNum(l.maxUserStorage), "max_total_storage", jsNum(l.maxTotalStorage))
}

func getTotalFileStorage() float64 {
	return toFloat(mustRow("SELECT COALESCE(SUM(size), 0) as total FROM files").Get("total"))
}

func getUserFileStorage(uploader string) float64 {
	return toFloat(mustRow("SELECT COALESCE(SUM(size), 0) as total FROM files WHERE uploader = ?", uploader).Get("total"))
}

func toFloat(v any) float64 {
	switch x := v.(type) {
	case int64:
		return float64(x)
	case float64:
		return x
	}
	return 0
}

func tooLarge(w http.ResponseWriter, l fileLimits) {
	errJSON(w, 413, fmt.Sprintf("File too large (max %sMB)", jsNumString(l.maxFileSize/1024/1024)))
}

// checkQuota writes the 507 and returns false when size doesn't fit.
func checkQuota(w http.ResponseWriter, l fileLimits, sender string, size float64) bool {
	if getUserFileStorage(sender)+size > l.maxUserStorage {
		errJSON(w, 507, fmt.Sprintf("User storage quota exceeded (%sMB per user)", jsNumString(math.Floor(l.maxUserStorage/1024/1024+0.5))))
		return false
	}
	if getTotalFileStorage()+size > l.maxTotalStorage {
		errJSON(w, 507, "Global storage quota exceeded")
		return false
	}
	return true
}

// uuidV4 is crypto.randomUUID().
func uuidV4() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// nodeExtname is path.extname from Node (posix): the last ".ext" of the last
// segment, "" for dotfiles like ".bashrc"; trailing slashes are ignored.
func nodeExtname(p string) string {
	startDot, startPart, end, matchedSlash, preDotState := -1, 0, -1, true, 0
	for i := len(p) - 1; i >= 0; i-- {
		c := p[i]
		if c == '/' {
			if !matchedSlash {
				startPart = i + 1
				break
			}
			continue
		}
		if end == -1 {
			matchedSlash, end = false, i+1
		}
		if c == '.' {
			if startDot == -1 {
				startDot = i
			} else if preDotState != 1 {
				preDotState = 1
			}
		} else if startDot != -1 {
			preDotState = -1
		}
	}
	if startDot == -1 || end == -1 || preDotState == 0 ||
		preDotState == 1 && startDot == end-1 && startDot == startPart+1 {
		return ""
	}
	return p[startDot:end]
}

// jsLower is String.prototype.toLowerCase for what the allowlists compare:
// JavaScript lowercases İ to "i̇", Go to "i".
func jsLower(s string) string { return strings.ToLower(strings.ReplaceAll(s, "İ", "i̇")) }

// mimeBase is s.toLowerCase().split(";")[0].trim().
func mimeBase(s string) string { return strings.Trim(strings.SplitN(jsLower(s), ";", 2)[0], jsSpace) }

// Safe MIME types served back verbatim on download. Everything else gets
// forced to application/octet-stream so browsers won't auto-render an
// attacker-chosen Content-Type (e.g. text/html with inline script).
var ALLOWED_DOWNLOAD_MIME = map[string]bool{
	"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true,
	"application/pdf": true,
	"text/plain":      true, "text/csv": true, "text/markdown": true, "text/yaml": true,
	"application/json": true, "application/yaml": true, "application/x-yaml": true,
	"application/zip": true, "application/gzip": true, "application/x-tar": true,
	"video/mp4": true, "video/webm": true,
	"audio/mpeg": true, "audio/ogg": true, "audio/wav": true,
}

// bunUploadMime: Bun's FormData ignores a part's Content-Type and types the
// File by its name's extension (case-sensitive). These are the extensions
// whose Bun type is on ALLOWED_DOWNLOAD_MIME (taken from Bun 1.3's table);
// any other upload is stored as application/octet-stream.
var bunUploadMime = map[string]string{
	"conf": "text/plain", "def": "text/plain", "in": "text/plain", "ini": "text/plain", "list": "text/plain",
	"log": "text/plain", "text": "text/plain", "txt": "text/plain",
	"csv": "text/csv", "markdown": "text/markdown", "md": "text/markdown", "yaml": "text/yaml", "yml": "text/yaml",
	"json": "application/json", "map": "application/json",
	"gif": "image/gif", "jpe": "image/jpeg", "jpeg": "image/jpeg", "jpg": "image/jpeg", "png": "image/png", "webp": "image/webp",
	"pdf": "application/pdf", "gz": "application/gzip", "tar": "application/x-tar", "zip": "application/zip",
	"mp4": "video/mp4", "mp4v": "video/mp4", "mpg4": "video/mp4", "webm": "video/webm",
	"m2a": "audio/mpeg", "m3a": "audio/mpeg", "mp2": "audio/mpeg", "mp3": "audio/mpeg", "mpga": "audio/mpeg",
	"oga": "audio/ogg", "ogg": "audio/ogg", "opus": "audio/ogg", "spx": "audio/ogg",
}

// uploadMime is the mime_type an uploaded file named name gets.
func uploadMime(name string) string {
	base := strings.TrimRight(name, "/")
	base = base[strings.LastIndexByte(base, '/')+1:]
	if i := strings.LastIndexByte(base, '.'); i > 0 {
		if m, ok := bunUploadMime[base[i+1:]]; ok {
			return m
		}
	}
	return "application/octet-stream"
}

// bunDisposition reads a part's Content-Disposition the way Bun's FormData
// does: it must start with "form-data;"; values are kept raw (a quoted value
// ends at the first `"` not preceded by `\`, and backslashes stay; an
// unquoted one runs to the next `"`); the first name and filename win. A part
// with no name is dropped. hasFile says whether there was a filename key.
func bunDisposition(v string) (name, filename string, hasFile, ok bool) {
	rest, found := strings.CutPrefix(v, "form-data;")
	if !found {
		return
	}
	haveName := false
	for rest != "" {
		eq, semi := strings.IndexByte(rest, '='), strings.IndexByte(rest, ';')
		if eq < 0 || semi >= 0 && semi < eq {
			if semi < 0 {
				break
			}
			rest = rest[semi+1:]
			continue
		}
		key := strings.ToLower(strings.Trim(rest[:eq], " "))
		rest = rest[eq+1:]
		var val string
		if strings.HasPrefix(rest, `"`) {
			end := -1
			for i := 1; i < len(rest); i++ {
				if rest[i] == '"' && rest[i-1] != '\\' {
					end = i
					break
				}
			}
			if end < 0 {
				val, rest = rest[1:], ""
			} else {
				val, rest = rest[1:end], rest[end+1:]
			}
		} else if end := strings.IndexByte(rest, '"'); end >= 0 {
			val, rest = rest[:end], rest[end:]
		} else {
			val, rest = rest, ""
		}
		switch {
		case key == "name" && !haveName:
			name, haveName = val, true
		case key == "filename" && !hasFile:
			filename, hasFile = val, true
		}
		if i := strings.IndexByte(rest, ';'); i >= 0 {
			rest = rest[i+1:]
		} else {
			rest = ""
		}
	}
	return name, filename, hasFile, name != ""
}

type upload struct {
	isFile bool
	name   string // "" is File.name undefined
	data   []byte
	tooBig bool // the body went past the upload limit
}

// formFile is Hono's parseBody()["file"]: the last "file" field of a
// multipart or urlencoded body, or nil. A broken multipart body panics (500),
// as request.formData() throws. ponytail: parts are read into memory, like
// Bun's formData(); stream to disk if uploads outgrow RAM.
func formFile(r *http.Request) *upload {
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "application/x-www-form-urlencoded") {
		return nil // every urlencoded field is a string
	}
	if !strings.HasPrefix(ct, "multipart/form-data") {
		return nil
	}
	_, params, err := mime.ParseMediaType(ct)
	if err != nil || params["boundary"] == "" {
		panic("TypeError: FormData parse error missing boundary")
	}
	mr := multipart.NewReader(r.Body, params["boundary"])
	var last *upload
	for {
		part, err := mr.NextRawPart()
		if err == io.EOF {
			return last
		}
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return &upload{tooBig: true}
		}
		if err != nil {
			panic(err)
		}
		data, err := io.ReadAll(part)
		if errors.As(err, &tooBig) {
			return &upload{tooBig: true}
		}
		if err != nil {
			panic(err)
		}
		name, filename, hasFile, ok := bunDisposition(part.Header.Get("Content-Disposition"))
		if ok && name == "file" {
			last = &upload{isFile: hasFile, name: filename, data: data}
		}
	}
}

// POST /files/upload — multipart, field "file".
func handleFilesUpload(w http.ResponseWriter, r *http.Request) {
	sender := st(r).sender
	limits := getFileSettings()

	// Reject oversized requests before reading the body. Multipart framing
	// can push Content-Length a bit above the file size: allow 64 KiB.
	cl := "0"
	if v, ok := r.Header["Content-Length"]; ok {
		cl = strings.Join(v, ", ")
	}
	if n, ok := jsParseInt(cl); ok && n > limits.maxFileSize+65536 {
		tooLarge(w, limits)
		return
	}

	// The body itself is capped too, as Content-Length can be absent or wrong.
	r.Body = http.MaxBytesReader(w, r.Body, int64(limits.maxFileSize)+65536)
	file := formFile(r)
	if file != nil && file.tooBig {
		tooLarge(w, limits)
		return
	}
	if file == nil || !file.isFile {
		errJSON(w, 400, "Missing file field")
		return
	}
	size := float64(len(file.data))
	if size > limits.maxFileSize {
		tooLarge(w, limits)
		return
	}
	if !checkQuota(w, limits, sender, size) {
		return
	}
	id, mimeType := storeFile(sender, file.name, file.data)
	var respName any = undefined
	if file.name != "" {
		respName = file.name
	}
	writeJSON(w, 201, obj("id", id, "filename", respName, "size", len(file.data), "mime_type", mimeType))
}

// storeFile writes an upload (encrypted when at-rest encryption is on) and
// its files row, not yet attached to a message. Limits are the caller's.
func storeFile(sender, name string, data []byte) (id, mimeType string) {
	id = uuidV4()
	storedName := id + strings.ToLower(nodeExtname(name))
	mimeType = uploadMime(name)
	if err := os.WriteFile(cfg.FilesDir+"/"+storedName, encFile(data), 0o666); err != nil {
		panic(err)
	}
	dbName := name
	if dbName == "" {
		dbName = "unnamed"
	}
	mustExec("INSERT INTO files (id, filename, stored_name, size, mime_type, uploader, uploaded_at) VALUES (?, ?, ?, ?, ?, ?, ?)",
		id, dbName, storedName, len(data), mimeType, sender, nowISO())
	fileUploadsTotal.Add(1)
	logEvent("file.uploaded", "uploader", sender, "size", len(data), "mime", strings.Split(mimeType, "/")[0], "id", id)
	return id, mimeType
}

// uploadLimitError is why an upload of size bytes by sender is refused, or "".
func uploadLimitError(sender string, size float64) string {
	l := getFileSettings()
	switch {
	case size > l.maxFileSize:
		return fmt.Sprintf("File too large (max %sMB)", jsNumString(l.maxFileSize/1024/1024))
	case getUserFileStorage(sender)+size > l.maxUserStorage:
		return fmt.Sprintf("User storage quota exceeded (%sMB per user)", jsNumString(math.Floor(l.maxUserStorage/1024/1024+0.5)))
	case getTotalFileStorage()+size > l.maxTotalStorage:
		return "Global storage quota exceeded"
	}
	return ""
}

// Text-only file creation from the UI (2.6.31): JSON-bodied, same storage
// and files row as an upload. A narrow, text-only subset of the download list.
var ALLOWED_CREATE_MIME = []string{"text/markdown", "text/plain", "text/csv", "application/json", "text/yaml"}

// POST /files/create {filename, content, mime_type}
func handleFilesCreate(w http.ResponseWriter, r *http.Request) {
	sender := st(r).sender
	limits := getFileSettings()
	body, err := readJSON(r)
	if err != nil {
		errJSON(w, 400, "Invalid JSON body")
		return
	}
	if body == nil {
		panic("null is not an object (evaluating 'body.filename')")
	}
	filename, _ := jsGet(body, "filename").(string)
	filename = strings.Trim(filename, jsSpace)
	content, _ := jsGet(body, "content").(string)
	declared := ""
	if m, ok := jsGet(body, "mime_type").(string); ok {
		declared = mimeBase(m)
	}
	if filename == "" || jsLength(filename) > 255 || strings.ContainsAny(filename, "/\x00") {
		errJSON(w, 400, "Invalid filename (1–255 chars, no '/' or null bytes)")
		return
	}
	allowed := false
	for _, m := range ALLOWED_CREATE_MIME {
		allowed = allowed || m == declared
	}
	if !allowed {
		errJSON(w, 400, "Unsupported filetype (allowed: "+strings.Join(ALLOWED_CREATE_MIME, ", ")+")")
		return
	}
	data := []byte(content) // TextEncoder: UTF-8 (lone surrogates already U+FFFD)
	size := float64(len(data))
	if size > limits.maxFileSize {
		tooLarge(w, limits)
		return
	}
	if !checkQuota(w, limits, sender, size) {
		return
	}

	id := uuidV4()
	storedName := id + strings.ToLower(nodeExtname(filename))
	if err := os.WriteFile(cfg.FilesDir+"/"+storedName, encFile(data), 0o666); err != nil {
		panic(err)
	}
	mustExec("INSERT INTO files (id, filename, stored_name, size, mime_type, uploader, uploaded_at) VALUES (?, ?, ?, ?, ?, ?, ?)",
		id, filename, storedName, len(data), declared, sender, nowISO())
	fileUploadsTotal.Add(1)
	logEvent("file.created", "uploader", sender, "size", len(data), "mime", strings.Split(declared, "/")[0], "id", id)
	writeJSON(w, 201, obj("id", id, "filename", filename, "size", len(data), "mime_type", declared))
}

// GET /files/storage — storage usage, for any signed-in caller.
func handleFilesStorage(w http.ResponseWriter, r *http.Request) {
	sender := principalOf(r).Username
	if sender == "" {
		sender = "unknown"
	}
	limits := getFileSettings()
	writeJSON(w, 200, obj(
		"user", obj("used", getUserFileStorage(sender), "limit", jsNum(limits.maxUserStorage)),
		"global", obj("used", getTotalFileStorage(), "limit", jsNum(limits.maxTotalStorage)),
		"max_file_size", jsNum(limits.maxFileSize),
	))
}

// GET /files/:id/download. 2.9.0: an attached file is as private as its
// message's room; an unattached upload only its uploader can fetch.
func handleFilesDownload(w http.ResponseWriter, r *http.Request) {
	row := mustRow("SELECT stored_name, filename, mime_type, size, uploader, message_id FROM files WHERE id = ?", r.PathValue("id"))
	if row == nil {
		errJSON(w, 404, "File not found")
		return
	}
	p := principalOf(r)
	var allowed bool
	if mid := row.Get("message_id"); mid != nil {
		roomId := roomIdOfMessage(mid)
		allowed = roomId != nil && roomAccess(p, getRoom(roomId)) != "none"
	} else {
		allowed = row.Str("uploader") == p.Username
	}
	if !allowed {
		errJSON(w, 404, "File not found")
		return
	}
	// Whole file in memory: uploads are capped (50 MB default) and may be encrypted.
	raw, err := os.ReadFile(cfg.FilesDir + "/" + row.Str("stored_name"))
	if err != nil {
		errJSON(w, 404, "File not found on disk")
		return
	}
	data, err := decFile(raw)
	if err != nil {
		logError("file decrypt", row.Str("stored_name"), err)
		errJSON(w, 500, "File could not be decrypted")
		return
	}

	// Re-check the allowlist on the way out: rows stored before the upload
	// allowlist may hold attacker-chosen types.
	safeMime := "application/octet-stream"
	if mt := row.Str("mime_type"); ALLOWED_DOWNLOAD_MIME[jsLower(mt)] {
		safeMime = mt
	}
	// The stdlib quotes the name, and uses RFC 2231 (filename*=utf-8'') for
	// non-ASCII ones, so any stored name downloads under its own name.
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": row.Str("filename")})
	if disposition == "" {
		disposition = "attachment"
	}
	h := w.Header()
	h.Set("Content-Type", safeMime)
	h.Set("Content-Disposition", disposition)
	h.Set("Content-Length", strconv.Itoa(len(data)))
	h.Set("X-Content-Type-Options", "nosniff")
	w.Write(data)
}

// GET /files-list — the sidebar's files panel: attached files in the
// caller's rooms (or ?room=), newest first, with their message's mentions.
func handleFilesList(w http.ResponseWriter, r *http.Request) {
	scope, params, ok := roomScope(w, r)
	if !ok {
		return
	}
	rows := mustRows(`SELECT id, filename, size, mime_type, uploader, message_id, uploaded_at FROM files
     WHERE message_id IN (SELECT id FROM messages WHERE `+scope+`) ORDER BY uploaded_at DESC LIMIT 500`, params...)
	var msgIds []any
	seen := map[any]bool{}
	for _, f := range rows {
		if mid := f.Get("message_id"); !seen[mid] {
			seen[mid] = true
			msgIds = append(msgIds, mid)
		}
	}
	mentionsByMsg := map[int64]any{}
	if len(msgIds) > 0 {
		for _, m := range mustRows("SELECT id, mentions FROM messages WHERE id IN ("+placeholders(len(msgIds))+")", msgIds...) {
			raw := m.Str("mentions")
			if raw == "" {
				raw = "[]"
			}
			var v any
			if json.Unmarshal([]byte(raw), &v) != nil {
				v = []any{}
			}
			mentionsByMsg[m.Int("id")] = v
		}
	}
	files := make([]Row, len(rows))
	for i, f := range rows {
		mentions, ok := mentionsByMsg[f.Int("message_id")]
		if !ok || mentions == nil { // `?? []`: a stored "null" too
			mentions = []any{}
		}
		files[i] = obj("id", f.Get("id"), "filename", f.Get("filename"), "size", f.Get("size"), "mime_type", f.Get("mime_type"),
			"uploader", f.Get("uploader"), "message_id", f.Get("message_id"), "uploaded_at", f.Get("uploaded_at"), "mentions", mentions)
	}
	writeJSON(w, 200, obj("files", files))
}

// POST /admin/settings/files — update file limits. Each must be > 0 (in
// JavaScript's loose sense: "5" counts) and is stored as String(value). The
// body is parsed unguarded, so bad JSON is a 500.
func handleAdminFileSettings(w http.ResponseWriter, r *http.Request) {
	body, err := readJSON(r)
	if err != nil {
		errJSON(w, 400, "Invalid JSON body")
		return
	}
	if body == nil {
		panic("null is not an object (evaluating 'body.max_file_size')")
	}
	sid := adminSid(r)
	updated := []string{}
	for _, key := range []string{"max_file_size", "max_user_storage", "max_total_storage"} {
		v := jsGet(body, key)
		if !nullish(v) && jsToNumber(v) > 0 {
			setSetting(key, v)
			updated = append(updated, key)
			logEvent("settings.updated", "key", key, "new_value_summary", v, "admin_session_id", sid)
		}
	}
	writeJSON(w, 200, obj("updated", updated, "settings", getFileSettings().json()))
}
