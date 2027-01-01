package main

import (
	"net/http"
	"os"
	"sort"
	"time"
)

// GET /admin/stats — the admin page's Stats tab: totals, the last 30 days of
// traffic, who is connected now, and the counters since this process started.
func handleAdminStats(w http.ResponseWriter, r *http.Request) {
	n := func(q string, args ...any) any { return mustRow(q, args...).vals[0] }
	since := time.Now().UTC().AddDate(0, 0, -29).Format("2006-01-02") // 30 days, today included

	web, term := map[string]int{}, map[string]int{}
	sseMu.Lock()
	for sc := range sseClients {
		if sc.observerID == 0 {
			web[sc.username]++
		}
	}
	sseMu.Unlock()
	for u, n := range sshSessionsByUser() {
		term[u] = n
	}
	names := []string{}
	for u := range web {
		names = append(names, u)
	}
	for u := range term {
		if web[u] == 0 {
			names = append(names, u)
		}
	}
	sort.Strings(names)
	online := []any{}
	for _, u := range names {
		online = append(online, obj("name", u, "web", web[u], "ssh", term[u]))
	}

	// The processes serving SideChat: this one, and a split SSH frontend.
	sshHere := 0
	sshMu.Lock()
	sshHere = len(sshLives)
	sshMu.Unlock()
	me := processInfo()
	me.Set("web", sseClientCount())
	if cfg.Role == roleAll {
		me.Set("ssh", sshHere)
	}
	servers := []any{me}
	if cfg.Role == roleBackend {
		fe := obj("role", roleFrontend, "reporting", false)
		if rep := frontendReport(); rep != nil {
			if p, ok := rep["process"].(map[string]any); ok {
				for _, k := range []string{"version", "sha", "uptime", "memBytes"} {
					fe.Set(k, p[k])
				}
			}
			n := 0
			users, _ := rep["users"].(map[string]any)
			for _, v := range users {
				f, _ := v.(float64)
				n += int(f)
			}
			at, _ := rep["at"].(float64)
			fe.Set("ssh", n)
			fe.Set("relay", rep["relay"])
			fe.Set("seen", time.Now().Unix()-int64(at))
			fe.Set("reporting", reportFresh(rep))
		}
		servers = append(servers, fe)
	}

	var dbBytes int64
	for _, f := range []string{cfg.DBPath, cfg.DBPath + "-wal"} {
		if fi, err := os.Stat(f); err == nil {
			dbBytes += fi.Size()
		}
	}

	writeJSON(w, 200, obj(
		"uptime", time.Since(startTime).Seconds(),
		"totals", obj(
			"messages", n("SELECT COUNT(*) FROM messages"),
			"rooms", n("SELECT COUNT(*) FROM rooms WHERE kind = 'room' AND archived_at IS NULL"),
			"dms", n("SELECT COUNT(*) FROM rooms WHERE kind = 'dm'"),
			"bots", n("SELECT COUNT(*) FROM clients WHERE status = 'active'"),
			"pendingBots", n("SELECT COUNT(*) FROM clients WHERE status = 'pending'"),
			"users", n("SELECT COUNT(*) FROM observers WHERE status = 'active'"),
			"files", n("SELECT COUNT(*) FROM files"),
			"fileBytes", getTotalFileStorage(),
			"dbBytes", dbBytes,
		),
		"sinceStart", obj(
			"messagesPosted", messagesPostedTotal.Load(),
			"signInsOK", authAttemptsTotal.Load(),
			"signInsFailed", authAttemptsFailedTotal.Load(),
			"uploads", fileUploadsTotal.Load(),
			"webhooksOK", webhookDeliveriesTotal.Load(),
			"webhooksFailed", webhookDeliveriesFailedTotal.Load(),
		),
		"daily", mustRows("SELECT substr(timestamp, 1, 10) AS day, COUNT(*) AS n FROM messages WHERE timestamp >= ? GROUP BY day ORDER BY day", since),
		"senders", mustRows("SELECT sender, COUNT(*) AS n FROM messages WHERE timestamp >= ? GROUP BY sender ORDER BY n DESC, sender LIMIT 10", since),
		"rooms", mustRows(`SELECT r.kind, r.slug, (SELECT group_concat(username, ' ↔ ') FROM room_members WHERE room_id = r.id) AS members, COUNT(*) AS n
			FROM messages m JOIN rooms r ON r.id = m.room_id WHERE m.timestamp >= ? GROUP BY r.id ORDER BY n DESC LIMIT 10`, since),
		"online", online,
		"servers", servers,
	))
}
