package main

import (
	"fmt"
	"net/http"
	"strings"
)

type apiNotificationView struct {
	ID          string                `json:"id"`
	Name        string                `json:"name"`
	Type        string                `json:"type"`
	Enabled     bool                  `json:"enabled"`
	URLMasked   string                `json:"url_masked,omitempty"`
	HasURL      bool                  `json:"has_url"`
	HasToken    bool                  `json:"has_token"`
	UserKey     string                `json:"user_key,omitempty"`
	HasUserKey  bool                  `json:"has_user_key"`
	SMTPHost    string                `json:"smtp_host,omitempty"`
	SMTPPort    int                   `json:"smtp_port,omitempty"`
	SMTPUser    string                `json:"smtp_user,omitempty"`
	HasSMTPPass bool                  `json:"has_smtp_pass"`
	EmailFrom   string                `json:"email_from,omitempty"`
	EmailTo     string                `json:"email_to,omitempty"`
	Events      []string              `json:"events"`
	Categories  []string              `json:"categories"`
	Priority    string                `json:"priority"`
	Stats       notificationTelemetry `json:"stats"`
}

type apiNotificationInput struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Type         string   `json:"type"`
	Enabled      *bool    `json:"enabled"`
	URL          string   `json:"url"`
	KeepURL      bool     `json:"keep_url"`
	Token        string   `json:"token"`
	KeepToken    bool     `json:"keep_token"`
	UserKey      string   `json:"user_key"`
	KeepUserKey  bool     `json:"keep_user_key"`
	SMTPHost     string   `json:"smtp_host"`
	SMTPPort     int      `json:"smtp_port"`
	SMTPUser     string   `json:"smtp_user"`
	SMTPPass     string   `json:"smtp_pass"`
	KeepSMTPPass bool     `json:"keep_smtp_pass"`
	EmailFrom    string   `json:"email_from"`
	EmailTo      string   `json:"email_to"`
	Events       []string `json:"events"`
	Categories   []string `json:"categories"`
	Priority     string   `json:"priority"`
}

func (d *daemon) handleAPINotificationsGet(w http.ResponseWriter, r *http.Request) {
	_, cfg := d.snapshot()
	out := make([]apiNotificationView, 0, len(cfg.Notifications))
	for i, n := range cfg.Notifications {
		events := normalizeStringList(n.Events, true)
		if events == nil {
			events = []string{}
		}
		cats := normalizeStringList(n.Categories, true)
		if cats == nil {
			cats = []string{}
		}
		visibleUserKey := ""
		if !isSecretUserKey(n.Type) {
			visibleUserKey = n.UserKey
		}
		port := n.SMTPPort
		if strings.EqualFold(n.Type, "email") && port == 0 {
			port = 587
		}
		out = append(out, apiNotificationView{
			ID:          n.ID,
			Name:        n.label(i),
			Type:        strings.ToLower(strings.TrimSpace(n.Type)),
			Enabled:     n.isEnabled(),
			URLMasked:   maskNotificationURL(n.URL),
			HasURL:      strings.TrimSpace(n.URL) != "",
			HasToken:    n.Token != "",
			UserKey:     visibleUserKey,
			HasUserKey:  strings.TrimSpace(n.UserKey) != "",
			SMTPHost:    n.SMTPHost,
			SMTPPort:    port,
			SMTPUser:    n.SMTPUser,
			HasSMTPPass: n.SMTPPass != "",
			EmailFrom:   n.EmailFrom,
			EmailTo:     n.EmailTo,
			Events:      events,
			Categories:  cats,
			Priority:    n.effectivePriority(),
			Stats:       d.notifier.telemetry(n.ID),
		})
	}
	legacy := map[string]any{
		"configured":  cfg.NotifyURL != "",
		"masked_host": maskNotificationURL(cfg.NotifyURL),
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"notifications":     out,
		"legacy_notify_url": legacy,
		"supported_events":  supportedNotificationEvents,
		"supported_types":   supportedNotificationTypes,
		"dropped_events":    d.notifier.droppedCount(),
	})
}

func resolveNotificationInput(in apiNotificationInput, existing *notificationConfig, taken map[string]bool, forTest bool) notificationConfig {
	typ := strings.ToLower(strings.TrimSpace(in.Type))
	id := strings.TrimSpace(in.ID)
	if id == "" {
		if forTest {
			id = "draft-test"
		} else {
			id = makeNotificationID(in.Name, typ, taken)
		}
	} else if taken != nil {
		taken[strings.ToLower(id)] = true
	}

	urlVal := strings.TrimSpace(in.URL)
	if in.KeepURL && urlVal == "" && existing != nil {
		urlVal = existing.URL
	}
	tokVal := in.Token
	if in.KeepToken && tokVal == "" && existing != nil {
		tokVal = existing.Token
	}
	userKeyVal := strings.TrimSpace(in.UserKey)
	if in.KeepUserKey && userKeyVal == "" && existing != nil {
		userKeyVal = existing.UserKey
	}
	smtpPassVal := in.SMTPPass
	if in.KeepSMTPPass && smtpPassVal == "" && existing != nil {
		smtpPassVal = existing.SMTPPass
	}

	en := true
	if in.Enabled != nil {
		en = *in.Enabled
	}
	prio := strings.ToLower(strings.TrimSpace(in.Priority))
	if prio == "" {
		prio = "default"
	}
	name := strings.TrimSpace(in.Name)
	if forTest && name == "" {
		name = "Test " + typ
	}
	port := in.SMTPPort
	if typ == "email" && port == 0 {
		port = 587
	}
	return notificationConfig{
		ID:         id,
		Name:       name,
		Type:       typ,
		Enabled:    &en,
		URL:        urlVal,
		Token:      tokVal,
		UserKey:    userKeyVal,
		SMTPHost:   strings.TrimSpace(in.SMTPHost),
		SMTPPort:   port,
		SMTPUser:   strings.TrimSpace(in.SMTPUser),
		SMTPPass:   smtpPassVal,
		EmailFrom:  strings.TrimSpace(in.EmailFrom),
		EmailTo:    strings.TrimSpace(in.EmailTo),
		Events:     normalizeStringList(in.Events, true),
		Categories: normalizeStringList(in.Categories, true),
		Priority:   prio,
	}
}

func (d *daemon) handleAPINotificationsPut(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Notifications []apiNotificationInput `json:"notifications"`
	}
	if err := decodeJSON(r, &req, 256<<10); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.Notifications) > maxNotifications {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("at most %d notification channels are allowed", maxNotifications))
		return
	}
	if err := d.updateConfig(func(c *config) error {
		oldByID := make(map[string]*notificationConfig, len(c.Notifications))
		for i := range c.Notifications {
			oldByID[strings.ToLower(c.Notifications[i].ID)] = &c.Notifications[i]
		}
		taken := map[string]bool{}
		// Reserve explicit IDs first so generated IDs cannot collide with later entries.
		for _, in := range req.Notifications {
			if id := strings.TrimSpace(in.ID); id != "" {
				taken[strings.ToLower(id)] = true
			}
		}
		next := make([]notificationConfig, 0, len(req.Notifications))
		seen := map[string]bool{}
		for i, in := range req.Notifications {
			var existing *notificationConfig
			if id := strings.TrimSpace(in.ID); id != "" {
				existing = oldByID[strings.ToLower(id)]
			}
			nc := resolveNotificationInput(in, existing, taken, false)
			if err := validateNotification(i, nc); err != nil {
				return err
			}
			key := strings.ToLower(nc.ID)
			if seen[key] {
				return fmt.Errorf("duplicate notification id %q", nc.ID)
			}
			seen[key] = true
			next = append(next, nc)
		}
		c.Notifications = next
		return nil
	}); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	d.handleAPINotificationsGet(w, r)
}

func (d *daemon) handleAPINotificationsTest(w http.ResponseWriter, r *http.Request) {
	var req apiNotificationInput
	if err := decodeJSON(r, &req, 32<<10); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	_, cfg := d.snapshot()
	var existing *notificationConfig
	if id := strings.TrimSpace(req.ID); id != "" {
		for i := range cfg.Notifications {
			if strings.EqualFold(cfg.Notifications[i].ID, id) {
				existing = &cfg.Notifications[i]
				break
			}
		}
	}
	var ch notificationConfig
	if strings.TrimSpace(req.Type) == "" {
		if existing == nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":         false,
				"latency_ms": 0,
				"error":      "notification channel not found",
			})
			return
		}
		ch = existing.clone()
	} else {
		ch = resolveNotificationInput(req, existing, nil, true)
	}
	dur, err := sendNotificationTest(r.Context(), ch, cfg.AllowPrivateURLs)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":         false,
			"latency_ms": dur.Milliseconds(),
			"error":      err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"latency_ms": dur.Milliseconds(),
	})
}
