package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/javi11/nntppool/v5"
	"github.com/pelletier/go-toml/v2"
	"golang.org/x/sys/unix"
)

const (
	defaultListen    = "127.0.0.1:8080"
	maxNotifications = 64
)

var (
	notificationIDRe           = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	supportedNotificationTypes = []string{
		"discord",
		"ntfy",
		"pushover",
		"gotify",
		"telegram",
		"webhook",
		"email",
		"apprise",
	}
	supportedNotificationEvents = []string{
		"startup",
		"add",
		"complete",
		"failed",
		"password",
		"queue_done",
		"warning",
	}
)

type notificationConfig struct {
	ID         string   `toml:"id" json:"id"`
	Name       string   `toml:"name" json:"name"`
	Type       string   `toml:"type" json:"type"`
	Enabled    *bool    `toml:"enabled,omitempty" json:"enabled"`
	URL        string   `toml:"url,omitempty" json:"url,omitempty"`
	Token      string   `toml:"token,omitempty" json:"token,omitempty"`
	UserKey    string   `toml:"user_key,omitempty" json:"user_key,omitempty"`
	SMTPHost   string   `toml:"smtp_host,omitempty" json:"smtp_host,omitempty"`
	SMTPPort   int      `toml:"smtp_port,omitempty" json:"smtp_port,omitempty"`
	SMTPUser   string   `toml:"smtp_user,omitempty" json:"smtp_user,omitempty"`
	SMTPPass   string   `toml:"smtp_pass,omitempty" json:"smtp_pass,omitempty"`
	EmailFrom  string   `toml:"email_from,omitempty" json:"email_from,omitempty"`
	EmailTo    string   `toml:"email_to,omitempty" json:"email_to,omitempty"`
	Events     []string `toml:"events,omitempty" json:"events"`
	Categories []string `toml:"categories,omitempty" json:"categories,omitempty"`
	Priority   string   `toml:"priority,omitempty" json:"priority,omitempty"`
}

func (n notificationConfig) isEnabled() bool {
	return n.Enabled == nil || *n.Enabled
}

func (n notificationConfig) label(idx int) string {
	if s := strings.TrimSpace(n.Name); s != "" {
		return s
	}
	if s := strings.TrimSpace(n.ID); s != "" {
		return s
	}
	return fmt.Sprintf("notification-%d", idx+1)
}

func (n notificationConfig) effectivePriority() string {
	switch strings.ToLower(strings.TrimSpace(n.Priority)) {
	case "low", "high":
		return strings.ToLower(strings.TrimSpace(n.Priority))
	default:
		return "default"
	}
}

func (n notificationConfig) effectiveSMTPPort() int {
	if n.SMTPPort > 0 {
		return n.SMTPPort
	}
	return 587
}

func (n notificationConfig) subscribesEvent(event string) bool {
	event = strings.ToLower(strings.TrimSpace(event))
	for _, e := range n.Events {
		if strings.EqualFold(strings.TrimSpace(e), event) {
			return true
		}
	}
	return false
}

func (n notificationConfig) matchesCategory(cat string) bool {
	if len(n.Categories) == 0 || strings.TrimSpace(cat) == "" {
		return true
	}
	for _, c := range n.Categories {
		if strings.EqualFold(strings.TrimSpace(c), strings.TrimSpace(cat)) {
			return true
		}
	}
	return false
}

func (n notificationConfig) clone() notificationConfig {
	cp := n
	if n.Enabled != nil {
		v := *n.Enabled
		cp.Enabled = &v
	}
	if len(n.Events) > 0 {
		cp.Events = append([]string(nil), n.Events...)
	} else {
		cp.Events = nil
	}
	if len(n.Categories) > 0 {
		cp.Categories = append([]string(nil), n.Categories...)
	} else {
		cp.Categories = nil
	}
	return cp
}

type serverConfig struct {
	Name        string `toml:"name,omitempty" json:"name"`
	Address     string `toml:"address" json:"address"`
	Username    string `toml:"username,omitempty" json:"username"`
	Password    string `toml:"password,omitempty" json:"password,omitempty"`
	Connections int    `toml:"connections,omitempty" json:"connections"`
	Backup      bool   `toml:"backup,omitempty" json:"backup"`
	Plaintext   bool   `toml:"plaintext,omitempty" json:"plaintext"`
	Retention   int    `toml:"retention,omitempty" json:"retention"`
	Enabled     *bool  `toml:"enabled,omitempty" json:"enabled"`
	// Retention (days) keeps older articles off this server while another
	// server of its tier can serve them; nntppool never lets it strand one.
	// Priority orders servers (0-99): the lowest value present is the main
	// tier and the rest are backups, tried in order after a missing article.
	// Unset follows Backup.
	Priority *int `toml:"priority,omitempty" json:"priority"`
	// QuotaBytes caps bytes per cycle. QuotaResetDay (1-31, UTC) starts each
	// monthly cycle; 0 never resets, like a block account. ExpireDate
	// (YYYY-MM-DD) is the last day the account works.
	QuotaBytes    int64  `toml:"quota_bytes,omitempty" json:"quota_bytes"`
	QuotaResetDay int    `toml:"quota_reset_day,omitempty" json:"quota_reset_day"`
	ExpireDate    string `toml:"expire_date,omitempty" json:"expire_date"`
}

func (s serverConfig) priority() int {
	switch {
	case s.Priority != nil:
		return *s.Priority
	case s.Backup:
		return 1
	}
	return 0
}

func (s serverConfig) isEnabled() bool {
	return s.Enabled == nil || *s.Enabled
}

func (s serverConfig) label(idx int) string {
	if strings.TrimSpace(s.Name) != "" {
		return strings.TrimSpace(s.Name)
	}
	return fmt.Sprintf("server-%d", idx+1)
}

type authConfig struct {
	Username      string `toml:"username,omitempty"`
	PasswordHash  string `toml:"password_hash,omitempty"`
	SetupComplete bool   `toml:"setup_complete,omitempty"`
}

type config struct {
	Listen     string            `toml:"listen,omitempty"`
	APIKey     string            `toml:"api_key,omitempty"`
	NZBKey     string            `toml:"nzb_key,omitempty"`
	Categories map[string]policy `toml:"category,omitempty"`
	roots      map[string]*destination
	Floor      int64 `toml:"floor_bytes"`
	Precheck   bool  `toml:"precheck"`
	// RateLimit caps download speed in bytes per second. Zero means none.
	RateLimit        int64 `toml:"rate_limit_bytes"`
	RateLimitPercent *int  `toml:"rate_limit_percent,omitempty"`
	// DuplicateMode handles an NZB whose articles match a queued or recently
	// finished job: "off" (default), "ignore" (refuse it), "pause" or "fail".
	// SmartDuplicateMode does the same for another release of the same
	// episode or movie. It also stops Sonarr and Radarr quality upgrades.
	DuplicateMode       string `toml:"duplicate_mode,omitempty"`
	SmartDuplicateMode  string `toml:"smart_duplicate_mode,omitempty"`
	DuplicateWindowDays *int   `toml:"duplicate_window_days,omitempty"`
	// UnwantedExtensions lists file types a release must not carry.
	// UnwantedMode "reject" (default) fails the job; "delete" drops the files.
	UnwantedExtensions []string `toml:"unwanted_extensions,omitempty"`
	UnwantedMode       string   `toml:"unwanted_mode,omitempty"`
	// IgnoreSamples "delete" drops sample videos even where extras are kept.
	IgnoreSamples string `toml:"ignore_samples,omitempty"`
	// Passwords are tried on encrypted archives before a job holds for one.
	// Like server passwords, the API never returns them.
	Passwords []string `toml:"passwords,omitempty"`
	// History retention hides finished rows older than the days or beyond
	// the newest count. Zero or unset keeps them.
	HistoryRetentionDays  int `toml:"history_retention_days,omitempty"`
	HistoryRetentionCount int `toml:"history_retention_count,omitempty"`
	// RAMCacheBytes caps tmpfs staging for archived downloads. Nil auto-sizes; 0 disables.
	RAMCacheBytes      *int64 `toml:"ram_cache_bytes,omitempty"`
	FailureCap         *int   `toml:"failure_cap,omitempty"`
	FailureWindowHours *int   `toml:"failure_window_hours,omitempty"`
	NZBRetentionDays   *int   `toml:"nzb_retention_days,omitempty"`
	WatchDir           string `toml:"watch_dir,omitempty"`
	WatchCategory      string `toml:"watch_category,omitempty"`
	// WatchIntervalSeconds spaces watch folder scans: 5 to 3600, 0 means 10.
	WatchIntervalSeconds int      `toml:"watch_interval_seconds,omitempty"`
	AllowPrivateURLs     []string `toml:"allow_private_urls,omitempty"`
	// NotifyURL receives each lasting warning as a plain-text POST. It may
	// carry a token, so the API never returns it.
	NotifyURL     string               `toml:"notify_url,omitempty"`
	Notifications []notificationConfig `toml:"notification,omitempty"`
	Schedules     []scheduleConfig     `toml:"schedule,omitempty"`
	RSS           []rssConfig          `toml:"rss,omitempty"`
	Auth          authConfig           `toml:"auth,omitempty"`
	Servers       []serverConfig       `toml:"server,omitempty"`
}

func (cfg config) watchInterval() time.Duration {
	return time.Duration(cmp.Or(cfg.WatchIntervalSeconds, 10)) * time.Second
}

func (cfg config) rateLimitPercent() int {
	if cfg.RateLimit <= 0 {
		return 0
	}
	if cfg.RateLimitPercent == nil {
		return 100
	}
	return max(0, min(100, *cfg.RateLimitPercent))
}

func (cfg config) effectiveRateLimit() int64 {
	if cfg.RateLimit <= 0 {
		return 0
	}
	pct := cfg.rateLimitPercent()
	if pct <= 0 {
		return 0
	}
	if pct >= 100 {
		return cfg.RateLimit
	}
	eff := (cfg.RateLimit * int64(pct)) / 100
	if eff <= 0 {
		return 1
	}
	return eff
}

var extensionName = regexp.MustCompile(`^[A-Za-z0-9]{1,16}$`)

// unwanted returns the unwanted extensions as lowercase ".ext" suffixes.
func (cfg config) unwanted() []string {
	out := make([]string, 0, len(cfg.UnwantedExtensions))
	for _, ext := range cfg.UnwantedExtensions {
		out = append(out, "."+strings.ToLower(strings.TrimPrefix(ext, ".")))
	}
	return out
}

func (cfg config) duplicateMode() string      { return cmp.Or(cfg.DuplicateMode, "off") }
func (cfg config) smartDuplicateMode() string { return cmp.Or(cfg.SmartDuplicateMode, "off") }

// duplicateWindow is how many seconds of finished history duplicate
// detection searches. Zero searches all of it.
func (cfg config) duplicateWindow() int64 {
	if cfg.DuplicateWindowDays == nil {
		return 30 * 86400
	}
	return int64(*cfg.DuplicateWindowDays) * 86400
}

func (cfg config) hasEnabledNotificationEvent(event string) bool {
	for _, n := range cfg.Notifications {
		if n.isEnabled() && n.subscribesEvent(event) {
			return true
		}
	}
	return false
}

func (cfg config) failureCap() int {
	if cfg.FailureCap == nil {
		return failureLimit
	}
	return *cfg.FailureCap
}

func (cfg config) failureWindowSeconds() int64 {
	if cfg.FailureWindowHours == nil {
		return failureWindow
	}
	return int64(*cfg.FailureWindowHours) * 3600
}

func (cfg config) nzbRetentionDays() int {
	if cfg.NZBRetentionDays == nil {
		return 14
	}
	return *cfg.NZBRetentionDays
}

func (cfg config) listenAddr() string {
	if strings.TrimSpace(cfg.Listen) != "" {
		return strings.TrimSpace(cfg.Listen)
	}
	return defaultListen
}

// listenAddrs splits a comma-separated listen setting, such as loopback plus a
// Docker bridge address for containers on this host.
func (cfg config) listenAddrs() []string {
	addrs := strings.Split(cfg.listenAddr(), ",")
	for i := range addrs {
		addrs[i] = strings.TrimSpace(addrs[i])
	}
	return addrs
}

func validateHTTPURL(raw, field string) error {
	if strings.ContainsAny(raw, "\r\n\x00") {
		return fmt.Errorf("%s must be a valid http or https URL", field)
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fmt.Errorf("%s must be a valid http or https URL", field)
	}
	u, err := url.Parse(raw)
	if err != nil || (!strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https")) || strings.TrimSpace(u.Host) == "" {
		return fmt.Errorf("%s must be an http or https URL", field)
	}
	return nil
}

func parseEmailRecipients(raw string) ([]string, error) {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if strings.ContainsAny(part, "\r\n\x00") {
			return nil, errors.New("email recipient contains invalid control characters")
		}
		addr, err := mail.ParseAddress(part)
		if err != nil || strings.TrimSpace(addr.Address) == "" {
			return nil, fmt.Errorf("invalid email recipient %q", part)
		}
		out = append(out, addr.Address)
	}
	if len(out) == 0 {
		return nil, errors.New("at least one valid email_to recipient is required")
	}
	return out, nil
}

func validateNotification(i int, n notificationConfig) error {
	id := strings.TrimSpace(n.ID)
	if !notificationIDRe.MatchString(id) {
		return fmt.Errorf("notification %d: id must match [A-Za-z0-9._-] (1-64 chars)", i+1)
	}
	name := strings.TrimSpace(n.Name)
	if name == "" || len(name) > 120 || strings.ContainsAny(name, "\r\n\x00") {
		return fmt.Errorf("notification %q: name must be 1-120 characters", id)
	}
	typ := strings.ToLower(strings.TrimSpace(n.Type))
	if !slices.Contains(supportedNotificationTypes, typ) {
		return fmt.Errorf("notification %q: unsupported type %q", id, n.Type)
	}
	for _, s := range []string{n.URL, n.Token, n.UserKey, n.SMTPHost, n.SMTPUser, n.SMTPPass, n.EmailFrom, n.EmailTo, n.Priority} {
		if strings.ContainsAny(s, "\r\n\x00") {
			return fmt.Errorf("notification %q: fields must not contain newline or NUL characters", id)
		}
	}
	prio := strings.ToLower(strings.TrimSpace(n.Priority))
	if prio != "" && prio != "default" && prio != "low" && prio != "high" {
		return fmt.Errorf("notification %q: priority must be default, low, or high", id)
	}
	for _, ev := range n.Events {
		if !slices.Contains(supportedNotificationEvents, strings.ToLower(strings.TrimSpace(ev))) {
			return fmt.Errorf("notification %q: unsupported event %q", id, ev)
		}
	}
	for _, cat := range n.Categories {
		if !categoryName.MatchString(strings.ToLower(strings.TrimSpace(cat))) {
			return fmt.Errorf("notification %q: invalid category filter %q", id, cat)
		}
	}
	switch typ {
	case "webhook", "ntfy", "discord", "apprise":
		if err := validateHTTPURL(n.URL, "url"); err != nil {
			return fmt.Errorf("notification %q: %w", id, err)
		}
	case "gotify":
		if err := validateHTTPURL(n.URL, "url"); err != nil {
			return fmt.Errorf("notification %q: %w", id, err)
		}
		if strings.TrimSpace(n.Token) == "" {
			return fmt.Errorf("notification %q: gotify requires an application token", id)
		}
	case "pushover":
		if strings.TrimSpace(n.Token) == "" || strings.TrimSpace(n.UserKey) == "" {
			return fmt.Errorf("notification %q: pushover requires both token and user_key", id)
		}
		if strings.TrimSpace(n.URL) != "" {
			if err := validateHTTPURL(n.URL, "url"); err != nil {
				return fmt.Errorf("notification %q: %w", id, err)
			}
		}
	case "telegram":
		if strings.TrimSpace(n.Token) == "" || strings.TrimSpace(n.UserKey) == "" {
			return fmt.Errorf("notification %q: telegram requires both bot token and chat_id (user_key)", id)
		}
		if strings.ContainsAny(n.Token, "/?# \t") {
			return fmt.Errorf("notification %q: invalid telegram bot token", id)
		}
		if strings.TrimSpace(n.URL) != "" {
			if err := validateHTTPURL(n.URL, "url"); err != nil {
				return fmt.Errorf("notification %q: %w", id, err)
			}
		}
	case "email":
		host := strings.TrimSpace(n.SMTPHost)
		if host == "" || strings.ContainsAny(host, " \t:/") {
			return fmt.Errorf("notification %q: valid smtp_host is required", id)
		}
		if n.SMTPPort < 0 || n.SMTPPort > 65535 {
			return fmt.Errorf("notification %q: smtp_port must be between 1 and 65535", id)
		}
		if n.SMTPPass != "" && strings.TrimSpace(n.SMTPUser) == "" {
			return fmt.Errorf("notification %q: smtp_user is required when smtp_pass is set", id)
		}
		fromAddr, err := mail.ParseAddress(strings.TrimSpace(n.EmailFrom))
		if err != nil || strings.TrimSpace(fromAddr.Address) == "" {
			return fmt.Errorf("notification %q: valid email_from address is required", id)
		}
		if _, err := parseEmailRecipients(n.EmailTo); err != nil {
			return fmt.Errorf("notification %q: %w", id, err)
		}
	}
	return nil
}

func validateConfig(cfg config) error {
	if cfg.Floor <= 0 || cfg.RateLimit < 0 || (cfg.RAMCacheBytes != nil && *cfg.RAMCacheBytes < 0) {
		return errors.New("invalid config.toml (check keys, positive floor_bytes and rate_limit_bytes of 0 or more)")
	}
	if cfg.RateLimitPercent != nil && (*cfg.RateLimitPercent < 0 || *cfg.RateLimitPercent > 100) {
		return errors.New("rate_limit_percent must be between 0 and 100")
	}
	for key, mode := range map[string]string{"duplicate_mode": cfg.DuplicateMode, "smart_duplicate_mode": cfg.SmartDuplicateMode} {
		switch mode {
		case "", "off", "ignore", "pause", "fail":
		default:
			return fmt.Errorf("%s must be off, ignore, pause or fail", key)
		}
	}
	if cfg.DuplicateWindowDays != nil && (*cfg.DuplicateWindowDays < 0 || *cfg.DuplicateWindowDays > 3650) {
		return errors.New("duplicate_window_days must be between 0 and 3650")
	}
	if len(cfg.UnwantedExtensions) > 64 {
		return errors.New("at most 64 unwanted_extensions are allowed")
	}
	for _, ext := range cfg.UnwantedExtensions {
		if !extensionName.MatchString(strings.TrimPrefix(ext, ".")) {
			return fmt.Errorf("unwanted extension %q must be 1-16 letters or digits", ext)
		}
	}
	if cfg.UnwantedMode != "" && cfg.UnwantedMode != "reject" && cfg.UnwantedMode != "delete" {
		return errors.New("unwanted_mode must be reject or delete")
	}
	if cfg.IgnoreSamples != "" && cfg.IgnoreSamples != "off" && cfg.IgnoreSamples != "delete" {
		return errors.New("ignore_samples must be off or delete")
	}
	if len(cfg.Passwords) > 50 {
		return errors.New("at most 50 saved passwords are allowed")
	}
	for _, pw := range cfg.Passwords {
		if pw == "" || !validPassword(pw) {
			return errors.New("saved passwords must be 1-1024 characters without control characters")
		}
	}
	if cfg.HistoryRetentionDays < 0 || cfg.HistoryRetentionDays > 36500 || cfg.HistoryRetentionCount < 0 || cfg.HistoryRetentionCount > 100000 {
		return errors.New("history_retention_days must be 0-36500 and history_retention_count 0-100000")
	}
	if cfg.FailureCap != nil && (*cfg.FailureCap < 0 || *cfg.FailureCap > 100) {
		return errors.New("failure_cap must be between 0 and 100")
	}
	if cfg.FailureWindowHours != nil && (*cfg.FailureWindowHours < 1 || *cfg.FailureWindowHours > 720) {
		return errors.New("failure_window_hours must be between 1 and 720")
	}
	if cfg.NZBRetentionDays != nil && (*cfg.NZBRetentionDays < 0 || *cfg.NZBRetentionDays > 3650) {
		return errors.New("nzb_retention_days must be between 0 and 3650")
	}
	if cfg.WatchCategory != "" && !categoryName.MatchString(cfg.WatchCategory) {
		return errors.New("invalid watch_category")
	}
	for _, addr := range cfg.listenAddrs() {
		host, port, err := net.SplitHostPort(addr)
		p, e := strconv.ParseUint(port, 10, 16)
		if err != nil || e != nil || (host != "" && strings.ContainsAny(host, "\r\n\x00")) || p > 65535 {
			return errors.New("invalid listen address")
		}
	}
	for _, entry := range cfg.AllowPrivateURLs {
		if strings.TrimSpace(entry) == "" || strings.ContainsAny(entry, "\r\n\x00") {
			return errors.New("invalid allow_private_urls entry")
		}
	}
	if cfg.NotifyURL != "" {
		if err := validateHTTPURL(cfg.NotifyURL, "notify_url"); err != nil {
			return err
		}
	}
	if len(cfg.Notifications) > maxNotifications {
		return fmt.Errorf("at most %d notification channels are allowed", maxNotifications)
	}
	seenNotif := map[string]bool{}
	for i, n := range cfg.Notifications {
		if err := validateNotification(i, n); err != nil {
			return err
		}
		key := strings.ToLower(strings.TrimSpace(n.ID))
		if seenNotif[key] {
			return fmt.Errorf("duplicate notification id %q", n.ID)
		}
		seenNotif[key] = true
	}
	if len(cfg.Schedules) > maxSchedules {
		return fmt.Errorf("at most %d schedules are allowed", maxSchedules)
	}
	seenSched := map[string]bool{}
	for i, s := range cfg.Schedules {
		if err := validateSchedule(i, s); err != nil {
			return err
		}
		key := strings.ToLower(strings.TrimSpace(s.ID))
		if seenSched[key] {
			return fmt.Errorf("duplicate schedule id %q", s.ID)
		}
		seenSched[key] = true
	}
	if cfg.WatchIntervalSeconds != 0 && (cfg.WatchIntervalSeconds < 5 || cfg.WatchIntervalSeconds > 3600) {
		return errors.New("watch_interval_seconds must be 5-3600")
	}
	if len(cfg.RSS) > maxFeeds {
		return fmt.Errorf("at most %d feeds are allowed", maxFeeds)
	}
	seenFeed := map[string]bool{}
	for i, f := range cfg.RSS {
		if err := validateRSS(i, f); err != nil {
			return err
		}
		key := strings.ToLower(strings.TrimSpace(f.ID))
		if seenFeed[key] {
			return fmt.Errorf("duplicate feed id %q", f.ID)
		}
		seenFeed[key] = true
	}
	for name, p := range cfg.Categories {
		if !categoryName.MatchString(name) || p.WarnDays < 0 || p.WarnDays > 36500 || p.ExpireDays < 0 || p.ExpireDays > 36500 ||
			p.WarnBytes < 0 || p.PasswordHours < 0 || p.PasswordHours > 720 || p.Priority < -1 || p.Priority > 1 ||
			p.PPMode != nil && (*p.PPMode < 0 || *p.PPMode > 3) {
			return errors.New("invalid category policy")
		}
		if p.Library != "" && (!filepath.IsAbs(p.Library) || filepath.Clean(p.Library) != p.Library || strings.ContainsAny(p.Library, "\r\n\x00")) {
			return errors.New("category library must be a clean absolute path")
		}
		if p.PostWebhookURL != "" {
			u, err := url.Parse(p.PostWebhookURL)
			if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || len(p.PostWebhookURL) > 2048 || strings.ContainsAny(p.PostWebhookURL, "\r\n\x00 ") {
				return fmt.Errorf("category %s: post-publish webhook must be an http or https address", name)
			}
		}
		if len(p.PostWebhookSecret) > 256 || strings.ContainsAny(p.PostWebhookSecret, "\r\n\x00") {
			return fmt.Errorf("category %s: webhook secret must be at most 256 characters", name)
		}
		if p.Content != "" && p.Content != "any" && p.Content != "video" && p.Content != "audio" {
			return errors.New("category content must be any, video, or audio")
		}
	}
	return nil
}

// maxConnections matches what large provider plans allow; SABnzbd setups use 200.
const maxConnections = 500

func validateServer(i int, s serverConfig) error {
	host, port, err := net.SplitHostPort(s.Address)
	p, e := strconv.ParseUint(port, 10, 16)
	if err != nil || host == "" || e != nil || p == 0 || s.Connections < 0 || s.Connections > maxConnections ||
		s.Retention < 0 || s.Retention > 100000 || s.Priority != nil && (*s.Priority < 0 || *s.Priority > 99) ||
		s.QuotaBytes < 0 || s.QuotaResetDay < 0 || s.QuotaResetDay > 31 ||
		strings.ContainsAny(s.Name+s.Username+s.Password, "\r\n\x00") || (s.Username == "") != (s.Password == "") {
		return fmt.Errorf("invalid server %d in config.toml", i+1)
	}
	if s.Plaintext && s.Username != "" {
		return errors.New("credentials require TLS")
	}
	if s.ExpireDate != "" {
		if _, err := time.Parse(time.DateOnly, s.ExpireDate); err != nil {
			return fmt.Errorf("server %d: expire_date must be YYYY-MM-DD", i+1)
		}
	}
	return nil
}

func loadConfig(state *os.File) (config, error) {
	cfg := config{Floor: 1 << 30, Precheck: true}
	f, err := openChild(state, "config.toml", unix.O_RDONLY, 0)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return cfg, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 1<<20 {
		return cfg, errors.New("config.toml must be a private regular file (0600) under 1 MiB")
	}
	if err := toml.NewDecoder(f).DisallowUnknownFields().Decode(&cfg); err != nil {
		return cfg, errors.New("invalid config.toml (check keys, positive floor_bytes and rate_limit_bytes of 0 or more)")
	}
	if err := validateConfig(cfg); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// saveConfig writes config.toml atomically inside state with mode 0600.
func saveConfig(state *os.File, cfg config) error {
	if err := validateConfig(cfg); err != nil {
		return err
	}
	for i, s := range cfg.Servers {
		if err := validateServer(i, s); err != nil {
			return err
		}
	}
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(cfg); err != nil {
		return err
	}
	if buf.Len() > 1<<20 {
		return errors.New("config.toml exceeds 1 MiB")
	}
	tmpName := ".config.toml." + rand.Text()
	f, err := openChild(state, tmpName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, werr := f.Write(buf.Bytes())
	serr := f.Sync()
	cerr := f.Close()
	if err = errors.Join(werr, serr, cerr); err != nil {
		unix.Unlinkat(int(state.Fd()), tmpName, 0)
		return err
	}
	if err = unix.Renameat(int(state.Fd()), tmpName, int(state.Fd()), "config.toml"); err != nil {
		unix.Unlinkat(int(state.Fd()), tmpName, 0)
		return err
	}
	return state.Sync()
}

func randomHexKey(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func ensureAPIKeys(state *os.File, cfg *config) (bool, error) {
	changed := false
	if cfg.APIKey == "" {
		cfg.APIKey = randomHexKey(16)
		changed = true
	}
	if cfg.NZBKey == "" {
		cfg.NZBKey = randomHexKey(16)
		changed = true
	}
	if changed {
		if err := saveConfig(state, *cfg); err != nil {
			return false, err
		}
	}
	return changed, nil
}

const pbkdf2Iterations = 600000

func hashPassword(password string) (string, error) {
	if len(password) < 8 || len(password) > 1024 {
		return "", errors.New("password must be between 8 and 1024 characters")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha256.New, password, salt, pbkdf2Iterations, 32)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", pbkdf2Iterations, hex.EncodeToString(salt), hex.EncodeToString(key)), nil
}

func verifyPassword(encoded, password string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return false
	}
	iters, err := strconv.Atoi(parts[1])
	if err != nil || iters < 10000 || iters > 2000000 {
		return false
	}
	salt, err := hex.DecodeString(parts[2])
	if err != nil || len(salt) == 0 {
		return false
	}
	want, err := hex.DecodeString(parts[3])
	if err != nil || len(want) == 0 {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, iters, len(want))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}

// cleanJobName strips {{password}} suffixes and trims whitespace so secrets
// embedded in NZB filenames never appear in responses or logs.
func cleanJobName(name string) string {
	clean, _, _ := strings.Cut(name, "{{")
	clean = strings.TrimSpace(clean)
	if clean == "" {
		return "unnamed"
	}
	return clean
}

// cleanDisplayTitle strips {{password}} and any trailing .nzb suffix.
func cleanDisplayTitle(name string) string {
	clean := cleanJobName(name)
	if len(clean) > 4 && strings.EqualFold(clean[len(clean)-4:], ".nzb") {
		clean = strings.TrimSpace(clean[:len(clean)-4])
	}
	if clean == "" {
		return "unnamed"
	}
	return clean
}

// testServerConnection verifies connectivity, TLS and authentication for one
// NNTP server without storing or mutating queue state.
func testServerConnection(ctx context.Context, s serverConfig) (time.Duration, error) {
	if err := validateServer(0, s); err != nil {
		return 0, err
	}
	host, _, _ := net.SplitHostPort(s.Address)
	p := nntppool.Provider{
		Name:        s.label(0),
		Host:        s.Address,
		Connections: 1,
		SkipPing:    false,
		Auth:        nntppool.Auth{Username: s.Username, Password: s.Password},
	}
	if !s.Plaintext {
		p.TLSConfig = &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	}
	start := time.Now()
	tctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	c, err := nntppool.NewClient(tctx, []nntppool.Provider{p})
	if err != nil {
		return time.Since(start), providerError("NNTP connection failed", err)
	}
	defer c.Close()
	// Exercise an authenticated round-trip using a synthetic STAT probe.
	_, err = c.Exists(tctx, nntppool.Req{MessageID: "nzbduck-probe@invalid.example"})
	if err != nil && !errors.Is(err, nntppool.ErrArticleNotFound) {
		return time.Since(start), providerError("NNTP probe failed", err)
	}
	return time.Since(start), nil
}

func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	host = strings.TrimSpace(host)
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
