package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"charm.land/ssh"
	"charm.land/wish/v2/scp"
	"github.com/pkg/sftp"
	gossh "golang.org/x/crypto/ssh"
)

// --- Files sent over SSH (5.2.0) ---
// `scp notes.md host:general` posts notes.md as a Message in #general, as if
// it was attached on the web page; `host:@alice` posts it in the DM with
// alice. Modern scp speaks SFTP, older scp (or scp -O) the scp protocol; both
// land here. The remote tree is one folder per Room the User can post in
// (slug, or @name for a DM) and nothing can be read back.

// uploadToRoom stores data as a file and posts it in room (a slug or @name).
func uploadToRoom(p Principal, observerID int64, room, name string, data []byte) (int, Row) {
	if cfg.Role == roleFrontend {
		return backendUpload(observerID, room, name, data)
	}
	return localUploadToRoom(p, room, name, data)
}

func localUploadToRoom(p Principal, room, name string, data []byte) (int, Row) {
	if why := uploadLimitError(p.Username, float64(len(data))); why != "" {
		return 413, obj("error", why)
	}
	// Check the room first so a refused upload leaves no file behind.
	r, status, msg := resolveRoomRef(p, room, strings.HasPrefix(room, "@"))
	if r == nil {
		return status, obj("error", msg)
	}
	if roomAccess(p, r) != "post" {
		return 403, obj("error", "You can't post in "+room)
	}
	id, _ := storeFile(p.Username, name, data)
	status, resp := postMessage(p, p.Username, map[string]any{"content": name, "room": r.Str("slug"), "file_ids": []any{id}})
	if status != 201 { // don't keep a file no message points at
		if f := mustRow("SELECT stored_name FROM files WHERE id = ? AND message_id IS NULL", id); f != nil {
			os.Remove(cfg.FilesDir + "/" + f.Str("stored_name"))
			mustExec("DELETE FROM files WHERE id = ?", id)
		}
	}
	return status, resp
}

// sshUploader is the User behind an scp or sftp session, or why not.
func sshUploader(s ssh.Session) (Principal, int64, error) {
	pk := s.PublicKey()
	if pk == nil {
		return Principal{}, 0, errors.New("SideChat only accepts SSH public keys")
	}
	owner, reason := keyOwner(gossh.FingerprintSHA256(pk))
	if owner == nil {
		if reason == "unknown_key" {
			return Principal{}, 0, fmt.Errorf("this key isn't linked to a SideChat account yet: run `ssh %s` once to link it", strings.TrimPrefix(strings.TrimPrefix(cfg.PublicURL, "https://"), "http://"))
		}
		return Principal{}, 0, errors.New("this key's account is no longer active")
	}
	p := sshPrincipal(owner.Int("id"))
	if p.Username == "" {
		return Principal{}, 0, errors.New("this key's account is no longer active")
	}
	return p, owner.Int("id"), nil
}

// roomOfPath splits /general/notes.md into ("general", "notes.md").
func roomOfPath(p string) (room, name string) {
	p = strings.Trim(path.Clean("/"+p), "/")
	room, name, _ = strings.Cut(p, "/")
	return room, name
}

// postableRooms are the folder names a User can upload into.
func postableRooms(p Principal) []string {
	var out []string
	if ids := readableRoomIds(p); len(ids) > 0 {
		for _, r := range mustRows("SELECT * FROM rooms WHERE id IN ("+placeholders(len(ids))+") ORDER BY kind, slug", ids...) {
			if roomAccess(p, r) != "post" {
				continue
			}
			j := roomJson(r, p)
			if j.Str("kind") == "dm" {
				out = append(out, "@"+j.Str("name"))
			} else {
				out = append(out, j.Str("slug"))
			}
		}
	}
	return out
}

func logUpload(p Principal, via, room, name string, size int, status int, resp Row) {
	if status == 201 {
		logEvent("ssh.upload", "username", p.Username, "via", via, "room", room, "filename", name, "size", size)
	} else {
		logEvent("ssh.upload.fail", "username", p.Username, "via", via, "room", room, "filename", name, "reason", resp.Str("error"))
	}
}

// --- scp protocol (scp -O, older clients) ---

type scpUploads struct{}

func (scpUploads) Mkdir(ssh.Session, *scp.DirEntry) error {
	return errors.New("copy files into a room, for example host:general; folders aren't supported")
}

func (scpUploads) Write(s ssh.Session, e *scp.FileEntry) (int64, error) {
	p, oid, err := sshUploader(s)
	if err != nil {
		return 0, err
	}
	room, name := roomOfPath(e.Filepath)
	if name == "" || strings.Contains(name, "/") {
		return 0, errors.New("copy into a room: host:general, or host:@name for a DM")
	}
	max := int64(getFileSettings().maxFileSize)
	if e.Size > max {
		return 0, errors.New(uploadLimitError(p.Username, float64(e.Size)))
	}
	data, err := io.ReadAll(io.LimitReader(e.Reader, e.Size))
	if err != nil {
		return int64(len(data)), err
	}
	status, resp := uploadToRoom(p, oid, room, name, data)
	logUpload(p, "scp", room, name, len(data), status, resp)
	if status != 201 {
		return int64(len(data)), errors.New(resp.Str("error"))
	}
	return int64(len(data)), nil
}

// --- SFTP (what scp uses by default since OpenSSH 9.0) ---

func sftpSubsystem(s ssh.Session) {
	p, oid, err := sshUploader(s)
	if err != nil {
		fmt.Fprintln(s.Stderr(), "SideChat:", err)
		s.Exit(1)
		return
	}
	h := &sftpUploads{p: p, oid: oid}
	srv := sftp.NewRequestServer(s, sftp.Handlers{FileGet: h, FilePut: h, FileCmd: h, FileList: h}, sftp.WithStartDirectory("/"))
	if err := srv.Serve(); err != nil && !errors.Is(err, io.EOF) {
		logError("sftp:", err)
	}
	s.Exit(0) // before any Close, which would drop the session: scp wants the status
}

type sftpUploads struct {
	p   Principal
	oid int64
}

var errSFTPDenied = sftp.ErrSSHFxPermissionDenied

func (h *sftpUploads) Fileread(*sftp.Request) (io.ReaderAt, error) { return nil, errSFTPDenied }

func (h *sftpUploads) Filecmd(r *sftp.Request) error {
	if r.Method == "Setstat" { // scp sets the mode and times after writing; nothing to keep
		return nil
	}
	return errSFTPDenied
}

func (h *sftpUploads) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	room, name := roomOfPath(r.Filepath)
	if name == "" || strings.Contains(name, "/") || !h.canPostIn(room) {
		return nil, errSFTPDenied
	}
	return &uploadBuf{max: int64(getFileSettings().maxFileSize), done: func(data []byte) error {
		status, resp := uploadToRoom(h.p, h.oid, room, name, data)
		logUpload(h.p, "sftp", room, name, len(data), status, resp)
		if status != 201 {
			return errors.New(resp.Str("error"))
		}
		return nil
	}}, nil
}

func (h *sftpUploads) canPostIn(room string) bool {
	if strings.HasPrefix(room, "@") { // a DM is created on the first upload
		return activePrincipalNames()[room[1:]] && room[1:] != h.p.Username
	}
	for _, r := range postableRooms(h.p) {
		if r == room {
			return true
		}
	}
	return false
}

func (h *sftpUploads) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	room, name := roomOfPath(r.Filepath)
	switch r.Method {
	case "List":
		if room != "" {
			return listing{}, nil // files in a room aren't listed
		}
		var out listing
		for _, r := range postableRooms(h.p) {
			out = append(out, dirInfo(r))
		}
		return out, nil
	case "Stat", "Lstat":
		if room == "" {
			return listing{dirInfo("/")}, nil
		}
		if name == "" && h.canPostIn(room) {
			return listing{dirInfo(room)}, nil
		}
		return nil, os.ErrNotExist // scp then writes the file there
	}
	return nil, errSFTPDenied
}

type listing []os.FileInfo

func (l listing) ListAt(out []os.FileInfo, off int64) (int, error) {
	if off >= int64(len(l)) {
		return 0, io.EOF
	}
	n := copy(out, l[off:])
	if n < len(out) {
		return n, io.EOF
	}
	return n, nil
}

type dirInfo string

func (d dirInfo) Name() string       { return string(d) }
func (d dirInfo) Size() int64        { return 0 }
func (d dirInfo) Mode() fs.FileMode  { return fs.ModeDir | 0o755 }
func (d dirInfo) ModTime() time.Time { return startTime }
func (d dirInfo) IsDir() bool        { return true }
func (d dirInfo) Sys() any           { return nil }

// uploadBuf collects an SFTP upload in memory (at most max bytes) and posts
// it when the client closes the file.
type uploadBuf struct {
	mu     sync.Mutex
	b      []byte
	max    int64
	tooBig bool
	done   func([]byte) error
}

func (u *uploadBuf) WriteAt(p []byte, off int64) (int, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	end := off + int64(len(p))
	if off < 0 || end > u.max {
		u.tooBig = true
		return 0, fmt.Errorf("file too large (max %d MB)", u.max>>20)
	}
	if end > int64(len(u.b)) {
		u.b = append(u.b, make([]byte, end-int64(len(u.b)))...)
	}
	return copy(u.b[off:], p), nil
}

func (u *uploadBuf) Close() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.tooBig {
		return errors.New("file too large")
	}
	return u.done(u.b)
}

// --- Frontend → backend (split roles) ---

// POST /internal/upload — the raw file body, with the User, room and file
// name in headers (url-escaped).
func handleInternalUpload(w http.ResponseWriter, r *http.Request) {
	if !internalOK(r) {
		notFound(w, r)
		return
	}
	oid, _ := strconv.ParseInt(r.Header.Get("X-Observer-Id"), 10, 64)
	room, _ := url.QueryUnescape(r.Header.Get("X-Room"))
	name, _ := url.QueryUnescape(r.Header.Get("X-Filename"))
	p := sshPrincipal(oid)
	if p.Username == "" {
		errJSON(w, 403, "Your account is no longer active.")
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, int64(getFileSettings().maxFileSize)+1))
	if err != nil {
		errJSON(w, 413, uploadLimitError(p.Username, getFileSettings().maxFileSize+1))
		return
	}
	status, resp := localUploadToRoom(p, room, name, data)
	writeJSON(w, status, resp)
}

var backendUploadHTTP = &http.Client{Timeout: 2 * time.Minute}

func backendUpload(observerID int64, room, name string, data []byte) (int, Row) {
	req, _ := http.NewRequest("POST", strings.TrimRight(cfg.BackendURL, "/")+"/internal/upload", bytes.NewReader(data))
	req.Header.Set("Authorization", "Bearer "+cfg.InternalToken)
	req.Header.Set("X-Observer-Id", strconv.FormatInt(observerID, 10))
	req.Header.Set("X-Room", url.QueryEscape(room))
	req.Header.Set("X-Filename", url.QueryEscape(name))
	resp, err := backendUploadHTTP.Do(req)
	if err != nil {
		return 503, obj("error", "SideChat is restarting; try again in a few seconds.")
	}
	defer resp.Body.Close()
	var out Row
	json.NewDecoder(resp.Body).Decode(&out)
	if out == nil {
		out = obj("error", fmt.Sprintf("The server answered %d.", resp.StatusCode))
	}
	return resp.StatusCode, out
}
