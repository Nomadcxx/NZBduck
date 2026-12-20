package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPostPublishWebhook(t *testing.T) {
	a := newAPIEnv(t, true)
	type delivery struct {
		sig, event string
		body       []byte
	}
	got := make(chan delivery, 4)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got <- delivery{r.Header.Get("X-NZBduck-Signature"), r.Header.Get("X-NZBduck-Event"), body}
	}))
	defer hook.Close()
	a.must(a.daemon.updateConfig(func(c *config) error { c.AllowPrivateURLs = []string{"127.0.0.1"}; return nil }))
	put := func(body map[string]any) map[string]any {
		code, resp := a.native(http.MethodPut, "/api/v1/categories/tv", body)
		if code != http.StatusOK {
			t.Fatalf("put %d %+v", code, resp)
		}
		for _, c := range resp["categories"].([]any) {
			if c := c.(map[string]any); c["name"] == "tv" {
				return c
			}
		}
		t.Fatal("no tv category")
		return nil
	}
	tv := put(map[string]any{"video_only": true, "post_webhook_url": hook.URL + "/plex?token=hooktoken", "post_webhook_secret": "s3cret"})
	if s := fmt.Sprint(tv); strings.Contains(s, "hooktoken") || strings.Contains(s, "s3cret") {
		t.Fatalf("category view leaks the webhook: %s", s)
	}
	if wh := tv["webhook"].(map[string]any); wh["url_masked"] != hook.URL+"/•••" || wh["has_secret"] != true {
		t.Fatalf("webhook view %+v", wh)
	}
	// Saving the policy without webhook fields keeps the webhook.
	put(map[string]any{"video_only": true})

	vid := a.nntp.post("Show.S01E01.mkv", []byte("episode"), 7)
	if add := a.sabAddFile(a.apiKey, "Show.S01E01.nzb", "tv", "0", "<nzb>"+vid+"</nzb>"); add["status"] != true {
		t.Fatalf("addfile: %+v", add)
	}
	var d delivery
	select {
	case d = <-got:
	case <-time.After(15 * time.Second):
		t.Fatal("no webhook delivery")
	}
	var ev publishedEvent
	a.must(json.Unmarshal(d.body, &ev))
	if d.event != "published" || d.sig != webhookSignature("s3cret", d.body) || !strings.HasPrefix(d.sig, "sha256=") {
		t.Fatalf("headers %q %q", d.event, d.sig)
	}
	if ev.Event != "published" || ev.Category != "tv" || ev.JobID == 0 || ev.Title != "Show.S01E01" || ev.OutputPath == "" ||
		len(ev.Files) != 1 || ev.Files[0] != "Show.S01E01.mkv" || ev.PublishedAt == 0 {
		t.Fatalf("event %+v", ev)
	}
	if strings.Contains(fmt.Sprint(a.daemon.logs.list(1000, "")), "hooktoken") {
		t.Fatal("log leaks the webhook URL")
	}

	// An empty URL removes the webhook and its secret.
	put(map[string]any{"video_only": true, "post_webhook_url": ""})
	if _, cfg := a.daemon.snapshot(); cfg.Categories["tv"].PostWebhookURL != "" || cfg.Categories["tv"].PostWebhookSecret != "" {
		t.Fatalf("webhook kept: %+v", cfg.Categories["tv"])
	}
	if validateConfig(config{Floor: 1, Categories: map[string]policy{"tv": {PostWebhookURL: "file:///etc/passwd"}}}) == nil {
		t.Fatal("accepted a file URL")
	}
}
