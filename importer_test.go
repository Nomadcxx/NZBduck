package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestImporterReport(t *testing.T) {
	a := newAPIEnv(t, true)
	vid := a.nntp.post("Show.S01E01.mkv", []byte("episode"), 7)
	if add := a.sabAddFile(a.apiKey, "Show.S01E01.nzb", "tv", "0", "<nzb>"+vid+"</nzb>"); add["status"] != true {
		t.Fatalf("addfile: %+v", add)
	}
	var storage string
	a.eventually("job completes", func() bool {
		slots := a.sabGet("mode=history&output=json&apikey=" + a.apiKey)["history"].(map[string]any)["slots"].([]any)
		if len(slots) != 1 || slots[0].(map[string]any)["status"] != "Completed" {
			return false
		}
		storage = slots[0].(map[string]any)["storage"].(string)
		return true
	})
	_, history := a.native(http.MethodGet, "/api/v1/history", nil)
	id := int64(history["items"].([]any)[0].(map[string]any)["id"].(float64))

	report := func(body map[string]any) (int, map[string]any) {
		return a.native(http.MethodPost, "/api/v1/importer-report", body)
	}
	kept := map[string]any{"path": storage + "/Show.S01E01.mkv", "outcome": "kept",
		"message": "existing file has equal or better quality\x07", "source": "Plex2Jellyfin"}
	if code, body := report(kept); code != http.StatusOK || body["recorded"] != true || int64(body["job"].(float64)) != id {
		t.Fatalf("report %d %+v", code, body)
	}
	if code, body := report(kept); code != http.StatusOK || body["recorded"] != false {
		t.Fatalf("a repeated note must not be recorded twice: %d %+v", code, body)
	}
	for _, bad := range []struct {
		body map[string]any
		code int
	}{
		{map[string]any{"path": storage + "-other/x.mkv", "outcome": "kept"}, http.StatusNotFound},
		{map[string]any{"path": "/elsewhere/x.mkv", "outcome": "kept"}, http.StatusNotFound},
		{map[string]any{"path": storage, "outcome": "deleted"}, http.StatusBadRequest},
		{map[string]any{"path": "relative/x.mkv", "outcome": "kept"}, http.StatusBadRequest},
		{map[string]any{"path": storage, "outcome": "kept", "extra": true}, http.StatusBadRequest},
	} {
		if code, body := report(bad.body); code != bad.code {
			t.Fatalf("%+v answered %d %+v, want %d", bad.body, code, body, bad.code)
		}
	}

	note := "Plex2Jellyfin kept it: existing file has equal or better quality"
	_, detail := a.native(http.MethodGet, fmt.Sprintf("/api/v1/history/%d", id), nil)
	if !strings.Contains(fmt.Sprint(detail["attempts"]), note) {
		t.Fatalf("stage log lacks the importer note: %+v", detail["attempts"])
	}

	_, err := a.daemon.db.Exec("UPDATE publications SET published=unixepoch()-3700")
	a.must(err)
	_, body := a.native(http.MethodGet, "/api/v1/warnings", nil)
	var message string
	for _, w := range body["warnings"].([]any) {
		if w := w.(map[string]any); w["code"] == "unclaimed_threshold" {
			message = w["message"].(string)
		}
	}
	if !strings.HasSuffix(message, " "+note+".") {
		t.Fatalf("unclaimed warning should quote the importer: %q", message)
	}

	// The importer discards the download; the note still lands in history.
	discarded := map[string]any{"path": storage, "outcome": "discarded", "message": "identical copy already in library", "source": "Plex2Jellyfin"}
	if code, body := report(discarded); code != http.StatusOK || body["recorded"] != true {
		t.Fatalf("discard report %d %+v", code, body)
	}
}
