package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// --- Roles (5.0.0) ---
// SIDECHAT_ROLE runs one image as one or two containers, so a deploy of the
// web server doesn't end SSH sessions:
//
//	all (default)  one process does everything, as before 5.0.
//	backend        web, API, bots, webhooks, migrations; no SSH. Serves
//	               /internal/* to the frontend.
//	frontend       the SSH screen only. It reads SQLite directly from the
//	               same volume, sends writes other people must see (messages,
//	               read receipts, new DMs, admin actions) through the backend,
//	               and replays the backend's events into its own hub.
//
// Both split roles need the same SIDECHAT_INTERNAL_TOKEN; the frontend also
// needs SIDECHAT_BACKEND_URL (e.g. http://sidechat:3000).

const (
	roleAll      = "all"
	roleBackend  = "backend"
	roleFrontend = "frontend"
)

func checkRole() error {
	switch cfg.Role {
	case roleAll:
		return nil
	case roleBackend, roleFrontend:
		if len(cfg.InternalToken) < 32 {
			return errors.New("SIDECHAT_ROLE=" + cfg.Role + " needs SIDECHAT_INTERNAL_TOKEN (32+ characters, the same in both containers)")
		}
		if cfg.Role == roleFrontend && cfg.BackendURL == "" {
			return errors.New("SIDECHAT_ROLE=frontend needs SIDECHAT_BACKEND_URL")
		}
		return nil
	}
	return errors.New("SIDECHAT_ROLE must be all, backend or frontend")
}

// --- Backend side ---

// relayEnv is one hub delivery, replayed by the frontend with the same call.
type relayEnv struct {
	Kind       string   `json:"kind"` // room, users, admins, kick
	Event      string   `json:"event,omitempty"`
	Data       string   `json:"data,omitempty"`
	RoomID     int64    `json:"room_id,omitempty"`
	Users      []string `json:"users,omitempty"`
	ObserverID int64    `json:"observer_id,omitempty"`
	FP         string   `json:"fp,omitempty"`
	Reason     string   `json:"reason,omitempty"`
}

// relay hands a delivery to connected frontends (none outside role backend).
func relay(env relayEnv) {
	var payload string
	for _, sc := range sseSnapshot() {
		if sc.relay {
			if payload == "" {
				payload = jsonString(env)
			}
			sc.send("relay", payload)
		}
	}
}

// internalOK: the frontend's token, sent straight to the backend's port.
// Requests through tailscale serve or another proxy carry X-Forwarded-For
// and are refused even with the token.
func internalOK(r *http.Request) bool {
	if cfg.Role != roleBackend || r.Header.Get("X-Forwarded-For") != "" {
		return false
	}
	got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	return subtle.ConstantTimeCompare([]byte(got), []byte(cfg.InternalToken)) == 1
}

// GET /internal/events — every hub delivery, for the frontend.
func handleInternalEvents(w http.ResponseWriter, r *http.Request) {
	if !internalOK(r) {
		notFound(w, r)
		return
	}
	sc := &sseClient{username: "(frontend)", relay: true, wake: make(chan struct{}, 1)}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache, no-transform")
	w.WriteHeader(200)
	rc := http.NewResponseController(w)
	if writeSSE(w, rc, "connected", "{}") != nil {
		return
	}
	sseMu.Lock()
	sseClients[sc] = true
	sseMu.Unlock()
	defer func() { sseMu.Lock(); delete(sseClients, sc); sseMu.Unlock() }()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-sc.wake:
			for _, ev := range sc.take() {
				if writeSSE(w, rc, ev.event, ev.data) != nil {
					return
				}
			}
		case <-heartbeat.C:
			if writeSSE(w, rc, "ping", "keepalive") != nil {
				return
			}
		}
	}
}

// POST /internal/call {op, observer_id, ...} — a write made on the SSH
// screen, done as that User.
func handleInternalCall(w http.ResponseWriter, r *http.Request) {
	if !internalOK(r) {
		notFound(w, r)
		return
	}
	v, err := readJSON(r)
	in, _ := v.(map[string]any)
	if err != nil || in == nil {
		errJSON(w, 400, "Invalid JSON")
		return
	}
	oid, _ := in["observer_id"].(float64)
	p := sshPrincipal(int64(oid))
	if p.Username == "" {
		errJSON(w, 403, "Your account is no longer active.")
		return
	}
	switch in["op"] {
	case "post":
		status, resp := postMessage(p, p.Username, in["body"])
		writeJSON(w, status, resp)
	case "read":
		addReceipt("read", int64(num(in["id"])), p.Username, serverNow(), int64(num(in["room_id"])), readEvent, nil)
		writeJSON(w, 200, obj("status", "ok"))
	case "dm":
		name, _ := in["name"].(string)
		room, status, msg := resolveRoomRef(p, "@"+name, true)
		if room == nil {
			errJSON(w, status, msg)
			return
		}
		writeJSON(w, 200, obj("slug", room.Str("slug")))
	case "admin":
		method, _ := in["method"].(string)
		path, _ := in["path"].(string)
		ip, _ := in["ip"].(string)
		status, out := adminCall(p, int64(oid), ip, method, path, in["body"])
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write(out)
	default:
		errJSON(w, 400, "Unknown op")
	}
}

func num(v any) float64 { f, _ := v.(float64); return f }

// --- The SSH screen's writes, wherever the server runs ---

var backendHTTP = &http.Client{Timeout: 10 * time.Second}

// backendRaw posts in to the backend's /internal/call: the status and body.
func backendRaw(in Row) (int, []byte) {
	b, _ := json.Marshal(in)
	req, _ := http.NewRequest("POST", strings.TrimRight(cfg.BackendURL, "/")+"/internal/call", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+cfg.InternalToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := backendHTTP.Do(req)
	if err != nil {
		return 503, []byte(`{"error":"SideChat is restarting; try again in a few seconds."}`)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

// rowFromJSON is a JSON object as a Row (which encoding/json can't fill itself).
func rowFromJSON(status int, b []byte) Row {
	var m map[string]any
	if json.Unmarshal(b, &m) != nil || m == nil {
		return obj("error", fmt.Sprintf("The server answered %d.", status))
	}
	out := obj()
	for k, v := range m {
		out.Set(k, v)
	}
	return out
}

func backendCall(in Row) (int, Row) {
	status, b := backendRaw(in)
	return status, rowFromJSON(status, b)
}

func postAs(p Principal, observerID int64, body map[string]any) (int, Row) {
	if cfg.Role != roleFrontend {
		return postMessage(p, p.Username, body)
	}
	return backendCall(obj("op", "post", "observer_id", observerID, "body", body))
}

// markReadAs reports whether the receipt was recorded (or already was).
func markReadAs(observerID int64, me string, id, roomID int64) bool {
	if cfg.Role != roleFrontend {
		addReceipt("read", id, me, serverNow(), roomID, readEvent, nil)
		return true
	}
	status, _ := backendCall(obj("op", "read", "observer_id", observerID, "id", id, "room_id", roomID))
	return status == 200
}

// openDMAs opens (creating if needed) the DM with name: its slug, or why not.
func openDMAs(p Principal, observerID int64, name string) (string, string) {
	if cfg.Role != roleFrontend {
		room, _, msg := resolveRoomRef(p, "@"+name, true)
		if room == nil {
			return "", msg
		}
		return room.Str("slug"), ""
	}
	status, resp := backendCall(obj("op", "dm", "observer_id", observerID, "name", name))
	if status != 200 {
		return "", resp.Str("error")
	}
	return resp.Str("slug"), ""
}

// memWriter collects a handler's answer for adminCall.
type memWriter struct {
	h      http.Header
	status int
	bytes.Buffer
}

func (w *memWriter) Header() http.Header  { return w.h }
func (w *memWriter) WriteHeader(code int) { w.status = code }

// adminCall runs one admin-page API call as the SSH admin p, through the
// handler the web page uses. Only the routes in adminRoutes are reachable.
func adminCall(p Principal, observerID int64, ip, method, path string, body any) (status int, out []byte) {
	if !p.Admin {
		return 403, []byte(`{"error":"Admins only."}`)
	}
	defer func() { // the handlers panic by design on odd input
		if e := recover(); e != nil {
			logError("admin call:", e)
			status, out = 500, []byte(`{"error":"Internal Server Error"}`)
		}
	}()
	var b []byte
	if body != nil {
		b = marshal(body)
	}
	r, err := http.NewRequest(method, path, bytes.NewReader(b))
	if err != nil {
		return 400, []byte(`{"error":"Bad request."}`)
	}
	r.Header.Set("Content-Type", "application/json")
	r.RemoteAddr = ip
	s := &reqState{adminObserverID: observerID, adminUsername: p.Username, adminSSH: true}
	w := &memWriter{h: http.Header{}, status: 200}
	adminMux().ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, s)))
	return w.status, w.Bytes()
}

// adminAs is adminCall wherever the server runs.
func adminAs(p Principal, observerID int64, ip, method, path string, body any) (int, []byte) {
	if cfg.Role != roleFrontend {
		return adminCall(p, observerID, ip, method, path, body)
	}
	return backendRaw(obj("op", "admin", "observer_id", observerID, "ip", ip, "method", method, "path", path, "body", body))
}

// --- Frontend side ---

// relayLoop follows the backend's events for as long as the process runs,
// reconnecting after each backend restart. After a reconnect every screen
// reloads, since events sent while the backend was down are lost.
func relayLoop() {
	first := true
	for {
		err := followRelay(func() {
			relayUp.Store(true)
			if !first {
				for _, sc := range sseSnapshot() {
					sc.send("resync", "{}")
				}
			}
			first = false
		})
		relayUp.Store(false)
		logError("backend events:", err, "- reconnecting")
		time.Sleep(2 * time.Second)
	}
}

func followRelay(onConnect func()) error {
	req, _ := http.NewRequest("GET", strings.TrimRight(cfg.BackendURL, "/")+"/internal/events", nil)
	req.Header.Set("Authorization", "Bearer "+cfg.InternalToken)
	resp, err := (&http.Client{}).Do(req) // no timeout: the stream stays open
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("HTTP %d (check SIDECHAT_INTERNAL_TOKEN)", resp.StatusCode)
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	event := ""
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			event = line[7:]
		case strings.HasPrefix(line, "data: "):
			data := line[6:]
			if event == "connected" {
				onConnect()
			} else if event == "relay" {
				var env relayEnv
				if json.Unmarshal([]byte(data), &env) == nil {
					replay(env)
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return errors.New("stream ended")
}

func replay(env relayEnv) {
	switch env.Kind {
	case "room":
		broadcastEvent(env.Event, json.RawMessage(env.Data), env.RoomID)
	case "users":
		notifyRoomsChanged(env.Users)
	case "admins":
		notifyAdminsRoomsChanged()
	case "kick":
		sshKick(env.ObserverID, env.FP, env.Reason)
	}
}

// frontendLiveKey is where the frontend publishes its SSH sessions per User
// for the backend's Stats tab.
const frontendLiveKey = "ssh_frontend_live"

func publishFrontendLive() {
	users := map[string]int{}
	sshMu.Lock()
	for l := range sshLives {
		users[l.username]++
	}
	sshMu.Unlock()
	mustExec("INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value",
		frontendLiveKey, jsonString(obj("at", time.Now().Unix(), "users", users, "process", processInfo(), "relay", relayUp.Load())))
}

// relayUp is whether a frontend is following the backend's events now.
var relayUp atomic.Bool

// processInfo is this process as the admin page's Stats tab shows it.
func processInfo() Row {
	return obj("role", cfg.Role, "version", serverVersion, "sha", serverSHA,
		"uptime", time.Since(startTime).Seconds(), "memBytes", rssBytes())
}

// frontendReport is a split frontend's last report (role backend only), or nil.
func frontendReport() map[string]any {
	if cfg.Role != roleBackend {
		return nil
	}
	row := mustRow("SELECT value FROM settings WHERE key = ?", frontendLiveKey)
	if row == nil {
		return nil
	}
	var rep map[string]any
	if json.Unmarshal([]byte(row.Str("value")), &rep) != nil {
		return nil
	}
	return rep
}

// sshSessionsByUser is every live SSH session per User: this process's,
// plus a split frontend's when its report is fresh.
func sshSessionsByUser() map[string]int {
	out := map[string]int{}
	sshMu.Lock()
	for l := range sshLives {
		out[l.username]++
	}
	sshMu.Unlock()
	if rep := frontendReport(); rep != nil && reportFresh(rep) {
		users, _ := rep["users"].(map[string]any)
		for u, n := range users {
			f, _ := n.(float64)
			out[u] += int(f)
		}
	}
	return out
}

func reportFresh(rep map[string]any) bool {
	at, _ := rep["at"].(float64)
	return time.Now().Unix()-int64(at) < 30
}

// runFrontend is main() for SIDECHAT_ROLE=frontend: no migrations, no web
// pages, no timers but its own. It waits for the backend, which owns the
// schema, before taking SSH connections.
func runFrontend() {
	if err := openDB(cfg.DBPath); err != nil {
		fatal(err)
	}
	if err := loadDataKey(); err != nil {
		fatal(err)
	}
	loadVersion()
	for i := 0; ; i++ {
		resp, err := backendHTTP.Get(strings.TrimRight(cfg.BackendURL, "/") + "/health")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				break
			}
		}
		if i%15 == 0 {
			fmt.Println("frontend: waiting for the backend at", cfg.BackendURL)
		}
		time.Sleep(2 * time.Second)
	}
	if err := verifyDataKey(); err != nil {
		fatal(err)
	}
	go relayLoop()
	go auditWriter()
	stopSSH := startSSH()
	every(10*time.Second, publishFrontendLive)

	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sig
		stopSSH()
		os.Exit(0)
	}()

	// /health only, for the image's healthcheck.
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", cfg.Port))
	if err != nil {
		fatal(err)
	}
	fmt.Printf("SideChat frontend (SSH only) running; backend %s\n", cfg.BackendURL)
	fatal(http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, 200, obj("status", "ok", "role", roleFrontend, "sshSessions", sshLiveCount()))
	})))
}
