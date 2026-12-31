package main

import (
	"database/sql"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf16"
)

// --- Rooms (2.9.0) ---
// A room is its rooms row as a Row (SELECT *), so it serialises with the
// columns in table order, as the TypeScript Room objects do.

const GENERAL_ROOM_ID = 1

func getRoom(id any) Row { return mustRow("SELECT * FROM rooms WHERE id = ?", id) }

func getRoomBySlug(slug string) Row { return mustRow("SELECT * FROM rooms WHERE slug = ?", slug) }

// memberRole is "member", "reader", or "" (no row).
func memberRole(roomID any, username string) string {
	return mustRow("SELECT role FROM room_members WHERE room_id = ? AND username = ?", roomID, username).Str("role")
}

// roomAccess is the single access rule: member → post, reader → read,
// archived → at most read, superuser → at least read everywhere.
func roomAccess(p Principal, room Row) string {
	if room == nil || p.Username == "" {
		return "none"
	}
	a := "none"
	switch memberRole(room.Get("id"), p.Username) {
	case "member":
		a = "post"
	case "reader":
		a = "read"
	}
	if a == "none" && p.Superuser {
		a = "read"
	}
	if a == "post" && truthy(room.Get("archived_at")) {
		a = "read"
	}
	return a
}

// readableRoomIds: every room for a superuser, else the caller's rooms.
// Not cached, as in server.ts: membership is read fresh every time.
func readableRoomIds(p Principal) []any {
	var rows []Row
	if p.Superuser {
		rows = mustRows("SELECT id FROM rooms")
	} else {
		rows = mustRows("SELECT room_id FROM room_members WHERE username = ?", p.Username)
	}
	ids := make([]any, len(rows))
	for i, r := range rows {
		ids[i] = r.vals[0]
	}
	return ids
}

// placeholders is ids.map(() => "?").join(",").
func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

// roomIdOfMessage is the message's room id, or nil for no such message.
func roomIdOfMessage(id any) any {
	r := mustRow("SELECT room_id FROM messages WHERE id = ?", id)
	if r == nil {
		return nil
	}
	return r.Get("room_id")
}

func roomSlugMap() map[int64]string {
	m := map[int64]string{}
	for _, r := range mustRows("SELECT id, slug FROM rooms") {
		m[r.Int("id")] = r.Str("slug")
	}
	return m
}

func activePrincipalNames() map[string]bool {
	names, err := activeNames(db)
	if err != nil {
		panic(err)
	}
	set := map[string]bool{cfg.AdminUser: true}
	for _, n := range names {
		set[n] = true
	}
	return set
}

func addRoomMember(q querier, roomID any, username, role, addedBy string) error {
	_, err := q.Exec(`INSERT INTO room_members (room_id, username, role, added_by, added_at) VALUES (?, ?, ?, ?, ?)
     ON CONFLICT(room_id, username) DO UPDATE SET role = excluded.role`, roomID, username, role, addedBy, nowISO())
	return err
}

// joinGeneral: new principals start in `general` (Jason 2026-12-27: nothing
// changes until an admin makes more rooms). An existing row, e.g. a reader,
// is left alone.
func joinGeneral(username, addedBy string) {
	mustExec("INSERT OR IGNORE INTO room_members (room_id, username, role, added_by, added_at) VALUES (?, ?, 'member', ?, ?)",
		GENERAL_ROOM_ID, username, addedBy, nowISO())
}

func dmSlug(a, b string) string {
	x := []string{a, b}
	sort.Strings(x) // ponytail: byte order; JS sort is UTF-16 order, same for every name the validators allow
	return "dm:" + x[0] + ":" + x[1]
}

// dmMu makes ensureDm's check-then-create atomic, as it is on Bun's one thread.
var dmMu sync.Mutex

// ensureDm is the DM between a and b, created on first use. Both are members.
func ensureDm(a, b string) Row {
	dmMu.Lock()
	defer dmMu.Unlock()
	slug := dmSlug(a, b)
	if existing := getRoomBySlug(slug); existing != nil {
		return existing
	}
	err := withTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT OR IGNORE INTO rooms (slug, name, kind, created_by, created_at) VALUES (?, ?, 'dm', ?, ?)", slug, slug, a, nowISO()); err != nil {
			return err
		}
		room, err := queryRow(tx, "SELECT * FROM rooms WHERE slug = ?", slug)
		if err != nil {
			return err
		}
		if err := addRoomMember(tx, room.Get("id"), a, "member", a); err != nil {
			return err
		}
		return addRoomMember(tx, room.Get("id"), b, "member", a)
	})
	if err != nil {
		panic(err)
	}
	room := getRoomBySlug(slug)
	logEvent("room.dm_created", "room_id", room.Get("id"), "created_by", a, "with", b)
	notifyRoomsChanged([]string{a, b})
	return room
}

// dmPartner is the other member of a DM, or "" (not a DM, or alone in it).
func dmPartner(room Row, me string) string {
	if room.Str("kind") != "dm" {
		return ""
	}
	return mustRow("SELECT username FROM room_members WHERE room_id = ? AND username != ? LIMIT 1", room.Get("id"), me).Str("username")
}

var digitsRe = regexp.MustCompile(`^\d+$`)

// resolveRoomRef resolves a room reference: undefined/null/"" → general, an
// id, a slug ("#" optional), or "@user" for the DM with that user (created
// only when create is set). On failure room is nil and status/msg say why.
func resolveRoomRef(p Principal, ref any, create bool) (room Row, status int, msg string) {
	notFound := func() (Row, int, string) { return nil, 404, "Room not found" }
	if nullish(ref) || ref == "" {
		return getRoom(GENERAL_ROOM_ID), 0, ""
	}
	s, isStr := ref.(string)
	if f, isNum := ref.(float64); isNum || isStr && digitsRe.MatchString(s) {
		if isStr {
			f, _ = strconv.ParseFloat(s, 64) // Number("007") is 7
		}
		if r := getRoom(sqlArg(f)); r != nil {
			return r, 0, ""
		}
		return notFound()
	}
	if !isStr {
		return nil, 400, "room must be a slug, an id or @username"
	}
	if strings.HasPrefix(s, "@") {
		other := s[1:]
		if other == "" || other == p.Username {
			return nil, 400, "A DM needs another participant"
		}
		if !activePrincipalNames()[other] {
			return nil, 404, "No active user named " + other
		}
		if create {
			return ensureDm(p.Username, other), 0, ""
		}
		if r := getRoomBySlug(dmSlug(p.Username, other)); r != nil {
			return r, 0, ""
		}
		return notFound()
	}
	if r := getRoomBySlug(strings.TrimPrefix(s, "#")); r != nil {
		return r, 0, ""
	}
	return notFound()
}

// auditSuperuserRead logs a superuser's read of a room they are not in.
func auditSuperuserRead(p Principal, room Row, path string) {
	if p.Superuser && memberRole(room.Get("id"), p.Username) == "" {
		logEvent("superuser.read", "admin", p.Username, "room_id", room.Get("id"), "room", room.Get("slug"), "path", path)
	}
}

// --- Mentions ---

// parseMentions: who `@name` mentions in content. Only the room's active
// members with role 'member': readers can't reply, and non-members never
// see the room.
func parseMentions(content string, roomID any) []string {
	active := activePrincipalNames()
	out := []string{}
	for _, r := range mustRows("SELECT username FROM room_members WHERE room_id = ? AND role = 'member'", roomID) {
		u := r.Str("username")
		if active[u] && mentionedIn(content, u) {
			out = append(out, u)
		}
	}
	return out
}

// mentionedIn is new RegExp(`@${escaped}\b`, "i").test(content): JavaScript's
// non-unicode ignore-case match on UTF-16 units (an ASCII letter never matches
// a non-ASCII one, unlike Go's (?i) with K and ſ), then an ASCII \b.
func mentionedIn(content, name string) bool {
	c, n := utf16.Encode([]rune(content)), utf16.Encode([]rune(name))
	for i := 0; i+1+len(n) <= len(c); i++ {
		if c[i] != '@' {
			continue
		}
		match := true
		for j, u := range n {
			if jsCanonicalize(c[i+1+j]) != jsCanonicalize(u) {
				match = false
				break
			}
		}
		end := i + 1 + len(n)
		if match && isWordUnit(c[end-1]) != (end < len(c) && isWordUnit(c[end])) {
			return true
		}
	}
	return false
}

// jsCanonicalize is the regexp spec's Canonicalize for /i without /u.
func jsCanonicalize(u uint16) uint16 {
	if utf16.IsSurrogate(rune(u)) {
		return u
	}
	up := unicode.ToUpper(rune(u))
	if up > 0xFFFF || u >= 128 && up < 128 {
		return u
	}
	return uint16(up)
}

func isWordUnit(u uint16) bool {
	return u == '_' || u >= '0' && u <= '9' || u >= 'a' && u <= 'z' || u >= 'A' && u <= 'Z'
}

// isAutoMentionOptedOut: the per-user opt-out for "a reply to my message
// mentions me". Default on; the env admin with no row is on.
func isAutoMentionOptedOut(username string) bool {
	if c := mustRow("SELECT auto_mention_replies_to_me AS v FROM clients WHERE name = ?", username); c != nil {
		return c.Int("v") == 0
	}
	if o := mustRow("SELECT auto_mention_replies_to_me AS v FROM observers WHERE username = ?", username); o != nil {
		return o.Int("v") == 0
	}
	return false
}

// --- Rooms API (2.9.0) ---

func roomJson(r Row, p Principal) Row {
	role := memberRole(r.Get("id"), p.Username)
	isDm := r.Str("kind") == "dm"
	// A DM the caller is in is named after the other person; one seen only
	// through superuser mode is named after both.
	var partner, name any = nil, r.Get("name")
	if isDm && role != "" {
		if pn := dmPartner(r, p.Username); pn != "" {
			partner, name = pn, pn
		}
	}
	if isDm && role == "" {
		var ms []string
		for _, m := range mustRows("SELECT username FROM room_members WHERE room_id = ? ORDER BY username", r.Get("id")) {
			ms = append(ms, m.Str("username"))
		}
		name = strings.Join(ms, " and ")
	}
	var roleV, with, suView any = nil, undefined, undefined
	if role != "" {
		roleV = role
	}
	if partner != nil {
		with = partner
	}
	if role == "" && p.Superuser {
		suView = true
	}
	return obj(
		"id", r.Get("id"),
		"slug", r.Get("slug"),
		"name", name,
		"kind", r.Get("kind"),
		"topic", r.Get("topic"),
		"archived", truthy(r.Get("archived_at")),
		"role", roleV,
		"access", roomAccess(p, r),
		"with", with,
		"superuser_view", suView,
	)
}

// GET /rooms — the rooms the caller can read (all of them in superuser mode).
func handleRooms(w http.ResponseWriter, r *http.Request) {
	p := principalOf(r)
	ids := readableRoomIds(p)
	rooms := []Row{}
	if len(ids) > 0 {
		for _, room := range mustRows("SELECT * FROM rooms WHERE id IN ("+placeholders(len(ids))+") ORDER BY kind, slug", ids...) {
			rooms = append(rooms, roomJson(room, p))
		}
	}
	writeJSON(w, 200, obj("rooms", rooms, "superuser", p.Superuser, "server_now", serverNow()))
}

// POST /rooms/dm {with} — open (or create) the caller's DM with another
// principal. Anyone who can post may start a DM, bots included.
func handleRoomsDm(w http.ResponseWriter, r *http.Request) {
	body, ok := parseJsonBody(w, r)
	if !ok {
		return
	}
	other, _ := jsGet(body, "with").(string)
	if other == "" {
		errJSON(w, 400, "with must be a username")
		return
	}
	p := principalOf(r)
	room, status, msg := resolveRoomRef(p, "@"+strings.TrimPrefix(other, "@"), true)
	if room == nil {
		errJSON(w, status, msg)
		return
	}
	writeJSON(w, 200, obj("room", roomJson(room, p)))
}

var ROOM_SLUG_RE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,47}$`)

func knownPrincipal(username string) bool {
	return mustRow("SELECT 1 FROM clients WHERE name = ?", username) != nil ||
		mustRow("SELECT 1 FROM observers WHERE username = ?", username) != nil ||
		username == cfg.AdminUser
}

// GET /admin/rooms — every room (DMs included) with its members.
func handleAdminRooms(w http.ResponseWriter, r *http.Request) {
	rooms := mustRows("SELECT * FROM rooms ORDER BY kind, slug")
	byRoom := map[int64][]Row{}
	for _, m := range mustRows("SELECT room_id, username, role FROM room_members ORDER BY username") {
		byRoom[m.Int("room_id")] = append(byRoom[m.Int("room_id")], obj("username", m.Get("username"), "role", m.Get("role")))
	}
	counts := map[int64]any{}
	for _, c := range mustRows("SELECT room_id, COUNT(*) AS n FROM messages GROUP BY room_id") {
		counts[c.Int("room_id")] = c.Get("n")
	}
	for _, room := range rooms {
		id := room.Int("id")
		members := byRoom[id]
		if members == nil {
			members = []Row{}
		}
		n, ok := counts[id]
		if !ok {
			n = 0
		}
		room.Set("archived", truthy(room.Get("archived_at")))
		room.Set("members", members)
		room.Set("message_count", n)
	}
	writeJSON(w, 200, obj("rooms", rooms))
}

// optString checks an optional string field: absent and null pass; anything
// else must be a string of at most max UTF-16 units (and non-empty if asked).
func optString(v any, max int, nonEmpty bool) bool {
	if nullish(v) {
		return true
	}
	s, ok := v.(string)
	return ok && jsLength(s) <= max && !(nonEmpty && s == "")
}

// POST /admin/rooms {slug, name?, topic?} — create a room. The creating admin
// is its first member; add others with PUT …/members/:username.
func handleAdminCreateRoom(w http.ResponseWriter, r *http.Request) {
	body, ok := parseJsonBody(w, r)
	if !ok {
		return
	}
	slug, isStr := jsGet(body, "slug").(string)
	name, topic := jsGet(body, "name"), jsGet(body, "topic")
	if !isStr || !ROOM_SLUG_RE.MatchString(slug) {
		errJSON(w, 400, "slug must be 1-48 chars: lowercase letters, digits, - and _, starting with a letter or digit")
		return
	}
	if !optString(name, 80, false) {
		errJSON(w, 400, "name must be at most 80 chars")
		return
	}
	if !optString(topic, 500, false) {
		errJSON(w, 400, "topic must be at most 500 chars")
		return
	}
	if getRoomBySlug(slug) != nil {
		errJSON(w, 409, "A room with that slug exists")
		return
	}
	admin := st(r).adminUsername
	if !truthy(name) {
		name = slug
	}
	_, id := mustExec("INSERT INTO rooms (slug, name, kind, topic, created_by, created_at) VALUES (?, ?, 'room', ?, ?, ?)",
		slug, name, sqlArg(topic), admin, nowISO())
	if err := addRoomMember(db, id, admin, "member", admin); err != nil {
		panic(err)
	}
	logEvent("room.created", "room_id", id, "slug", slug, "admin", admin)
	notifyRoomsChanged([]string{admin})
	notifyAdminsRoomsChanged()
	writeJSON(w, 201, obj("room", getRoom(id)))
}

// roomFromPath is `parseInt(id)` then getRoom when finite, or nil.
func roomFromPath(r *http.Request) (float64, Row) {
	id, ok := jsParseInt(r.PathValue("id"))
	if !ok || !isFinite(id) {
		return id, nil
	}
	return id, getRoom(sqlArg(id))
}

// PATCH /admin/rooms/:id {name?, topic?, archived?}
func handleAdminPatchRoom(w http.ResponseWriter, r *http.Request) {
	fid, room := roomFromPath(r)
	if room == nil {
		errJSON(w, 404, "Room not found")
		return
	}
	id := sqlArg(fid)
	body, ok := parseJsonBody(w, r)
	if !ok {
		return
	}
	name, topic, archived := jsGet(body, "name"), jsGet(body, "topic"), jsGet(body, "archived")
	if !optString(name, 80, true) {
		errJSON(w, 400, "name must be 1-80 chars")
		return
	}
	if !optString(topic, 500, false) {
		errJSON(w, 400, "topic must be at most 500 chars")
		return
	}
	if _, isBool := archived.(bool); !nullish(archived) && !isBool {
		errJSON(w, 400, "archived must be true or false")
		return
	}
	if archived == true && room.Int("id") == GENERAL_ROOM_ID {
		errJSON(w, 400, "general can't be archived")
		return
	}
	if !nullish(name) {
		mustExec("UPDATE rooms SET name = ? WHERE id = ?", name, id)
	}
	if topic != undefined {
		mustExec("UPDATE rooms SET topic = ? WHERE id = ?", sqlArg(topic), id)
	}
	if !nullish(archived) {
		var at any
		if archived == true {
			at = nowISO()
		}
		mustExec("UPDATE rooms SET archived_at = ? WHERE id = ?", at, id)
	}
	logName := name
	if nullish(name) {
		logName = undefined
	}
	admin := st(r).adminUsername
	logEvent("room.updated", "room_id", id, "admin", admin, "name", logName, "topic_set", topic != undefined, "archived", archived)
	var usernames []string
	for _, m := range mustRows("SELECT username FROM room_members WHERE room_id = ?", id) {
		usernames = append(usernames, m.Str("username"))
	}
	notifyRoomsChanged(usernames)
	notifyAdminsRoomsChanged()
	writeJSON(w, 200, obj("room", getRoom(id)))
}

// PUT /admin/rooms/:id/members/:username {role} — add a member or change a role.
func handleAdminPutMember(w http.ResponseWriter, r *http.Request) {
	fid, room := roomFromPath(r)
	if room == nil {
		errJSON(w, 404, "Room not found")
		return
	}
	if room.Str("kind") == "dm" {
		errJSON(w, 400, "DM membership can't be changed")
		return
	}
	id := sqlArg(fid)
	username := r.PathValue("username")
	if !knownPrincipal(username) {
		errJSON(w, 404, "No user or bot named "+username)
		return
	}
	body, ok := parseJsonBody(w, r)
	if !ok {
		return
	}
	role := coalesce(jsGet(body, "role"), "member")
	if role != "member" && role != "reader" {
		errJSON(w, 400, "role must be member or reader")
		return
	}
	admin := st(r).adminUsername
	if err := addRoomMember(db, id, username, role.(string), admin); err != nil {
		panic(err)
	}
	logEvent("room.member_set", "room_id", id, "username", username, "role", role, "admin", admin)
	notifyRoomsChanged([]string{username})
	writeJSON(w, 200, obj("room_id", id, "username", username, "role", role))
}

// DELETE /admin/rooms/:id/members/:username
func handleAdminDeleteMember(w http.ResponseWriter, r *http.Request) {
	fid, room := roomFromPath(r)
	if room == nil {
		errJSON(w, 404, "Room not found")
		return
	}
	if room.Str("kind") == "dm" {
		errJSON(w, 400, "DM membership can't be changed")
		return
	}
	id := sqlArg(fid)
	username := r.PathValue("username")
	if changes, _ := mustExec("DELETE FROM room_members WHERE room_id = ? AND username = ?", id, username); changes == 0 {
		errJSON(w, 404, "Not a member")
		return
	}
	logEvent("room.member_removed", "room_id", id, "username", username, "admin", st(r).adminUsername)
	notifyRoomsChanged([]string{username})
	writeJSON(w, 200, obj("room_id", id, "username", username, "removed", true))
}

// POST /admin/superuser {on} — superuser mode for this admin session: read
// every room and DM. Off by default; each read of a room the admin isn't in
// is logged (superuser.read).
func handleAdminSuperuser(w http.ResponseWriter, r *http.Request) {
	body, ok := parseJsonBody(w, r)
	if !ok {
		return
	}
	on, isBool := jsGet(body, "on").(bool)
	if !isBool {
		errJSON(w, 400, "on must be true or false")
		return
	}
	s := st(r)
	v := 0
	if on {
		v = 1
	}
	mustExec("UPDATE observer_sessions SET superuser = ? WHERE token = ?", v, tokenHash(s.adminSessionToken))
	logEvent("superuser.toggled", "admin", s.adminUsername, "on", on, "admin_session_id", adminSessionIdShort(s.adminSessionToken))
	notifyRoomsChanged([]string{s.adminUsername})
	writeJSON(w, 200, obj("superuser", on))
}
