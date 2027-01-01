package main

import (
	"fmt"
	"os"
	"time"
)

// --- Structured audit log ---
// One JSON line per security/activity event to stdout. `docker logs sidechat`
// is the canonical audit surface. Spec: docs/PLAN-logging-2026-04-15.md.

// localTimestamp is server-local time without zone or milliseconds, as in
// server.ts (2026-12-29T09:31:00).
func localTimestamp() string { return time.Now().Format("2006-01-02T15:04:05") }

// logEvent("observer.login.ok", "username", u, "ip", ip) prints
// {"ts":…,"event":…,"username":…,"ip":…}: keys in the order given, an
// undefined value dropped and nil printed as null, like JSON.stringify.
func logEvent(event string, kv ...any) {
	ts := localTimestamp()
	line := jsonString(obj(append([]any{"ts", ts, "event", event}, kv...)...))
	fmt.Fprintln(os.Stdout, line)
	auditRecord(ts, event, line)
}

// logError is console.error.
func logError(a ...any) { fmt.Fprintln(os.Stderr, a...) }
