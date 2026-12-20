package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWarningWebhook(t *testing.T) {
	for _, bad := range []string{"ntfy.sh/topic", "ftp://example.com/x", "http://", "http://host/\n"} {
		if validateConfig(config{Floor: 1, NotifyURL: bad}) == nil {
			t.Fatalf("accepted notify_url %q", bad)
		}
	}
	a := newAPIEnv(t, true)
	var mu sync.Mutex
	var sent []string
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		sent = append(sent, r.Header.Get("Title")+": "+string(body))
		mu.Unlock()
	}))
	defer hook.Close()
	a.must(a.daemon.updateConfig(func(c *config) error { c.NotifyURL = hook.URL + "/topic?auth=secret"; return nil }))
	vid := a.nntp.post("Show.S01E01.mkv", []byte("episode"), 7)
	if add := a.sabAddFile(a.apiKey, "Show.S01E01.nzb", "tv", "0", "<nzb>"+vid+"</nzb>"); add["status"] != true {
		t.Fatalf("addfile: %+v", add)
	}
	a.eventually("job completes", func() bool {
		slots := a.sabGet("mode=history&output=json&apikey=" + a.apiKey)["history"].(map[string]any)["slots"].([]any)
		return len(slots) == 1 && slots[0].(map[string]any)["status"] == "Completed"
	})
	// A move-detecting category warns after an hour unclaimed, not a week.
	_, err := a.daemon.db.Exec("UPDATE publications SET published=unixepoch()-3700")
	a.must(err)
	var logs strings.Builder
	logger := log.New(&logs, "", 0)
	al := &alerter{active: map[string]*alert{}, client: hook.Client()}
	now := time.Now()
	for _, at := range []time.Duration{0, warningSettle, warningSettle + time.Minute} {
		a.daemon.alertWarnings(context.Background(), al, now.Add(at), logger)
		mu.Lock()
		n := len(sent)
		mu.Unlock()
		if want := min(1, int(at/warningSettle)); n != want {
			t.Fatalf("after %v: %d notifications %q, want %d", at, n, sent, want)
		}
	}
	if !strings.HasPrefix(sent[0], "NZBduck warning: Job ") || !strings.Contains(sent[0], "(tv) finished 1 hour ago, but nothing has picked up its") {
		t.Fatalf("notification %q", sent[0])
	}
	// A failed delivery is logged without the URL, which carries a token.
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	a.must(a.daemon.updateConfig(func(c *config) error { c.NotifyURL = down.URL + "/topic?auth=secret"; return nil }))
	al = &alerter{active: map[string]*alert{}, client: down.Client()}
	a.daemon.alertWarnings(context.Background(), al, now, logger)
	a.daemon.alertWarnings(context.Background(), al, now.Add(warningSettle), logger)
	if !strings.Contains(logs.String(), "warning notification failed") || strings.Contains(logs.String(), "secret") {
		t.Fatalf("log %q", logs.String())
	}
}

func TestPrometheusMetricsAlignment(t *testing.T) {
	a := newAPIEnv(t, true)

	// Place an unknown path inside the download root and publish an unclaimed job
	// whose age exceeds warn_days, so metrics & disk report agree on every counter.
	a.must(os.WriteFile(filepath.Join(a.root, "stranger.txt"), []byte("unowned"), 0600))
	vid := a.nntp.post("Show.S01E01.mkv", []byte("episode-video-bytes-for-metrics"), 31)
	add := a.sabAddFile(a.apiKey, "Show.S01E01.nzb", "tv", "0", "<nzb>"+vid+"</nzb>")
	if add["status"] != true {
		t.Fatalf("addfile: %+v", add)
	}
	a.eventually("job completes", func() bool {
		h := a.sabGet("mode=history&output=json&category=tv&apikey=" + a.apiKey)
		slots := h["history"].(map[string]any)["slots"].([]any)
		return len(slots) == 1 && slots[0].(map[string]any)["status"] == "Completed"
	})
	// Age the publication beyond default 7 days so unclaimed_over_threshold fires.
	_, err := a.daemon.db.Exec("UPDATE publications SET published=unixepoch()-10*86400")
	a.must(err)

	rep, warnings, _, _, err := a.daemon.buildDiskReport()
	a.must(err)

	resp, err := http.Get(a.ts.URL + "/metrics")
	a.must(err)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/metrics status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	a.must(err)
	text := string(body)

	// Verify exact alignment between diskReport and Prometheus exposition.
	var tvAlloc int64
	for _, o := range rep.Outputs {
		if o.Category == "tv" {
			tvAlloc = o.Allocated
		}
	}
	if tvAlloc <= 0 {
		t.Fatalf("expected positive tv allocated blocks, got %d", tvAlloc)
	}
	for _, want := range []string{
		"nzbduck_up 1",
		fmt.Sprintf("nzbduck_download_root_allocated_bytes %d", rep.Allocated),
		fmt.Sprintf("nzbduck_download_root_floor_bytes %d", rep.Floor),
		fmt.Sprintf("nzbduck_category_allocated_bytes{category=\"tv\"} %d", tvAlloc),
		`nzbduck_category_unclaimed_jobs{category="tv"} 1`,
		`nzbduck_category_unclaimed_over_threshold_jobs{category="tv"} 1`,
		"nzbduck_unknown_paths_total 1",
		fmt.Sprintf("nzbduck_warnings_total %d", len(warnings)),
		`nzbduck_warnings_by_code{code="unknown_paths"} 1`,
		`nzbduck_warnings_by_code{code="unclaimed_threshold"} 1`,
		`nzbduck_jobs{state="completed"} 1`,
		`nzbduck_provider_bytes_total{server="server-1"}`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing metric line %q in:\n%s", want, text)
		}
	}
}
