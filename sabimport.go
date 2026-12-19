package main

import (
	"bufio"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
)

type sabImportServer struct {
	Name        string `json:"name"`
	Address     string `json:"address"`
	Username    string `json:"username"`
	Password    string `json:"-"`
	HasPassword bool   `json:"has_password"`
	Connections int    `json:"connections"`
	Backup      bool   `json:"backup"`
	Plaintext   bool   `json:"plaintext"`
	Retention   int    `json:"retention"`
	Enabled     bool   `json:"enabled"`
}

type sabImportCategory struct {
	Name string `json:"name"`
	// Priority is nil when the source sets none, so an existing one stays.
	Priority   *int   `json:"priority,omitempty"`
	IgnoredDir string `json:"ignored_dir,omitempty"`
}

type sabImportNotification struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Type        string   `json:"type"`
	Enabled     bool     `json:"enabled"`
	URL         string   `json:"-"`
	URLMasked   string   `json:"url_masked,omitempty"`
	HasURL      bool     `json:"has_url"`
	Token       string   `json:"-"`
	HasToken    bool     `json:"has_token"`
	UserKey     string   `json:"-"`
	HasUserKey  bool     `json:"has_user_key"`
	SMTPHost    string   `json:"smtp_host,omitempty"`
	SMTPPort    int      `json:"smtp_port,omitempty"`
	SMTPUser    string   `json:"smtp_user,omitempty"`
	SMTPPass    string   `json:"-"`
	HasSMTPPass bool     `json:"has_smtp_pass"`
	EmailFrom   string   `json:"email_from,omitempty"`
	EmailTo     string   `json:"email_to,omitempty"`
	Events      []string `json:"events"`
	Priority    string   `json:"priority,omitempty"`
}

func (n sabImportNotification) config() notificationConfig {
	en := n.Enabled
	return notificationConfig{
		ID:        n.ID,
		Name:      n.Name,
		Type:      n.Type,
		Enabled:   &en,
		URL:       n.URL,
		Token:     n.Token,
		UserKey:   n.UserKey,
		SMTPHost:  n.SMTPHost,
		SMTPPort:  n.SMTPPort,
		SMTPUser:  n.SMTPUser,
		SMTPPass:  n.SMTPPass,
		EmailFrom: n.EmailFrom,
		EmailTo:   n.EmailTo,
		Events:    append([]string(nil), n.Events...),
		Priority:  n.Priority,
	}
}

type sabImportResult struct {
	Servers       []sabImportServer       `json:"servers"`
	Categories    []sabImportCategory     `json:"categories"`
	Notifications []sabImportNotification `json:"notifications,omitempty"`
	HasAPIKey     bool                    `json:"has_api_key"`
	HasNZBKey     bool                    `json:"has_nzb_key"`
	APIKey        string                  `json:"-"`
	NZBKey        string                  `json:"-"`
	Precheck      *bool                   `json:"precheck,omitempty"`
	RateLimit     int64                   `json:"rate_limit_bytes,omitempty"`
	Warnings      []string                `json:"warnings,omitempty"`
}

func validImportedKey(k string) bool {
	if len(k) < 8 || len(k) > 256 {
		return false
	}
	for i := range len(k) {
		if k[i] <= ' ' || k[i] > '~' {
			return false
		}
	}
	return true
}

func decodeSABSecret(raw string) (string, error) {
	if encoded, ok := strings.CutPrefix(raw, "!!!encoded!!!"); ok {
		b, err := hex.DecodeString(encoded)
		if err != nil {
			return "", errors.New("invalid encoded SABnzbd secret")
		}
		var decoded strings.Builder
		for _, ch := range b {
			decoded.WriteRune(rune(ch))
		}
		return decoded.String(), nil
	}
	return raw, nil
}

func sabIniBool(raw string) bool {
	v := strings.TrimSpace(raw)
	return v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
}

func parseSABNotifyEvents(m map[string]string, prefix string) []string {
	type mapping struct {
		key   string
		event string
	}
	checks := []mapping{
		{prefix + "startup", "startup"},
		{prefix + "download", "add"},
		{prefix + "complete", "complete"},
		{prefix + "failed", "failed"},
		{prefix + "queue_done", "queue_done"},
		{prefix + "warning", "warning"},
		{prefix + "error", "warning"},
		{prefix + "disk_full", "warning"},
		{prefix + "pp", "password"},
		{prefix + "other", "password"},
	}
	foundAny := false
	seen := map[string]bool{}
	var events []string
	for _, c := range checks {
		raw, ok := m[c.key]
		if !ok {
			continue
		}
		foundAny = true
		n, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil || n == -100 {
			continue
		}
		if !seen[c.event] {
			seen[c.event] = true
			events = append(events, c.event)
		}
	}
	if !foundAny {
		return []string{"complete", "failed", "password", "warning"}
	}
	return events
}

// parseSABIni parses a SABnzbd sabnzbd.ini file (ConfigObj format).
// It imports servers, category names/priorities, notification channels, and
// optional API keys, and explicitly refuses to adopt SAB's download or
// completion directories.
func parseSABIni(content string) (sabImportResult, error) {
	if len(content) > 2<<20 {
		return sabImportResult{}, errors.New("sabnzbd.ini exceeds 2 MiB")
	}
	var res sabImportResult
	section := ""
	subsection := ""
	servers := map[string]map[string]string{}
	var serverOrder []string
	categories := map[string]map[string]string{}
	var catOrder []string
	misc := map[string]string{}
	ntfySec := map[string]string{}
	pushoverSec := map[string]string{}
	appriseSec := map[string]string{}
	emailSec := map[string]string{}

	sc := bufio.NewScanner(strings.NewReader(content))
	sc.Buffer(make([]byte, 64*1024), 512*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[[[") {
			// Ignore deeper nesting if any.
			continue
		}
		if strings.HasPrefix(line, "[[") && strings.HasSuffix(line, "]]") {
			subsection = strings.TrimSpace(line[2 : len(line)-2])
			switch section {
			case "servers":
				if _, ok := servers[subsection]; !ok {
					servers[subsection] = map[string]string{}
					serverOrder = append(serverOrder, subsection)
				}
			case "categories":
				if _, ok := categories[subsection]; !ok {
					categories[subsection] = map[string]string{}
					catOrder = append(catOrder, subsection)
				}
			}
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			subsection = ""
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		switch section {
		case "misc":
			misc[k] = v
		case "servers":
			if subsection != "" {
				servers[subsection][k] = v
			}
		case "categories":
			if subsection != "" {
				categories[subsection][k] = v
			}
		case "ntfy":
			ntfySec[k] = v
		case "pushover":
			pushoverSec[k] = v
		case "apprise":
			appriseSec[k] = v
		case "email":
			emailSec[k] = v
		}
	}
	if err := sc.Err(); err != nil {
		return res, err
	}

	if k := strings.TrimSpace(misc["api_key"]); k != "" {
		if validImportedKey(k) {
			res.APIKey = k
			res.HasAPIKey = true
		} else {
			res.Warnings = append(res.Warnings, "Ignored invalid SAB api_key (must be 8-256 printable non-whitespace ASCII characters).")
		}
	}
	if k := strings.TrimSpace(misc["nzb_key"]); k != "" {
		if validImportedKey(k) {
			res.NZBKey = k
			res.HasNZBKey = true
		} else {
			res.Warnings = append(res.Warnings, "Ignored invalid SAB nzb_key (must be 8-256 printable non-whitespace ASCII characters).")
		}
	}
	if v, ok := misc["pre_check"]; ok {
		b := sabIniBool(v)
		res.Precheck = &b
	}
	if bw := strings.TrimSpace(misc["bandwidth_max"]); bw != "" {
		if bps, err := parseSpeedValue(bw); err == nil && bps >= 0 {
			res.RateLimit = bps
		}
	}
	for _, dirKey := range []string{"download_dir", "complete_dir", "dirscan_dir"} {
		if v := strings.TrimSpace(misc[dirKey]); v != "" {
			res.Warnings = append(res.Warnings, fmt.Sprintf("Ignored SAB %s (%s): bind empty directories in NZBduck to preserve the disk contract.", dirKey, v))
		}
	}

	for _, key := range serverOrder {
		m := servers[key]
		host := strings.TrimSpace(m["host"])
		if host == "" {
			continue
		}
		port := strings.TrimSpace(m["port"])
		if port == "" {
			if m["ssl"] == "0" {
				port = "119"
			} else {
				port = "563"
			}
		}
		conns, _ := strconv.Atoi(m["connections"])
		if conns <= 0 {
			conns = 4
		}
		if conns > maxConnections {
			res.Warnings = append(res.Warnings, fmt.Sprintf("SABnzbd server capped at %d connections", maxConnections))
			conns = maxConnections
		}
		prio, _ := strconv.Atoi(m["priority"])
		retention, _ := strconv.Atoi(m["retention"])
		if retention < 0 {
			retention = 0
		}
		if retention > 100000 {
			retention = 100000
		}
		ssl := m["ssl"] != "0" && !strings.EqualFold(m["ssl"], "false")
		enabled := m["enable"] != "0" && !strings.EqualFold(m["enable"], "false")
		optional := sabIniBool(m["optional"])
		name := strings.TrimSpace(m["displayname"])
		if name == "" {
			name = strings.TrimSpace(m["name"])
		}
		if name == "" {
			name = key
		}
		user := m["username"]
		pass, err := decodeSABSecret(m["password"])
		if err != nil {
			return res, errors.New("invalid encoded SABnzbd password")
		}
		plaintext := !ssl
		if plaintext && user != "" {
			plaintext = false
			res.Warnings = append(res.Warnings, fmt.Sprintf("Server %q uses credentials without SSL in SAB; NZBduck requires TLS for authenticated servers.", name))
		}
		res.Servers = append(res.Servers, sabImportServer{
			Name:        name,
			Address:     net.JoinHostPort(host, port),
			Username:    user,
			Password:    pass,
			HasPassword: pass != "",
			Connections: conns,
			Backup:      prio > 0 || optional,
			Plaintext:   plaintext,
			Retention:   retention,
			Enabled:     enabled,
		})
	}

	seenCats := map[string]bool{}
	for _, key := range catOrder {
		m := categories[key]
		name := strings.TrimSpace(m["name"])
		if name == "" {
			name = key
		}
		if name == "*" || strings.EqualFold(name, "default") {
			name = "default"
		}
		name = strings.ToLower(name)
		if !categoryName.MatchString(name) {
			res.Warnings = append(res.Warnings, fmt.Sprintf("Skipped category %q: invalid name for NZBduck.", name))
			continue
		}
		if seenCats[name] {
			continue
		}
		seenCats[name] = true
		ignoredDir := strings.TrimSpace(m["dir"])
		if ignoredDir != "" {
			res.Warnings = append(res.Warnings, fmt.Sprintf("Ignored SAB directory %q for category %q: bind a new empty directory in NZBduck.", ignoredDir, name))
		}
		res.Categories = append(res.Categories, sabImportCategory{
			Name:       name,
			Priority:   sabPriorityToInternal(m["priority"]),
			IgnoredDir: ignoredDir,
		})
	}

	takenNotifIDs := map[string]bool{}
	addImportedNotification := func(n sabImportNotification) {
		n.ID = makeNotificationID(n.ID, n.Type, takenNotifIDs)
		if err := validateNotification(len(res.Notifications), n.config()); err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("Skipped SAB %s notification: %v", n.Type, err))
			return
		}
		n.URLMasked = maskNotificationURL(n.URL)
		n.HasURL = n.URL != ""
		n.HasToken = n.Token != ""
		n.HasUserKey = n.UserKey != ""
		n.HasSMTPPass = n.SMTPPass != ""
		res.Notifications = append(res.Notifications, n)
	}

	// [ntfy]
	if len(ntfySec) > 0 {
		server := strings.TrimSpace(ntfySec["ntfy_server"])
		topic := strings.TrimSpace(ntfySec["ntfy_topic"])
		targetURL := server
		if topic != "" {
			if targetURL == "" {
				targetURL = "https://ntfy.sh"
			}
			targetURL = strings.TrimRight(targetURL, "/") + "/" + strings.TrimLeft(topic, "/")
		}
		if targetURL != "" {
			tok := strings.TrimSpace(ntfySec["ntfy_token"])
			user := strings.TrimSpace(ntfySec["ntfy_username"])
			if tok == "" {
				if pass, err := decodeSABSecret(ntfySec["ntfy_password"]); err == nil && pass != "" {
					tok = pass
				}
			} else {
				user = ""
			}
			addImportedNotification(sabImportNotification{
				ID:       "sab-ntfy",
				Name:     "SABnzbd ntfy",
				Type:     "ntfy",
				Enabled:  sabIniBool(ntfySec["ntfy_enable"]),
				URL:      targetURL,
				Token:    tok,
				UserKey:  user,
				Events:   parseSABNotifyEvents(ntfySec, "ntfy_prio_"),
				Priority: "default",
			})
		}
	}

	// [pushover]
	if len(pushoverSec) > 0 {
		tok := strings.TrimSpace(pushoverSec["pushover_token"])
		uk := strings.TrimSpace(pushoverSec["pushover_userkey"])
		if tok != "" && uk != "" {
			addImportedNotification(sabImportNotification{
				ID:       "sab-pushover",
				Name:     "SABnzbd Pushover",
				Type:     "pushover",
				Enabled:  sabIniBool(pushoverSec["pushover_enable"]),
				Token:    tok,
				UserKey:  uk,
				Events:   parseSABNotifyEvents(pushoverSec, "pushover_prio_"),
				Priority: "default",
			})
		} else if sabIniBool(pushoverSec["pushover_enable"]) {
			res.Warnings = append(res.Warnings, "Skipped SAB [pushover] notification: missing pushover_token or pushover_userkey.")
		}
	}

	// [apprise]
	if len(appriseSec) > 0 {
		enabled := sabIniBool(appriseSec["apprise_enable"])
		events := parseSABNotifyEvents(appriseSec, "apprise_prio_")
		serverURL := strings.TrimSpace(appriseSec["apprise_server"])
		if serverURL == "" {
			serverURL = strings.TrimSpace(appriseSec["apprise_url"])
		}
		rawURLs := strings.FieldsFunc(appriseSec["apprise_urls"], func(r rune) bool {
			return r == ',' || r == ' ' || r == '\t' || r == '\n'
		})
		var otherApprise []string
		for _, entry := range rawURLs {
			entry = strings.TrimSpace(entry)
			if entry == "" {
				continue
			}
			lower := strings.ToLower(entry)
			switch {
			case strings.HasPrefix(lower, "discord://"):
				parts := strings.Split(strings.TrimPrefix(entry[len("discord://"):], "/"), "/")
				if len(parts) >= 2 && parts[0] != "" && parts[1] != "" {
					addImportedNotification(sabImportNotification{
						ID:       "sab-discord",
						Name:     "SABnzbd Discord",
						Type:     "discord",
						Enabled:  enabled,
						URL:      "https://discord.com/api/webhooks/" + parts[0] + "/" + parts[1],
						Events:   events,
						Priority: "default",
					})
				} else {
					otherApprise = append(otherApprise, entry)
				}
			case strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://"):
				if serverURL == "" {
					serverURL = entry
				} else {
					otherApprise = append(otherApprise, entry)
				}
			default:
				otherApprise = append(otherApprise, entry)
			}
		}
		if serverURL != "" {
			addImportedNotification(sabImportNotification{
				ID:       "sab-apprise",
				Name:     "SABnzbd Apprise",
				Type:     "apprise",
				Enabled:  enabled,
				URL:      serverURL,
				UserKey:  strings.Join(otherApprise, ","),
				Events:   events,
				Priority: "default",
			})
		} else if len(otherApprise) > 0 {
			res.Warnings = append(res.Warnings, "SABnzbd [apprise] uses local apprise URLs without an HTTP Apprise API server; configure an Apprise API endpoint under Notifications.")
		}
	}

	// Email (from [misc] email_* or optional [email] section)
	emailMerged := map[string]string{}
	for _, k := range []string{"email_server", "email_to", "email_from", "email_account", "email_pwd", "email_endjob", "email_full"} {
		if v, ok := misc[k]; ok && v != "" {
			emailMerged[k] = v
		}
	}
	for k, v := range emailSec {
		if v != "" {
			emailMerged[k] = v
		}
	}
	emailSrv := strings.TrimSpace(emailMerged["email_server"])
	emailFrom := strings.TrimSpace(emailMerged["email_from"])
	emailTo := strings.TrimSpace(emailMerged["email_to"])
	if emailSrv != "" && emailFrom != "" && emailTo != "" {
		smtpHost := emailSrv
		smtpPort := 587
		if h, p, err := net.SplitHostPort(emailSrv); err == nil && h != "" {
			smtpHost = h
			if pn, perr := strconv.Atoi(p); perr == nil && pn > 0 && pn <= 65535 {
				smtpPort = pn
			}
		}
		smtpPass, err := decodeSABSecret(emailMerged["email_pwd"])
		if err != nil {
			res.Warnings = append(res.Warnings, "Skipped SAB email notification: invalid encoded email_pwd.")
		} else {
			endJob := strings.TrimSpace(emailMerged["email_endjob"])
			fullWarn := sabIniBool(emailMerged["email_full"])
			var events []string
			switch endJob {
			case "1":
				events = append(events, "complete", "failed")
			case "2":
				events = append(events, "failed")
			}
			if fullWarn {
				events = append(events, "warning")
			}
			enabled := len(events) > 0
			if len(events) == 0 {
				events = []string{"complete", "failed", "warning"}
			}
			addImportedNotification(sabImportNotification{
				ID:        "sab-email",
				Name:      "SABnzbd Email",
				Type:      "email",
				Enabled:   enabled,
				SMTPHost:  smtpHost,
				SMTPPort:  smtpPort,
				SMTPUser:  strings.TrimSpace(emailMerged["email_account"]),
				SMTPPass:  smtpPass,
				EmailFrom: emailFrom,
				EmailTo:   emailTo,
				Events:    events,
				Priority:  "default",
			})
		}
	}

	if len(res.Servers) == 0 && len(res.Categories) == 0 && len(res.Notifications) == 0 && !res.HasAPIKey && !res.HasNZBKey {
		return res, errors.New("no SABnzbd servers, categories, notifications or API keys found in INI")
	}
	return res, nil
}

// sabPriorityToInternal returns nil for SAB's -100 (use the default).
func sabPriorityToInternal(raw string) *int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n == -100 {
		return nil
	}
	return new(max(-1, min(n, 1)))
}

func parseSpeedValue(raw string) (int64, error) {
	s := strings.TrimSpace(strings.ToUpper(raw))
	if s == "" || s == "0" {
		return 0, nil
	}
	s = strings.TrimSpace(strings.TrimSuffix(s, "/S"))
	s = strings.TrimSpace(strings.TrimSuffix(s, "B"))
	mult := int64(1)
	switch {
	case strings.HasSuffix(s, "G"):
		mult = 1 << 30
		s = strings.TrimSpace(s[:len(s)-1])
	case strings.HasSuffix(s, "M"):
		mult = 1 << 20
		s = strings.TrimSpace(s[:len(s)-1])
	case strings.HasSuffix(s, "K"):
		mult = 1 << 10
		s = strings.TrimSpace(s[:len(s)-1])
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > float64(math.MaxInt64/mult) {
		return 0, errors.New("invalid speed value")
	}
	return int64(f * float64(mult)), nil
}

type sabImportOptions struct {
	ImportServers       bool `json:"import_servers"`
	ReplaceServers      bool `json:"replace_servers"`
	ImportCategories    bool `json:"import_categories"`
	ImportNotifications bool `json:"import_notifications"`
	ImportAPIKey        bool `json:"import_api_key"`
	ImportNZBKey        bool `json:"import_nzb_key"`
	ImportMisc          bool `json:"import_misc"`
}

// applySABImportConfig returns how many servers it added and skipped. A server
// already configured with the same address and username is skipped, since a
// second copy would open more connections than the account allows.
func applySABImportConfig(cfg *config, parsed sabImportResult, opts sabImportOptions) (added, skipped int, err error) {
	next := *cfg
	if next.Categories == nil {
		next.Categories = map[string]policy{}
	} else {
		copied := make(map[string]policy, len(next.Categories))
		for k, v := range next.Categories {
			copied[k] = v
		}
		next.Categories = copied
	}
	if len(next.Notifications) > 0 {
		copied := make([]notificationConfig, len(next.Notifications))
		for i, n := range next.Notifications {
			copied[i] = n.clone()
		}
		next.Notifications = copied
	}
	if opts.ImportServers && len(parsed.Servers) > 0 {
		var servers []serverConfig
		if !opts.ReplaceServers {
			servers = append(servers, next.Servers...)
		}
		identity := func(s serverConfig) string { return strings.ToLower(s.Address) + "\x00" + s.Username }
		seen := map[string]bool{}
		for _, s := range servers {
			seen[identity(s)] = true
		}
		for _, s := range parsed.Servers {
			if seen[identity(s.config())] {
				skipped++
				continue
			}
			seen[identity(s.config())] = true
			servers = append(servers, s.config())
			added++
		}
		next.Servers = servers
	}
	if opts.ImportCategories {
		for _, c := range parsed.Categories {
			pol := next.rules(c.Name)
			if c.Priority != nil {
				pol.Priority = *c.Priority
			}
			next.Categories[c.Name] = pol
		}
	}
	if opts.ImportNotifications && len(parsed.Notifications) > 0 {
		seenID := map[string]bool{}
		seenKey := map[string]bool{}
		notifIdentity := func(n notificationConfig) string {
			return strings.ToLower(n.Type) + "\x00" + strings.ToLower(strings.TrimSpace(n.Name))
		}
		for _, existing := range next.Notifications {
			seenID[strings.ToLower(existing.ID)] = true
			seenKey[notifIdentity(existing)] = true
		}
		for _, imp := range parsed.Notifications {
			nc := imp.config()
			if seenKey[notifIdentity(nc)] {
				continue
			}
			if seenID[strings.ToLower(nc.ID)] {
				nc.ID = makeNotificationID(nc.ID, nc.Type, seenID)
			} else {
				seenID[strings.ToLower(nc.ID)] = true
			}
			seenKey[notifIdentity(nc)] = true
			next.Notifications = append(next.Notifications, nc)
		}
	}
	if opts.ImportAPIKey && parsed.APIKey != "" {
		next.APIKey = parsed.APIKey
	}
	if opts.ImportNZBKey && parsed.NZBKey != "" {
		next.NZBKey = parsed.NZBKey
	}
	if opts.ImportMisc {
		if parsed.Precheck != nil {
			next.Precheck = *parsed.Precheck
		}
		if parsed.RateLimit > 0 {
			next.RateLimit = parsed.RateLimit
		}
	}
	if err = validateConfig(next); err != nil {
		return 0, 0, err
	}
	for i, s := range next.Servers {
		if err = validateServer(i, s); err != nil {
			return 0, 0, err
		}
	}
	*cfg = next
	return added, skipped, nil
}

func applySABImport(state *os.File, cfg *config, parsed sabImportResult, opts sabImportOptions) (added, skipped int, err error) {
	next := *cfg
	if added, skipped, err = applySABImportConfig(&next, parsed, opts); err != nil {
		return 0, 0, err
	}
	if err = saveConfig(state, next); err != nil {
		return 0, 0, err
	}
	*cfg = next
	return added, skipped, nil
}

// NZBGet numbers servers and categories independently. Keep the file order,
// ignore script/control credentials and never translate paths into bindings.
func parseNZBGet(content string) (sabImportResult, error) {
	var res sabImportResult
	if len(content) > 2<<20 {
		return res, errors.New("nzbget.conf exceeds 2 MiB")
	}
	groups := map[string]map[string]string{}
	var order []string
	for line := range strings.Lines(strings.TrimPrefix(content, "\ufeff")) {
		name, val, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || strings.HasPrefix(name, "#") {
			continue
		}
		section, key, ok := strings.Cut(strings.ToLower(strings.TrimSpace(name)), ".")
		if !ok {
			continue
		}
		number, server := strings.CutPrefix(section, "server")
		if !server {
			var category bool
			number, category = strings.CutPrefix(section, "category")
			if !category {
				continue
			}
		}
		id, err := strconv.ParseUint(number, 10, 32)
		if err != nil || id < 1 {
			continue
		}
		if groups[section] == nil {
			order = append(order, section)
			groups[section] = map[string]string{}
		}
		groups[section][key] = strings.TrimSpace(val)
	}
	seen := map[string]bool{}
	for _, section := range order {
		m := groups[section]
		name := m["name"]
		if strings.HasPrefix(section, "category") {
			name = strings.ToLower(name)
			if !categoryName.MatchString(name) || seen[name] {
				res.Warnings = append(res.Warnings, "Skipped invalid or duplicate category "+section)
				continue
			}
			seen[name] = true
			res.Categories = append(res.Categories, sabImportCategory{Name: name})
			continue
		}
		if name == "" {
			name = section
		}
		if m["host"] == "" {
			return res, fmt.Errorf("%s is missing Host", section)
		}
		secure, err := nzbgetBool(m["encryption"], false)
		if err != nil {
			return res, fmt.Errorf("%s has invalid Encryption", section)
		}
		enabled, err := nzbgetBool(m["active"], true)
		if err != nil {
			return res, fmt.Errorf("%s has invalid Active", section)
		}
		if !secure && m["username"] != "" {
			secure = true
			res.Warnings = append(res.Warnings, section+" requires TLS for credentials. Check the port before importing.")
		}
		port := m["port"]
		if port == "" {
			port = "119"
			if secure {
				port = "563"
			}
		}
		conns, err := strconv.Atoi(m["connections"])
		if m["connections"] == "" {
			conns, err = 4, nil
		}
		if err != nil || conns < 1 {
			return res, fmt.Errorf("%s has invalid Connections", section)
		}
		if conns > maxConnections {
			res.Warnings = append(res.Warnings, fmt.Sprintf("%s capped at %d connections", section, maxConnections))
		}
		level, err := strconv.Atoi(m["level"])
		if m["level"] != "" && (err != nil || level < 0) {
			return res, fmt.Errorf("%s has invalid Level", section)
		}
		retention, err := strconv.Atoi(m["retention"])
		if m["retention"] != "" && err != nil {
			return res, fmt.Errorf("%s has invalid Retention", section)
		}
		s := sabImportServer{Name: name, Address: net.JoinHostPort(strings.Trim(m["host"], "[]"), port), Username: m["username"], Password: m["password"], HasPassword: m["password"] != "", Connections: min(conns, maxConnections), Backup: level > 0, Plaintext: !secure, Retention: retention, Enabled: enabled}
		if err := validateServer(len(res.Servers), s.config()); err != nil {
			return res, fmt.Errorf("%s: %w", section, err)
		}
		res.Servers = append(res.Servers, s)
	}
	if len(res.Servers)+len(res.Categories) == 0 {
		return res, errors.New("no NZBGet servers or categories found")
	}
	return res, nil
}

// nzbgetBool accepts NZBGet's yes/no and the common true/false and 1/0.
func nzbgetBool(raw string, def bool) (bool, error) {
	switch strings.ToLower(raw) {
	case "":
		return def, nil
	case "yes", "true", "1":
		return true, nil
	case "no", "false", "0":
		return false, nil
	}
	return false, errors.New("invalid boolean")
}

func (s sabImportServer) config() serverConfig {
	return serverConfig{Name: s.Name, Address: s.Address, Username: s.Username, Password: s.Password, Connections: s.Connections, Backup: s.Backup, Plaintext: s.Plaintext, Retention: s.Retention, Enabled: &s.Enabled}
}
