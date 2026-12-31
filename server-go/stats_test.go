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
