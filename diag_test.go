package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
)

func TestConfigExportAndDiagnostics(t *testing.T) {
	a := newAPIEnv(t, true)
	secrets := []string{"notifytoken123", "feedapikey456", "hooksecret789", "archivepw000", "srvpassword", a.apiKey}
	a.must(a.daemon.updateConfig(func(c *config) error {
		c.Passwords = []string{"archivepw000"}
		off := false
		c.Servers = append(c.Servers, serverConfig{Name: "backup", Address: "news.provider.example:563", Username: "srvuser", Password: "srvpassword", Enabled: &off})
		c.Notifications = []notificationConfig{{ID: "n", Name: "N", Type: "gotify", URL: "https://gotify.example", Token: "notifytoken123", Events: []string{"complete"}}}
		c.RSS = []rssConfig{{ID: "f", Name: "F", URL: "https://indexer.example/rss?apikey=feedapikey456"}}
		p := c.Categories["tv"]
		p.PostWebhookURL, p.PostWebhookSecret = "https://hooks.example/x", "hooksecret789"
		if c.Categories == nil {
			c.Categories = map[string]policy{}
		}
		c.Categories["tv"] = p
		return nil
	}))
	get := func(method, path string, body string) (int, string) {
		req, err := http.NewRequest(method, a.ts.URL+path, strings.NewReader(body))
		a.must(err)
		req.Header.Set("X-Api-Key", a.apiKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		a.must(err)
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		a.must(err)
		return resp.StatusCode, string(raw)
	}
	code, plain := get(http.MethodGet, "/api/v1/settings/export", "")
	if code != http.StatusOK || !strings.HasPrefix(plain, "# NZBduck config.toml exported") {
		t.Fatalf("export %d %q", code, plain[:min(80, len(plain))])
	}
	for _, s := range secrets {
		if strings.Contains(plain, s) {
			t.Errorf("plain export leaks %q", s)
		}
	}
	var parsed config
	if err := toml.NewDecoder(bytes.NewReader([]byte(plain))).DisallowUnknownFields().Decode(&parsed); err != nil || len(parsed.RSS) != 1 || parsed.Servers[1].Username != "srvuser" {
		t.Fatalf("export does not parse back: %v %+v", err, parsed.RSS)
	}
	if _, body := get(http.MethodPost, "/api/v1/settings/export", `{}`); strings.Contains(body, "srvpassword") {
		t.Fatal("POST without include_secrets leaked secrets")
	}
	if _, body := get(http.MethodPost, "/api/v1/settings/export", `{"include_secrets":true}`); !strings.Contains(body, "srvpassword") || !strings.Contains(body, "hooksecret789") {
		t.Fatal("secret export lacks secrets")
	}

	vid := a.nntp.post("Secret.Title.S01E01.mkv", []byte("episode"), 7)
	if add := a.sabAddFile(a.apiKey, "Secret.Title.S01E01.nzb", "tv", "0", "<nzb>"+vid+"</nzb>"); add["status"] != true {
		t.Fatalf("addfile: %+v", add)
	}
	a.eventually("job completes", func() bool {
		slots := a.sabGet("mode=history&output=json&apikey=" + a.apiKey)["history"].(map[string]any)["slots"].([]any)
		return len(slots) == 1 && slots[0].(map[string]any)["status"] == "Completed"
	})
	a.daemon.logs.warnf("watch folder: queued job 2 (Secret.Title.S01E01.nzb) via %s", a.nntp.addr)
	code, diag := get(http.MethodGet, "/api/v1/diagnostics", "")
	if code != http.StatusOK {
		t.Fatalf("diagnostics %d", code)
	}
	var report map[string]any
	a.must(json.Unmarshal([]byte(diag), &report))
	if report["schema"].(float64) != float64(len(migrations)) || report["jobs"] == nil {
		t.Fatalf("report %v", report["schema"])
	}
	for _, s := range append(secrets, "Secret.Title", "secret title", a.nntp.addr, "srvuser", "news.provider.example", "backup") {
		if strings.Contains(strings.ToLower(diag), strings.ToLower(s)) {
			t.Errorf("diagnostics leak %q", s)
		}
	}
	if !strings.Contains(diag, "[title]") || !strings.Contains(diag, "server 1") {
		t.Fatal("diagnostics did not mark what they hid")
	}
}
