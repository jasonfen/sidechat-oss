package main

import (
	"fmt"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// --- SSE client management ---

// 2.9.0: each SSE client remembers who it is, so events go only to clients
// that can read the event's room. Observers are re-read per event (by session
// token) so a superuser toggle or a demotion applies to open streams at once.
type sseClient struct {
	username      string
	observerToken string      // the session's stored token hash; "" for bots
	observerID    int64       // SSH screen (4.1.0): the User, re-read per event; 0 for /events
	relay         bool        // a split frontend's /internal/events (5.0.0): gets every delivery
	superuser     atomic.Bool // SSH screen: /superuser is on in this session (5.5.3)

	mu    sync.Mutex
	queue []sseEvent    // unbounded, like Bun's stream buffer
	wake  chan struct{} // cap 1: "queue has something"
}

type sseEvent struct{ event, data string }

// send queues an event; the client's own handler goroutine writes it.
func (sc *sseClient) send(event, data string) {
	sc.mu.Lock()
	sc.queue = append(sc.queue, sseEvent{event, data})
	sc.mu.Unlock()
	select {
	case sc.wake <- struct{}{}:
	default:
	}
}

func (sc *sseClient) take() []sseEvent {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	q := sc.queue
	sc.queue = nil
	return q
}

var (
	sseMu      sync.Mutex
	sseClients = map[*sseClient]bool{}
	// Per-sender open-connection counter. A runaway bot opening dozens of
	// streams could exhaust file descriptors, so cap it per identity.
	sseConnectionsPerSender = map[string]int{}
)

const MAX_SSE_CONNECTIONS_PER_SENDER = 5

var logVerbose = os.Getenv("LOG_VERBOSE") == "1"

// sseClientCount is the number of open /events streams (sseClients.size),
// for /health and /metrics. SSH screens share the hub but aren't counted.
func sseClientCount() int {
	sseMu.Lock()
	defer sseMu.Unlock()
	n := 0
	for sc := range sseClients {
		if sc.observerID == 0 && !sc.relay {
			n++
		}
	}
	return n
}

// sseConnections is how many /events streams this bot or user has open
// (sseConnectionsPerSender), for the bot-channel metric and bot-health.
func sseConnections(username string) int {
	sseMu.Lock()
	defer sseMu.Unlock()
	return sseConnectionsPerSender[username]
}

// snapshot copies the client set so DB work happens outside sseMu.
func sseSnapshot() []*sseClient {
	sseMu.Lock()
	defer sseMu.Unlock()
	out := make([]*sseClient, 0, len(sseClients))
	for sc := range sseClients {
		out = append(out, sc)
	}
	return out
}

func ssePrincipal(sc *sseClient) Principal {
	if sc.observerID != 0 {
		return sc.sshPrincipal()
	}
	if sc.observerToken == "" {
		return Principal{Username: sc.username}
	}
	s := mustRow(`SELECT os.superuser, o.role FROM observer_sessions os JOIN observers o ON o.id = os.observer_id
     WHERE os.token = ? AND o.status = 'active' AND (os.expires_at IS NULL OR os.expires_at > strftime('%Y-%m-%dT%H:%M:%fZ','now'))`, sc.observerToken)
	if s == nil {
		return Principal{}
	}
	admin := s.Str("role") == "admin"
	return Principal{Username: sc.username, Admin: admin, Superuser: admin && s.Int("superuser") == 1}
}

// sshPrincipal is an SSH session's User, in superuser mode only while they are
// an admin and have switched it on in that session.
func (sc *sseClient) sshPrincipal() Principal {
	p := sshPrincipal(sc.observerID)
	p.Superuser = p.Admin && sc.superuser.Load()
	return p
}

// broadcastEvent sends an event to every client that can read roomId.
func broadcastEvent(event string, data any, roomId any) {
	room := getRoom(roomId)
	payload := jsonString(data)
	if room != nil {
		relay(relayEnv{Kind: "room", Event: event, Data: payload, RoomID: room.Int("id")})
	}
	for _, sc := range sseSnapshot() {
		if !sc.relay && roomAccess(ssePrincipal(sc), room) != "none" {
			sc.send(event, payload)
		}
	}
}

// notifyRoomsChanged tells these users their room list changed (joined,
// left, renamed, new DM).
func notifyRoomsChanged(usernames []string) {
	set := map[string]bool{}
	for _, u := range usernames {
		set[u] = true
	}
	relay(relayEnv{Kind: "users", Users: usernames})
	payload := jsonString(obj("changed", true))
	for _, sc := range sseSnapshot() {
		if set[sc.username] {
			sc.send("rooms", payload)
		}
	}
}

// notifyAdminsRoomsChanged: superuser mode changes the room list of every
// room, so admins' open streams get told too.
func notifyAdminsRoomsChanged() {
	relay(relayEnv{Kind: "admins"})
	payload := jsonString(obj("changed", true))
	for _, sc := range sseSnapshot() {
		if (sc.observerToken != "" || sc.superuser.Load()) && ssePrincipal(sc).Admin {
			sc.send("rooms", payload)
		}
	}
}

// writeSSE is Hono's stream.writeSSE: event line, one data line per line
// of data, blank line; flushed at once.
func writeSSE(w http.ResponseWriter, rc *http.ResponseController, event, data string) error {
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data); err != nil {
		return err
	}
	return rc.Flush()
}

// GET /events — SSE, bot or user. First a "connected" event, then the events
// of every room the caller can read, and a "ping" every 15 s.
func handleEvents(w http.ResponseWriter, r *http.Request) {
	s := st(r)
	username, canPost, observerToken := "unknown", false, ""
	if s.client != nil {
		username, canPost = s.client.Str("name"), truthy(s.client.Get("can_post"))
	} else if s.observer != nil {
		username, canPost, observerToken = s.observer.Str("username"), truthy(s.observer.Get("can_post")), s.observer.Str("token") // the stored hash
	}

	sseMu.Lock()
	openCount := sseConnectionsPerSender[username]
	if openCount >= MAX_SSE_CONNECTIONS_PER_SENDER {
		sseMu.Unlock()
		logEvent("sse.rejected", "username", username, "reason", "rate_limit")
		errJSON(w, 429, "Too many open SSE connections for this user")
		return
	}
	sseConnectionsPerSender[username] = openCount + 1
	sseMu.Unlock()
	if logVerbose {
		logEvent("sse.connected", "username", username, "connection_count", openCount+1)
	}
	sc := &sseClient{username: username, observerToken: observerToken, wake: make(chan struct{}, 1)}
	defer func() {
		sseMu.Lock()
		delete(sseClients, sc)
		if n := sseConnectionsPerSender[username] - 1; n <= 0 {
			delete(sseConnectionsPerSender, username)
		} else {
			sseConnectionsPerSender[username] = n
		}
		sseMu.Unlock()
	}()

	readable := readableRoomIds(principalOf(r))
	var messageCount any = 0
	if len(readable) > 0 {
		messageCount = mustRow("SELECT COUNT(*) as n FROM messages WHERE room_id IN ("+placeholders(len(readable))+")", readable...).Get("n")
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	rc := http.NewResponseController(w)
	if writeSSE(w, rc, "connected", jsonString(obj("messageCount", messageCount, "username", username, "canPost", canPost))) != nil {
		return
	}
	sseMu.Lock()
	sseClients[sc] = true
	sseMu.Unlock()

	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-sc.wake:
			for _, ev := range sc.take() {
				writeSSE(w, rc, ev.event, ev.data) // a failed event write is ignored, as in server.ts
			}
		case <-heartbeat.C:
			if writeSSE(w, rc, "ping", "keepalive") != nil {
				return
			}
		}
	}
}
