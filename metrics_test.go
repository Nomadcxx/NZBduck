package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
