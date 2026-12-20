package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

func init() {
	sdNotifyHook = sendSDNotify
	startSystemdNotifyHook = runSystemdNotify
}

// sendSDNotify sends a systemd sd_notify datagram over NOTIFY_SOCKET without
// external dependencies. Supports filesystem paths and Linux @abstract sockets.
func sendSDNotify(state string) {
	sock := os.Getenv("NOTIFY_SOCKET")
	if sock == "" || state == "" {
		return
	}
	if strings.HasPrefix(sock, "@") {
		sock = "\x00" + sock[1:]
	}
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: sock, Net: "unixgram"})
	if err != nil {
		return
	}
	defer conn.Close()
	_, _ = conn.Write([]byte(state))
}

func runSystemdNotify(ctx context.Context, logger *log.Logger) func() {
	sendSDNotify("READY=1\nSTATUS=NZBduck running")
	usecRaw := strings.TrimSpace(os.Getenv("WATCHDOG_USEC"))
	if usecRaw == "" {
		return func() {}
	}
	if pidRaw := strings.TrimSpace(os.Getenv("WATCHDOG_PID")); pidRaw != "" {
		if pid, err := strconv.Atoi(pidRaw); err == nil && pid != os.Getpid() {
			return func() {}
		}
	}
	usec, err := strconv.ParseInt(usecRaw, 10, 64)
	if err != nil || usec <= 0 {
		return func() {}
	}
	interval := max(50*time.Millisecond, time.Duration(usec)*time.Microsecond/2)
	done := make(chan struct{})
	go func() {
		tick := time.NewTicker(interval)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-tick.C:
				sendSDNotify("WATCHDOG=1")
			}
		}
	}()
	if logger != nil {
		logger.Printf("systemd watchdog enabled (interval %v)", interval)
	}
	return func() { close(done) }
}

// warningSettle is how long a warning must last before it is sent, so a
// queue that stalls briefly between jobs stays quiet.
const warningSettle = 10 * time.Minute

// notifyQueueCap bounds queued async notification events so slow endpoints
// never stall downloads or post-processing.
const notifyQueueCap = 64

var (
	digits               = regexp.MustCompile(`[0-9]+`)
	slugStripRe          = regexp.MustCompile(`[^a-z0-9._-]+`)
	notifyRequestTimeout = 10 * time.Second
)

type alert struct {
	first time.Time
	sent  bool
}

type alerter struct {
	active map[string]*alert
	failed bool
	client *http.Client
}

func (d *daemon) alertLoop(ctx context.Context, logger *log.Logger) {
	a := &alerter{active: map[string]*alert{}, client: &http.Client{Timeout: notifyRequestTimeout}}
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			d.alertWarnings(ctx, a, now, logger)
		}
	}
}

// alertWarnings sends each warning once after it has lasted warningSettle,
// delivering to both legacy notify_url and any enabled [[notification]]
// channels subscribed to "warning". A warning that clears and returns is sent
// again. Counts and ages in a message do not make it a new warning.
func (d *daemon) alertWarnings(ctx context.Context, a *alerter, now time.Time, logger *log.Logger) {
	_, cfg := d.snapshot()
	hasLegacy := cfg.NotifyURL != ""
	hasChannels := cfg.hasEnabledNotificationEvent("warning")
	if !hasLegacy && !hasChannels {
		return
	}
	_, warnings, _, _, err := d.buildDiskReport()
	if err != nil {
		return
	}
	seen := map[string]bool{}
	for _, w := range warnings {
		key := w.Key
		seen[key] = true
		s := a.active[key]
		if s == nil {
			s = &alert{first: now}
			a.active[key] = s
		}
		if s.sent || now.Sub(s.first) < warningSettle {
			continue
		}
		legacyOK := true
		if hasLegacy {
			client := a.client
			if client == nil {
				var closeIdle func()
				client, closeIdle = newSafeHTTPClient(cfg.AllowPrivateURLs, notifyRequestTimeout)
				defer closeIdle()
			}
			if err := postWarning(ctx, client, cfg.NotifyURL, w); err != nil {
				legacyOK = false
				if !a.failed && logger != nil {
					logger.Printf("warning notification failed: %v", err)
				}
				a.failed = true
			} else {
				if a.failed && logger != nil {
					logger.Printf("warning notifications delivered again")
				}
				a.failed = false
			}
		}
		channelsOK := true
		if hasChannels && d.notifier != nil {
			sev := "warning"
			if strings.EqualFold(w.Level, "ERROR") {
				sev = "error"
			}
			ev := notifyEvent{
				Type:        "warning",
				Title:       "NZBduck: " + cmp.Or(w.Title, strings.ToLower(w.Level)),
				Message:     w.Message,
				Severity:    sev,
				Timestamp:   now,
				JobID:       w.Job,
				WarningCode: w.Code,
			}
			delivered, failed := d.notifier.deliverEvent(ctx, cfg, ev)
			if delivered == 0 && failed > 0 {
				channelsOK = false
			}
		}
		if legacyOK && channelsOK {
			s.sent = true
		}
	}
	for key := range a.active {
		if !seen[key] {
			delete(a.active, key)
		}
	}
}

// postWarning sends the message as plain text with ntfy's Title and Priority
// headers. Errors never include the URL, which may carry a token.
func postWarning(ctx context.Context, client *http.Client, target string, w systemWarning) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(w.Message))
	if err != nil {
		return errors.New("invalid notify_url")
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	req.Header.Set("Title", "NZBduck "+strings.ToLower(w.Level))
	if w.Level == "ERROR" {
		req.Header.Set("Priority", "high")
	}
	resp, err := client.Do(req)
	if ue, ok := errors.AsType[*url.Error](err); ok {
		err = ue.Err
	}
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("notify_url answered %s", resp.Status)
	}
	return nil
}

// notifyEvent describes a normalized daemon or job event dispatched to
// configured notification channels.
type notifyEvent struct {
	Type            string    `json:"event"`
	Title           string    `json:"title"`
	Message         string    `json:"message"`
	Severity        string    `json:"severity"`
	Timestamp       time.Time `json:"-"`
	JobID           int64     `json:"job_id,omitempty"`
	JobName         string    `json:"job_name,omitempty"`
	Category        string    `json:"category,omitempty"`
	Bytes           int64     `json:"bytes,omitempty"`
	DurationSeconds int64     `json:"duration_seconds,omitempty"`
	Status          string    `json:"status,omitempty"`
	Reason          string    `json:"reason,omitempty"`
	WarningCode     string    `json:"warning_code,omitempty"`
	ForceAllEnabled bool      `json:"-"`
	// Hook, when set, makes this a category's post-publish webhook rather
	// than a notification.
	Hook *postHook `json:"-"`
}

type notificationTelemetry struct {
	LastSentAt int64  `json:"last_sent_at,omitempty"`
	LastError  string `json:"last_error,omitempty"`
	SentCount  int64  `json:"sent_count"`
	ErrorCount int64  `json:"error_count"`
}

type notifier struct {
	queue   chan notifyEvent
	dropped atomic.Int64
	mu      sync.RWMutex
	stats   map[string]*notificationTelemetry
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	logger  *log.Logger
}

func newNotifier(snapshot func() (*os.File, config), out io.Writer) *notifier {
	ctx, cancel := context.WithCancel(context.Background())
	var logger *log.Logger
	if out != nil {
		logger = log.New(out, "", log.LstdFlags)
	}
	n := &notifier{
		queue:  make(chan notifyEvent, notifyQueueCap),
		stats:  map[string]*notificationTelemetry{},
		cancel: cancel,
		logger: logger,
	}
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case ev := <-n.queue:
				_, cfg := snapshot()
				if ev.Hook != nil {
					n.deliverHook(ctx, cfg, *ev.Hook)
					continue
				}
				n.deliverEvent(ctx, cfg, ev)
			}
		}
	}()
	return n
}

func (n *notifier) close() {
	if n == nil {
		return
	}
	n.cancel()
	n.wg.Wait()
}

func (n *notifier) emit(ev notifyEvent) {
	if n == nil {
		return
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now()
	}
	select {
	case n.queue <- ev:
	default:
		n.dropped.Add(1)
		if n.logger != nil {
			n.logger.Printf("notification queue full, dropped %s event", ev.Type)
		}
	}
}

func (n *notifier) droppedCount() int64 {
	if n == nil {
		return 0
	}
	return n.dropped.Load()
}

func (n *notifier) telemetry(id string) notificationTelemetry {
	if n == nil {
		return notificationTelemetry{}
	}
	n.mu.RLock()
	defer n.mu.RUnlock()
	if st := n.stats[id]; st != nil {
		return *st
	}
	return notificationTelemetry{}
}

func (n *notifier) recordResult(id string, at time.Time, err error) {
	if n == nil || id == "" {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	st := n.stats[id]
	if st == nil {
		st = &notificationTelemetry{}
		n.stats[id] = st
	}
	if err != nil {
		st.ErrorCount++
		st.LastError = err.Error()
		return
	}
	st.SentCount++
	st.LastSentAt = at.Unix()
	st.LastError = ""
}

func (n *notifier) deliverEvent(ctx context.Context, cfg config, ev notifyEvent) (delivered, failed int) {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now()
	}
	var targets []notificationConfig
	for _, ch := range cfg.Notifications {
		if !ch.isEnabled() {
			continue
		}
		if !ev.ForceAllEnabled && !ch.subscribesEvent(ev.Type) {
			continue
		}
		if !ch.matchesCategory(ev.Category) {
			continue
		}
		targets = append(targets, ch)
	}
	if len(targets) == 0 {
		return 0, 0
	}
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	var mu sync.Mutex
	for i, ch := range targets {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, channel notificationConfig) {
			defer wg.Done()
			defer func() { <-sem }()
			rctx, cancel := context.WithTimeout(ctx, notifyRequestTimeout)
			defer cancel()
			err := sendNotification(rctx, channel, ev, cfg.AllowPrivateURLs)
			now := time.Now()
			if n != nil {
				n.recordResult(channel.ID, now, err)
			}
			mu.Lock()
			if err != nil {
				failed++
				if n != nil && n.logger != nil {
					n.logger.Printf("notification %q (%s) failed for %s: %v", channel.label(idx), channel.Type, ev.Type, err)
				}
			} else {
				delivered++
			}
			mu.Unlock()
		}(i, ch)
	}
	wg.Wait()
	return delivered, failed
}

// sendNotificationTest sends a synthetic test notification synchronously and
// returns round-trip latency and any sanitized error.
func sendNotificationTest(ctx context.Context, ch notificationConfig, allowPrivate []string) (time.Duration, error) {
	if err := validateNotification(0, ch); err != nil {
		return 0, err
	}
	start := time.Now()
	tctx, cancel := context.WithTimeout(ctx, notifyRequestTimeout)
	defer cancel()
	ev := notifyEvent{
		Type:      "test",
		Title:     "NZBduck test notification",
		Message:   "This is a test notification from NZBduck. Your notification channel is configured and working.",
		Severity:  "info",
		Timestamp: start,
		Status:    "test",
	}
	err := sendNotification(tctx, ch, ev, allowPrivate)
	return time.Since(start), err
}

func sendNotification(ctx context.Context, ch notificationConfig, ev notifyEvent, allowPrivate []string) error {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now()
	}
	typ := strings.ToLower(strings.TrimSpace(ch.Type))
	var err error
	switch typ {
	case "webhook":
		err = sendWebhookNotification(ctx, ch, ev, allowPrivate)
	case "ntfy":
		err = sendNtfyNotification(ctx, ch, ev, allowPrivate)
	case "discord":
		err = sendDiscordNotification(ctx, ch, ev, allowPrivate)
	case "pushover":
		err = sendPushoverNotification(ctx, ch, ev, allowPrivate)
	case "gotify":
		err = sendGotifyNotification(ctx, ch, ev, allowPrivate)
	case "telegram":
		err = sendTelegramNotification(ctx, ch, ev, allowPrivate)
	case "email":
		err = sendEmailNotification(ctx, ch, ev, allowPrivate)
	case "apprise":
		err = sendAppriseNotification(ctx, ch, ev, allowPrivate)
	default:
		err = fmt.Errorf("unsupported notification type %q", ch.Type)
	}
	if err != nil {
		return scrubNotificationError(err, ch)
	}
	return nil
}

func effectiveNotifyPriority(ch notificationConfig, ev notifyEvent) string {
	if p := ch.effectivePriority(); p != "default" {
		return p
	}
	switch ev.Severity {
	case "error":
		return "high"
	default:
		return "default"
	}
}

func singleLineHeader(s string) string {
	s = strings.NewReplacer("\r", " ", "\n", " ", "\x00", "").Replace(strings.TrimSpace(s))
	if len(s) > 200 {
		return s[:200]
	}
	return s
}

func doNotifyHTTP(ctx context.Context, allowPrivate []string, req *http.Request) error {
	client, closeIdle := newSafeHTTPClient(allowPrivate, notifyRequestTimeout)
	defer closeIdle()
	req.Header.Set("User-Agent", "NZBduck/1.3")
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, errBlockedURL) {
			return errBlockedURL
		}
		if errors.Is(err, errURLScheme) {
			return errURLScheme
		}
		if errors.Is(err, errURLDowngrade) {
			return errURLDowngrade
		}
		return unwrapURLError(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("endpoint returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func sendWebhookNotification(ctx context.Context, ch notificationConfig, ev notifyEvent, allowPrivate []string) error {
	payload := struct {
		Source          string `json:"source"`
		Event           string `json:"event"`
		Title           string `json:"title"`
		Message         string `json:"message"`
		Severity        string `json:"severity"`
		Timestamp       int64  `json:"timestamp"`
		JobID           int64  `json:"job_id,omitempty"`
		JobName         string `json:"job_name,omitempty"`
		Category        string `json:"category,omitempty"`
		Bytes           int64  `json:"bytes,omitempty"`
		DurationSeconds int64  `json:"duration_seconds,omitempty"`
		Status          string `json:"status,omitempty"`
		Reason          string `json:"reason,omitempty"`
		WarningCode     string `json:"warning_code,omitempty"`
	}{
		Source:          "nzbduck",
		Event:           ev.Type,
		Title:           ev.Title,
		Message:         ev.Message,
		Severity:        ev.Severity,
		Timestamp:       ev.Timestamp.Unix(),
		JobID:           ev.JobID,
		JobName:         ev.JobName,
		Category:        ev.Category,
		Bytes:           ev.Bytes,
		DurationSeconds: ev.DurationSeconds,
		Status:          ev.Status,
		Reason:          ev.Reason,
		WarningCode:     ev.WarningCode,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSpace(ch.URL), bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid webhook URL")
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	if tok := strings.TrimSpace(ch.Token); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	return doNotifyHTTP(ctx, allowPrivate, req)
}

func ntfyTagForEvent(evType string) string {
	switch evType {
	case "complete":
		return "white_check_mark"
	case "failed":
		return "x"
	case "password":
		return "lock"
	case "warning":
		return "warning"
	case "queue_done":
		return "checkered_flag"
	case "add":
		return "inbox_tray"
	case "startup":
		return "rocket"
	default:
		return "bell"
	}
}

func sendNtfyNotification(ctx context.Context, ch notificationConfig, ev notifyEvent, allowPrivate []string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSpace(ch.URL), strings.NewReader(ev.Message))
	if err != nil {
		return errors.New("invalid ntfy URL")
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	req.Header.Set("Title", singleLineHeader(ev.Title))
	req.Header.Set("Priority", effectiveNotifyPriority(ch, ev))
	req.Header.Set("Tags", ntfyTagForEvent(ev.Type))
	if user := strings.TrimSpace(ch.UserKey); user != "" && ch.Token != "" {
		req.SetBasicAuth(user, ch.Token)
	} else if tok := strings.TrimSpace(ch.Token); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	return doNotifyHTTP(ctx, allowPrivate, req)
}

func discordColorForEvent(ev notifyEvent) int {
	switch ev.Type {
	case "complete", "queue_done":
		return 0x34D399
	case "failed":
		return 0xF87171
	case "password", "warning":
		if ev.Severity == "error" {
			return 0xF87171
		}
		return 0xF59E0B
	default:
		return 0x38BDF8
	}
}

func sendDiscordNotification(ctx context.Context, ch notificationConfig, ev notifyEvent, allowPrivate []string) error {
	type embedField struct {
		Name   string `json:"name"`
		Value  string `json:"value"`
		Inline bool   `json:"inline"`
	}
	var fields []embedField
	if ev.Category != "" {
		fields = append(fields, embedField{Name: "Category", Value: ev.Category, Inline: true})
	}
	if ev.Bytes > 0 {
		fields = append(fields, embedField{Name: "Size", Value: formatBytesHuman(ev.Bytes), Inline: true})
	}
	if ev.DurationSeconds > 0 {
		fields = append(fields, embedField{Name: "Duration", Value: formatDurationHuman(ev.DurationSeconds), Inline: true})
	}
	if ev.Status != "" && ev.Type != "test" {
		fields = append(fields, embedField{Name: "Status", Value: ev.Status, Inline: true})
	}
	if ev.Reason != "" {
		fields = append(fields, embedField{Name: "Reason", Value: ev.Reason, Inline: false})
	}
	payload := map[string]any{
		"username": "NZBduck",
		"embeds": []map[string]any{
			{
				"title":       ev.Title,
				"description": ev.Message,
				"color":       discordColorForEvent(ev),
				"fields":      fields,
				"timestamp":   ev.Timestamp.UTC().Format(time.RFC3339),
				"footer":      map[string]string{"text": "NZBduck"},
			},
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSpace(ch.URL), bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid Discord webhook URL")
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	return doNotifyHTTP(ctx, allowPrivate, req)
}

func sendPushoverNotification(ctx context.Context, ch notificationConfig, ev notifyEvent, allowPrivate []string) error {
	endpoint := strings.TrimSpace(ch.URL)
	if endpoint == "" {
		endpoint = "https://api.pushover.net/1/messages.json"
	}
	prio := "0"
	switch effectiveNotifyPriority(ch, ev) {
	case "low":
		prio = "-1"
	case "high":
		prio = "1"
	}
	form := url.Values{}
	form.Set("token", strings.TrimSpace(ch.Token))
	form.Set("user", strings.TrimSpace(ch.UserKey))
	form.Set("title", ev.Title)
	form.Set("message", ev.Message)
	form.Set("priority", prio)
	form.Set("timestamp", strconv.FormatInt(ev.Timestamp.Unix(), 10))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return errors.New("invalid Pushover endpoint URL")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return doNotifyHTTP(ctx, allowPrivate, req)
}

func sendGotifyNotification(ctx context.Context, ch notificationConfig, ev notifyEvent, allowPrivate []string) error {
	endpoint := strings.TrimRight(strings.TrimSpace(ch.URL), "/")
	if !strings.HasSuffix(strings.ToLower(endpoint), "/message") {
		endpoint += "/message"
	}
	prio := 5
	switch effectiveNotifyPriority(ch, ev) {
	case "low":
		prio = 2
	case "high":
		prio = 8
	}
	body, err := json.Marshal(map[string]any{
		"title":    ev.Title,
		"message":  ev.Message,
		"priority": prio,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid Gotify URL")
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("X-Gotify-Key", strings.TrimSpace(ch.Token))
	return doNotifyHTTP(ctx, allowPrivate, req)
}

func sendTelegramNotification(ctx context.Context, ch notificationConfig, ev notifyEvent, allowPrivate []string) error {
	base := strings.TrimRight(strings.TrimSpace(ch.URL), "/")
	if base == "" {
		base = "https://api.telegram.org"
	}
	endpoint := base + "/bot" + strings.TrimSpace(ch.Token) + "/sendMessage"
	text := ev.Title
	if ev.Message != "" {
		text += "\n\n" + ev.Message
	}
	body, err := json.Marshal(map[string]any{
		"chat_id":              strings.TrimSpace(ch.UserKey),
		"text":                 text,
		"disable_notification": effectiveNotifyPriority(ch, ev) == "low",
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid Telegram API request")
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	return doNotifyHTTP(ctx, allowPrivate, req)
}

func sendAppriseNotification(ctx context.Context, ch notificationConfig, ev notifyEvent, allowPrivate []string) error {
	appriseType := "info"
	switch ev.Severity {
	case "success":
		appriseType = "success"
	case "warning":
		appriseType = "warning"
	case "error":
		appriseType = "failure"
	}
	payload := map[string]any{
		"title": ev.Title,
		"body":  ev.Message,
		"type":  appriseType,
	}
	if uk := strings.TrimSpace(ch.UserKey); uk != "" {
		if strings.Contains(uk, "://") {
			payload["urls"] = uk
		} else {
			payload["tag"] = uk
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSpace(ch.URL), bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid Apprise URL")
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	if tok := strings.TrimSpace(ch.Token); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	return doNotifyHTTP(ctx, allowPrivate, req)
}

func sendEmailNotification(ctx context.Context, ch notificationConfig, ev notifyEvent, allowPrivate []string) error {
	host := strings.TrimSpace(ch.SMTPHost)
	port := ch.effectiveSMTPPort()
	fromAddr, err := mail.ParseAddress(strings.TrimSpace(ch.EmailFrom))
	if err != nil {
		return errors.New("invalid email_from address")
	}
	rcpts, err := parseEmailRecipients(ch.EmailTo)
	if err != nil {
		return err
	}
	dial := safeDialContext(allowPrivate, notifyRequestTimeout)
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	conn, err := dial(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(notifyRequestTimeout))
	}

	tlsCfg := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	tlsActive := false
	if port == 465 {
		tconn := tls.Client(conn, tlsCfg)
		if err := tconn.HandshakeContext(ctx); err != nil {
			return fmt.Errorf("SMTP TLS handshake failed: %w", err)
		}
		conn = tconn
		tlsActive = true
	}

	client, err := smtp.NewClient(conn, host)
	if err != nil {
		return fmt.Errorf("SMTP connect failed: %w", err)
	}
	defer client.Close()

	if !tlsActive {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(tlsCfg); err != nil {
				return fmt.Errorf("SMTP STARTTLS failed: %w", err)
			}
			tlsActive = true
		}
	}

	if user := strings.TrimSpace(ch.SMTPUser); user != "" {
		if !tlsActive && !isLoopbackAddr(host) {
			return errors.New("SMTP authentication requires TLS (STARTTLS or port 465)")
		}
		auth := smtp.PlainAuth("", user, ch.SMTPPass, host)
		if err := client.Auth(auth); err != nil {
			return fmt.Errorf("SMTP authentication failed: %w", err)
		}
	}

	if err := client.Mail(fromAddr.Address); err != nil {
		return fmt.Errorf("SMTP MAIL FROM failed: %w", err)
	}
	for _, rcpt := range rcpts {
		if err := client.Rcpt(rcpt); err != nil {
			return fmt.Errorf("SMTP RCPT TO failed: %w", err)
		}
	}
	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("SMTP DATA failed: %w", err)
	}

	var msg strings.Builder
	msg.WriteString("From: " + singleLineHeader(fromAddr.String()) + "\r\n")
	msg.WriteString("To: " + singleLineHeader(strings.Join(rcpts, ", ")) + "\r\n")
	msg.WriteString("Subject: " + singleLineHeader("[NZBduck] "+ev.Title) + "\r\n")
	msg.WriteString("Date: " + ev.Timestamp.UTC().Format(time.RFC1123Z) + "\r\n")
	msg.WriteString("MIME-Version: 1.0\r\n")
	msg.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	msg.WriteString("\r\n")
	msg.WriteString(strings.ReplaceAll(strings.ReplaceAll(ev.Message, "\r\n", "\n"), "\n", "\r\n"))
	msg.WriteString("\r\n")
	if _, err := io.WriteString(w, msg.String()); err != nil {
		_ = w.Close()
		return fmt.Errorf("SMTP write failed: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("SMTP send failed: %w", err)
	}
	_ = client.Quit()
	return nil
}

// scrubNotificationError ensures URLs, tokens, user keys, and SMTP passwords
// are never echoed back in logs, telemetry, or HTTP error responses.
func scrubNotificationError(err error, ch notificationConfig) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, sec := range []string{ch.URL, ch.Token, ch.SMTPPass} {
		if sec != "" && strings.Contains(msg, sec) {
			msg = strings.ReplaceAll(msg, sec, "[REDACTED]")
		}
	}
	if isSecretUserKey(ch.Type) && ch.UserKey != "" && strings.Contains(msg, ch.UserKey) {
		msg = strings.ReplaceAll(msg, ch.UserKey, "[REDACTED]")
	}
	return errors.New(msg)
}

func isSecretUserKey(typ string) bool {
	switch strings.ToLower(strings.TrimSpace(typ)) {
	case "pushover", "apprise":
		return true
	default:
		return false
	}
}

// maskNotificationURL strips credentials, path secrets, and query parameters
// so GET API responses never leak webhook tokens or auth queries.
func maskNotificationURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	base := strings.ToLower(u.Scheme) + "://" + u.Host
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return base + "/•••"
	}
	return base
}

func makeNotificationID(name, typ string, taken map[string]bool) string {
	base := strings.ToLower(strings.TrimSpace(name))
	if base == "" {
		base = strings.ToLower(strings.TrimSpace(typ))
	}
	base = slugStripRe.ReplaceAllString(base, "-")
	base = strings.Trim(base, "-._")
	if base == "" || !notificationIDRe.MatchString(base) {
		base = "notif-" + randomHexKey(4)
	}
	if len(base) > 48 {
		base = strings.TrimRight(base[:48], "-._")
	}
	cand := base
	for i := 2; taken[strings.ToLower(cand)]; i++ {
		cand = fmt.Sprintf("%s-%d", base, i)
	}
	taken[strings.ToLower(cand)] = true
	return cand
}

func normalizeStringList(items []string, lower bool) []string {
	var out []string
	seen := map[string]bool{}
	for _, raw := range items {
		s := strings.TrimSpace(raw)
		if lower {
			s = strings.ToLower(s)
		}
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func formatBytesHuman(b int64) string {
	if b <= 0 {
		return "0 B"
	}
	units := []string{"B", "KiB", "MiB", "GiB", "TiB"}
	val := float64(b)
	idx := 0
	for val >= 1024 && idx < len(units)-1 {
		val /= 1024
		idx++
	}
	if idx == 0 || val >= 100 {
		return fmt.Sprintf("%.0f %s", val, units[idx])
	}
	return fmt.Sprintf("%.1f %s", val, units[idx])
}

func formatDurationHuman(secs int64) string {
	if secs <= 0 {
		return "0s"
	}
	d := secs / 86400
	h := (secs % 86400) / 3600
	m := (secs % 3600) / 60
	s := secs % 60
	switch {
	case d > 0:
		return fmt.Sprintf("%dd %dh", d, h)
	case h > 0:
		return fmt.Sprintf("%dh %dm", h, m)
	case m > 0:
		return fmt.Sprintf("%dm %ds", m, s)
	default:
		return fmt.Sprintf("%ds", s)
	}
}

func buildJobCompleteMessage(title, category string, bytes, duration int64, status string) string {
	parts := []string{title}
	meta := []string{}
	if category != "" {
		meta = append(meta, "category: "+category)
	}
	if bytes > 0 {
		meta = append(meta, "size: "+formatBytesHuman(bytes))
	}
	if duration > 0 {
		meta = append(meta, "duration: "+formatDurationHuman(duration))
	}
	if status != "" {
		meta = append(meta, status)
	}
	if len(meta) > 0 {
		parts = append(parts, "("+strings.Join(meta, ", ")+")")
	}
	return strings.Join(parts, " ")
}

func buildJobFailedMessage(title, category, reason string) string {
	msg := title
	if category != "" {
		msg += " [" + category + "]"
	}
	if reason != "" {
		msg += " — " + reason
	}
	return msg
}

func buildJobPasswordMessage(title, category string, holdUntil int64) string {
	msg := fmt.Sprintf("%s [%s] requires an archive password before extraction can continue.", title, category)
	if holdUntil > 0 {
		rem := holdUntil - time.Now().Unix()
		if rem > 0 {
			msg += fmt.Sprintf(" Hold expires in %s.", formatDurationHuman(rem))
		}
	}
	return msg
}

func buildJobAddedMessage(title, category string, bytes int64) string {
	msg := fmt.Sprintf("%s added to %s", title, category)
	if bytes > 0 {
		msg += fmt.Sprintf(" (%s)", formatBytesHuman(bytes))
	}
	return msg
}

func validateAllowedNotifyEvents(events []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, e := range events {
		ev := strings.ToLower(strings.TrimSpace(e))
		if slices.Contains(supportedNotificationEvents, ev) && !seen[ev] {
			seen[ev] = true
			out = append(out, ev)
		}
	}
	return out
}
