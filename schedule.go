package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxSchedules = 64

var (
	supportedScheduleDays = []string{
		"daily", "mon", "tue", "wed", "thu", "fri", "sat", "sun",
	}
	supportedScheduleActions = []string{
		"speedlimit",
		"pause_all",
		"resume_all",
		"pause_pp",
		"resume_pp",
		"enable_server",
		"disable_server",
	}
	scheduleTimeRe = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)
)

type scheduleConfig struct {
	ID      string   `toml:"id" json:"id"`
	Name    string   `toml:"name" json:"name"`
	Enabled *bool    `toml:"enabled,omitempty" json:"enabled"`
	Days    []string `toml:"days" json:"days"`
	Time    string   `toml:"time" json:"time"`
	Action  string   `toml:"action" json:"action"`
	Value   string   `toml:"value,omitempty" json:"value,omitempty"`
}

func (s scheduleConfig) isEnabled() bool {
	return s.Enabled == nil || *s.Enabled
}

func (s scheduleConfig) label(idx int) string {
	if name := strings.TrimSpace(s.Name); name != "" {
		return name
	}
	if id := strings.TrimSpace(s.ID); id != "" {
		return id
	}
	return fmt.Sprintf("schedule-%d", idx+1)
}

func (s scheduleConfig) clone() scheduleConfig {
	cp := s
	if s.Enabled != nil {
		v := *s.Enabled
		cp.Enabled = &v
	}
	if len(s.Days) > 0 {
		cp.Days = append([]string(nil), s.Days...)
	} else {
		cp.Days = nil
	}
	return cp
}

func weekdayToken(wd time.Weekday) string {
	switch wd {
	case time.Monday:
		return "mon"
	case time.Tuesday:
		return "tue"
	case time.Wednesday:
		return "wed"
	case time.Thursday:
		return "thu"
	case time.Friday:
		return "fri"
	case time.Saturday:
		return "sat"
	case time.Sunday:
		return "sun"
	default:
		return ""
	}
}

func (s scheduleConfig) matchesWeekday(wd time.Weekday) bool {
	tok := weekdayToken(wd)
	for _, d := range s.Days {
		norm := strings.ToLower(strings.TrimSpace(d))
		if norm == "daily" || norm == tok {
			return true
		}
	}
	return false
}

func normalizeScheduleDays(days []string) []string {
	norm := normalizeStringList(days, true)
	if slices.Contains(norm, "daily") {
		return []string{"daily"}
	}
	return norm
}

// parseSpeedLimitArg parses either a percentage ("0".."100", "50%", "0%") or
// an absolute speed ("50M", "500K", "2MB", "1048576").
func parseSpeedLimitArg(raw string) (isPercent bool, percent int, bytesPerSec int64, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false, 0, 0, errors.New("speed limit value is required")
	}
	if strings.ContainsAny(s, "\r\n\x00") {
		return false, 0, 0, errors.New("invalid speed limit value")
	}
	if strings.HasSuffix(s, "%") {
		numStr := strings.TrimSpace(strings.TrimSuffix(s, "%"))
		n, perr := strconv.Atoi(numStr)
		if perr != nil || n < 0 || n > 100 {
			return false, 0, 0, errors.New("speed percentage must be between 0% and 100%")
		}
		return true, n, 0, nil
	}
	// Plain integer 0..100 without unit follows SABnzbd percentage semantics.
	if n, perr := strconv.Atoi(s); perr == nil {
		if n < 0 {
			return false, 0, 0, errors.New("speed limit must be 0 or greater")
		}
		if n <= 100 {
			return true, n, 0, nil
		}
		return false, 0, int64(n), nil
	}
	bps, serr := parseSpeedValue(s)
	if serr != nil || bps < 0 {
		return false, 0, 0, errors.New("invalid speed limit (use 0-100%, or values like 25M, 500K)")
	}
	return false, 0, bps, nil
}

func validateSchedule(i int, s scheduleConfig) error {
	id := strings.TrimSpace(s.ID)
	if !notificationIDRe.MatchString(id) {
		return fmt.Errorf("schedule %d: id must match [A-Za-z0-9._-] (1-64 chars)", i+1)
	}
	name := strings.TrimSpace(s.Name)
	if name == "" || len(name) > 120 || strings.ContainsAny(name, "\r\n\x00") {
		return fmt.Errorf("schedule %q: name must be 1-120 characters", id)
	}
	if strings.ContainsAny(s.Time+s.Action+s.Value, "\r\n\x00") {
		return fmt.Errorf("schedule %q: fields must not contain control characters", id)
	}
	if !scheduleTimeRe.MatchString(strings.TrimSpace(s.Time)) {
		return fmt.Errorf("schedule %q: time must be in 24-hour HH:MM format", id)
	}
	if len(s.Days) == 0 {
		return fmt.Errorf("schedule %q: select at least one day (or daily)", id)
	}
	for _, d := range s.Days {
		if !slices.Contains(supportedScheduleDays, strings.ToLower(strings.TrimSpace(d))) {
			return fmt.Errorf("schedule %q: unsupported day %q", id, d)
		}
	}
	action := strings.ToLower(strings.TrimSpace(s.Action))
	if !slices.Contains(supportedScheduleActions, action) {
		return fmt.Errorf("schedule %q: unsupported action %q", id, s.Action)
	}
	val := strings.TrimSpace(s.Value)
	switch action {
	case "speedlimit":
		if _, _, _, err := parseSpeedLimitArg(val); err != nil {
			return fmt.Errorf("schedule %q: %w", id, err)
		}
	case "enable_server", "disable_server":
		if val == "" || len(val) > 120 {
			return fmt.Errorf("schedule %q: %s requires a server name", id, action)
		}
	case "pause_all":
		if val != "" {
			mins, err := strconv.Atoi(val)
			if err != nil || mins < 0 || mins > 10080 {
				return fmt.Errorf("schedule %q: pause_all value must be blank or 0-10080 minutes", id)
			}
		}
	case "resume_all", "pause_pp", "resume_pp":
		if val != "" {
			return fmt.Errorf("schedule %q: %s does not accept a value", id, action)
		}
	}
	return nil
}

type scheduleTelemetry struct {
	LastRunAt  int64  `json:"last_run_at,omitempty"`
	LastResult string `json:"last_result,omitempty"`
	LastError  string `json:"last_error,omitempty"`
	RunCount   int64  `json:"run_count"`
}

type scheduler struct {
	mu        sync.Mutex
	lastFired map[string]string
	stats     map[string]*scheduleTelemetry
}

func newScheduler() *scheduler {
	return &scheduler{
		lastFired: map[string]string{},
		stats:     map[string]*scheduleTelemetry{},
	}
}

func (sc *scheduler) claimMinute(id, minuteKey string) bool {
	if sc == nil {
		return true
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.lastFired[id] == minuteKey {
		return false
	}
	sc.lastFired[id] = minuteKey
	return true
}

func (sc *scheduler) recordRun(id string, at time.Time, result string, err error) {
	if sc == nil || id == "" {
		return
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	st := sc.stats[id]
	if st == nil {
		st = &scheduleTelemetry{}
		sc.stats[id] = st
	}
	st.RunCount++
	st.LastRunAt = at.Unix()
	if err != nil {
		st.LastError = err.Error()
		st.LastResult = ""
	} else {
		st.LastError = ""
		st.LastResult = result
	}
}

func (sc *scheduler) telemetry(id string) scheduleTelemetry {
	if sc == nil {
		return scheduleTelemetry{}
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if st := sc.stats[id]; st != nil {
		return *st
	}
	return scheduleTelemetry{}
}

// scheduleLoop evaluates recurring schedules at each local wall-clock minute
// boundary while staying safe across DST transitions and clock jumps.
func (d *daemon) scheduleLoop(ctx context.Context, logger *log.Logger) {
	d.evaluateSchedules(time.Now(), logger)
	for {
		now := time.Now()
		nextMin := now.Truncate(time.Minute).Add(time.Minute)
		wait := time.Until(nextMin)
		if wait < time.Second {
			wait = time.Second
		}
		if wait > time.Minute {
			wait = time.Minute
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
			d.evaluateSchedules(time.Now(), logger)
		}
	}
}

// evaluateSchedules executes every enabled schedule matching now's local
// weekday and HH:MM at most once per local wall-clock minute.
func (d *daemon) evaluateSchedules(now time.Time, logger *log.Logger) int {
	_, cfg := d.snapshot()
	if len(cfg.Schedules) == 0 {
		return 0
	}
	localNow := now.Local()
	hhmm := localNow.Format("15:04")
	// Wall-clock YYYY-MM-DDTHH:MM prevents double-firing within a minute and
	// prevents duplicate execution during DST fall-back repeat hours.
	minuteKey := localNow.Format("2006-01-02T15:04")
	wd := localNow.Weekday()

	fired := 0
	for i, s := range cfg.Schedules {
		if !s.isEnabled() {
			continue
		}
		if strings.TrimSpace(s.Time) != hhmm || !s.matchesWeekday(wd) {
			continue
		}
		if !d.scheduler.claimMinute(s.ID, minuteKey) {
			continue
		}
		fired++
		res, err := d.runScheduleAction(s, logger)
		d.scheduler.recordRun(s.ID, localNow, res, err)
		if logger != nil {
			if err != nil {
				logger.Printf("schedule %q (%s) failed: %v", s.label(i), s.Action, err)
			} else {
				logger.Printf("schedule %q (%s): %s", s.label(i), s.Action, res)
			}
		}
	}
	return fired
}

// applySpeedLimitString updates the live rate limit from either a percentage
// ("0".."100", "50%") or an absolute speed ("25M", "500K").
func (d *daemon) applySpeedLimitString(raw string) (string, error) {
	isPct, pct, bps, err := parseSpeedLimitArg(raw)
	if err != nil {
		return "", err
	}
	var eff int64
	var finalPct int
	if err := d.updateConfig(func(c *config) error {
		if isPct {
			// 100% of no maximum is still unlimited; clients such as LunaSea
			// send 100 to mean "no limit".
			if pct > 0 && pct < 100 && c.RateLimit <= 0 {
				return errors.New("configure a maximum speed limit (bytes_per_sec) before setting a percentage")
			}
			v := pct
			c.RateLimitPercent = &v
		} else {
			c.RateLimit = bps
			if bps > 0 {
				v := 100
				c.RateLimitPercent = &v
			} else {
				v := 0
				c.RateLimitPercent = &v
			}
		}
		eff = c.effectiveRateLimit()
		finalPct = c.rateLimitPercent()
		return nil
	}); err != nil {
		return "", err
	}
	if eff <= 0 {
		return "speed limit removed (unlimited)", nil
	}
	return fmt.Sprintf("speed limit set to %s/s (%d%%)", formatBytesHuman(eff), finalPct), nil
}

func (d *daemon) runScheduleAction(s scheduleConfig, _ *log.Logger) (string, error) {
	action := strings.ToLower(strings.TrimSpace(s.Action))
	val := strings.TrimSpace(s.Value)
	switch action {
	case "speedlimit":
		return d.applySpeedLimitString(val)
	case "pause_all":
		mins := 0
		if val != "" {
			var err error
			mins, err = strconv.Atoi(val)
			if err != nil || mins < 0 || mins > 10080 {
				return "", errors.New("invalid pause_all duration")
			}
		}
		if err := setGlobalPause(d.db, true, mins); err != nil {
			return "", err
		}
		d.wake()
		if mins > 0 {
			return fmt.Sprintf("queue paused for %d minutes", mins), nil
		}
		return "queue paused", nil
	case "resume_all":
		if err := setGlobalPause(d.db, false, 0); err != nil {
			return "", err
		}
		d.wake()
		return "queue resumed", nil
	case "pause_pp":
		if err := setGlobalPausePP(d.db, true); err != nil {
			return "", err
		}
		return "post-processing paused", nil
	case "resume_pp":
		if err := setGlobalPausePP(d.db, false); err != nil {
			return "", err
		}
		d.wake()
		return "post-processing resumed", nil
	case "enable_server", "disable_server":
		wantEnable := action == "enable_server"
		var matched string
		if err := d.updateConfig(func(c *config) error {
			for i := range c.Servers {
				lbl := c.Servers[i].label(i)
				if strings.EqualFold(lbl, val) || strings.EqualFold(strings.TrimSpace(c.Servers[i].Name), val) || strings.EqualFold(strings.TrimSpace(c.Servers[i].Address), val) {
					v := wantEnable
					c.Servers[i].Enabled = &v
					matched = lbl
					return nil
				}
			}
			return fmt.Errorf("server %q not found", val)
		}); err != nil {
			return "", err
		}
		if wantEnable {
			return fmt.Sprintf("enabled server %s", matched), nil
		}
		return fmt.Sprintf("disabled server %s", matched), nil
	default:
		return "", fmt.Errorf("unsupported schedule action %q", s.Action)
	}
}

type apiScheduleView struct {
	ID      string            `json:"id"`
	Name    string            `json:"name"`
	Enabled bool              `json:"enabled"`
	Days    []string          `json:"days"`
	Time    string            `json:"time"`
	Action  string            `json:"action"`
	Value   string            `json:"value,omitempty"`
	Stats   scheduleTelemetry `json:"stats"`
}

func (d *daemon) handleAPISchedulesGet(w http.ResponseWriter, r *http.Request) {
	_, cfg := d.snapshot()
	out := make([]apiScheduleView, 0, len(cfg.Schedules))
	for i, s := range cfg.Schedules {
		days := normalizeScheduleDays(s.Days)
		if days == nil {
			days = []string{}
		}
		out = append(out, apiScheduleView{
			ID:      s.ID,
			Name:    s.label(i),
			Enabled: s.isEnabled(),
			Days:    days,
			Time:    strings.TrimSpace(s.Time),
			Action:  strings.ToLower(strings.TrimSpace(s.Action)),
			Value:   strings.TrimSpace(s.Value),
			Stats:   d.scheduler.telemetry(s.ID),
		})
	}
	serverNames := make([]string, 0, len(cfg.Servers))
	for i, srv := range cfg.Servers {
		serverNames = append(serverNames, srv.label(i))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"schedules":         out,
		"server_names":      serverNames,
		"supported_actions": supportedScheduleActions,
		"supported_days":    supportedScheduleDays,
	})
}

func (d *daemon) handleAPISchedulesPut(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Schedules []struct {
			ID      string   `json:"id"`
			Name    string   `json:"name"`
			Enabled *bool    `json:"enabled"`
			Days    []string `json:"days"`
			Time    string   `json:"time"`
			Action  string   `json:"action"`
			Value   string   `json:"value"`
		} `json:"schedules"`
	}
	if err := decodeJSON(r, &req, 256<<10); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.Schedules) > maxSchedules {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("at most %d schedules are allowed", maxSchedules))
		return
	}
	if err := d.updateConfig(func(c *config) error {
		taken := map[string]bool{}
		for _, in := range req.Schedules {
			if id := strings.TrimSpace(in.ID); id != "" {
				taken[strings.ToLower(id)] = true
			}
		}
		next := make([]scheduleConfig, 0, len(req.Schedules))
		seen := map[string]bool{}
		for i, in := range req.Schedules {
			action := strings.ToLower(strings.TrimSpace(in.Action))
			id := strings.TrimSpace(in.ID)
			if id == "" {
				id = makeNotificationID(in.Name, action, taken)
			}
			en := true
			if in.Enabled != nil {
				en = *in.Enabled
			}
			sc := scheduleConfig{
				ID:      id,
				Name:    strings.TrimSpace(in.Name),
				Enabled: &en,
				Days:    normalizeScheduleDays(in.Days),
				Time:    strings.TrimSpace(in.Time),
				Action:  action,
				Value:   strings.TrimSpace(in.Value),
			}
			if err := validateSchedule(i, sc); err != nil {
				return err
			}
			key := strings.ToLower(sc.ID)
			if seen[key] {
				return fmt.Errorf("duplicate schedule id %q", sc.ID)
			}
			seen[key] = true
			next = append(next, sc)
		}
		c.Schedules = next
		return nil
	}); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	d.handleAPISchedulesGet(w, r)
}

func (d *daemon) handleAPIScheduleRun(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	_, cfg := d.snapshot()
	var target *scheduleConfig
	for i := range cfg.Schedules {
		if strings.EqualFold(cfg.Schedules[i].ID, id) {
			cp := cfg.Schedules[i].clone()
			target = &cp
			break
		}
	}
	if target == nil {
		writeErr(w, http.StatusNotFound, "schedule not found")
		return
	}
	res, err := d.runScheduleAction(*target, nil)
	d.scheduler.recordRun(target.ID, time.Now(), res, err)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res})
}

func (d *daemon) handleAPIQueueSpeedLimit(w http.ResponseWriter, r *http.Request) {
	var req struct {
		BytesPerSec *int64 `json:"bytes_per_sec"`
		Percent     *int   `json:"percent"`
	}
	if err := decodeJSON(r, &req, 4096); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.BytesPerSec == nil && req.Percent == nil {
		writeErr(w, http.StatusBadRequest, "provide bytes_per_sec and/or percent")
		return
	}
	if req.BytesPerSec != nil && *req.BytesPerSec < 0 {
		writeErr(w, http.StatusBadRequest, "bytes_per_sec must be 0 or greater")
		return
	}
	if req.Percent != nil && (*req.Percent < 0 || *req.Percent > 100) {
		writeErr(w, http.StatusBadRequest, "percent must be between 0 and 100")
		return
	}
	if err := d.updateConfig(func(c *config) error {
		if req.BytesPerSec != nil {
			c.RateLimit = *req.BytesPerSec
			if req.Percent == nil {
				if *req.BytesPerSec > 0 {
					v := 100
					c.RateLimitPercent = &v
				} else {
					v := 0
					c.RateLimitPercent = &v
				}
			}
		}
		if req.Percent != nil {
			if *req.Percent > 0 && c.RateLimit <= 0 {
				return errors.New("set a maximum speed limit (bytes_per_sec) before applying a percentage")
			}
			v := *req.Percent
			c.RateLimitPercent = &v
		}
		return nil
	}); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	_, updated := d.snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"rate_limit_bytes":           updated.RateLimit,
		"rate_limit_percent":         updated.rateLimitPercent(),
		"effective_rate_limit_bytes": updated.effectiveRateLimit(),
	})
}

func (d *daemon) handleAPIQueueEndAction(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Action string `json:"action"`
	}
	if err := decodeJSON(r, &req, 1024); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := setEndOfQueueAction(d.db, req.Action); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"end_of_queue_action": getEndOfQueueAction(d.db),
	})
}

func sabSchedulesConfig(schedules []scheduleConfig) []string {
	out := make([]string, 0, len(schedules))
	for _, s := range schedules {
		if !s.isEnabled() {
			continue
		}
		h, m, ok := strings.Cut(strings.TrimSpace(s.Time), ":")
		if !ok {
			continue
		}
		dayNums := []string{}
		for _, d := range s.Days {
			switch strings.ToLower(strings.TrimSpace(d)) {
			case "daily":
				dayNums = []string{"1", "2", "3", "4", "5", "6", "7"}
			case "mon":
				dayNums = append(dayNums, "1")
			case "tue":
				dayNums = append(dayNums, "2")
			case "wed":
				dayNums = append(dayNums, "3")
			case "thu":
				dayNums = append(dayNums, "4")
			case "fri":
				dayNums = append(dayNums, "5")
			case "sat":
				dayNums = append(dayNums, "6")
			case "sun":
				dayNums = append(dayNums, "7")
			}
		}
		// SAB writes "minute hour days action" without zero padding.
		hour, _ := strconv.Atoi(h)
		minute, _ := strconv.Atoi(m)
		entry := fmt.Sprintf("%d %d %s %s", minute, hour, strings.Join(dayNums, ""), s.Action)
		if strings.TrimSpace(s.Value) != "" {
			entry += " " + strings.TrimSpace(s.Value)
		}
		out = append(out, entry)
	}
	return out
}
