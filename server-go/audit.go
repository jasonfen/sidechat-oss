package main

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// --- Audit trail ---
// Every logEvent line also goes into the audit_log table, for the admin page's
// Audit tab. A frontend writes its own lines into the shared database, as it
// does its live report. Writes happen on one goroutine so logEvent never
// waits on SQLite.

const auditKeepDays = 90

type auditLine struct{ TS, Event, Data string }

var auditQ = make(chan auditLine, 5000)

// auditRecord queues a line; when the queue is full (the database stuck for a
// long time) the line is kept on stdout only.
func auditRecord(ts, event, data string) {
	select {
	case auditQ <- auditLine{ts, event, data}:
	default:
	}
}

func auditWriter() {
	if cfg.Role != roleFrontend {
		auditPrune()
	}
	prune := time.NewTicker(24 * time.Hour)
	for {
		select {
		case l := <-auditQ:
			auditInsert(append([]auditLine{l}, auditTake()...))
		case <-prune.C:
			if cfg.Role != roleFrontend {
				auditPrune()
			}
		}
	}
}

func auditTake() (b []auditLine) {
	for len(b) < 500 {
		select {
		case l := <-auditQ:
			b = append(b, l)
		default:
			return
		}
	}
	return
}

// auditDrain writes whatever is queued, now (tests; the writer does this in a loop).
func auditDrain() {
	if b := auditTake(); len(b) > 0 {
		auditInsert(b)
	}
}

func auditInsert(b []auditLine) {
	if db == nil {
		return
	}
	tx, err := db.Begin()
	if err != nil {
		logError("audit:", err)
		return
	}
	for _, l := range b {
		tx.Exec("INSERT INTO audit_log (ts, event, data) VALUES (?, ?, ?)", l.TS, l.Event, l.Data)
	}
	if err := tx.Commit(); err != nil {
		logError("audit:", err)
	}
}

func auditPrune() {
	cut := time.Now().AddDate(0, 0, -auditKeepDays).Format("2006-01-02T15:04:05")
	mustExec("DELETE FROM audit_log WHERE ts < ?", cut)
}

// GET /admin/audit?q=text&before=id — newest first, 200 at a time.
func handleAdminAudit(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	before, err := strconv.ParseInt(q.Get("before"), 10, 64)
	if err != nil || before <= 0 {
		before = 1 << 62
	}
	sql, args := "SELECT id, ts, event, data FROM audit_log WHERE id < ?", []any{before}
	if s := strings.TrimSpace(q.Get("q")); s != "" {
		sql += " AND instr(lower(data), lower(?)) > 0"
		args = append(args, s)
	}
	out := []any{}
	for _, row := range mustRows(sql+" ORDER BY id DESC LIMIT 200", args...) {
		var data map[string]any
		json.Unmarshal([]byte(row.Str("data")), &data)
		delete(data, "ts")
		delete(data, "event")
		out = append(out, obj("id", row.Get("id"), "ts", row.Get("ts"), "event", row.Get("event"), "data", data))
	}
	writeJSON(w, 200, obj("events", out, "keepDays", auditKeepDays))
}
