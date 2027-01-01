package main

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAuditLog(t *testing.T) {
	roomsTestDB(t)
	auditTake() // drop lines queued by setup
	old := time.Now().AddDate(0, 0, -auditKeepDays-1).Format("2006-01-02T15:04:05")
	mustExec("INSERT INTO audit_log (ts, event, data) VALUES (?, 'old.event', '{}')", old)
	logEvent("ssh.link.fail", "username", "alice", "ip", "100.1.2.3", "reason", "bot_key", "bot", "kbot")
	logEvent("observer.login.ok", "username", "bob")
	auditDrain()
	auditPrune()

	get := func(url string) (out struct {
		Events []struct {
			ID    int64
			TS    string
			Event string
			Data  map[string]any
		}
	}) {
		rec := httptest.NewRecorder()
		handleAdminAudit(rec, httptest.NewRequest("GET", url, nil))
		json.Unmarshal(rec.Body.Bytes(), &out)
		return
	}
	all := get("/admin/audit")
	if len(all.Events) != 2 || all.Events[0].Event != "observer.login.ok" || all.Events[1].Data["bot"] != "kbot" {
		t.Fatalf("newest first, old row pruned: %+v", all.Events)
	}
	if _, ok := all.Events[1].Data["ts"]; ok {
		t.Errorf("ts repeated inside data")
	}
	if f := get("/admin/audit?q=ALICE"); len(f.Events) != 1 || f.Events[0].Event != "ssh.link.fail" {
		t.Errorf("filter by text: %+v", f.Events)
	}
	if p := get("/admin/audit?before=" + jsonString(all.Events[0].ID)); len(p.Events) != 1 || p.Events[0].Event != "ssh.link.fail" {
		t.Errorf("paging: %+v", p.Events)
	}
}
