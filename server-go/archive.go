package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// --- Markdown archive (every 15 min) ---
// A human-readable log stream; the DB is the source of truth. 2.9.0: one
// file per room per (UTC) day. `general` keeps the old <date>.md name; other
// rooms are <date>-<slug>.md, with anything but [A-Za-z0-9_-] (the ":" in DM
// slugs) as "-".

const ARCHIVE_INTERVAL = 15 * time.Minute

var archiveSlugRe = regexp.MustCompile(`[^A-Za-z0-9_-]`)

func todayLogPath(slug, date string) string {
	if slug == "general" {
		return cfg.ArchiveDir + "/" + date + ".md"
	}
	return cfg.ArchiveDir + "/" + date + "-" + archiveSlugRe.ReplaceAllString(slug, "-") + ".md"
}

// writeArchive appends the messages after lastArchivedId to their room's
// file. lastArchivedId moves only once every room's file is written.
func writeArchive() {
	defer func() {
		if err := recover(); err != nil {
			logError(err)
		}
	}()
	msgs := mustRows("SELECT id, timestamp, sender, content, reply_to_id, room_id FROM messages WHERE id > ? ORDER BY id", lastArchivedId)
	if len(msgs) == 0 {
		return
	}
	slugs := roomSlugMap()
	var order []string
	byRoom := map[string][]Row{}
	for _, m := range msgs {
		slug, ok := slugs[m.Int("room_id")]
		if !ok {
			slug = "general"
		}
		if _, seen := byRoom[slug]; !seen {
			order = append(order, slug)
		}
		byRoom[slug] = append(byRoom[slug], m)
	}
	for _, slug := range order {
		date := nowISO()[:10]
		path := todayLogPath(slug, date)
		var lines []string
		existing, err := os.ReadFile(path)
		if err != nil {
			title := "# SideChat Log — " + date
			if slug != "general" {
				title = "# SideChat Log — " + slug + " — " + date
			}
			lines = append(lines, title, "", "---", "")
		}
		for _, m := range byRoom[slug] {
			ts := m.Str("timestamp")
			t := ts
			if parts := strings.Split(ts, "T"); len(parts) > 1 {
				t = strings.Split(parts[1], ".")[0]
			}
			reply := ""
			if truthy(m.Get("reply_to_id")) {
				reply = fmt.Sprintf(" ↪#%v", m.Get("reply_to_id"))
			}
			lines = append(lines, "**["+t+"] "+m.Str("sender")+"**"+reply, m.Str("content"), "", "---", "")
		}
		err = os.MkdirAll(filepath.Dir(path), 0o755) // Bun.write creates missing directories
		if err == nil {
			err = os.WriteFile(path, append(existing, strings.Join(lines, "\n")...), 0o666)
		}
		if err != nil {
			logError(fmt.Sprintf("Archive failed: %v", err))
			return
		}
		fmt.Printf("Archive appended %d messages to %s\n", len(byRoom[slug]), path)
	}
	lastArchivedId = msgs[len(msgs)-1].Int("id")
}
