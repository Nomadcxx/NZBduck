package main

import (
	"bytes"
	"fmt"
	"maps"
	"net"
	"net/http"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

// scrubbedConfig is cfg with every credential and secret URL blanked.
func scrubbedConfig(cfg config) config {
	c := cfg
	c.APIKey, c.NZBKey, c.NotifyURL, c.Passwords = "", "", "", nil
	c.Auth.PasswordHash = ""
	c.Servers = slices.Clone(cfg.Servers)
	for i := range c.Servers {
		c.Servers[i].Password = ""
	}
	c.Notifications = slices.Clone(cfg.Notifications)
	for i := range c.Notifications {
		n := &c.Notifications[i]
		n.URL, n.Token, n.SMTPPass = "", "", ""
		if isSecretUserKey(n.Type) {
			n.UserKey = ""
		}
	}
	c.RSS = slices.Clone(cfg.RSS)
	for i := range c.RSS {
		c.RSS[i].URL = ""
	}
	c.Categories = maps.Clone(cfg.Categories)
	for name, p := range c.Categories {
		p.PostWebhookURL, p.PostWebhookSecret = "", ""
		c.Categories[name] = p
	}
	return c
}

func (d *daemon) writeConfigExport(w http.ResponseWriter, withSecrets bool) {
	_, cfg := d.snapshot()
	note := "secrets removed: re-enter keys, passwords and secret URLs after restoring"
	if !withSecrets {
		cfg = scrubbedConfig(cfg)
	} else {
		note = "CONTAINS SECRETS: API keys, passwords and secret URLs. Store it privately"
	}
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "# NZBduck config.toml exported %s\n# %s\n", time.Now().Format(time.RFC3339), note)
	if err := toml.NewEncoder(&buf).Encode(cfg); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/toml; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="nzbduck-config.toml"`)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(buf.Bytes())
}

// handleAPIConfigExport downloads config.toml without secrets.
func (d *daemon) handleAPIConfigExport(w http.ResponseWriter, r *http.Request) {
	d.writeConfigExport(w, false)
}

// handleAPIConfigExportSecrets downloads config.toml with its secrets. It
// takes a POST, so a browser session also needs the CSRF token, and the
// body must ask for secrets explicitly.
func (d *daemon) handleAPIConfigExportSecrets(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IncludeSecrets bool `json:"include_secrets"`
	}
	if err := decodeJSON(r, &req, 1<<10); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	d.writeConfigExport(w, req.IncludeSecrets)
}

// diagScrubber hides what a shared diagnostics file must not carry: job
// and feed titles, and server labels, hosts and usernames. Secrets never
// reach it, since the log buffer and scrubbedConfig remove them first.
func (d *daemon) diagScrubber(cfg config) *strings.Replacer {
	var pairs []string
	add := func(s, with string) {
		if len(strings.TrimSpace(s)) >= 3 {
			pairs = append(pairs, s, with)
		}
	}
	for i, s := range cfg.Servers {
		label := fmt.Sprintf("server %d", i+1)
		host, _, _ := net.SplitHostPort(s.Address)
		add(s.Address, label)
		add(host, label)
		add(s.label(i), label)
		add(s.Username, "[username]")
	}
	if rows, err := d.db.Query("SELECT name FROM jobs ORDER BY id DESC LIMIT 5000"); err == nil {
		for rows.Next() {
			var name string
			if rows.Scan(&name) == nil {
				add(name, "[title]")
				add(cleanJobName(name), "[title]")
				add(cleanDisplayTitle(name), "[title]")
				add(mediaKey(name), "[title]")
			}
		}
		rows.Close()
	}
	if rows, err := d.db.Query("SELECT title FROM rss_seen ORDER BY seen_at DESC LIMIT 5000"); err == nil {
		for rows.Next() {
			var title string
			if rows.Scan(&title) == nil {
				add(title, "[title]")
			}
		}
		rows.Close()
	}
	// Longer names first, so a title never leaves a fragment of a longer one.
	type pair struct{ from, to string }
	var list []pair
	for i := 0; i < len(pairs); i += 2 {
		list = append(list, pair{pairs[i], pairs[i+1]})
	}
	slices.SortFunc(list, func(a, b pair) int { return len(b.from) - len(a.from) })
	pairs = pairs[:0]
	for _, p := range list {
		pairs = append(pairs, p.from, p.to)
	}
	return strings.NewReplacer(pairs...)
}

// handleAPIDiagnostics downloads a JSON report for troubleshooting that is
// safe to share: no secrets, titles, server hosts or usernames.
func (d *daemon) handleAPIDiagnostics(w http.ResponseWriter, r *http.Request) {
	_, cfg := d.snapshot()
	scrub := d.diagScrubber(cfg)
	revision, modified := "unknown", false
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			switch s.Key {
			case "vcs.revision":
				revision = s.Value
			case "vcs.modified":
				modified = s.Value == "true"
			}
		}
	}
	var schema int
	_ = d.db.QueryRow("PRAGMA user_version").Scan(&schema)
	states := map[string]int{}
	if rows, err := d.db.Query("SELECT state,count(*) FROM jobs GROUP BY state"); err == nil {
		for rows.Next() {
			var s string
			var n int
			if rows.Scan(&s, &n) == nil {
				states[s] = n
			}
		}
		rows.Close()
	}
	type failedJob struct {
		Job    int64  `json:"job"`
		At     int64  `json:"completed_at"`
		Reason string `json:"reason"`
	}
	var failures []failedJob
	if rows, err := d.db.Query(`SELECT j.id,coalesce(a.ended_at,0),j.reason FROM jobs j LEFT JOIN attempts a ON a.id=j.attempt
		WHERE j.state='failed' ORDER BY j.id DESC LIMIT 25`); err == nil {
		for rows.Next() {
			var f failedJob
			if rows.Scan(&f.Job, &f.At, &f.Reason) == nil {
				f.Reason = scrub.Replace(f.Reason)
				failures = append(failures, f)
			}
		}
		rows.Close()
	}
	servers := make([]map[string]any, 0, len(cfg.Servers))
	for i, s := range cfg.Servers {
		servers = append(servers, map[string]any{
			"server": i + 1, "enabled": s.isEnabled(), "connections": s.Connections, "tls": !s.Plaintext,
			"priority": s.priority(), "retention_days": s.Retention, "quota_bytes": s.QuotaBytes,
			"has_username": s.Username != "", "has_password": s.Password != "",
		})
	}
	cats := map[string]any{}
	for _, name := range slices.Sorted(maps.Keys(cfg.Categories)) {
		p := cfg.rules(name)
		cats[name] = map[string]any{
			"bound": cfg.roots[name] != nil, "content": p.Content, "pp_mode": p.PPMode, "library": p.Library != "",
			"webhook": p.PostWebhookURL != "", "priority": p.Priority,
		}
	}
	rep, warnings, lowSpace, stalled, _ := d.buildDiskReport()
	for i := range warnings {
		warnings[i].Message = scrub.Replace(warnings[i].Message)
	}
	logs := d.logs.list(400, "")
	for i := range logs {
		logs[i].Message = scrub.Replace(logs[i].Message)
	}
	snap := d.tracker.snapshot()
	report := map[string]any{
		"generated_at": time.Now().Unix(),
		"build":        map[string]any{"revision": revision, "modified": modified, "go": runtime.Version(), "os": runtime.GOOS, "arch": runtime.GOARCH},
		"schema":       schema,
		"uptime":       snap.UptimeSeconds,
		"settings": map[string]any{
			"precheck": cfg.Precheck, "rate_limit_bytes": cfg.RateLimit, "rate_limit_percent": cfg.rateLimitPercent(),
			"floor_bytes": cfg.Floor, "duplicate_mode": cfg.duplicateMode(), "smart_duplicate_mode": cfg.smartDuplicateMode(),
			"watch_folder": cfg.WatchDir != "", "notifications": len(cfg.Notifications), "schedules": len(cfg.Schedules), "rss_feeds": len(cfg.RSS),
			"ram_cache_bytes": cfg.RAMCacheBytes, "failure_cap": cfg.failureCap(),
		},
		"servers":         servers,
		"categories":      cats,
		"jobs":            states,
		"recent_failures": failures,
		"warnings":        warnings,
		"low_space":       lowSpace,
		"stalled":         stalled,
		"disk": map[string]any{
			"available": rep.Available, "floor": rep.Floor, "reserved": rep.Reserved, "allocated": rep.Allocated,
			"unresolved": rep.Unresolved, "pending_cleanup": rep.Pending, "tool_errors": rep.ToolErrors,
		},
		"logs": logs,
	}
	w.Header().Set("Content-Disposition", `attachment; filename="nzbduck-diagnostics.json"`)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, report)
}
