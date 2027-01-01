package main

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAdminStats(t *testing.T) {
	roomsTestDB(t)
	day := func(d int) string { return time.Now().UTC().AddDate(0, 0, -d).Format(time.RFC3339) }
	mustExec("INSERT INTO messages (timestamp, sender, content, mentions, room_id) VALUES (?, 'alice', 'a', '[]', 2), (?, 'alice', 'b', '[]', 2), (?, 'bot1', 'c', '[]', 1), (?, 'bot1', 'too old', '[]', 2)",
		day(0), day(0), day(3), day(40))
	sc := &sseClient{username: "bot1"}
	sseMu.Lock()
	sseClients[sc] = true
	sseMu.Unlock()
	t.Cleanup(func() { sseMu.Lock(); delete(sseClients, sc); sseMu.Unlock() })

	rec := httptest.NewRecorder()
	handleAdminStats(rec, httptest.NewRequest("GET", "/admin/stats", nil))
	var got struct {
		Totals map[string]float64
		Daily  []struct {
			Day string
			N   int
		}
		Senders []struct {
			Sender string
			N      int
		}
		Rooms []struct {
			Slug string
			N    int
		}
		Online []struct {
			Name     string
			Web, SSH int
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err, rec.Body.String())
	}
	if got.Totals["messages"] != 4 || got.Totals["rooms"] != 2 || got.Totals["bots"] != 2 || got.Totals["users"] != 2 {
		t.Errorf("totals %v", got.Totals) // rooms: general + ops; the archived one isn't counted
	}
	if len(got.Daily) != 2 || got.Daily[1].N != 2 || got.Daily[0].N != 1 {
		t.Errorf("daily %+v (the 40-day-old message is outside the 30 days)", got.Daily)
	}
	if len(got.Senders) != 2 || got.Senders[0].Sender != "alice" || got.Senders[0].N != 2 {
		t.Errorf("senders %+v", got.Senders)
	}
	if len(got.Rooms) != 2 || got.Rooms[0].Slug != "ops" || got.Rooms[0].N != 2 {
		t.Errorf("rooms %+v", got.Rooms)
	}
	if len(got.Online) != 1 || got.Online[0].Name != "bot1" || got.Online[0].Web != 1 {
		t.Errorf("online %+v", got.Online)
	}
}

// 5.2.0: the Servers table: one process in role all; in role backend, the
// split frontend's report too, marked stale once it stops reporting.
func TestAdminStatsServers(t *testing.T) {
	roomsTestDB(t)
	servers := func() []map[string]any {
		rec := httptest.NewRecorder()
		handleAdminStats(rec, httptest.NewRequest("GET", "/admin/stats", nil))
		var got struct{ Servers []map[string]any }
		json.Unmarshal(rec.Body.Bytes(), &got)
		return got.Servers
	}
	if s := servers(); len(s) != 1 || s[0]["role"] != "all" || s[0]["memBytes"] == nil {
		t.Fatalf("role all: %v", s)
	}
	cfg.Role = roleBackend
	t.Cleanup(func() { cfg.Role = roleAll })
	if s := servers(); len(s) != 2 || s[1]["reporting"] != false {
		t.Fatalf("a frontend that never reported: %v", s)
	}
	report := func(at int64) {
		mustExec("INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value", frontendLiveKey,
			jsonString(obj("at", at, "users", obj("alice", 2), "relay", true, "process", obj("role", "frontend", "version", "9.9.9", "uptime", 60, "memBytes", 1e6))))
	}
	report(time.Now().Unix())
	s := servers()
	if len(s) != 2 || s[1]["reporting"] != true || s[1]["ssh"] != 2.0 || s[1]["version"] != "9.9.9" || s[1]["relay"] != true {
		t.Fatalf("fresh report: %v", s[1])
	}
	report(time.Now().Unix() - 120)
	if s := servers(); s[1]["reporting"] != false || s[1]["seen"].(float64) < 120 {
		t.Fatalf("stale report: %v", s[1])
	}
}
