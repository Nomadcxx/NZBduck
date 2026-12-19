package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNotificationProviderPayloads(t *testing.T) {
	type captured struct {
		Method  string
		Path    string
		Headers http.Header
		Body    string
	}
	var mu sync.Mutex
	var got []captured
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, captured{
			Method:  r.Method,
			Path:    r.URL.RequestURI(),
			Headers: r.Header.Clone(),
			Body:    string(b),
		})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	ev := notifyEvent{
		Type:            "complete",
		Title:           "Download complete: Sample Release",
		Message:         "Sample Release (category: movies, size: 1.5 GiB, duration: 2m 5s, published)",
		Severity:        "success",
		Timestamp:       time.Unix(1766140000, 0).UTC(),
		JobID:           42,
		JobName:         "Sample Release",
		Category:        "movies",
		Bytes:           1610612736,
		DurationSeconds: 125,
		Status:          "published",
	}
	allow := []string{"127.0.0.1"}

	// 1. Webhook
	if err := sendNotification(context.Background(), notificationConfig{
		ID: "wh", Name: "Webhook", Type: "webhook", URL: srv.URL + "/hook", Token: "wh-secret-tok",
	}, ev, allow); err != nil {
		t.Fatalf("webhook: %v", err)
	}
	// 2. ntfy (Bearer)
	if err := sendNotification(context.Background(), notificationConfig{
		ID: "nt1", Name: "ntfy bearer", Type: "ntfy", URL: srv.URL + "/ntfy-topic", Token: "tk_bearer", Priority: "high",
	}, ev, allow); err != nil {
		t.Fatalf("ntfy bearer: %v", err)
	}
	// 3. ntfy (Basic)
	if err := sendNotification(context.Background(), notificationConfig{
		ID: "nt2", Name: "ntfy basic", Type: "ntfy", URL: srv.URL + "/ntfy-basic", UserKey: "duck", Token: "pass123",
	}, ev, allow); err != nil {
		t.Fatalf("ntfy basic: %v", err)
	}
	// 4. Discord
	if err := sendNotification(context.Background(), notificationConfig{
		ID: "dc", Name: "Discord", Type: "discord", URL: srv.URL + "/discord/123/abc",
	}, ev, allow); err != nil {
		t.Fatalf("discord: %v", err)
	}
	// 5. Pushover
	if err := sendNotification(context.Background(), notificationConfig{
		ID: "po", Name: "Pushover", Type: "pushover", URL: srv.URL + "/pushover", Token: "po-app-tok", UserKey: "po-user-key", Priority: "low",
	}, ev, allow); err != nil {
		t.Fatalf("pushover: %v", err)
	}
	// 6. Gotify (auto-appends /message)
	if err := sendNotification(context.Background(), notificationConfig{
		ID: "gt", Name: "Gotify", Type: "gotify", URL: srv.URL + "/gotify-base", Token: "gotify-key-99", Priority: "high",
	}, ev, allow); err != nil {
		t.Fatalf("gotify: %v", err)
	}
	// 7. Telegram
	if err := sendNotification(context.Background(), notificationConfig{
		ID: "tg", Name: "Telegram", Type: "telegram", URL: srv.URL, Token: "123456:BOTSECRET", UserKey: "-100999888", Priority: "low",
	}, ev, allow); err != nil {
		t.Fatalf("telegram: %v", err)
	}
	// 8. Apprise (tag mode)
	if err := sendNotification(context.Background(), notificationConfig{
		ID: "ap1", Name: "Apprise Tag", Type: "apprise", URL: srv.URL + "/notify/key1", Token: "ap-bearer", UserKey: "ops",
	}, ev, allow); err != nil {
		t.Fatalf("apprise tag: %v", err)
	}
	// 9. Apprise (stateless urls mode)
	if err := sendNotification(context.Background(), notificationConfig{
		ID: "ap2", Name: "Apprise URLs", Type: "apprise", URL: srv.URL + "/notify", UserKey: "slack://tokA/tokB/tokC",
	}, ev, allow); err != nil {
		t.Fatalf("apprise urls: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 9 {
		t.Fatalf("captured %d requests, want 9", len(got))
	}

	// Verify Webhook
	var whBody map[string]any
	if err := json.Unmarshal([]byte(got[0].Body), &whBody); err != nil {
		t.Fatalf("webhook json: %v", err)
	}
	if got[0].Headers.Get("Authorization") != "Bearer wh-secret-tok" || whBody["source"] != "nzbduck" || whBody["event"] != "complete" || whBody["category"] != "movies" {
		t.Fatalf("unexpected webhook capture: %+v %+v", got[0].Headers, whBody)
	}

	// Verify ntfy Bearer
	if got[1].Headers.Get("Authorization") != "Bearer tk_bearer" || got[1].Headers.Get("Title") != ev.Title || got[1].Headers.Get("Priority") != "high" || got[1].Headers.Get("Tags") != "white_check_mark" {
		t.Fatalf("unexpected ntfy bearer headers: %+v", got[1].Headers)
	}

	// Verify ntfy Basic
	wantBasic := "Basic " + base64.StdEncoding.EncodeToString([]byte("duck:pass123"))
	if got[2].Headers.Get("Authorization") != wantBasic {
		t.Fatalf("unexpected ntfy basic auth: %q want %q", got[2].Headers.Get("Authorization"), wantBasic)
	}

	// Verify Discord embed
	var dcBody map[string]any
	if err := json.Unmarshal([]byte(got[3].Body), &dcBody); err != nil {
		t.Fatalf("discord json: %v", err)
	}
	embeds := dcBody["embeds"].([]any)
	embed := embeds[0].(map[string]any)
	if dcBody["username"] != "NZBduck" || embed["title"] != ev.Title || int(embed["color"].(float64)) != 0x34D399 {
		t.Fatalf("unexpected discord payload: %+v", dcBody)
	}

	// Verify Pushover form
	form, err := url.ParseQuery(got[4].Body)
	if err != nil {
		t.Fatalf("pushover form: %v", err)
	}
	if form.Get("token") != "po-app-tok" || form.Get("user") != "po-user-key" || form.Get("priority") != "-1" || form.Get("title") != ev.Title {
		t.Fatalf("unexpected pushover form: %+v", form)
	}

	// Verify Gotify
	var gtBody map[string]any
	if err := json.Unmarshal([]byte(got[5].Body), &gtBody); err != nil {
		t.Fatalf("gotify json: %v", err)
	}
	if got[5].Path != "/gotify-base/message" || got[5].Headers.Get("X-Gotify-Key") != "gotify-key-99" || int(gtBody["priority"].(float64)) != 8 {
		t.Fatalf("unexpected gotify capture: path=%s headers=%+v body=%+v", got[5].Path, got[5].Headers, gtBody)
	}

	// Verify Telegram
	var tgBody map[string]any
	if err := json.Unmarshal([]byte(got[6].Body), &tgBody); err != nil {
		t.Fatalf("telegram json: %v", err)
	}
	if got[6].Path != "/bot123456:BOTSECRET/sendMessage" || tgBody["chat_id"] != "-100999888" || tgBody["disable_notification"] != true {
		t.Fatalf("unexpected telegram capture: path=%s body=%+v", got[6].Path, tgBody)
	}

	// Verify Apprise tag mode & stateless URLs mode
	var ap1, ap2 map[string]any
	if err := json.Unmarshal([]byte(got[7].Body), &ap1); err != nil {
		t.Fatalf("apprise1 json: %v", err)
	}
	if got[7].Headers.Get("Authorization") != "Bearer ap-bearer" || ap1["tag"] != "ops" || ap1["type"] != "success" {
		t.Fatalf("unexpected apprise tag payload: %+v", ap1)
	}
	if err := json.Unmarshal([]byte(got[8].Body), &ap2); err != nil {
		t.Fatalf("apprise2 json: %v", err)
	}
	if ap2["urls"] != "slack://tokA/tokB/tokC" || ap2["type"] != "success" {
		t.Fatalf("unexpected apprise urls payload: %+v", ap2)
	}

	// 10. Email (loopback SMTP listener)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	smtpDone := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			smtpDone <- ""
			return
		}
		defer conn.Close()
		rw := bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn))
		writeLine := func(s string) {
			_, _ = rw.WriteString(s + "\r\n")
			_ = rw.Flush()
		}
		writeLine("220 test.local ESMTP")
		var transcript strings.Builder
		inData := false
		for {
			line, err := rw.ReadString('\n')
			if err != nil {
				break
			}
			if inData {
				if line == ".\r\n" {
					inData = false
					writeLine("250 OK")
					continue
				}
				transcript.WriteString(line)
				continue
			}
			cmd := strings.TrimSpace(line)
			upper := strings.ToUpper(cmd)
			switch {
			case strings.HasPrefix(upper, "EHLO"):
				writeLine("250-test.local")
				writeLine("250 OK")
			case strings.HasPrefix(upper, "MAIL FROM:"), strings.HasPrefix(upper, "RCPT TO:"):
				transcript.WriteString(cmd + "\n")
				writeLine("250 OK")
			case upper == "DATA":
				inData = true
				writeLine("354 Start mail input")
			case upper == "QUIT":
				writeLine("221 Bye")
				smtpDone <- transcript.String()
				return
			default:
				writeLine("250 OK")
			}
		}
		smtpDone <- transcript.String()
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	portNum, _ := strconv.Atoi(portStr)
	if err := sendNotification(context.Background(), notificationConfig{
		ID:        "mail1",
		Name:      "Ops Mail",
		Type:      "email",
		SMTPHost:  host,
		SMTPPort:  portNum,
		EmailFrom: "nzbduck@example.org",
		EmailTo:   "ops@example.org, alerts@example.org",
	}, ev, allow); err != nil {
		t.Fatalf("email send: %v", err)
	}
	rawMail := <-smtpDone
	for _, want := range []string{
		"MAIL FROM:<nzbduck@example.org>",
		"RCPT TO:<ops@example.org>",
		"RCPT TO:<alerts@example.org>",
		"Subject: [NZBduck] " + ev.Title,
		"Sample Release",
	} {
		if !strings.Contains(rawMail, want) {
			t.Fatalf("SMTP transcript missing %q:\n%s", want, rawMail)
		}
	}
}

func TestNotificationSSRFValidationAndSecretRedaction(t *testing.T) {
	// SSRF: loopback destination blocked unless allow_private_urls permits it.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	err := sendNotification(context.Background(), notificationConfig{
		ID: "ssrf", Name: "Local", Type: "webhook", URL: srv.URL + "/secret-path?key=TOPSECRET", Token: "SUPERTOKEN",
	}, notifyEvent{Type: "test", Title: "Test", Message: "Hi"}, nil)
	if err == nil || !strings.Contains(err.Error(), "allow_private_urls") {
		t.Fatalf("expected SSRF block error, got: %v", err)
	}
	if strings.Contains(err.Error(), "TOPSECRET") || strings.Contains(err.Error(), "SUPERTOKEN") {
		t.Fatalf("secret leaked in SSRF error: %v", err)
	}

	// Validation rejects CRLF, unsupported types/events, invalid emails, duplicate IDs.
	badConfigs := []config{
		{Floor: 1, Notifications: []notificationConfig{{ID: "a", Name: "Bad\nName", Type: "webhook", URL: "https://example.org/h"}}},
		{Floor: 1, Notifications: []notificationConfig{{ID: "a", Name: "BadType", Type: "carrier_pigeon", URL: "https://example.org/h"}}},
		{Floor: 1, Notifications: []notificationConfig{{ID: "a", Name: "BadEvent", Type: "webhook", URL: "https://example.org/h", Events: []string{"bogus"}}}},
		{Floor: 1, Notifications: []notificationConfig{{ID: "a", Name: "BadEmail", Type: "email", SMTPHost: "smtp.example.org", SMTPPort: 587, EmailFrom: "not-an-email", EmailTo: "a@b.org"}}},
		{Floor: 1, Notifications: []notificationConfig{{ID: "a", Name: "SMTPPassNoUser", Type: "email", SMTPHost: "smtp.example.org", SMTPPort: 587, SMTPPass: "pw", EmailFrom: "a@b.org", EmailTo: "c@d.org"}}},
		{Floor: 1, Notifications: []notificationConfig{
			{ID: "dup", Name: "One", Type: "webhook", URL: "https://example.org/1"},
			{ID: "DUP", Name: "Two", Type: "webhook", URL: "https://example.org/2"},
		}},
	}
	for i, cfg := range badConfigs {
		if validateConfig(cfg) == nil {
			t.Fatalf("bad config %d unexpectedly validated", i)
		}
	}

	// API secret redaction + keep_* preservation + /test endpoint.
	a := newAPIEnv(t, false)
	a.must(a.daemon.updateConfig(func(c *config) error {
		c.AllowPrivateURLs = []string{"127.0.0.1"}
		return nil
	}))

	var mu sync.Mutex
	var hits []string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, r.URL.RequestURI()+"|"+r.Header.Get("Authorization"))
		mu.Unlock()
		if strings.Contains(r.URL.Path, "fail") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	apiDo := func(method, path string, body any) (int, map[string]any, string) {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			a.must(err)
			rdr = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, a.ts.URL+path, rdr)
		a.must(err)
		req.Header.Set("X-Api-Key", a.apiKey)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		a.must(err)
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		a.must(err)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return resp.StatusCode, out, string(raw)
	}

	// Save two channels containing sensitive URLs, tokens, and keys.
	code, _, raw := apiDo(http.MethodPut, "/api/v1/notifications", map[string]any{
		"notifications": []map[string]any{
			{
				"id":      "discord-main",
				"name":    "Discord Homelab",
				"type":    "discord",
				"enabled": true,
				"url":     target.URL + "/webhooks/12345/SUPER_SECRET_WEBHOOK_TOKEN",
				"events":  []string{"complete", "failed"},
			},
			{
				"id":       "po-main",
				"name":     "Pushover Ops",
				"type":     "pushover",
				"enabled":  true,
				"url":      target.URL + "/pushover",
				"token":    "PUSHOVER_APP_SECRET_999",
				"user_key": "PUSHOVER_USER_SECRET_888",
				"events":   []string{"warning"},
			},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("PUT notifications status %d: %s", code, raw)
	}
	for _, secret := range []string{"SUPER_SECRET_WEBHOOK_TOKEN", "PUSHOVER_APP_SECRET_999", "PUSHOVER_USER_SECRET_888"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("PUT response leaked secret %q: %s", secret, raw)
		}
	}

	// GET must never return any secret.
	code, _, rawGet := apiDo(http.MethodGet, "/api/v1/notifications", nil)
	if code != http.StatusOK {
		t.Fatalf("GET notifications status %d: %s", code, rawGet)
	}
	for _, secret := range []string{"SUPER_SECRET_WEBHOOK_TOKEN", "PUSHOVER_APP_SECRET_999", "PUSHOVER_USER_SECRET_888"} {
		if strings.Contains(rawGet, secret) {
			t.Fatalf("GET response leaked secret %q: %s", secret, rawGet)
		}
	}
	if !strings.Contains(rawGet, `"has_url":true`) || !strings.Contains(rawGet, `"has_token":true`) || !strings.Contains(rawGet, `"has_user_key":true`) {
		t.Fatalf("GET response missing secret flags: %s", rawGet)
	}

	// Re-save editing name/events with keep_*=true and blank secrets -> secrets preserved!
	code, _, rawPut2 := apiDo(http.MethodPut, "/api/v1/notifications", map[string]any{
		"notifications": []map[string]any{
			{
				"id":       "discord-main",
				"name":     "Discord Renamed",
				"type":     "discord",
				"enabled":  true,
				"url":      "",
				"keep_url": true,
				"events":   []string{"complete", "failed", "password"},
			},
			{
				"id":            "po-main",
				"name":          "Pushover Ops",
				"type":          "pushover",
				"enabled":       true,
				"url":           "",
				"keep_url":      true,
				"token":         "",
				"keep_token":    true,
				"user_key":      "",
				"keep_user_key": true,
				"events":        []string{"warning"},
			},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("PUT keep_* failed %d: %s", code, rawPut2)
	}

	// Test saved channel by ID alone: hits the preserved secret URL!
	code, testResp, rawTest := apiDo(http.MethodPost, "/api/v1/notifications/test", map[string]any{"id": "discord-main"})
	if code != http.StatusOK || testResp["ok"] != true {
		t.Fatalf("POST test saved channel failed: %d %s", code, rawTest)
	}
	mu.Lock()
	if len(hits) != 1 || !strings.Contains(hits[0], "SUPER_SECRET_WEBHOOK_TOKEN") {
		t.Fatalf("saved URL was not preserved: hits=%v", hits)
	}
	mu.Unlock()

	// Test unsaved failing draft -> returns ok:false without leaking secret token/URL!
	code, failResp, rawFail := apiDo(http.MethodPost, "/api/v1/notifications/test", map[string]any{
		"type":  "webhook",
		"name":  "Failing Hook",
		"url":   target.URL + "/fail?secret=LEAKME_URL",
		"token": "LEAKME_BEARER",
	})
	if code != http.StatusOK || failResp["ok"] != false {
		t.Fatalf("expected ok:false on failing draft, got %d %s", code, rawFail)
	}
	if strings.Contains(rawFail, "LEAKME_URL") || strings.Contains(rawFail, "LEAKME_BEARER") {
		t.Fatalf("test error response leaked secrets: %s", rawFail)
	}
}

func TestNotificationAsyncNonBlockingAndDrop(t *testing.T) {
	oldTimeout := notifyRequestTimeout
	notifyRequestTimeout = 120 * time.Millisecond
	defer func() { notifyRequestTimeout = oldTimeout }()

	unblock := make(chan struct{})
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-unblock:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(unblock)
		slowSrv.Close()
	}()

	cfg := config{
		Floor:            1 << 20,
		AllowPrivateURLs: []string{"127.0.0.1"},
		Notifications: []notificationConfig{
			{
				ID:     "slow",
				Name:   "Slow Hook",
				Type:   "webhook",
				URL:    slowSrv.URL + "/hang",
				Events: []string{"add"},
			},
		},
	}
	var logBuf bytes.Buffer
	n := newNotifier(func() (*os.File, config) { return nil, cfg }, &logBuf)
	defer n.close()

	// Flood more than notifyQueueCap events; emit MUST return immediately without blocking.
	start := time.Now()
	for i := range notifyQueueCap + 20 {
		n.emit(notifyEvent{Type: "add", Title: "Job", Message: strconv.Itoa(i), Severity: "info"})
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("emit blocked for %v on slow endpoint", elapsed)
	}
	if n.droppedCount() == 0 {
		t.Fatalf("expected dropped_events > 0 when saturating queue of cap %d", notifyQueueCap)
	}
}

func TestNotificationEventLifecycle(t *testing.T) {
	a := newAPIEnv(t, true)

	type eventPayload struct {
		Event    string `json:"event"`
		Title    string `json:"title"`
		Message  string `json:"message"`
		JobName  string `json:"job_name"`
		Category string `json:"category"`
		Reason   string `json:"reason"`
		Status   string `json:"status"`
	}
	var mu sync.Mutex
	var allEvents []eventPayload
	var moviesOnly []eventPayload

	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var ev eventPayload
		if err := json.Unmarshal(b, &ev); err == nil {
			mu.Lock()
			if r.URL.Path == "/all" {
				allEvents = append(allEvents, ev)
			} else if r.URL.Path == "/movies" {
				moviesOnly = append(moviesOnly, ev)
			}
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer hook.Close()

	a.must(a.daemon.updateConfig(func(c *config) error {
		c.AllowPrivateURLs = []string{"127.0.0.1"}
		pol := c.rules("movies")
		pol.PasswordHours = 1
		if c.Categories == nil {
			c.Categories = map[string]policy{}
		}
		c.Categories["movies"] = pol
		c.Notifications = []notificationConfig{
			{
				ID:     "all-events",
				Name:   "All Events",
				Type:   "webhook",
				URL:    hook.URL + "/all",
				Events: []string{"add", "complete", "failed", "password", "queue_done", "warning"},
			},
			{
				ID:         "movies-only",
				Name:       "Movies Only",
				Type:       "webhook",
				URL:        hook.URL + "/movies",
				Events:     []string{"complete", "failed"},
				Categories: []string{"movies"},
			},
		}
		return nil
	}))

	hasEvent := func(list *[]eventPayload, evType, cat string) bool {
		mu.Lock()
		defer mu.Unlock()
		for _, e := range *list {
			if e.Event == evType && (cat == "" || e.Category == cat) {
				return true
			}
		}
		return false
	}

	// 1. Add & complete a TV release (includes {{inlinepw}} to prove stripping).
	vid := a.nntp.post("Show.S01E01.mkv", []byte("episode-video-data"), 18)
	add := a.sabAddFile(a.apiKey, "Show.S01E01{{INLINE_SECRET}}.nzb", "tv", "0", "<nzb>"+vid+"</nzb>")
	if add["status"] != true {
		t.Fatalf("addfile: %+v", add)
	}
	a.eventually("add + complete + queue_done notifications delivered", func() bool {
		return hasEvent(&allEvents, "add", "tv") &&
			hasEvent(&allEvents, "complete", "tv") &&
			hasEvent(&allEvents, "queue_done", "")
	})
	mu.Lock()
	for _, e := range allEvents {
		if strings.Contains(e.Title+e.Message+e.JobName, "INLINE_SECRET") {
			t.Fatalf("inline {{password}} leaked in notification: %+v", e)
		}
	}
	if len(moviesOnly) != 0 {
		t.Fatalf("movies-only channel received tv events: %+v", moviesOnly)
	}
	mu.Unlock()

	// 2. Disc image in tv -> failed event.
	badISO := a.nntp.post("Bad.iso", []byte("iso-data"), 8)
	if res := a.sabAddFile(a.apiKey, "BadDisc.S01E02.nzb", "tv", "0", "<nzb>"+badISO+"</nzb>"); res["status"] != true {
		t.Fatalf("addfile iso: %+v", res)
	}
	a.eventually("failed notification delivered", func() bool {
		return hasEvent(&allEvents, "failed", "tv")
	})

	// 3. Encrypted archive in movies (PasswordHours=1) -> password notification.
	dir := t.TempDir()
	a.must(os.WriteFile(filepath.Join(dir, "Film.mkv"), []byte("secret-movie"), 0600))
	a.tool(dir, "7z", "a", "-pmoviepw", "-mhe=on", "locked.7z", "Film.mkv")
	encData := []byte(a.read(filepath.Join(dir, "locked.7z")))
	if res := a.sabAddFile(a.apiKey, "Locked.Film.2026.nzb", "movies", "0", "<nzb>"+a.nntp.post("locked.7z", encData, len(encData))+"</nzb>"); res["status"] != true {
		t.Fatalf("addfile locked: %+v", res)
	}
	a.eventually("password notification delivered", func() bool {
		return hasEvent(&allEvents, "password", "movies")
	})

	// 4. Warning notification honors warningSettle (10m) and updates channel telemetry.
	_, err := a.daemon.db.Exec("UPDATE publications SET published=unixepoch()-3700")
	a.must(err)
	al := &alerter{active: map[string]*alert{}}
	now := time.Now()
	logger := log.New(io.Discard, "", 0)
	a.daemon.alertWarnings(context.Background(), al, now, logger)
	if hasEvent(&allEvents, "warning", "") {
		t.Fatal("warning fired before warningSettle elapsed")
	}
	a.daemon.alertWarnings(context.Background(), al, now.Add(warningSettle), logger)
	if !hasEvent(&allEvents, "warning", "") {
		t.Fatal("warning did not fire after warningSettle")
	}
	st := a.daemon.notifier.telemetry("all-events")
	if st.SentCount < 4 || st.LastSentAt == 0 || st.ErrorCount != 0 {
		t.Fatalf("unexpected channel telemetry: %+v", st)
	}
}

func TestSABImportNotifications(t *testing.T) {
	ini := `
[misc]
api_key = 1234567890abcdef1234567890abcdef
email_server = smtp.example.org:587
email_from = nzbduck@example.org
email_to = ops@example.org
email_account = smtpuser
email_pwd = !!!encoded!!!736d747070617373
email_endjob = 1
email_full = 1

[ntfy]
ntfy_enable = 1
ntfy_server = https://ntfy.example.org
ntfy_topic = my-secret-topic
ntfy_token = tk_ntfy_secret_token
ntfy_prio_complete = 0
ntfy_prio_failed = 1
ntfy_prio_warning = 0
ntfy_prio_startup = -100

[pushover]
pushover_enable = 1
pushover_token = po_app_secret_111
pushover_userkey = po_usr_secret_222
pushover_prio_complete = 0
pushover_prio_failed = 1
pushover_prio_queue_done = 0

[apprise]
apprise_enable = 1
apprise_urls = discord://987654321/DISCORD_SECRET_TOK, https://apprise.example.org/notify/key99
apprise_prio_complete = 0
apprise_prio_failed = 1
`
	parsed, err := parseSABIni(ini)
	if err != nil {
		t.Fatalf("parseSABIni: %v", err)
	}
	if len(parsed.Notifications) != 5 {
		t.Fatalf("got %d imported notifications, want 5: %+v", len(parsed.Notifications), parsed.Notifications)
	}

	// Verify preview JSON NEVER leaks raw secrets!
	b, err := json.Marshal(parsed)
	if err != nil {
		t.Fatal(err)
	}
	previewJSON := string(b)
	for _, secret := range []string{"smtppass", "my-secret-topic", "tk_ntfy_secret_token", "po_app_secret_111", "po_usr_secret_222", "DISCORD_SECRET_TOK", "key99"} {
		if strings.Contains(previewJSON, secret) {
			t.Fatalf("SAB import preview leaked secret %q: %s", secret, previewJSON)
		}
	}

	// Verify Apply persists channels and deduplicates on second apply.
	cfg := config{Floor: 1 << 20}
	if _, _, err := applySABImportConfig(&cfg, parsed, sabImportOptions{ImportNotifications: true}); err != nil {
		t.Fatalf("applySABImportConfig 1: %v", err)
	}
	if len(cfg.Notifications) != 5 {
		t.Fatalf("expected 5 notifications in config, got %d", len(cfg.Notifications))
	}
	if _, _, err := applySABImportConfig(&cfg, parsed, sabImportOptions{ImportNotifications: true}); err != nil {
		t.Fatalf("applySABImportConfig 2: %v", err)
	}
	if len(cfg.Notifications) != 5 {
		t.Fatalf("expected deduplication to keep 5 notifications, got %d", len(cfg.Notifications))
	}
}
