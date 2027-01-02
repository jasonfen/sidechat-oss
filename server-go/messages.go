package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// --- Message ids ---

// messageCounter is the id generator for new posts, initialized from
// MAX(id) at startup and incremented under postMu.
var messageCounter int64

// initMessageCounter: messageCounter starts from SQLite.
func initMessageCounter() {
	r, err := queryRow(db, "SELECT COALESCE(MAX(id), 0) AS max_id FROM messages")
	if err != nil {
		logError(fmt.Sprintf("Failed to initialize messageCounter from SQLite: %v", err))
		return
	}
	messageCounter = r.Int("max_id")
	fmt.Printf("messageCounter initialized from SQLite: %d\n", messageCounter)
}

// --- Request helpers ---

// roomScope is the "room_id IN (…)" filter for list reads: the ?room= room
// (which must be readable, else 404 is written and ok is false) or, without
// it, every room the caller can read.
func roomScope(w http.ResponseWriter, r *http.Request) (where string, params []any, ok bool) {
	p := principalOf(r)
	var ids []any
	if ref := r.URL.Query().Get("room"); ref != "" {
		room, _, _ := resolveRoomRef(p, ref, false)
		if room == nil || roomAccess(p, room) == "none" {
			errJSON(w, 404, "Room not found")
			return "", nil, false
		}
		auditSuperuserRead(p, room, r.URL.Path)
		ids = []any{room.Get("id")}
	} else {
		ids = readableRoomIds(p)
	}
	if len(ids) == 0 {
		return "0", nil, true
	}
	return "room_id IN (" + placeholders(len(ids)) + ")", ids, true
}

// messageIdParam is parseInt(c.req.param("id"), 10); ok=false is NaN.
func messageIdParam(r *http.Request) (any, bool) {
	f, ok := jsParseInt(r.PathValue("id"))
	return sqlArg(f), ok
}

// --- Message shape ---

const MSG_COLS = "id, timestamp, sender, content, mentions, reply_to_id, room_id"

// dbRowsToMessages turns messages rows into the API's message objects, with
// their files, reply counts and room slug.
func dbRowsToMessages(rows []Row) []Row {
	out := []Row{}
	if len(rows) == 0 {
		return out
	}
	slugs := roomSlugMap()
	ids := make([]any, len(rows))
	for i, r := range rows {
		ids[i] = r.Get("id")
	}
	in := placeholders(len(ids))
	filesByMsg := map[int64][]Row{}
	for _, f := range mustRows("SELECT id, filename, size, mime_type, message_id FROM files WHERE message_id IN ("+in+")", ids...) {
		filesByMsg[f.Int("message_id")] = append(filesByMsg[f.Int("message_id")], obj("id", f.Get("id"), "filename", f.Get("filename"), "size", f.Get("size"), "mime_type", f.Get("mime_type")))
	}
	replyCounts := map[int64]any{}
	for _, rc := range mustRows("SELECT reply_to_id, COUNT(*) AS n FROM messages WHERE reply_to_id IN ("+in+") GROUP BY reply_to_id", ids...) {
		replyCounts[rc.Int("reply_to_id")] = rc.Get("n")
	}
	for _, r := range rows {
		var mentions any
		if err := json.Unmarshal([]byte(r.Str("mentions")), &mentions); err != nil {
			panic(err) // JSON.parse throws
		}
		files := filesByMsg[r.Int("id")]
		if files == nil {
			files = []Row{}
		}
		count, ok := replyCounts[r.Int("id")]
		if !ok {
			count = 0
		}
		slug, ok := slugs[r.Int("room_id")]
		if !ok {
			slug = "general"
		}
		out = append(out, obj(
			"id", r.Get("id"),
			"timestamp", r.Get("timestamp"),
			"sender", r.Get("sender"),
			"content", decField(r.Str("content")),
			"mentions", mentions,
			"files", files,
			"reply_to_id", r.Get("reply_to_id"),
			"reply_count", count,
			"room", slug,
		))
	}
	return out
}

// withReceipts adds readBy / deliveredTo / engagedBy (names) and their
// …At twins ({bot, at}) to each message, from message_receipts.
func withReceipts(msgs []Row) []Row {
	if len(msgs) == 0 {
		return []Row{}
	}
	ids := make([]any, len(msgs))
	for i, m := range msgs {
		ids[i] = m.Get("id")
	}
	type lists struct{ names, at map[string][]any }
	byMsg := map[int64]*lists{}
	for _, m := range msgs {
		byMsg[m.Int("id")] = &lists{map[string][]any{}, map[string][]any{}}
	}
	for _, r := range mustRows("SELECT message_id, username, kind, created_at FROM message_receipts WHERE message_id IN ("+placeholders(len(ids))+")", ids...) {
		b := byMsg[r.Int("message_id")]
		k := r.Str("kind")
		b.names[k] = append(b.names[k], r.Get("username"))
		b.at[k] = append(b.at[k], obj("bot", r.Get("username"), "at", r.Get("created_at")))
	}
	list := func(v []any) []any {
		if v == nil {
			return []any{}
		}
		return v
	}
	out := make([]Row, len(msgs))
	for i, m := range msgs {
		b := byMsg[m.Int("id")]
		o := &row{keys: append([]string{}, m.keys...), vals: append([]any{}, m.vals...)}
		o.Set("readBy", list(b.names["read"]))
		o.Set("deliveredTo", list(b.names["delivered"]))
		o.Set("engagedBy", list(b.names["engaged"]))
		o.Set("readByAt", list(b.at["read"]))
		o.Set("deliveredToAt", list(b.at["delivered"]))
		o.Set("engagedByAt", list(b.at["engaged"]))
		out[i] = o
	}
	return out
}

func dbAllMessages(where string, params []any) []Row {
	return dbRowsToMessages(mustRows("SELECT "+MSG_COLS+" FROM messages WHERE "+where+" ORDER BY id", params...))
}

// --- POST /message ---

// postMu serialises posting: the dedup check, id allocation, insert and
// broadcast run as one step, as they do on Bun's single thread, so ids and
// SSE events stay in order.
// ponytail: one global lock; per-room locks if posting throughput ever matters.
var postMu sync.Mutex

const DEDUP_WINDOW = 5 * time.Second

var recentMessages = map[string]time.Time{} // "sender:room:content" → when

func handlePostMessage(w http.ResponseWriter, r *http.Request) {
	body, err := readJSON(r)
	if err != nil {
		errJSON(w, 400, "Invalid JSON body")
		return
	}
	if body == nil {
		panic("null is not an object (evaluating 'body.content')")
	}
	status, resp := postMessage(principalOf(r), st(r).sender, body)
	writeJSON(w, status, resp)
}

// postSystemNotice posts content as "system" in #general and in every open
// room or DM that had a non-system message in the last 7 days, skipping the
// membership and dedup checks a real sender goes through.
func postSystemNotice(content string) {
	since := isoTime(time.Now().Add(-7 * 24 * time.Hour))
	rooms := mustRows(`SELECT id, slug FROM rooms WHERE archived_at IS NULL AND (slug = 'general' OR id IN
		(SELECT DISTINCT room_id FROM messages WHERE timestamp >= ? AND sender != 'system')) ORDER BY id`, since)
	postMu.Lock()
	defer postMu.Unlock()
	for _, room := range rooms {
		messageCounter++
		id, ts, roomID, slug := messageCounter, nowISO(), room.Get("id"), room.Get("slug")
		mustExec("INSERT INTO messages (id, timestamp, sender, content, mentions, reply_to_id, room_id) VALUES (?, ?, 'system', ?, '[]', NULL, ?)",
			id, ts, encField(content), roomID)
		broadcastEvent("message", obj("id", id, "timestamp", ts, "sender", "system", "content", content, "mentions", []string{},
			"files", undefined, "reply_to_id", nil, "room", slug), roomID)
		logEvent("message.posted", "sender", "system", "room", slug, "length", jsLength(content))
	}
}

// postMessage is POST /message after authentication: the SSH screen posts
// through it too. sender must already be allowed to post (can_post); room
// access is checked here. Returns the status and JSON body to answer with.
func postMessage(principal Principal, sender string, body any) (int, Row) {
	fail := func(status int, msg string) (int, Row) { return status, obj("error", msg) }
	content, _ := jsGet(body, "content").(string)
	if content == "" {
		return fail(400, "Missing content")
	}
	if jsLength(content) > 4096 {
		return fail(400, "Message too long (max 4096 chars)")
	}

	postMu.Lock()
	defer postMu.Unlock()

	// 2.9.0: a message goes to body.room (general if absent; "@user" opens a
	// DM), and a reply always goes to its parent's room.
	bodyRoom := jsGet(body, "room")
	var replyToId any // nil, or the parent's id as int64
	var room Row
	if rt := jsGet(body, "reply_to_id"); !nullish(rt) {
		if !isInteger(rt) || rt.(float64) <= 0 {
			return fail(400, "reply_to_id must be a positive integer")
		}
		parentRoomId := roomIdOfMessage(sqlArg(rt))
		if parentRoomId == nil || roomAccess(principal, getRoom(parentRoomId)) == "none" {
			return fail(404, fmt.Sprintf("reply_to_id %s not found", jsNumString(rt.(float64))))
		}
		room = getRoom(parentRoomId)
		if !nullish(bodyRoom) && bodyRoom != "" {
			if res, _, _ := resolveRoomRef(principal, bodyRoom, false); res == nil || res.Int("id") != room.Int("id") {
				return fail(400, fmt.Sprintf("A reply goes in its parent's room (%s)", room.Str("slug")))
			}
		}
		replyToId = sqlArg(rt)
	} else {
		res, status, msg := resolveRoomRef(principal, bodyRoom, true)
		if res == nil {
			return fail(status, msg)
		}
		room = res
	}
	roomID, slug := room.Get("id"), room.Str("slug")
	switch roomAccess(principal, room) {
	case "none":
		return fail(404, "Room not found")
	case "read":
		if truthy(room.Get("archived_at")) {
			return fail(403, "Room "+slug+" is archived")
		}
		return fail(403, "Read-only access to "+slug)
	}

	// The same text with a new attachment (a file sent twice) isn't a repeat.
	dedupKey := fmt.Sprintf("%s:%v:%s:%v", sender, roomID, content, jsGet(body, "file_ids"))
	now := time.Now()
	if last, ok := recentMessages[dedupKey]; ok && now.Sub(last) < DEDUP_WINDOW {
		return 429, obj("error", "Duplicate message", "deduplicated", true)
	}
	recentMessages[dedupKey] = now
	if len(recentMessages) > 500 {
		for k, ts := range recentMessages {
			if now.Sub(ts) > DEDUP_WINDOW {
				delete(recentMessages, k)
			}
		}
	}

	// File attachments: the sender's own, not yet attached.
	var files []Row
	if fids, ok := jsGet(body, "file_ids").([]any); ok && len(fids) > 0 {
		files = []Row{}
		for _, fid := range fids {
			if _, isArr := fid.([]any); isArr {
				panic("Binding expected string, TypedArray, boolean, number, bigint or null") // bun throws
			}
			f := mustRow("SELECT id, filename, size, mime_type, uploader FROM files WHERE id = ? AND uploader = ? AND message_id IS NULL", sqlArg(fid), sender)
			if f == nil {
				return fail(400, "Invalid file_id: "+jsTemplateString(fid))
			}
			files = append(files, obj("id", f.Get("id"), "filename", f.Get("filename"), "size", f.Get("size"), "mime_type", f.Get("mime_type")))
		}
	}

	// The sender's own @name isn't a mention of anyone.
	mentions := slices.DeleteFunc(parseMentions(content, roomID), func(u string) bool { return u == sender })
	addMention := func(u string) {
		if u == sender {
			return
		}
		for _, m := range mentions {
			if strings.ToLower(m) == strings.ToLower(u) { // ponytail: Go's per-rune lowercase, JS's for every name the validators allow
				return
			}
		}
		mentions = append(mentions, u)
	}
	// A reply implicitly @-mentions the parent's author (default on, per-user
	// opt-out), if they can still post in the room.
	if replyToId != nil {
		parentSender := mustRow("SELECT sender FROM messages WHERE id = ?", replyToId).Str("sender")
		if parentSender != "" && !isAutoMentionOptedOut(parentSender) && memberRole(roomID, parentSender) == "member" {
			addMention(parentSender)
		}
	}
	// Every DM message mentions the other participant, so a bot wakes on it.
	if room.Str("kind") == "dm" {
		if partner := dmPartner(room, sender); partner != "" {
			addMention(partner)
		}
	}

	messageCounter++
	id := messageCounter
	ts := nowISO()
	var filesV any = undefined
	if files != nil {
		filesV = files
	}
	msg := obj("id", id, "timestamp", ts, "sender", sender, "content", content, "mentions", mentions,
		"files", filesV, "reply_to_id", replyToId, "room", slug)

	for _, f := range files {
		mustExec("UPDATE files SET message_id = ? WHERE id = ?", id, f.Get("id"))
	}
	mustExec("INSERT INTO messages (id, timestamp, sender, content, mentions, reply_to_id, room_id) VALUES (?, ?, ?, ?, ?, ?, ?)",
		id, ts, sender, encField(content), jsonString(mentions), replyToId, roomID)
	messagesPostedTotal.Add(1)
	broadcastEvent("message", msg, roomID)
	broadcastEvent("activity", obj("date", localDateKey(ts), "room", slug), roomID)
	logRoom := slug
	if room.Str("kind") == "dm" {
		logRoom = "dm"
	}
	logEvent("message.posted", "sender", sender, "room", logRoom, "length", jsLength(content), "has_files", len(files) > 0,
		"files_count", len(files), "mentions_count", len(mentions))
	hooked := &row{keys: append([]string{}, msg.keys...), vals: append([]any{}, msg.vals...)}
	hooked.Set("room_id", roomID)
	deliverWebhooks(hooked)

	return 201, obj("id", id, "timestamp", ts, "room", slug, "server_now", serverNow())
}

// jsTemplateString is `${v}` for a decoded JSON value.
func jsTemplateString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return jsNumString(x)
	case bool:
		if x {
			return "true"
		}
		return "false"
	case nil:
		return "null"
	case map[string]any:
		return "[object Object]"
	case []any: // Array.prototype.join: null and undefined become ""
		parts := make([]string, len(x))
		for i, e := range x {
			if !nullish(e) {
				parts[i] = jsTemplateString(e)
			}
		}
		return strings.Join(parts, ",")
	case undefinedT:
		return "undefined"
	}
	return fmt.Sprint(v)
}

// --- Receipts ---

// markReceipt is the shared body of POST /messages/:id/read|engaged|delivered:
// the message must be readable; the first receipt of a kind wins (later ones
// keep its timestamp) and only a new one is broadcast.
func markReceipt(kind string, event func(id any, name string) Row, after func(id any, name string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := messageIdParam(r)
		if !ok {
			errJSON(w, 400, "Invalid message ID")
			return
		}
		roomId := roomIdOfMessage(id)
		p := principalOf(r)
		if roomId == nil || roomAccess(p, getRoom(roomId)) == "none" {
			errJSON(w, 404, "Message not found")
			return
		}
		at := serverNow()
		if p.Superuser && memberRole(roomId, p.Username) == "" {
			// A superuser reading a room they aren't in leaves no receipt, as on the SSH screen.
			writeJSON(w, 200, obj("status", "skipped", "at", at, "server_now", at))
			return
		}
		addReceipt(kind, id, st(r).sender, at, roomId, event, after)
		writeJSON(w, 200, obj("status", "ok", "at", at, "server_now", at))
	}
}

// addReceipt records name's receipt of kind on message id (in roomId) and
// broadcasts it if it's new. The SSH screen marks mentions read with it.
func addReceipt(kind string, id any, name, at string, roomId any, event func(id any, name string) Row, after func(id any, name string)) {
	if changes, _ := mustExec("INSERT OR IGNORE INTO message_receipts (message_id, username, kind, created_at) VALUES (?, ?, ?, ?)", id, name, kind, at); changes > 0 {
		broadcastEvent(kind, event(id, name), roomId)
		if after != nil {
			after(id, name)
		}
	}
}

func readEvent(id any, n string) Row { return obj("id", id, "reader", n) }

// POST /messages/:id/read — the bot is done responding.
var handleMarkRead = markReceipt("read", readEvent, nil)

// POST /messages/:id/engaged — the bot has fetched the mention to act on it.
var handleMarkEngaged = markReceipt("engaged", func(id any, n string) Row { return obj("id", id, "engager", n) },
	func(id any, n string) { logEvent("message.engaged", "id", id, "engager", n) })

// POST /messages/:id/delivered — the bot's MCP channel pushed this mention
// into its Claude Code session (2.8.0). Same receipt a webhook delivery records.
var handleMarkDelivered = markReceipt("delivered", func(id any, n string) Row { return obj("id", id, "bot", n) }, nil)

// --- Reads ---

// GET /messages/:id/replies
func handleReplies(w http.ResponseWriter, r *http.Request) {
	id, ok := messageIdParam(r)
	if !ok {
		errJSON(w, 400, "Invalid message ID")
		return
	}
	roomId := roomIdOfMessage(id)
	if roomId == nil || roomAccess(principalOf(r), getRoom(roomId)) == "none" {
		errJSON(w, 404, "Message not found")
		return
	}
	rows := mustRows("SELECT "+MSG_COLS+" FROM messages WHERE reply_to_id = ? ORDER BY id", id)
	writeJSON(w, 200, obj("parent_id", id, "messages", withReceipts(dbRowsToMessages(rows)), "count", len(rows)))
}

// DELETE /admin/messages {ids} — bulk delete, 1..100 positive integers.
// Children lose their reply_to_id and files their message_id first; receipts
// are deleted by hand (foreign_keys is off, so no cascade). Each room's
// connected clients get a "deleted" event with the ids removed there.
func handleAdminDeleteMessages(w http.ResponseWriter, r *http.Request) {
	body, err := readJSON(r)
	if err != nil {
		body = map[string]any{}
	}
	if body == nil {
		panic("null is not an object (evaluating 'body.ids')")
	}
	ids, _ := jsGet(body, "ids").([]any)
	if len(ids) == 0 {
		errJSON(w, 400, "ids must be a non-empty array of positive integers")
		return
	}
	if len(ids) > 100 {
		errJSON(w, 400, "ids may not exceed 100 per request")
		return
	}
	args := make([]any, len(ids))
	for i, n := range ids {
		if !isInteger(n) || n.(float64) <= 0 {
			errJSON(w, 400, "ids must all be positive integers")
			return
		}
		args[i] = sqlArg(n)
	}
	existingRows := mustRows("SELECT id, room_id FROM messages WHERE id IN ("+placeholders(len(args))+")", args...)
	deleted := make([]any, len(existingRows))
	for i, e := range existingRows {
		deleted[i] = e.Get("id")
	}
	if len(deleted) == 0 {
		writeJSON(w, 200, obj("deleted", 0, "ids", []any{}))
		return
	}
	in := placeholders(len(deleted))
	err = withTx(func(tx *sql.Tx) error {
		for _, q := range []string{
			"UPDATE messages SET reply_to_id = NULL WHERE reply_to_id IN (" + in + ")",
			"UPDATE files SET message_id = NULL WHERE message_id IN (" + in + ")",
			"DELETE FROM message_receipts WHERE message_id IN (" + in + ")",
			"DELETE FROM messages WHERE id IN (" + in + ")",
		} {
			if _, err := tx.Exec(q, deleted...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		panic(err)
	}
	logEvent("admin.messages.bulk_delete", "admin_session_id", adminSid(r), "count", len(deleted), "ids", deleted)
	var order []int64
	byRoom := map[int64][]any{}
	for _, e := range existingRows {
		rid := e.Int("room_id")
		if _, seen := byRoom[rid]; !seen {
			order = append(order, rid)
		}
		byRoom[rid] = append(byRoom[rid], e.Get("id"))
	}
	for _, rid := range order {
		broadcastEvent("deleted", obj("ids", byRoom[rid]), rid)
	}
	writeJSON(w, 200, obj("deleted", len(deleted), "ids", deleted))
}

// GET /users — ?room= lists that room's members (for @-autocomplete);
// without it, every active principal (for the DM picker).
func handleUsers(w http.ResponseWriter, r *http.Request) {
	if ref := r.URL.Query().Get("room"); ref != "" {
		p := principalOf(r)
		room, _, _ := resolveRoomRef(p, ref, false)
		if room == nil || roomAccess(p, room) == "none" {
			errJSON(w, 404, "Room not found")
			return
		}
		active := activePrincipalNames()
		members := []string{}
		for _, m := range mustRows("SELECT username FROM room_members WHERE room_id = ? ORDER BY username", room.Get("id")) {
			if u := m.Str("username"); active[u] {
				members = append(members, u)
			}
		}
		writeJSON(w, 200, obj("users", members, "room", room.Get("slug")))
		return
	}
	names, err := activeNames(db)
	if err != nil {
		panic(err)
	}
	if !slices.Contains(names, cfg.AdminUser) {
		names = append(names, cfg.AdminUser)
	}
	writeJSON(w, 200, obj("users", names))
}

// GET /messages — ?since=<ISO> (exclusive) and/or ?until=<ISO> (inclusive);
// ?lookback_hours=N for the last N hours, or, if that is empty, the N hours
// up to the latest message; no args, the last 50. ?room= limits to one room.
func handleMessages(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	since, until, lookback := q.Get("since"), q.Get("until"), q.Get("lookback_hours")
	scope, params, ok := roomScope(w, r)
	if !ok {
		return
	}
	var rows []Row
	switch {
	case since != "" || until != "":
		where, args := scope, append([]any{}, params...)
		if since != "" {
			where += " AND timestamp > ?"
			args = append(args, since)
		}
		if until != "" {
			where += " AND timestamp <= ?"
			args = append(args, until)
		}
		rows = mustRows("SELECT "+MSG_COLS+" FROM messages WHERE "+where+" ORDER BY id", args...)
	case lookback != "":
		hours := jsNumber(lookback)
		if !isFinite(hours) || hours <= 0 {
			errJSON(w, 400, "lookback_hours must be a positive number")
			return
		}
		window := hours * 3600 * 1000
		after := "SELECT " + MSG_COLS + " FROM messages WHERE " + scope + " AND timestamp > ? ORDER BY id"
		rows = mustRows(after, append(append([]any{}, params...), jsISO(nowMs()-window))...)
		if len(rows) == 0 {
			// Fallback: the window ending at the most recent message.
			if latest := mustRow("SELECT timestamp FROM messages WHERE "+scope+" ORDER BY id DESC LIMIT 1", params...); latest != nil {
				t, ok := parseISO(latest.Str("timestamp"))
				if !ok {
					panic("RangeError: Invalid Date")
				}
				rows = mustRows(after, append(append([]any{}, params...), jsISO(float64(t.UnixMilli())-window))...)
			}
		}
	default:
		rows = mustRows("SELECT "+MSG_COLS+" FROM messages WHERE "+scope+" ORDER BY id DESC LIMIT 50", params...)
		for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
			rows[i], rows[j] = rows[j], rows[i]
		}
	}
	result := dbRowsToMessages(rows)
	writeJSON(w, 200, obj("messages", withReceipts(result), "count", len(result), "server_now", serverNow()))
}

// GET /messages/all
func handleMessagesAll(w http.ResponseWriter, r *http.Request) {
	scope, params, ok := roomScope(w, r)
	if !ok {
		return
	}
	all := dbAllMessages(scope, params)
	writeJSON(w, 200, obj("messages", withReceipts(all), "count", len(all), "server_now", serverNow()))
}

// GET /messages/pending-mentions — bots only. The caller's mentions with no
// read receipt, in rooms where it can still post, minus any whose reply
// subtree already holds a post of its own (2.6.55). Every one returned is
// marked engaged first. ?since=<ISO> or ?since_hours=N (non-positive or
// non-numeric: no filter).
func handlePendingMentions(w http.ResponseWriter, r *http.Request) {
	me := st(r).client.Str("name")
	q := r.URL.Query()
	sinceRaw := q.Get("since")
	if sinceRaw == "" {
		if _, present := q["since_hours"]; present {
			if n := jsNumber(q.Get("since_hours")); isFinite(n) && n > 0 {
				sinceRaw = jsISO(nowMs() - n*3600*1000)
			}
		}
	}
	params := []any{me, me, me, me}
	where := "je.value = ? AND m.sender != ? AND NOT EXISTS (SELECT 1 FROM message_receipts r WHERE r.message_id = m.id AND r.username = ? AND r.kind = 'read')" +
		" AND m.room_id IN (SELECT rm.room_id FROM room_members rm JOIN rooms ro ON ro.id = rm.room_id WHERE rm.username = ? AND rm.role = 'member' AND ro.archived_at IS NULL)"
	if sinceRaw != "" {
		where += " AND m.timestamp > ?"
		params = append(params, sinceRaw)
	}
	params = append(params, me)
	rows := mustRows(`WITH RECURSIVE candidates AS (
         SELECT DISTINCT m.id, m.timestamp, m.sender, m.content, m.mentions, m.reply_to_id, m.room_id
         FROM messages m, json_each(m.mentions) je
         WHERE `+where+`
       ),
       descendants(root_id, id) AS (
         SELECT id, id FROM candidates
         UNION ALL
         SELECT d.root_id, msg.id
         FROM messages msg
         JOIN descendants d ON msg.reply_to_id = d.id
       )
       SELECT c.id, c.timestamp, c.sender, c.content, c.mentions, c.reply_to_id, c.room_id
       FROM candidates c
       WHERE NOT EXISTS (
         SELECT 1 FROM descendants d
         JOIN messages dm ON dm.id = d.id
         WHERE d.root_id = c.id AND dm.sender = ?
       )
       ORDER BY c.id`, params...)
	pending := dbRowsToMessages(rows)

	// Side effect: mark each engaged (INSERT OR IGNORE: repeats are no-ops).
	newEngagements := 0
	engagedTs := nowISO()
	for _, m := range pending {
		if changes, _ := mustExec("INSERT OR IGNORE INTO message_receipts (message_id, username, kind, created_at) VALUES (?, ?, ?, ?)", m.Get("id"), me, "engaged", engagedTs); changes > 0 {
			newEngagements++
			roomId := roomIdOfMessage(m.Get("id"))
			if roomId == nil {
				roomId = int64(GENERAL_ROOM_ID)
			}
			broadcastEvent("engaged", obj("id", m.Get("id"), "engager", me), roomId)
		}
	}
	if newEngagements > 0 {
		logEvent("message.engaged.batch", "engager", me, "count", newEngagements)
	}
	// channel_head_id: the newest message id the bot can read, so it can tell
	// whether a mention it is about to act on may be superseded.
	var head any = int64(0)
	if readable := readableRoomIds(Principal{Username: me}); len(readable) > 0 {
		head = coalesce(mustRow("SELECT MAX(id) AS id FROM messages WHERE room_id IN ("+placeholders(len(readable))+")", readable...).Get("id"), int64(0))
	}
	writeJSON(w, 200, obj("messages", withReceipts(pending), "count", len(pending), "server_now", serverNow(), "channel_head_id", head))
}

// GET /dates — per-day message counts for the calendar, keyed by
// server-local date.
func handleDates(w http.ResponseWriter, r *http.Request) {
	scope, params, ok := roomScope(w, r)
	if !ok {
		return
	}
	counts := map[string]int{}
	for _, m := range mustRows("SELECT timestamp FROM messages WHERE "+scope, params...) {
		counts[localDateKey(m.Str("timestamp"))]++
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	dates := make([]Row, len(keys))
	for i, k := range keys {
		dates[i] = obj("date", k, "count", counts[k])
	}
	writeJSON(w, 200, obj("dates", dates))
}
