package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// native calls the /api/v1 REST API with the full API key.
func (a *apiEnv) native(method, path string, body any) (int, map[string]any) {
	a.t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		a.must(err)
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, a.ts.URL+path, rdr)
	a.must(err)
	req.Header.Set("X-Api-Key", a.apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	a.must(err)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	a.must(err)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func TestParseSpeedLimitArg(t *testing.T) {
	for _, tc := range []struct {
		in      string
		percent bool
		pct     int
		bps     int64
		bad     bool
	}{
		{in: "50%", percent: true, pct: 50},
		{in: "50", percent: true, pct: 50},
		{in: "0", percent: true, pct: 0},
		{in: "100", percent: true, pct: 100},
		{in: "101", bps: 101},
		{in: "25M", bps: 25 << 20},
		{in: "500K", bps: 500 << 10},
		{in: "150%", bad: true},
		{in: "-1", bad: true},
		{in: "fast", bad: true},
		{in: "", bad: true},
	} {
		percent, pct, bps, err := parseSpeedLimitArg(tc.in)
		if tc.bad {
			if err == nil {
				t.Errorf("%q: accepted", tc.in)
			}
			continue
		}
		if err != nil || percent != tc.percent || pct != tc.pct || bps != tc.bps {
			t.Errorf("%q: got percent=%v pct=%d bps=%d err=%v", tc.in, percent, pct, bps, err)
		}
	}
}

func TestEffectiveRateLimit(t *testing.T) {
	pct := func(v int) *int { return &v }
	for _, tc := range []struct {
		rate int64
		pct  *int
		want int64
	}{
		{0, nil, 0},
		{0, pct(50), 0},
		{10 << 20, nil, 10 << 20},
		{10 << 20, pct(50), 5 << 20},
		{10 << 20, pct(100), 10 << 20},
		// Like SABnzbd, 0% lifts the cap.
		{10 << 20, pct(0), 0},
	} {
		if got := (config{RateLimit: tc.rate, RateLimitPercent: tc.pct}).effectiveRateLimit(); got != tc.want {
			t.Errorf("rate %d pct %v: got %d, want %d", tc.rate, tc.pct, got, tc.want)
		}
	}
}

// TestDynamicLimiter proves a speed change reaches a download mid-wait.
func TestDynamicLimiter(t *testing.T) {
	var rate atomic.Int64
	rate.Store(1000)
	l := newDynamicLimiter(rate.Load)
	ctx := context.Background()
	if err := l.wait(ctx, 1000); err != nil {
		t.Fatal(err)
	}
	// The next 1000 bytes are due in a second at 1000 B/s.
	time.AfterFunc(100*time.Millisecond, func() { rate.Store(1 << 30) })
	start := time.Now()
	if err := l.wait(ctx, 1000); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 600*time.Millisecond {
		t.Fatalf("raised limit took %v to apply", elapsed)
	}
	rate.Store(1)
	time.AfterFunc(100*time.Millisecond, func() { rate.Store(0) })
	start = time.Now()
	_ = l.wait(ctx, 1000)
	if err := l.wait(ctx, 1000); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 600*time.Millisecond {
		t.Fatalf("removed limit took %v to apply", elapsed)
	}
}

func TestSchedules(t *testing.T) {
	a := newAPIEnv(t, false)
	code, out := a.native(http.MethodPut, "/api/v1/schedules", map[string]any{"schedules": []map[string]any{
		{"name": "Night pause", "days": []string{"mon"}, "time": "01:30", "action": "pause_all"},
		{"name": "Day cap", "days": []string{"daily", "tue"}, "time": "08:00", "action": "speedlimit", "value": "5M"},
		{"name": "Off", "enabled": false, "days": []string{"daily"}, "time": "08:00", "action": "resume_all"},
	}})
	if code != http.StatusOK {
		t.Fatalf("put: %d %v", code, out)
	}
	list := out["schedules"].([]any)
	if len(list) != 3 {
		t.Fatalf("schedules %v", list)
	}
	cap := list[1].(map[string]any)
	if cap["id"] == "" || len(cap["days"].([]any)) != 1 {
		t.Fatalf("daily not normalised or id missing: %v", cap)
	}

	// 21 Dec 2026 is a Monday.
	monday := time.Date(2026, 12, 21, 1, 30, 20, 0, time.Local)
	if n := a.daemon.evaluateSchedules(monday, nil); n != 1 || !getGlobalPauseOnly(a) {
		t.Fatalf("monday 01:30 fired %d, paused=%v", n, getGlobalPauseOnly(a))
	}
	if n := a.daemon.evaluateSchedules(monday.Add(30*time.Second), nil); n != 0 {
		t.Fatalf("fired %d more times in the same minute", n)
	}
	if n := a.daemon.evaluateSchedules(monday.AddDate(0, 0, 1), nil); n != 0 {
		t.Fatalf("monday-only schedule fired on tuesday")
	}
	// The disabled resume at 08:00 must not run.
	if n := a.daemon.evaluateSchedules(time.Date(2026, 12, 23, 8, 0, 0, 0, time.Local), nil); n != 1 || !getGlobalPauseOnly(a) {
		t.Fatalf("08:00 fired %d, paused=%v", n, getGlobalPauseOnly(a))
	}
	_, cfg := a.daemon.snapshot()
	if cfg.effectiveRateLimit() != 5<<20 || a.daemon.tracker.rateLimitBytes() != 5<<20 {
		t.Fatalf("speed schedule: config %d, live %d", cfg.effectiveRateLimit(), a.daemon.tracker.rateLimitBytes())
	}

	_, out = a.native(http.MethodGet, "/api/v1/schedules", nil)
	for _, s := range out["schedules"].([]any) {
		s := s.(map[string]any)
		want := 1.0
		if s["name"] == "Off" {
			want = 0
		}
		if got := s["stats"].(map[string]any)["run_count"]; got != want {
			t.Errorf("%v ran %v times, want %v", s["name"], got, want)
		}
	}

	code, out = a.native(http.MethodPost, "/api/v1/schedules/"+cap["id"].(string)+"/run", nil)
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("run now: %d %v", code, out)
	}
	for _, bad := range []map[string]any{
		{"name": "x", "days": []string{"mon"}, "time": "8:00", "action": "pause_all"},
		{"name": "x", "days": []string{"someday"}, "time": "08:00", "action": "pause_all"},
		{"name": "x", "days": []string{"mon"}, "time": "08:00", "action": "reboot"},
		{"name": "x", "days": []string{"mon"}, "time": "08:00", "action": "enable_server"},
		{"name": "x", "days": []string{"mon"}, "time": "08:00", "action": "resume_all", "value": "5"},
	} {
		if code, out := a.native(http.MethodPut, "/api/v1/schedules", map[string]any{"schedules": []any{bad}}); code != http.StatusBadRequest {
			t.Errorf("accepted %v: %d %v", bad, code, out)
		}
	}
}

func getGlobalPauseOnly(a *apiEnv) bool {
	paused, _ := getGlobalPause(a.daemon.db)
	return paused
}

func TestSpeedLimitControls(t *testing.T) {
	a := newAPIEnv(t, false)
	effective := func() int64 {
		_, cfg := a.daemon.snapshot()
		if live := a.daemon.tracker.rateLimitBytes(); live != cfg.effectiveRateLimit() {
			t.Fatalf("live limiter %d, config %d", live, cfg.effectiveRateLimit())
		}
		return cfg.effectiveRateLimit()
	}
	if code, _ := a.native(http.MethodPost, "/api/v1/queue/speedlimit", map[string]any{"percent": 50}); code != http.StatusBadRequest {
		t.Fatalf("percentage without a maximum: %d", code)
	}
	if code, _ := a.native(http.MethodPost, "/api/v1/queue/speedlimit", map[string]any{"bytes_per_sec": 10 << 20}); code != http.StatusOK || effective() != 10<<20 {
		t.Fatalf("absolute: %d %d", code, effective())
	}
	if code, _ := a.native(http.MethodPost, "/api/v1/queue/speedlimit", map[string]any{"percent": 50}); code != http.StatusOK || effective() != 5<<20 {
		t.Fatalf("percent: %d %d", code, effective())
	}

	// SABnzbd treats 0-100 as a percentage of the maximum and suffixed values as absolute.
	if r := a.sabGet("mode=config&name=speedlimit&value=25&apikey=" + a.apiKey); r["status"] != true || effective() != (10<<20)/4 {
		t.Fatalf("sab percent: %v %d", r, effective())
	}
	q := a.sabGet("mode=queue&apikey=" + a.apiKey)["queue"].(map[string]any)
	if q["speedlimit"] != "25" || q["speedlimit_abs"] == "" {
		t.Fatalf("sab queue speedlimit %v abs %v", q["speedlimit"], q["speedlimit_abs"])
	}
	if r := a.sabGet("mode=config&name=speedlimit&value=4M&apikey=" + a.apiKey); r["status"] != true || effective() != 4<<20 {
		t.Fatalf("sab absolute: %v %d", r, effective())
	}
	if r := a.sabGet("mode=config&name=speedlimit&value=0&apikey=" + a.apiKey); r["status"] != true || effective() != 0 {
		t.Fatalf("sab unlimited: %v %d", r, effective())
	}
}

func TestEndOfQueueAction(t *testing.T) {
	a := newAPIEnv(t, true)
	if code, _ := a.native(http.MethodPut, "/api/v1/queue/end-action", map[string]any{"action": "shutdown"}); code != http.StatusBadRequest {
		t.Fatalf("accepted unknown action: %d", code)
	}
	if r := a.sabGet("mode=queue&name=change_complete_action&value=pause_all&apikey=" + a.apiKey); r["status"] != true {
		t.Fatalf("sab change_complete_action: %v", r)
	}
	if _, out := a.native(http.MethodGet, "/api/v1/queue", nil); out["end_of_queue_action"] != "pause_queue" {
		t.Fatalf("queue end action %v", out["end_of_queue_action"])
	}
	q := a.sabGet("mode=queue&apikey=" + a.apiKey)["queue"].(map[string]any)
	if q["finishaction"] != "pause_all" {
		t.Fatalf("sab finishaction %v", q["finishaction"])
	}

	// The action runs once when the queue drains, then resets.
	vid := a.nntp.post("Show.S01E01.mkv", []byte("episode-video-data"), 18)
	if r := a.sabAddFile(a.apiKey, "Show.S01E01.nzb", "tv", "0", "<nzb>"+vid+"</nzb>"); r["status"] != true {
		t.Fatalf("addfile: %v", r)
	}
	a.eventually("queue paused by end-of-queue action", func() bool {
		return getGlobalPauseOnly(a) && getEndOfQueueAction(a.daemon.db) == "none"
	})
}
