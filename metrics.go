package main

import (
	"bytes"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

func init() {
	metricsHandlerHook = servePrometheusMetrics
}

func promEscape(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	return s
}

func servePrometheusMetrics(d *daemon, w http.ResponseWriter, r *http.Request) {
	if !requestDirectLoopback(r) {
		_, cfg := d.snapshot()
		key := extractAPIKeyHeader(r)
		if key == "" {
			key = strings.TrimSpace(r.URL.Query().Get("apikey"))
		}
		ok := matchSecret(key, cfg.APIKey)
		if !ok {
			ok, _ = d.authenticate(r, false, false)
		}
		if !ok {
			writeErr(w, http.StatusUnauthorized, "authentication required")
			return
		}
	}

	rep, warnings, lowSpace, stalled, err := d.buildDiskReport()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	stats, err := d.buildProviderStats()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	snap := d.tracker.snapshot()
	_, cfg := d.snapshot()
	paused, _ := getGlobalPause(d.db)
	pausedPP := getGlobalPausePP(d.db)

	var buf bytes.Buffer
	line := func(format string, args ...any) { fmt.Fprintf(&buf, format+"\n", args...) }
	boolVal := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}

	line("# HELP nzbduck_up Whether NZBduck daemon is running.")
	line("# TYPE nzbduck_up gauge")
	line("nzbduck_up 1")

	line("# HELP nzbduck_uptime_seconds Daemon uptime in seconds.")
	line("# TYPE nzbduck_uptime_seconds gauge")
	line("nzbduck_uptime_seconds %d", snap.UptimeSeconds)

	line("# HELP nzbduck_paused Whether the download queue is globally paused.")
	line("# TYPE nzbduck_paused gauge")
	line("nzbduck_paused %d", boolVal(paused))

	line("# HELP nzbduck_paused_pp Whether post-processing is globally paused.")
	line("# TYPE nzbduck_paused_pp gauge")
	line("nzbduck_paused_pp %d", boolVal(pausedPP))

	line("# HELP nzbduck_low_space_paused Whether admission is paused due to low disk space.")
	line("# TYPE nzbduck_low_space_paused gauge")
	line("nzbduck_low_space_paused %d", boolVal(lowSpace))

	line("# HELP nzbduck_stalled_queue Whether the queue has unfinished work that cannot advance.")
	line("# TYPE nzbduck_stalled_queue gauge")
	line("nzbduck_stalled_queue %d", boolVal(stalled))

	line("# HELP nzbduck_download_speed_bytes_per_second Current download throughput in bytes per second.")
	line("# TYPE nzbduck_download_speed_bytes_per_second gauge")
	line("nzbduck_download_speed_bytes_per_second %.2f", snap.SpeedBPS)

	line("# HELP nzbduck_rate_limit_bytes_per_second Configured global speed limit in bytes per second (0 = unlimited).")
	line("# TYPE nzbduck_rate_limit_bytes_per_second gauge")
	line("nzbduck_rate_limit_bytes_per_second %d", cfg.RateLimit)

	// Job counts by internal state.
	states := []string{"waiting", "held", "checking", "downloading", "verifying", "repairing", "extracting", "publishing", "completed", "claimed", "discarding", "discarded", "failed"}
	counts := map[string]int{}
	if rows, err := d.db.Query("SELECT state, count(*) FROM jobs GROUP BY state"); err == nil {
		for rows.Next() {
			var st string
			var n int
			if rows.Scan(&st, &n) == nil {
				counts[st] = n
			}
		}
		rows.Close()
	}
	line("# HELP nzbduck_jobs Number of jobs in each internal state.")
	line("# TYPE nzbduck_jobs gauge")
	for _, st := range states {
		line(`nzbduck_jobs{state="%s"} %d`, st, counts[st])
	}

	// Per-filesystem accounting matching disk report §4.11.
	devs := make([]string, 0, len(rep.Devices))
	for dev := range rep.Devices {
		devs = append(devs, dev)
	}
	slices.Sort(devs)
	line("# HELP nzbduck_filesystem_available_bytes Available bytes on each managed filesystem.")
	line("# TYPE nzbduck_filesystem_available_bytes gauge")
	for _, dev := range devs {
		line(`nzbduck_filesystem_available_bytes{device="%s"} %d`, promEscape(dev), rep.Devices[dev].Available)
	}
	line("# HELP nzbduck_filesystem_floor_bytes Configured safety floor in bytes on each managed filesystem.")
	line("# TYPE nzbduck_filesystem_floor_bytes gauge")
	for _, dev := range devs {
		line(`nzbduck_filesystem_floor_bytes{device="%s"} %d`, promEscape(dev), rep.Devices[dev].Floor)
	}
	line("# HELP nzbduck_filesystem_reserved_bytes Outstanding future byte reservations on each managed filesystem.")
	line("# TYPE nzbduck_filesystem_reserved_bytes gauge")
	for _, dev := range devs {
		line(`nzbduck_filesystem_reserved_bytes{device="%s"} %d`, promEscape(dev), rep.Devices[dev].Reserved)
	}
	line("# HELP nzbduck_filesystem_allocated_bytes Allocated bytes owned by NZBduck on each managed filesystem (st_blocks).")
	line("# TYPE nzbduck_filesystem_allocated_bytes gauge")
	for _, dev := range devs {
		line(`nzbduck_filesystem_allocated_bytes{device="%s"} %d`, promEscape(dev), rep.Devices[dev].Allocated)
	}
	line("# HELP nzbduck_filesystem_state_headroom_bytes Reserved headroom for SQLite state and WAL on each filesystem.")
	line("# TYPE nzbduck_filesystem_state_headroom_bytes gauge")
	for _, dev := range devs {
		line(`nzbduck_filesystem_state_headroom_bytes{device="%s"} %d`, promEscape(dev), rep.Devices[dev].Headroom)
	}

	line("# HELP nzbduck_download_root_available_bytes Available bytes on the download root.")
	line("# TYPE nzbduck_download_root_available_bytes gauge")
	line("nzbduck_download_root_available_bytes %d", rep.Available)
	line("# HELP nzbduck_download_root_floor_bytes Safety floor in bytes on the download root.")
	line("# TYPE nzbduck_download_root_floor_bytes gauge")
	line("nzbduck_download_root_floor_bytes %d", rep.Floor)
	line("# HELP nzbduck_download_root_reserved_bytes Reserved bytes on the download root.")
	line("# TYPE nzbduck_download_root_reserved_bytes gauge")
	line("nzbduck_download_root_reserved_bytes %d", rep.Reserved)
	line("# HELP nzbduck_download_root_allocated_bytes Allocated bytes on the download root.")
	line("# TYPE nzbduck_download_root_allocated_bytes gauge")
	line("nzbduck_download_root_allocated_bytes %d", rep.Allocated)

	line("# HELP nzbduck_state_available_bytes Available bytes on the state directory filesystem.")
	line("# TYPE nzbduck_state_available_bytes gauge")
	line("nzbduck_state_available_bytes %d", rep.StateAvailable)
	line("# HELP nzbduck_state_headroom_bytes Required headroom bytes for the SQLite state database and WAL.")
	line("# TYPE nzbduck_state_headroom_bytes gauge")
	line("nzbduck_state_headroom_bytes %d", rep.StateHeadroom)

	// Per-category output roots and unclaimed job aging.
	unknownTotal := len(rep.Unknown)
	if len(rep.Outputs) > 0 {
		line("# HELP nzbduck_category_available_bytes Available bytes on each category completion filesystem.")
		line("# TYPE nzbduck_category_available_bytes gauge")
		for _, o := range rep.Outputs {
			line(`nzbduck_category_available_bytes{category="%s"} %d`, promEscape(o.Category), o.Available)
		}
		line("# HELP nzbduck_category_reserved_bytes Reserved destination bytes for each category.")
		line("# TYPE nzbduck_category_reserved_bytes gauge")
		for _, o := range rep.Outputs {
			line(`nzbduck_category_reserved_bytes{category="%s"} %d`, promEscape(o.Category), o.Reserved)
		}
		line("# HELP nzbduck_category_allocated_bytes Allocated output bytes in each category root.")
		line("# TYPE nzbduck_category_allocated_bytes gauge")
		for _, o := range rep.Outputs {
			line(`nzbduck_category_allocated_bytes{category="%s"} %d`, promEscape(o.Category), o.Allocated)
		}
		line("# HELP nzbduck_category_unclaimed_jobs Number of completed unclaimed jobs per category.")
		line("# TYPE nzbduck_category_unclaimed_jobs gauge")
		for _, o := range rep.Outputs {
			unknownTotal += len(o.Unknown)
			unclaimed := 0
			for _, it := range o.Items {
				if it.State == "completed" {
					unclaimed++
				}
			}
			line(`nzbduck_category_unclaimed_jobs{category="%s"} %d`, promEscape(o.Category), unclaimed)
		}
		line("# HELP nzbduck_category_unclaimed_oldest_age_seconds Age in seconds of the oldest unclaimed output per category.")
		line("# TYPE nzbduck_category_unclaimed_oldest_age_seconds gauge")
		for _, o := range rep.Outputs {
			var oldest int64
			for _, it := range o.Items {
				if it.State == "completed" && it.Age > oldest {
					oldest = it.Age
				}
			}
			line(`nzbduck_category_unclaimed_oldest_age_seconds{category="%s"} %d`, promEscape(o.Category), oldest)
		}
		line("# HELP nzbduck_category_unclaimed_over_threshold_jobs Unclaimed jobs exceeding age or size warning threshold per category.")
		line("# TYPE nzbduck_category_unclaimed_over_threshold_jobs gauge")
		for _, o := range rep.Outputs {
			over := 0
			for _, it := range o.Items {
				if strings.HasPrefix(it.Reason, "warning:") {
					over++
				}
			}
			line(`nzbduck_category_unclaimed_over_threshold_jobs{category="%s"} %d`, promEscape(o.Category), over)
		}
	}

	line("# HELP nzbduck_pending_cleanup_total Pending deletions awaiting confirmed disposal.")
	line("# TYPE nzbduck_pending_cleanup_total gauge")
	line("nzbduck_pending_cleanup_total %d", rep.Pending)

	line("# HELP nzbduck_unresolved_files_total Recorded files that are missing or modified and require review.")
	line("# TYPE nzbduck_unresolved_files_total gauge")
	line("nzbduck_unresolved_files_total %d", rep.Unresolved)

	line("# HELP nzbduck_unknown_paths_total Unrecorded paths inside NZBduck roots left untouched.")
	line("# TYPE nzbduck_unknown_paths_total gauge")
	line("nzbduck_unknown_paths_total %d", unknownTotal)

	line("# HELP nzbduck_warnings_total Active operational warnings.")
	line("# TYPE nzbduck_warnings_total gauge")
	line("nzbduck_warnings_total %d", len(warnings))

	warnByCode := map[string]int{}
	for _, wn := range warnings {
		warnByCode[wn.Code]++
	}
	if len(warnByCode) > 0 {
		codes := make([]string, 0, len(warnByCode))
		for c := range warnByCode {
			codes = append(codes, c)
		}
		slices.Sort(codes)
		line("# HELP nzbduck_warnings_by_code Active operational warnings grouped by warning code.")
		line("# TYPE nzbduck_warnings_by_code gauge")
		for _, c := range codes {
			line(`nzbduck_warnings_by_code{code="%s"} %d`, promEscape(c), warnByCode[c])
		}
	}

	// Provider statistics.
	srvNames := make([]string, 0, len(stats.Servers))
	for name := range stats.Servers {
		srvNames = append(srvNames, name)
	}
	slices.Sort(srvNames)
	line("# HELP nzbduck_provider_bytes_total Total bytes downloaded from each NNTP provider.")
	line("# TYPE nzbduck_provider_bytes_total counter")
	for _, name := range srvNames {
		line(`nzbduck_provider_bytes_total{server="%s"} %d`, promEscape(name), stats.Servers[name].Total)
	}
	line("# HELP nzbduck_provider_missing_articles_total Total missing articles reported by each NNTP provider.")
	line("# TYPE nzbduck_provider_missing_articles_total counter")
	for _, name := range srvNames {
		line(`nzbduck_provider_missing_articles_total{server="%s"} %d`, promEscape(name), stats.Servers[name].Missing)
	}
	line("# HELP nzbduck_provider_errors_total Total provider errors encountered per NNTP provider.")
	line("# TYPE nzbduck_provider_errors_total counter")
	for _, name := range srvNames {
		line(`nzbduck_provider_errors_total{server="%s"} %d`, promEscape(name), stats.Servers[name].Errors)
	}

	var disposedTotal int64
	_ = d.db.QueryRow("SELECT coalesce(sum(bytes),0) FROM disposals").Scan(&disposedTotal)
	line("# HELP nzbduck_disposed_bytes_total Total bytes disposed and audited by NZBduck.")
	line("# TYPE nzbduck_disposed_bytes_total counter")
	line("nzbduck_disposed_bytes_total %d", disposedTotal)

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}
