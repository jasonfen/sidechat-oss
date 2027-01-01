package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// The SQL here is copied verbatim from server.ts so the Go and TypeScript
// servers can take turns on the same database. Until server.ts is retired,
// schema changes are additive only (4.1.0's user_keys table), so the
// TypeScript server can still run on a database the Go server has used.

var db *sql.DB

// openDB opens DB_PATH. One connection, so statements run one at a time the
// way bun:sqlite runs them in TypeScript, and a sequence of statements in a
// handler sees no interleaving writes. Rules that follow from this:
//   - read every row set to the end before the next query (queryRows does);
//   - inside withTx, use only the *sql.Tx it hands you: a db.* call there
//     waits forever for the one connection the transaction holds.
func openDB(path string) error {
	var err error
	db, err = sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	db.SetConnMaxIdleTime(0)
	db.SetConnMaxLifetime(0)
	if _, err = db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		return err
	}
	return nil
}

// querier is what *sql.DB and *sql.Tx have in common, for helpers that run
// both inside and outside a transaction.
type querier interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
}

func withTx(fn func(tx *sql.Tx) error) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// queryRows runs a query and returns every row as an ordered Row (column
// order kept, so JSON output matches bun's `.all()` objects key for key).
func queryRows(q querier, query string, args ...any) ([]Row, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	out := []Row{}
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		for i, v := range vals {
			if b, ok := v.([]byte); ok {
				vals[i] = string(b)
			}
		}
		out = append(out, &row{keys: cols, vals: vals})
	}
	return out, rows.Err()
}

// queryRow is bun's `.get()`: the first row, or nil.
func queryRow(q querier, query string, args ...any) (Row, error) {
	rs, err := queryRows(q, query, args...)
	if err != nil || len(rs) == 0 {
		return nil, err
	}
	return rs[0], nil
}

// mustRow and mustRows are queryRow/queryRows for handlers: a DB error
// panics, and the recover middleware turns it into Hono's 500, which is what
// a throwing bun:sqlite call does in server.ts.
func mustRow(query string, args ...any) Row {
	r, err := queryRow(db, query, args...)
	if err != nil {
		panic(fmt.Errorf("%s: %w", query, err))
	}
	return r
}

func mustRows(query string, args ...any) []Row {
	r, err := queryRows(db, query, args...)
	if err != nil {
		panic(fmt.Errorf("%s: %w", query, err))
	}
	return r
}

// mustExec is db.run(): returns rows changed and the last insert id.
func mustExec(query string, args ...any) (changes, lastID int64) {
	res, err := db.Exec(query, args...)
	if err != nil {
		panic(fmt.Errorf("%s: %w", query, err))
	}
	changes, _ = res.RowsAffected()
	lastID, _ = res.LastInsertId()
	return
}

// nowISO is `new Date().toISOString()`. Expiry checks compare these as text,
// so the format (UTC, milliseconds, Z) must not change.
func nowISO() string { return isoTime(time.Now()) }

func isoTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// parseISO is Date.parse for the timestamps this server writes.
func parseISO(s string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339Nano, s)
	return t, err == nil
}

// --- Schema ---

const schemaSQL = `
  CREATE TABLE IF NOT EXISTS clients (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    name          TEXT NOT NULL,
    public_key    TEXT NOT NULL UNIQUE,
    fingerprint   TEXT NOT NULL UNIQUE,
    status        TEXT NOT NULL DEFAULT 'pending',
    can_post      INTEGER NOT NULL DEFAULT 1,
    source_ip     TEXT,
    registered_at TEXT NOT NULL,
    approved_at   TEXT,
    last_seen     TEXT,
    last_ip       TEXT,
    auto_mention_replies_to_me INTEGER NOT NULL DEFAULT 1
  );
  CREATE TABLE IF NOT EXISTS nonces (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    value       TEXT NOT NULL UNIQUE,
    fingerprint TEXT NOT NULL,
    expires_at  TEXT NOT NULL,
    used        INTEGER NOT NULL DEFAULT 0
  );
  CREATE TABLE IF NOT EXISTS sessions (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    token       TEXT NOT NULL UNIQUE,
    fingerprint TEXT NOT NULL,
    expires_at  TEXT NOT NULL,
    created_at  TEXT NOT NULL,
    scope       TEXT NOT NULL DEFAULT 'full'
  );
  CREATE TABLE IF NOT EXISTS admin_sessions (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    token      TEXT NOT NULL UNIQUE,
    expires_at TEXT NOT NULL,
    created_at TEXT NOT NULL
  );
  CREATE TABLE IF NOT EXISTS observers (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    username      TEXT NOT NULL UNIQUE,
    password_hash TEXT NOT NULL,
    status        TEXT NOT NULL DEFAULT 'active',
    can_post      INTEGER NOT NULL DEFAULT 1,
    created_at    TEXT NOT NULL,
    last_seen     TEXT,
    last_ip       TEXT,
    auto_mention_replies_to_me INTEGER NOT NULL DEFAULT 1
  );
  CREATE TABLE IF NOT EXISTS observer_sessions (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    token       TEXT NOT NULL UNIQUE,
    observer_id INTEGER NOT NULL REFERENCES observers(id),
    created_at  TEXT NOT NULL,
    expires_at  TEXT
  );
  CREATE TABLE IF NOT EXISTS files (
    id          TEXT PRIMARY KEY,
    filename    TEXT NOT NULL,
    stored_name TEXT NOT NULL,
    size        INTEGER NOT NULL,
    mime_type   TEXT NOT NULL DEFAULT 'application/octet-stream',
    uploader    TEXT NOT NULL,
    message_id  INTEGER,
    uploaded_at TEXT NOT NULL
  );
  CREATE TABLE IF NOT EXISTS settings (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
  );
  -- 5.4.0: every logEvent line, for the admin page's Audit tab (audit.go).
  CREATE TABLE IF NOT EXISTS audit_log (
    id    INTEGER PRIMARY KEY AUTOINCREMENT,
    ts    TEXT NOT NULL,
    event TEXT NOT NULL,
    data  TEXT NOT NULL
  );

  -- 2.4.0 scaffolding: messages + receipts tables. Reads + writes still flow
  -- through the in-memory messages array and receipt Maps until the read-path
  -- migration lands in a subsequent commit. Creating the tables now + running
  -- the one-time backfill at startup lets us verify the migration shape
  -- without touching the runtime hot path.
  CREATE TABLE IF NOT EXISTS messages (
    id          INTEGER PRIMARY KEY,
    timestamp   TEXT NOT NULL,
    sender      TEXT NOT NULL,
    content     TEXT NOT NULL,
    mentions    TEXT NOT NULL DEFAULT '[]',
    reply_to_id INTEGER REFERENCES messages(id)
  );
  CREATE INDEX IF NOT EXISTS messages_timestamp ON messages(timestamp);
  CREATE INDEX IF NOT EXISTS messages_reply_to_id ON messages(reply_to_id) WHERE reply_to_id IS NOT NULL;

  CREATE TABLE IF NOT EXISTS message_receipts (
    message_id INTEGER NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    username   TEXT NOT NULL,
    kind       TEXT NOT NULL CHECK(kind IN ('delivered', 'engaged', 'read')),
    created_at TEXT NOT NULL,
    PRIMARY KEY (message_id, username, kind)
  );
  CREATE INDEX IF NOT EXISTS message_receipts_msg_kind ON message_receipts(message_id, kind);

  -- 2.6.31: per-bot liveness for the mention pipeline. The poller (plugin
  -- monitor) posts to /bots/heartbeat each iteration so /admin/bot-health
  -- can show last-poll-ago / last-inject-ago / pending-queue-size per bot.
  -- One row per bot, upserted; we don't need history, just the latest beat.
  CREATE TABLE IF NOT EXISTS bot_heartbeats (
    username        TEXT PRIMARY KEY,
    last_poll_ms    INTEGER NOT NULL,
    last_inject_ms  INTEGER,
    queue_size      INTEGER NOT NULL DEFAULT 0,
    plugin_version  TEXT,
    updated_at      TEXT NOT NULL
  );
`

// Each runs on its own and may fail (column already there), like the
// `try { db.exec(...) } catch {}` lines in server.ts.
var columnMigrations = []string{
	"ALTER TABLE clients ADD COLUMN webhook_url TEXT",
	"ALTER TABLE clients ADD COLUMN webhook_secret TEXT",
	"ALTER TABLE observer_sessions ADD COLUMN expires_at TEXT",
	"ALTER TABLE clients ADD COLUMN last_known_version TEXT",
	"ALTER TABLE observers ADD COLUMN role TEXT NOT NULL DEFAULT 'observer'",
	"ALTER TABLE sessions ADD COLUMN scope TEXT NOT NULL DEFAULT 'full'",
	"ALTER TABLE clients ADD COLUMN auto_mention_replies_to_me INTEGER NOT NULL DEFAULT 1",
	"ALTER TABLE observers ADD COLUMN auto_mention_replies_to_me INTEGER NOT NULL DEFAULT 1",
	// 4.2.2: SSH screen preferences, set with /tz and /bell.
	"ALTER TABLE observers ADD COLUMN tz TEXT",
	"ALTER TABLE observers ADD COLUMN ssh_bell INTEGER NOT NULL DEFAULT 1",
	// 4.9.1: the room the SSH screen reopens on the next connect.
	"ALTER TABLE observers ADD COLUMN ssh_room TEXT",
}

// 2.9.0: rooms. Every message belongs to one room, and a principal sees a
// room only if they are in room_members (or are an admin in superuser mode).
// kind 'dm' is a two-member room. Room 1 is `general`; adding the column with
// DEFAULT 1 puts every existing message there.
const roomsSchemaSQL = `
  CREATE TABLE IF NOT EXISTS rooms (
    id          INTEGER PRIMARY KEY,
    slug        TEXT NOT NULL UNIQUE,
    name        TEXT NOT NULL,
    kind        TEXT NOT NULL CHECK(kind IN ('room', 'dm')),
    topic       TEXT,
    created_by  TEXT NOT NULL,
    created_at  TEXT NOT NULL,
    archived_at TEXT
  );
  CREATE TABLE IF NOT EXISTS room_members (
    room_id  INTEGER NOT NULL REFERENCES rooms(id),
    username TEXT NOT NULL,
    role     TEXT NOT NULL CHECK(role IN ('member', 'reader')),
    added_by TEXT NOT NULL,
    added_at TEXT NOT NULL,
    PRIMARY KEY (room_id, username)
  );
  CREATE INDEX IF NOT EXISTS room_members_username ON room_members(username);
`

// initSchema runs the schema and every migration in server.ts order.
func initSchema() error {
	if _, err := db.Exec(schemaSQL); err != nil {
		return err
	}
	for _, m := range columnMigrations {
		db.Exec(m)
	}
	if _, err := db.Exec(roomsSchemaSQL); err != nil {
		return err
	}
	db.Exec("ALTER TABLE messages ADD COLUMN room_id INTEGER NOT NULL DEFAULT 1")
	if _, err := db.Exec("CREATE INDEX IF NOT EXISTS messages_room ON messages(room_id, id)"); err != nil {
		return err
	}
	db.Exec("ALTER TABLE observer_sessions ADD COLUMN superuser INTEGER NOT NULL DEFAULT 0")
	if _, err := db.Exec(userKeysSchemaSQL); err != nil {
		return err
	}

	if err := migrateRoomsV290(); err != nil {
		fmt.Fprintln(os.Stderr, "[migration] rooms_v2_9_0 failed:", err)
	}
	if err := backfillReadGapV240(); err != nil {
		fmt.Fprintln(os.Stderr, "[migration] read_gap_v2_4_0 backfill failed:", err)
	}
	if err := migrateTokenHashV460(); err != nil {
		return fmt.Errorf("token_hash_v4_6_0: %w", err)
	}
	return nil
}

// One-time (4.6.0): session tables store tokenHash(token), not the token.
// Hash the rows already there so nobody has to log in again. One transaction
// with the marker, so a crash can't hash a row twice.
func migrateTokenHashV460() error {
	const markerKey = "migration_markers.token_hash_v4_6_0"
	if r, err := queryRow(db, "SELECT 1 FROM settings WHERE key = ?", markerKey); err != nil || r != nil {
		return err
	}
	var n int
	err := withTx(func(tx *sql.Tx) error {
		for _, table := range []string{"sessions", "admin_sessions", "observer_sessions"} {
			rows, err := queryRows(tx, "SELECT id, token FROM "+table)
			if err != nil {
				return err
			}
			for _, r := range rows {
				if _, err := tx.Exec("UPDATE "+table+" SET token = ? WHERE id = ?", tokenHash(r.Str("token")), r.Get("id")); err != nil {
					return err
				}
				n++
			}
		}
		_, err := tx.Exec("INSERT INTO settings (key, value) VALUES (?, ?)", markerKey, jsonString(obj("completed_at", nowISO(), "hashed", n)))
		return err
	})
	if err == nil {
		fmt.Printf("[migration] token_hash_v4_6_0: hashed %d session tokens\n", n)
	}
	return err
}

func activeNames(q querier) ([]string, error) {
	var names []string
	for _, sql := range []string{"SELECT name FROM clients WHERE status = 'active'", "SELECT username FROM observers WHERE status = 'active'"} {
		rows, err := queryRows(q, sql)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			names = append(names, r.Str(r.keys[0]))
		}
	}
	return names, nil
}

// One-time (2.9.0): create `general` and put every active principal in it,
// so nothing changes for anyone until an admin makes more rooms.
func migrateRoomsV290() error {
	const markerKey = "migration_markers.rooms_v2_9_0"
	if r, err := queryRow(db, "SELECT 1 FROM settings WHERE key = ?", markerKey); err != nil || r != nil {
		return err
	}
	ts := nowISO()
	var members int64
	err := withTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT OR IGNORE INTO rooms (id, slug, name, kind, created_by, created_at) VALUES (1, 'general', 'General', 'room', 'system', ?)", ts); err != nil {
			return err
		}
		names, err := activeNames(tx)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, n := range append(names, cfg.AdminUser) {
			if seen[n] {
				continue
			}
			seen[n] = true
			res, err := tx.Exec("INSERT OR IGNORE INTO room_members (room_id, username, role, added_by, added_at) VALUES (1, ?, 'member', 'system', ?)", n, ts)
			if err != nil {
				return err
			}
			c, _ := res.RowsAffected()
			members += c
		}
		r, err := queryRow(tx, "SELECT COUNT(*) AS n FROM messages WHERE room_id != 1")
		if err != nil {
			return err
		}
		marker := obj("completed_at", ts, "general_members", members, "messages_outside_general", r.Int("n"))
		_, err = tx.Exec("INSERT INTO settings (key, value) VALUES (?, ?)", markerKey, jsonString(marker))
		return err
	})
	if err != nil {
		return err
	}
	fmt.Printf("[migration] rooms_v2_9_0: created general with %d members\n", members)
	return nil
}

// One-time backfill (2.6.4): mark all pre-2.4.0 messages as `read` for every
// active client/observer. See server.ts for the history. Idempotent via the
// settings-table marker.
func backfillReadGapV240() error {
	const markerKey = "backfill_markers.read_gap_v2_4_0"
	if r, err := queryRow(db, "SELECT value FROM settings WHERE key = ?", markerKey); err != nil || r != nil {
		return err
	}
	const cutoff = "2026-04-19T00:00:00Z" // 2.4.0 ship date
	names, err := activeNames(db)
	if err != nil {
		return err
	}
	active := map[string]bool{}
	for _, n := range names {
		active[n] = true
	}
	ts := nowISO()
	var backfilled int64
	err = withTx(func(tx *sql.Tx) error {
		rows, err := queryRows(tx, "SELECT id, mentions FROM messages WHERE timestamp < ?", cutoff)
		if err != nil {
			return err
		}
		for _, row := range rows {
			var mentions []string
			json.Unmarshal([]byte(row.Str("mentions")), &mentions)
			for _, u := range mentions {
				if !active[u] {
					continue
				}
				res, err := tx.Exec("INSERT OR IGNORE INTO message_receipts (message_id, username, kind, created_at) VALUES (?, ?, 'read', ?)", row.Get("id"), u, ts)
				if err != nil {
					return err
				}
				if c, _ := res.RowsAffected(); c > 0 {
					backfilled++
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	marker := obj("completed_at", nowISO(), "cutoff", cutoff, "active_user_count", len(active), "receipts_inserted", backfilled)
	if _, err := db.Exec("INSERT INTO settings (key, value) VALUES (?, ?)", markerKey, jsonString(marker)); err != nil {
		return err
	}
	fmt.Printf("[migration] read_gap_v2_4_0 backfill: %d read receipts inserted for %d active users (cutoff %s)\n", backfilled, len(active), cutoff)
	return nil
}

// bootstrapAdmin: if no admin exists and ADMIN_USER + ADMIN_PASSWORD_HASH are
// set, seed one admin observer. Idempotent; the env stays a recovery hatch.
func bootstrapAdmin() error {
	if cfg.AdminPasswordHash != "" && !strings.HasPrefix(cfg.AdminPasswordHash, "$2") {
		return fmt.Errorf("ADMIN_PASSWORD_HASH is not a valid bcrypt hash (must start with $2). Refusing to start.")
	}
	if cfg.AdminUser == "" || cfg.AdminPasswordHash == "" {
		return nil
	}
	var logged []any
	err := withTx(func(tx *sql.Tx) error {
		r, err := queryRow(tx, "SELECT COUNT(*) AS n FROM observers WHERE role = 'admin'")
		if err != nil {
			return err
		}
		if r.Int("n") > 0 {
			return nil
		}
		existing, err := queryRow(tx, "SELECT id FROM observers WHERE username = ?", cfg.AdminUser)
		if err != nil {
			return err
		}
		if existing != nil {
			if _, err := tx.Exec("UPDATE observers SET role = 'admin', password_hash = ?, status = 'active' WHERE id = ?", cfg.AdminPasswordHash, existing.Get("id")); err != nil {
				return err
			}
			logged = []any{"username", cfg.AdminUser, "observer_id", existing.Get("id"), "action", "promoted_existing"}
		} else {
			if _, err := tx.Exec("INSERT INTO observers (username, password_hash, status, can_post, role, created_at) VALUES (?, ?, 'active', 1, 'admin', ?)", cfg.AdminUser, cfg.AdminPasswordHash, nowISO()); err != nil {
				return err
			}
			logged = []any{"username", cfg.AdminUser, "action", "inserted_new"}
		}
		// Rooms (2.9.0): the restored admin starts in general (room 1).
		_, err = tx.Exec("INSERT OR IGNORE INTO room_members (room_id, username, role, added_by, added_at) VALUES (1, ?, 'member', 'system', ?)", cfg.AdminUser, nowISO())
		return err
	})
	// TS logs inside the transaction; the line only matters if it committed.
	if err == nil && logged != nil {
		logEvent("admin.bootstrap.restored", logged...)
	}
	return err
}
