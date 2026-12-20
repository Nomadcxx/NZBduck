package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestWarningDismissal(t *testing.T) {
	a := newAPIEnv(t, true)
	vid := a.nntp.post("Show.S01E01.mkv", []byte("episode"), 7)
	if add := a.sabAddFile(a.apiKey, "Show.S01E01.nzb", "tv", "0", "<nzb>"+vid+"</nzb>"); add["status"] != true {
		t.Fatalf("addfile: %+v", add)
	}
	a.eventually("job completes", func() bool {
		slots := a.sabGet("mode=history&output=json&apikey=" + a.apiKey)["history"].(map[string]any)["slots"].([]any)
		return len(slots) == 1 && slots[0].(map[string]any)["status"] == "Completed"
	})
	_, err := a.daemon.db.Exec("UPDATE publications SET published=unixepoch()-3700")
	a.must(err)
	unclaimed := func() []map[string]any {
		_, body := a.native(http.MethodGet, "/api/v1/warnings", nil)
		var out []map[string]any
		for _, w := range body["warnings"].([]any) {
			if w := w.(map[string]any); w["code"] == "unclaimed_threshold" {
				out = append(out, w)
			}
		}
		return out
	}
	dismissed := func() (n int) {
		a.must(a.daemon.db.QueryRow("SELECT count(*) FROM runtime_state WHERE key LIKE 'dismissed_warning/%'").Scan(&n))
		return n
	}
	ws := unclaimed()
	if len(ws) != 1 || ws[0]["title"] != "Files not picked up" || ws[0]["key"] == "" || !strings.Contains(ws[0]["message"].(string), "nothing has picked up") {
		t.Fatalf("warnings %+v", ws)
	}
	key, id := ws[0]["key"].(string), int64(ws[0]["job"].(float64))

	// SABnzbd's clear dismisses everything that is active.
	a.sabGet("mode=warnings&name=clear&output=json&apikey=" + a.apiKey)
	if ws := unclaimed(); len(ws) != 0 || dismissed() == 0 {
		t.Fatalf("after clear %+v", ws)
	}
	_, err = a.daemon.db.Exec("DELETE FROM runtime_state WHERE key LIKE 'dismissed_warning/%'")
	a.must(err)

	if code, _ := a.native(http.MethodPost, "/api/v1/warnings/0000/dismiss", nil); code != http.StatusBadRequest {
		t.Fatalf("unknown key answered %d", code)
	}
	if code, body := a.native(http.MethodPost, "/api/v1/warnings/"+key+"/dismiss", nil); code != http.StatusOK {
		t.Fatalf("dismiss %d %+v", code, body)
	}
	if ws := unclaimed(); len(ws) != 0 {
		t.Fatalf("dismissed warning still listed: %+v", ws)
	}
	if strings.Contains(fmt.Sprint(a.sabGet("mode=warnings&output=json&apikey="+a.apiKey)), "picked up") {
		t.Fatal("SAB warnings list a dismissed warning")
	}

	// Picking the job up clears the warning, and its dismissal goes with it.
	if code, body := a.native(http.MethodPost, fmt.Sprintf("/api/v1/history/%d/claim", id), nil); code != http.StatusOK {
		t.Fatalf("claim %d %+v", code, body)
	}
	a.eventually("dismissal pruned", func() bool {
		unclaimed()
		return dismissed() == 0
	})
}
