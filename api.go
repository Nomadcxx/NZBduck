package main

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

func (d *daemon) registerNativeAPI(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/auth/status", d.handleAuthStatus)
	mux.HandleFunc("POST /api/v1/auth/login", d.handleAuthLogin)
	mux.HandleFunc("POST /api/v1/auth/logout", d.handleAuthLogout)
	mux.HandleFunc("POST /api/v1/setup", d.handleSetup)

	mux.HandleFunc("GET /api/v1/queue", d.requireRead(d.handleAPIQueue))
	mux.HandleFunc("POST /api/v1/queue/add", d.requireAdd(d.handleAPIQueueAdd))
	mux.HandleFunc("POST /api/v1/queue/addurl", d.requireAdd(d.handleAPIQueueAddURL))
	mux.HandleFunc("POST /api/v1/queue/pause", d.requireWrite(d.handleAPIQueueGlobalPause))
	mux.HandleFunc("POST /api/v1/queue/resume", d.requireWrite(d.handleAPIQueueGlobalResume))
	mux.HandleFunc("POST /api/v1/queue/pause-pp", d.requireWrite(d.handleAPIQueuePausePP))
	mux.HandleFunc("POST /api/v1/queue/resume-pp", d.requireWrite(d.handleAPIQueueResumePP))
	mux.HandleFunc("POST /api/v1/queue/reorder", d.requireWrite(d.handleAPIQueueReorder))
	mux.HandleFunc("POST /api/v1/queue/speedlimit", d.requireWrite(d.handleAPIQueueSpeedLimit))
	mux.HandleFunc("PUT /api/v1/queue/end-action", d.requireWrite(d.handleAPIQueueEndAction))
	mux.HandleFunc("GET /api/v1/queue/{id}/files", d.requireRead(d.handleAPIJobFiles))
	mux.HandleFunc("POST /api/v1/queue/{id}/rename", d.requireWrite(d.handleAPIJobRename))
	mux.HandleFunc("POST /api/v1/queue/{id}/pp", d.requireWrite(d.handleAPIJobPP))
	mux.HandleFunc("POST /api/v1/queue/{id}/pause", d.requireWrite(d.handleAPIJobPause))
	mux.HandleFunc("POST /api/v1/queue/{id}/resume", d.requireWrite(d.handleAPIJobResume))
	mux.HandleFunc("POST /api/v1/queue/{id}/priority", d.requireWrite(d.handleAPIJobPriority))
	mux.HandleFunc("POST /api/v1/queue/{id}/category", d.requireWrite(d.handleAPIJobCategory))
	mux.HandleFunc("POST /api/v1/queue/{id}/force", d.requireWrite(d.handleAPIJobForce))
	mux.HandleFunc("POST /api/v1/queue/{id}/password", d.requireWrite(d.handleAPIJobPassword))
	mux.HandleFunc("DELETE /api/v1/queue/{id}", d.requireWrite(d.handleAPIJobDiscard))

	mux.HandleFunc("GET /api/v1/history", d.requireRead(d.handleAPIHistory))
	mux.HandleFunc("GET /api/v1/history/{id}", d.requireRead(d.handleAPIHistoryDetail))
	mux.HandleFunc("POST /api/v1/history/{id}/retry", d.requireWrite(d.handleAPIHistoryRetry))
	mux.HandleFunc("POST /api/v1/history/{id}/claim", d.requireWrite(d.handleAPIHistoryClaim))
	mux.HandleFunc("POST /api/v1/history/{id}/forget", d.requireWrite(d.handleAPIHistoryForget))
	mux.HandleFunc("DELETE /api/v1/history/{id}", d.requireWrite(d.handleAPIHistoryDelete))
	mux.HandleFunc("POST /api/v1/importer-report", d.requireWrite(d.handleAPIImporterReport))

	mux.HandleFunc("GET /api/v1/disk", d.requireRead(d.handleAPIDisk))
	mux.HandleFunc("GET /api/v1/warnings", d.requireRead(d.handleAPIWarnings))
	mux.HandleFunc("POST /api/v1/warnings/{key}/dismiss", d.requireWrite(d.handleAPIWarningDismiss))
	mux.HandleFunc("GET /api/v1/stats", d.requireRead(d.handleAPIStats))
	mux.HandleFunc("GET /api/v1/logs", d.requireRead(d.handleAPILogs))

	mux.HandleFunc("GET /api/v1/servers", d.requireRead(d.handleAPIServersGet))
	mux.HandleFunc("PUT /api/v1/servers", d.requireWrite(d.handleAPIServersPut))
	mux.HandleFunc("POST /api/v1/servers/test", d.requireWrite(d.handleAPIServersTest))

	mux.HandleFunc("GET /api/v1/notifications", d.requireRead(d.handleAPINotificationsGet))
	mux.HandleFunc("PUT /api/v1/notifications", d.requireWrite(d.handleAPINotificationsPut))
	mux.HandleFunc("POST /api/v1/notifications/test", d.requireWrite(d.handleAPINotificationsTest))

	mux.HandleFunc("GET /api/v1/schedules", d.requireRead(d.handleAPISchedulesGet))
	mux.HandleFunc("PUT /api/v1/schedules", d.requireWrite(d.handleAPISchedulesPut))
	mux.HandleFunc("POST /api/v1/schedules/{id}/run", d.requireWrite(d.handleAPIScheduleRun))

	mux.HandleFunc("GET /api/v1/rss", d.requireRead(d.handleAPIRSSGet))
	mux.HandleFunc("PUT /api/v1/rss", d.requireWrite(d.handleAPIRSSPut))
	mux.HandleFunc("POST /api/v1/rss/{id}/read", d.requireWrite(d.handleAPIRSSRead))
	mux.HandleFunc("POST /api/v1/rss/{id}/preview", d.requireWrite(d.handleAPIRSSPreview))
	mux.HandleFunc("POST /api/v1/rss/{id}/download", d.requireWrite(d.handleAPIRSSDownload))

	mux.HandleFunc("GET /api/v1/categories", d.requireRead(d.handleAPICategoriesGet))
	mux.HandleFunc("PUT /api/v1/categories/{name}", d.requireWrite(d.handleAPICategoryPut))
	mux.HandleFunc("POST /api/v1/categories/{name}/bind", d.requireWrite(d.handleAPICategoryBind))
	mux.HandleFunc("DELETE /api/v1/categories/{name}", d.requireWrite(d.handleAPICategoryDelete))

	mux.HandleFunc("GET /api/v1/settings", d.requireRead(d.handleAPISettingsGet))
	mux.HandleFunc("PUT /api/v1/settings", d.requireWrite(d.handleAPISettingsPut))
	mux.HandleFunc("POST /api/v1/settings/rebind", d.requireWrite(d.handleAPIRebind))
	mux.HandleFunc("GET /api/v1/settings/export", d.requireRead(d.handleAPIConfigExport))
	mux.HandleFunc("POST /api/v1/settings/export", d.requireWrite(d.handleAPIConfigExportSecrets))
	mux.HandleFunc("GET /api/v1/diagnostics", d.requireRead(d.handleAPIDiagnostics))
	mux.HandleFunc("POST /api/v1/settings/init-root", d.requireWrite(d.handleAPISettingsInitRoot))

	mux.HandleFunc("GET /api/v1/keys", d.requireRead(d.handleAPIKeysGet))
	mux.HandleFunc("POST /api/v1/keys/regenerate", d.requireWrite(d.handleAPIKeysRegenerate))

	mux.HandleFunc("POST /api/v1/import/{source}/{action}", d.requireWrite(d.handleAPIImport))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

func decodeJSON(r *http.Request, dst any, maxBytes int64) error {
	if maxBytes <= 0 {
		maxBytes = 1 << 20
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, maxBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return errors.New("invalid JSON request body")
	}
	return nil
}

func extractAPIKeyHeader(r *http.Request) string {
	if k := strings.TrimSpace(r.Header.Get("X-Api-Key")); k != "" {
		return k
	}
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	return ""
}

func (d *daemon) authenticate(r *http.Request, requireCSRF bool, allowNZBKey bool) (bool, string) {
	_, cfg := d.snapshot()
	if !cfg.Auth.SetupComplete {
		return false, "initial setup required"
	}
	if key := extractAPIKeyHeader(r); key != "" {
		if matchSecret(key, cfg.APIKey) {
			return true, ""
		}
		if allowNZBKey && matchSecret(key, cfg.NZBKey) {
			return true, ""
		}
		return false, "invalid API key"
	}
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return false, "authentication required"
	}
	sess, ok := lookupSession(d.db, c.Value)
	if !ok {
		return false, "session expired"
	}
	if requireCSRF {
		gotCSRF := strings.TrimSpace(r.Header.Get("X-CSRF-Token"))
		if !matchSecret(gotCSRF, sess.CSRFToken) {
			return false, "invalid CSRF token"
		}
	}
	return true, ""
}

func (d *daemon) requireRead(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if ok, msg := d.authenticate(r, false, false); !ok {
			writeErr(w, http.StatusUnauthorized, msg)
			return
		}
		next(w, r)
	}
}

func (d *daemon) requireWrite(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if ok, msg := d.authenticate(r, true, false); !ok {
			status := http.StatusUnauthorized
			if msg == "invalid CSRF token" {
				status = http.StatusForbidden
			}
			writeErr(w, status, msg)
			return
		}
		next(w, r)
	}
}

func (d *daemon) requireAdd(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if ok, msg := d.authenticate(r, true, true); !ok {
			status := http.StatusUnauthorized
			if msg == "invalid CSRF token" {
				status = http.StatusForbidden
			}
			writeErr(w, status, msg)
			return
		}
		next(w, r)
	}
}

func (d *daemon) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	root, cfg := d.snapshot()
	resp := map[string]any{
		"authenticated":  false,
		"setup_complete": cfg.Auth.SetupComplete,
		"initialized":    root != nil,
		"listen":         cfg.listenAddr(),
		"version":        sabVersion,
	}
	if cfg.Auth.SetupComplete {
		if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
			if sess, ok := lookupSession(d.db, c.Value); ok {
				resp["authenticated"] = true
				resp["username"] = sess.Username
				resp["csrf_token"] = sess.CSRFToken
			}
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (d *daemon) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	_, cfg := d.snapshot()
	if !cfg.Auth.SetupComplete {
		writeErr(w, http.StatusPreconditionRequired, "complete initial setup first")
		return
	}
	if !d.loginLimiter.allow(r.RemoteAddr) {
		writeErr(w, http.StatusTooManyRequests, "too many failed login attempts, wait a minute")
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &req, 4096); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	userOK := matchSecret(strings.TrimSpace(req.Username), cfg.Auth.Username)
	passOK := verifyPassword(cfg.Auth.PasswordHash, req.Password)
	if !userOK || !passOK {
		d.loginLimiter.recordFailure(r.RemoteAddr)
		writeErr(w, http.StatusUnauthorized, "invalid username or password")
		return
	}
	d.loginLimiter.reset(r.RemoteAddr)
	tok, csrf, err := createSession(d.db, cfg.Auth.Username)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "failed to create session")
		return
	}
	setSessionCookie(w, r, tok, false)
	writeJSON(w, http.StatusOK, map[string]any{
		"username":   cfg.Auth.Username,
		"csrf_token": csrf,
	})
}

func (d *daemon) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		if sess, ok := lookupSession(d.db, c.Value); ok {
			gotCSRF := strings.TrimSpace(r.Header.Get("X-CSRF-Token"))
			if !matchSecret(gotCSRF, sess.CSRFToken) {
				writeErr(w, http.StatusForbidden, "invalid CSRF token")
				return
			}
			deleteSession(d.db, c.Value)
		}
	}
	setSessionCookie(w, r, "", true)
	writeJSON(w, http.StatusOK, map[string]any{"status": true})
}

var errSetupComplete = errors.New("setup already completed")

func (d *daemon) handleSetup(w http.ResponseWriter, r *http.Request) {
	if !requestDirectLoopback(r) {
		writeErr(w, http.StatusForbidden, "first-run setup is only permitted from localhost")
		return
	}
	d.setupMu.Lock()
	defer d.setupMu.Unlock()
	_, cfg := d.snapshot()
	if cfg.Auth.SetupComplete {
		writeErr(w, http.StatusConflict, errSetupComplete.Error())
		return
	}
	var req struct {
		Username     string `json:"username"`
		Password     string `json:"password"`
		Listen       string `json:"listen"`
		DownloadRoot string `json:"download_root"`
		FloorBytes   int64  `json:"floor_bytes"`
		Precheck     *bool  `json:"precheck"`
		Categories   []struct {
			Name      string `json:"name"`
			Path      string `json:"path"`
			StagePath string `json:"stage_path"`
			WorkPath  string `json:"work_path"`
		} `json:"categories"`
	}
	if err := decodeJSON(r, &req, 64<<10); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	user := strings.TrimSpace(req.Username)
	if user == "" || len(user) > 64 || strings.ContainsAny(user, "\r\n\x00 ") {
		writeErr(w, http.StatusBadRequest, "username must be 1-64 non-space characters")
		return
	}
	probe := cfg
	if strings.TrimSpace(req.Listen) != "" {
		probe.Listen = strings.TrimSpace(req.Listen)
	}
	if req.FloorBytes < 0 {
		writeErr(w, http.StatusBadRequest, "floor_bytes must be positive")
		return
	}
	if req.FloorBytes > 0 {
		probe.Floor = req.FloorBytes
	}
	if err := validateConfig(probe); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	hash, err := hashPassword(req.Password)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.DownloadRoot) != "" {
		p, err := d.bindPathClean(req.DownloadRoot)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := d.bindDownloadRoot(p); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	for _, c := range req.Categories {
		if strings.TrimSpace(c.Name) == "" || strings.TrimSpace(c.Path) == "" {
			continue
		}
		if err := d.bindCategoryRootWithWork(strings.ToLower(strings.TrimSpace(c.Name)), c.Path, c.StagePath, c.WorkPath); err != nil {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("bind %s: %v", c.Name, err))
			return
		}
	}
	prevListen := cfg.listenAddr()
	if err := d.updateConfig(func(c *config) error {
		if c.Auth.SetupComplete {
			return errSetupComplete
		}
		c.Auth = authConfig{
			Username:      user,
			PasswordHash:  hash,
			SetupComplete: true,
		}
		if strings.TrimSpace(req.Listen) != "" {
			c.Listen = strings.TrimSpace(req.Listen)
		}
		if req.FloorBytes > 0 {
			c.Floor = req.FloorBytes
		}
		if req.Precheck != nil {
			c.Precheck = *req.Precheck
		}
		if c.APIKey == "" {
			c.APIKey = randomHexKey(16)
		}
		if c.NZBKey == "" {
			c.NZBKey = randomHexKey(16)
		}
		return nil
	}); err != nil {
		if errors.Is(err, errSetupComplete) {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	tok, csrf, err := createSession(d.db, user)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "setup saved but session creation failed")
		return
	}
	setSessionCookie(w, r, tok, false)
	_, updated := d.snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"username":         user,
		"csrf_token":       csrf,
		"api_key":          updated.APIKey,
		"nzb_key":          updated.NZBKey,
		"listen":           updated.listenAddr(),
		"restart_required": updated.listenAddr() != prevListen,
	})
}

func (d *daemon) handleAPIQueue(w http.ResponseWriter, r *http.Request) {
	_, cfg := d.snapshot()
	cat := r.URL.Query().Get("category")
	items, err := d.listQueue(cat)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if items == nil {
		items = []queueJobView{}
	}
	paused, pauseUntil := getGlobalPause(d.db)
	pausedPP := getGlobalPausePP(d.db)
	snap := d.tracker.snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"paused":                     paused,
		"pause_until":                pauseUntil,
		"paused_pp":                  pausedPP,
		"speed_bytes_per_sec":        int64(snap.SpeedBPS),
		"rate_limit_bytes":           cfg.RateLimit,
		"rate_limit_percent":         cfg.rateLimitPercent(),
		"effective_rate_limit_bytes": cfg.effectiveRateLimit(),
		"end_of_queue_action":        getEndOfQueueAction(d.db),
		"active_job":                 snap.ActiveJob,
		"post_job":                   snap.PostJob,
		"items":                      items,
	})
}

// handleAPIJobFiles returns a queued job's files with their progress and the
// current attempt's stage log, which says what each step did and why.
func (d *daemon) handleAPIJobFiles(w http.ResponseWriter, r *http.Request) {
	id, err := jobID(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	files, err := jobFiles(d.db, id)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	var raw string
	_ = d.db.QueryRow("SELECT coalesce(a.stage_log,'[]') FROM jobs j JOIN attempts a ON a.id=j.attempt WHERE j.id=?", id).Scan(&raw)
	stages := []stageEntry{}
	_ = json.Unmarshal([]byte(raw), &stages)
	writeJSON(w, http.StatusOK, map[string]any{"files": files, "stage_log": stages})
}

func (d *daemon) handleAPIJobRename(w http.ResponseWriter, r *http.Request) {
	id, err := jobID(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var req struct {
		Name     string `json:"name"`
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &req, 4096); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := renameJob(d.db, id, req.Name, req.Password); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": true})
}

func (d *daemon) handleAPIJobPP(w http.ResponseWriter, r *http.Request) {
	id, err := jobID(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var req struct {
		PP int `json:"pp"`
	}
	if err := decodeJSON(r, &req, 1024); err != nil || req.PP < 0 || req.PP > 3 {
		writeErr(w, http.StatusBadRequest, "pp must be 0, 1, 2 or 3")
		return
	}
	ok, err := setJobPP(d.db, id, req.PP)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !ok {
		writeErr(w, http.StatusConflict, "post-processing already started or job not queued")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"pp": req.PP})
}

func (d *daemon) handleAPIQueueAdd(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxNZBSize+(1<<20))
	if err := r.ParseMultipartForm(4 << 20); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid multipart upload or NZB exceeds limit")
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()
	file, hdr, err := r.FormFile("file")
	if err != nil {
		file, hdr, err = r.FormFile("name")
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, "missing NZB file upload")
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxNZBSize+1))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "failed reading NZB upload")
		return
	}
	if len(data) > maxNZBSize {
		writeErr(w, http.StatusRequestEntityTooLarge, errNZBSize.Error())
		return
	}
	cat := strings.TrimSpace(r.FormValue("category"))
	if cat == "" || cat == "*" || strings.EqualFold(cat, "default") {
		cat = "default"
	}
	_, cfg := d.snapshot()
	prio := cfg.rules(cat).Priority
	if rawPrio := strings.TrimSpace(r.FormValue("priority")); rawPrio != "" {
		p, err := strconv.Atoi(rawPrio)
		if err != nil || p < -1 || p > 1 {
			writeErr(w, http.StatusBadRequest, "priority must be -1, 0 or 1")
			return
		}
		prio = p
	}
	pw := r.FormValue("password")
	name := strings.TrimSpace(r.FormValue("name_override"))
	if name == "" && hdr != nil {
		name = hdr.Filename
	}
	id, err := enqueueBytes(d.db, d.stateDir, name, data, cat, prio, pw, false)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	d.notifyJobAdded(id)
	d.wake()
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":     id,
		"nzo_id": fmt.Sprintf("SABnzbd_nzo_%d", id),
	})
}

func (d *daemon) handleAPIQueueAddURL(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL      string `json:"url"`
		Category string `json:"category"`
		Priority *int   `json:"priority"`
		Name     string `json:"name"`
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &req, 16<<10); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	_, cfg := d.snapshot()
	fetchedName, data, err := fetchNZBURL(r.Context(), req.URL, cfg.AllowPrivateURLs)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	cat := strings.TrimSpace(req.Category)
	if cat == "" || cat == "*" || strings.EqualFold(cat, "default") {
		cat = "default"
	}
	prio := cfg.rules(cat).Priority
	if req.Priority != nil {
		prio = *req.Priority
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = fetchedName
	}
	id, err := enqueueBytes(d.db, d.stateDir, name, data, cat, prio, req.Password, false)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	d.notifyJobAdded(id)
	d.wake()
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":     id,
		"nzo_id": fmt.Sprintf("SABnzbd_nzo_%d", id),
	})
}

func (d *daemon) handleAPIQueueGlobalPause(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Minutes int `json:"minutes"`
	}
	_ = decodeJSON(r, &req, 1024)
	if req.Minutes < 0 || req.Minutes > 10080 {
		writeErr(w, http.StatusBadRequest, "minutes must be between 0 and 10080")
		return
	}
	if err := setGlobalPause(d.db, true, req.Minutes); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	d.wake()
	paused, until := getGlobalPause(d.db)
	writeJSON(w, http.StatusOK, map[string]any{"paused": paused, "pause_until": until})
}

func (d *daemon) handleAPIQueueGlobalResume(w http.ResponseWriter, r *http.Request) {
	if err := setGlobalPause(d.db, false, 0); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	d.wake()
	writeJSON(w, http.StatusOK, map[string]any{"paused": false, "pause_until": 0})
}

func (d *daemon) handleAPIQueuePausePP(w http.ResponseWriter, r *http.Request) {
	if err := setGlobalPausePP(d.db, true); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"paused_pp": true})
}

func (d *daemon) handleAPIQueueResumePP(w http.ResponseWriter, r *http.Request) {
	if err := setGlobalPausePP(d.db, false); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	d.wake()
	writeJSON(w, http.StatusOK, map[string]any{"paused_pp": false})
}

func (d *daemon) handleAPIQueueReorder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID       int64 `json:"id"`
		Position int   `json:"position"`
	}
	if err := decodeJSON(r, &req, 4096); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	idx, prio, err := reorderJob(d.db, req.ID, req.Position)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"index": idx, "priority": prio})
}

func (d *daemon) handleAPIJobPause(w http.ResponseWriter, r *http.Request) {
	id, err := jobID(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := d.pauseJob(id); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": true})
}

func (d *daemon) handleAPIJobResume(w http.ResponseWriter, r *http.Request) {
	id, err := jobID(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := d.resumeJob(id); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": true})
}

func (d *daemon) handleAPIJobPriority(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Priority int `json:"priority"`
	}
	if err := decodeJSON(r, &req, 1024); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := setPriority(d.db, r.PathValue("id"), strconv.Itoa(req.Priority)); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": true})
}

func (d *daemon) handleAPIJobCategory(w http.ResponseWriter, r *http.Request) {
	id, err := jobID(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var req struct {
		Category string `json:"category"`
	}
	if err := decodeJSON(r, &req, 1024); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := changeCategory(d.db, id, req.Category); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": true})
}

func (d *daemon) handleAPIJobForce(w http.ResponseWriter, r *http.Request) {
	if err := force(d.db, r.PathValue("id")); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	d.wake()
	writeJSON(w, http.StatusOK, map[string]any{"status": true})
}

func (d *daemon) handleAPIJobPassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &req, 4096); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := supplyPassword(d.db, r.PathValue("id"), strings.NewReader(req.Password)); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	d.wake()
	writeJSON(w, http.StatusOK, map[string]any{"status": true})
}

func (d *daemon) handleAPIJobDiscard(w http.ResponseWriter, r *http.Request) {
	id, err := jobID(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := d.discardJob(id); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": true})
}

func (d *daemon) handleAPIHistory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	cat := q.Get("category")
	state := q.Get("state")
	failedOnly := q.Get("failed_only") == "1" || q.Get("failed_only") == "true"
	all, err := d.listHistory(cat, state, failedOnly, nil)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	total := len(all)
	start, _ := strconv.Atoi(q.Get("start"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	if start < 0 {
		start = 0
	}
	if start > len(all) {
		start = len(all)
	}
	paged := all[start:]
	if limit > 0 && limit < len(paged) {
		paged = paged[:limit]
	}
	if paged == nil {
		paged = []historyJobView{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"total": total,
		"items": paged,
	})
}

func (d *daemon) handleAPIHistoryDetail(w http.ResponseWriter, r *http.Request) {
	id, err := jobID(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	items, err := d.listHistory("", "", false, []int64{id})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if len(items) == 0 {
		writeErr(w, http.StatusNotFound, "history entry not found")
		return
	}
	type attemptDetail struct {
		ID              int64        `json:"id"`
		StartedAt       int64        `json:"started_at"`
		EndedAt         *int64       `json:"ended_at,omitempty"`
		Outcome         string       `json:"outcome"`
		DownloadSeconds int64        `json:"download_seconds"`
		PostprocSeconds int64        `json:"postproc_seconds"`
		CleanupReason   string       `json:"cleanup_reason,omitempty"`
		CleanupError    string       `json:"cleanup_error,omitempty"`
		CleanedAt       *int64       `json:"cleaned_at,omitempty"`
		StageLog        []stageEntry `json:"stage_log,omitempty"`
	}
	attempts := []attemptDetail{}
	rows, err := d.db.Query(`SELECT id,started_at,ended_at,outcome,download_seconds,postproc_seconds,
		coalesce(cleanup_reason,''),cleanup_error,cleaned_at,coalesce(stage_log,'[]')
		FROM attempts WHERE job=? ORDER BY id DESC`, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for rows.Next() {
		var a attemptDetail
		var ended, cleaned sql.NullInt64
		var stageRaw string
		if err = rows.Scan(&a.ID, &a.StartedAt, &ended, &a.Outcome, &a.DownloadSeconds, &a.PostprocSeconds,
			&a.CleanupReason, &a.CleanupError, &cleaned, &stageRaw); err != nil {
			rows.Close()
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if ended.Valid {
			a.EndedAt = &ended.Int64
		}
		if cleaned.Valid {
			a.CleanedAt = &cleaned.Int64
		}
		_ = json.Unmarshal([]byte(stageRaw), &a.StageLog)
		attempts = append(attempts, a)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	type disposalDetail struct {
		Attempt int64  `json:"attempt"`
		Path    string `json:"path"`
		Bytes   int64  `json:"bytes"`
		Reason  string `json:"reason"`
		At      int64  `json:"at"`
	}
	disposals := []disposalDetail{}
	drows, err := d.db.Query(`SELECT dp.attempt,dp.path,dp.bytes,dp.reason,dp.at
		FROM disposals dp JOIN attempts a ON a.id=dp.attempt WHERE a.job=? ORDER BY dp.id DESC`, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for drows.Next() {
		var dp disposalDetail
		if err = drows.Scan(&dp.Attempt, &dp.Path, &dp.Bytes, &dp.Reason, &dp.At); err != nil {
			drows.Close()
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		disposals = append(disposals, dp)
	}
	drows.Close()
	if err = drows.Err(); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"job":       items[0],
		"attempts":  attempts,
		"disposals": disposals,
	})
}

func (d *daemon) handleAPIHistoryRetry(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}
	_ = decodeJSON(r, &req, 4096)
	if err := retryWithPassword(d.db, r.PathValue("id"), req.Password); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	d.wake()
	writeJSON(w, http.StatusOK, map[string]any{"status": true})
}

func (d *daemon) handleAPIHistoryClaim(w http.ResponseWriter, r *http.Request) {
	id, err := jobID(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := claimJob(d.db, id); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	d.wakeCleanup()
	writeJSON(w, http.StatusOK, map[string]any{"status": true})
}

func (d *daemon) handleAPIHistoryForget(w http.ResponseWriter, r *http.Request) {
	if err := forget(d.db, r.PathValue("id")); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": true})
}

func (d *daemon) handleAPIHistoryDelete(w http.ResponseWriter, r *http.Request) {
	id, err := jobID(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	delFiles := r.URL.Query().Get("del_files") == "1" || r.URL.Query().Get("del_files") == "true"
	if err := deleteHistory(d.db, id, delFiles); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if delFiles {
		d.wakeCleanup()
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": true})
}

func (d *daemon) handleAPIDisk(w http.ResponseWriter, r *http.Request) {
	rep, warnings, lowSpace, stalled, err := d.buildDiskReport()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"report":           rep,
		"warnings":         warnings,
		"low_space_paused": lowSpace,
		"stalled_queue":    stalled,
	})
}

func (d *daemon) handleAPIWarnings(w http.ResponseWriter, r *http.Request) {
	_, warnings, _, _, err := d.buildDiskReport()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if warnings == nil {
		warnings = []systemWarning{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"warnings": warnings})
}

func (d *daemon) handleAPIWarningDismiss(w http.ResponseWriter, r *http.Request) {
	if err := d.dismissWarnings(r.PathValue("key")); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": true})
}

func (d *daemon) handleAPIStats(w http.ResponseWriter, r *http.Request) {
	stats, err := d.buildProviderStats()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	snap := d.tracker.snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"providers":      stats,
		"uptime_seconds": snap.UptimeSeconds,
		"speed_bps":      int64(snap.SpeedBPS),
	})
}

func (d *daemon) handleAPILogs(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	level := r.URL.Query().Get("level")
	entries := d.logs.list(limit, level)
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

type apiServerView struct {
	Name        string `json:"name"`
	Address     string `json:"address"`
	Username    string `json:"username"`
	HasPassword bool   `json:"has_password"`
	Connections int    `json:"connections"`
	Backup      bool   `json:"backup"`
	Plaintext   bool   `json:"plaintext"`
	Retention   int    `json:"retention"`
	Enabled     bool   `json:"enabled"`
	Priority    int    `json:"priority"`
	// Quota fields: QuotaUsed counts this cycle, which began on QuotaCycleStart.
	QuotaBytes      int64  `json:"quota_bytes"`
	QuotaResetDay   int    `json:"quota_reset_day"`
	QuotaUsed       int64  `json:"quota_used"`
	QuotaCycleStart string `json:"quota_cycle_start,omitempty"`
	ExpireDate      string `json:"expire_date"`
	// Unavailable says why downloads skip the server, if they do.
	Unavailable string `json:"unavailable,omitempty"`
	// ActiveConnections and MaxConnections are live while a download runs.
	ActiveConnections int `json:"active_connections"`
}

func (d *daemon) handleAPIServersGet(w http.ResponseWriter, r *http.Request) {
	_, cfg := d.snapshot()
	now := time.Now()
	used, err := quotaUsed(d.db, cfg, now)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	live := map[string]int{}
	for _, p := range d.tracker.serverStats() {
		live[p.Name] = p.ActiveConnections
	}
	out := make([]apiServerView, 0, len(cfg.Servers))
	for i, s := range cfg.Servers {
		v := apiServerView{
			Name:              s.label(i),
			Address:           s.Address,
			Username:          s.Username,
			HasPassword:       s.Password != "",
			Connections:       max(1, s.Connections),
			Backup:            s.Backup,
			Plaintext:         s.Plaintext,
			Retention:         s.Retention,
			Enabled:           s.isEnabled(),
			Priority:          s.priority(),
			QuotaBytes:        s.QuotaBytes,
			QuotaResetDay:     s.QuotaResetDay,
			QuotaUsed:         used[s.label(i)],
			ExpireDate:        s.ExpireDate,
			Unavailable:       s.unavailable(used[s.label(i)], now),
			ActiveConnections: live[s.label(i)],
		}
		if s.QuotaBytes > 0 {
			v.QuotaCycleStart = quotaCycleStart(s.QuotaResetDay, now)
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, map[string]any{"servers": out})
}

func (d *daemon) handleAPIServersPut(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Servers []struct {
			Name         string `json:"name"`
			Address      string `json:"address"`
			Username     string `json:"username"`
			Password     string `json:"password"`
			KeepPassword bool   `json:"keep_password"`
			Connections  int    `json:"connections"`
			Backup       bool   `json:"backup"`
			Plaintext    bool   `json:"plaintext"`
			Retention    int    `json:"retention"`
			Enabled      *bool  `json:"enabled"`
			Priority     *int   `json:"priority"`
			QuotaBytes   int64  `json:"quota_bytes"`
			QuotaReset   int    `json:"quota_reset_day"`
			ExpireDate   string `json:"expire_date"`
		} `json:"servers"`
	}
	if err := decodeJSON(r, &req, 256<<10); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := d.updateConfig(func(c *config) error {
		oldByAddr := map[string]string{}
		for _, old := range c.Servers {
			oldByAddr[old.Address+"|"+old.Username] = old.Password
		}
		var next []serverConfig
		for i, s := range req.Servers {
			pw := s.Password
			if s.KeepPassword && pw == "" {
				pw = oldByAddr[s.Address+"|"+s.Username]
			}
			en := true
			if s.Enabled != nil {
				en = *s.Enabled
			}
			sc := serverConfig{
				Name:          strings.TrimSpace(s.Name),
				Address:       strings.TrimSpace(s.Address),
				Username:      s.Username,
				Password:      pw,
				Connections:   s.Connections,
				Backup:        s.Backup,
				Plaintext:     s.Plaintext,
				Retention:     s.Retention,
				Enabled:       &en,
				Priority:      s.Priority,
				QuotaBytes:    s.QuotaBytes,
				QuotaResetDay: s.QuotaReset,
				ExpireDate:    strings.TrimSpace(s.ExpireDate),
			}
			if err := validateServer(i, sc); err != nil {
				return err
			}
			next = append(next, sc)
		}
		c.Servers = next
		return nil
	}); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	d.handleAPIServersGet(w, r)
}

func (d *daemon) handleAPIServersTest(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name         string `json:"name"`
		Address      string `json:"address"`
		Username     string `json:"username"`
		Password     string `json:"password"`
		KeepPassword bool   `json:"keep_password"`
		Plaintext    bool   `json:"plaintext"`
	}
	if err := decodeJSON(r, &req, 16<<10); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	pw := req.Password
	if req.KeepPassword && pw == "" {
		_, cfg := d.snapshot()
		for _, s := range cfg.Servers {
			if s.Address == req.Address && s.Username == req.Username {
				pw = s.Password
				break
			}
		}
	}
	sc := serverConfig{
		Name:        req.Name,
		Address:     strings.TrimSpace(req.Address),
		Username:    req.Username,
		Password:    pw,
		Connections: 1,
		Plaintext:   req.Plaintext,
	}
	writeServerTest(w, r, sc)
}

func writeServerTest(w http.ResponseWriter, r *http.Request, sc serverConfig) {
	dur, err := testServerConnection(r.Context(), sc)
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

type apiCategoryView struct {
	Name      string `json:"name"`
	Bound     bool   `json:"bound"`
	Path      string `json:"path,omitempty"`
	StagePath string `json:"stage_path,omitempty"`
	Online    bool   `json:"online"`
	WorkPath  string `json:"work_path,omitempty"`
	Error     string `json:"error,omitempty"`
	Policy    policy `json:"policy"`
	Webhook   struct {
		URLMasked string `json:"url_masked,omitempty"`
		HasSecret bool   `json:"has_secret"`
	} `json:"webhook"`
}

func (d *daemon) handleAPICategoriesGet(w http.ResponseWriter, r *http.Request) {
	_, cfg := d.snapshot()
	namesSet := map[string]bool{"default": true, "tv": true, "movies": true}
	for k := range cfg.Categories {
		namesSet[k] = true
	}
	for k := range cfg.roots {
		namesSet[k] = true
	}
	var names []string
	for k := range namesSet {
		names = append(names, k)
	}
	slices.Sort(names)
	var out []apiCategoryView
	for _, name := range names {
		view := apiCategoryView{
			Name:   name,
			Policy: cfg.rules(name),
		}
		view.Webhook.URLMasked = maskNotificationURL(view.Policy.PostWebhookURL)
		view.Webhook.HasSecret = view.Policy.PostWebhookSecret != ""
		if dest := cfg.roots[name]; dest != nil && dest.out != nil {
			view.Bound = true
			view.Path = dest.out.path
			if dest.stage != nil {
				view.StagePath = dest.stage.path
			}
			if dest.work != nil {
				view.WorkPath = dest.work.path
			}
			if _, err := dest.out.open(); err != nil {
				view.Online = false
				view.Error = err.Error()
			} else if dest.work != nil {
				if _, werr := dest.work.open(); werr != nil {
					view.Online = false
					view.Error = werr.Error()
				} else {
					view.Online = true
				}
			} else {
				view.Online = true
			}
		}
		out = append(out, view)
	}
	writeJSON(w, http.StatusOK, map[string]any{"categories": out})
}

func (d *daemon) handleAPICategoryPut(w http.ResponseWriter, r *http.Request) {
	name := strings.ToLower(strings.TrimSpace(r.PathValue("name")))
	if !categoryName.MatchString(name) {
		writeErr(w, http.StatusBadRequest, "invalid category name")
		return
	}
	// Leaving the webhook fields out keeps them; an empty URL removes the
	// webhook and its secret.
	var req struct {
		policy
		WebhookURL    *string `json:"post_webhook_url"`
		WebhookSecret *string `json:"post_webhook_secret"`
	}
	if err := decodeJSON(r, &req, 16<<10); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	pol := req.policy
	if pol.Content != "" {
		v := pol.Content == "video"
		pol.VideoOnly = &v
	}
	if err := d.updateConfig(func(c *config) error {
		if c.Categories == nil {
			c.Categories = map[string]policy{}
		}
		old := c.Categories[name]
		pol.PostWebhookURL, pol.PostWebhookSecret = old.PostWebhookURL, old.PostWebhookSecret
		if req.WebhookURL != nil {
			pol.PostWebhookURL = strings.TrimSpace(*req.WebhookURL)
		}
		if req.WebhookSecret != nil && *req.WebhookSecret != "" {
			pol.PostWebhookSecret = *req.WebhookSecret
		}
		if pol.PostWebhookURL == "" {
			pol.PostWebhookSecret = ""
		}
		c.Categories[name] = pol
		return nil
	}); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	d.handleAPICategoriesGet(w, r)
}

func (d *daemon) handleAPICategoryBind(w http.ResponseWriter, r *http.Request) {
	name := strings.ToLower(strings.TrimSpace(r.PathValue("name")))
	if !categoryName.MatchString(name) {
		writeErr(w, http.StatusBadRequest, "invalid category name")
		return
	}
	var req struct {
		Path      string `json:"path"`
		StagePath string `json:"stage_path"`
		WorkPath  string `json:"work_path"`
	}
	if err := decodeJSON(r, &req, 8192); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	p, err := d.bindPathClean(req.Path)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var sp, wp string
	if strings.TrimSpace(req.StagePath) != "" {
		sp, err = d.bindPathClean(req.StagePath)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if strings.TrimSpace(req.WorkPath) != "" {
		wp, err = d.bindPathClean(req.WorkPath)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if err := d.bindCategoryRootWithWork(name, p, sp, wp); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	d.handleAPICategoriesGet(w, r)
}

func (d *daemon) handleAPICategoryDelete(w http.ResponseWriter, r *http.Request) {
	name := strings.ToLower(strings.TrimSpace(r.PathValue("name")))
	if !categoryName.MatchString(name) || name == "default" {
		writeErr(w, http.StatusBadRequest, "cannot delete default or invalid category")
		return
	}
	var hasRoot bool
	_ = d.db.QueryRow("SELECT EXISTS(SELECT 1 FROM roots WHERE category=?)", name).Scan(&hasRoot)
	if hasRoot {
		writeErr(w, http.StatusConflict, "bound category roots cannot be deleted through the API to preserve disk ownership")
		return
	}
	if err := d.updateConfig(func(c *config) error {
		delete(c.Categories, name)
		return nil
	}); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": true})
}

func (d *daemon) handleAPISettingsGet(w http.ResponseWriter, r *http.Request) {
	root, cfg := d.snapshot()
	snap := d.tracker.snapshot()
	dlRoot := ""
	if root != nil {
		dlRoot = root.Name()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"listen":                     cfg.listenAddr(),
		"download_root":              dlRoot,
		"state_dir":                  d.statePath,
		"floor_bytes":                cfg.Floor,
		"precheck":                   cfg.Precheck,
		"rate_limit_bytes":           cfg.RateLimit,
		"rate_limit_percent":         cfg.rateLimitPercent(),
		"effective_rate_limit_bytes": cfg.effectiveRateLimit(),
		"end_of_queue_action":        getEndOfQueueAction(d.db),
		"failure_cap":                cfg.failureCap(),
		"failure_window_hours":       int(cfg.failureWindowSeconds() / 3600),
		"nzb_retention_days":         cfg.nzbRetentionDays(),
		"watch_dir":                  cfg.WatchDir,
		"watch_category":             cfg.WatchCategory,
		"watch_interval_seconds":     int(cfg.watchInterval() / time.Second),
		"watch_last_scan":            snap.WatchScan,
		"watch_rejected":             snap.WatchRejected,
		"allow_private_urls":         cfg.AllowPrivateURLs,
		"auth_username":              cfg.Auth.Username,
		"duplicate_mode":             cfg.duplicateMode(),
		"smart_duplicate_mode":       cfg.smartDuplicateMode(),
		"duplicate_window_days":      int(cfg.duplicateWindow() / 86400),
		"unwanted_extensions":        append([]string{}, cfg.UnwantedExtensions...),
		"unwanted_mode":              cmp.Or(cfg.UnwantedMode, "reject"),
		"ignore_samples":             cmp.Or(cfg.IgnoreSamples, "off"),
		// Saved passwords are write-only, like server passwords.
		"saved_password_count":    len(cfg.Passwords),
		"history_retention_days":  cfg.HistoryRetentionDays,
		"history_retention_count": cfg.HistoryRetentionCount,
	})
}

func (d *daemon) handleAPISettingsPut(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Listen             *string   `json:"listen"`
		FloorBytes         *int64    `json:"floor_bytes"`
		Precheck           *bool     `json:"precheck"`
		RateLimitBytes     *int64    `json:"rate_limit_bytes"`
		RateLimitPercent   *int      `json:"rate_limit_percent"`
		FailureCap         *int      `json:"failure_cap"`
		FailureWindowHours *int      `json:"failure_window_hours"`
		NZBRetentionDays   *int      `json:"nzb_retention_days"`
		WatchDir           *string   `json:"watch_dir"`
		WatchCategory      *string   `json:"watch_category"`
		WatchInterval      *int      `json:"watch_interval_seconds"`
		AllowPrivateURLs   *[]string `json:"allow_private_urls"`
		NewPassword        string    `json:"new_password"`
		CurrentPassword    string    `json:"current_password"`
		DuplicateMode      *string   `json:"duplicate_mode"`
		SmartDuplicateMode *string   `json:"smart_duplicate_mode"`
		DuplicateWindow    *int      `json:"duplicate_window_days"`
		UnwantedExtensions *[]string `json:"unwanted_extensions"`
		UnwantedMode       *string   `json:"unwanted_mode"`
		IgnoreSamples      *string   `json:"ignore_samples"`
		// Passwords replaces the saved archive passwords when present.
		Passwords    *[]string `json:"passwords"`
		HistoryDays  *int      `json:"history_retention_days"`
		HistoryCount *int      `json:"history_retention_count"`
	}
	if err := decodeJSON(r, &req, 64<<10); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	_, curCfg := d.snapshot()
	prevListen := curCfg.listenAddr()
	passwordChanged := false
	if err := d.updateConfig(func(c *config) error {
		if req.Listen != nil {
			c.Listen = strings.TrimSpace(*req.Listen)
		}
		if req.FloorBytes != nil {
			c.Floor = *req.FloorBytes
		}
		if req.Precheck != nil {
			c.Precheck = *req.Precheck
		}
		if req.RateLimitBytes != nil {
			c.RateLimit = *req.RateLimitBytes
			if req.RateLimitPercent == nil {
				if *req.RateLimitBytes > 0 && c.RateLimitPercent != nil && *c.RateLimitPercent == 0 {
					v := 100
					c.RateLimitPercent = &v
				} else if *req.RateLimitBytes == 0 {
					c.RateLimitPercent = nil
				}
			}
		}
		if req.RateLimitPercent != nil {
			v := *req.RateLimitPercent
			c.RateLimitPercent = &v
		}
		if req.FailureCap != nil {
			v := *req.FailureCap
			c.FailureCap = &v
		}
		if req.FailureWindowHours != nil {
			v := *req.FailureWindowHours
			c.FailureWindowHours = &v
		}
		if req.NZBRetentionDays != nil {
			v := *req.NZBRetentionDays
			c.NZBRetentionDays = &v
		}
		if req.DuplicateMode != nil {
			c.DuplicateMode = *req.DuplicateMode
		}
		if req.SmartDuplicateMode != nil {
			c.SmartDuplicateMode = *req.SmartDuplicateMode
		}
		if req.DuplicateWindow != nil {
			v := *req.DuplicateWindow
			c.DuplicateWindowDays = &v
		}
		if req.UnwantedExtensions != nil {
			c.UnwantedExtensions = normalizeStringList(*req.UnwantedExtensions, true)
		}
		if req.UnwantedMode != nil {
			c.UnwantedMode = *req.UnwantedMode
		}
		if req.IgnoreSamples != nil {
			c.IgnoreSamples = *req.IgnoreSamples
		}
		if req.Passwords != nil {
			c.Passwords = slices.DeleteFunc(slices.Clone(*req.Passwords), func(pw string) bool { return pw == "" })
		}
		if req.HistoryDays != nil {
			c.HistoryRetentionDays = *req.HistoryDays
		}
		if req.HistoryCount != nil {
			c.HistoryRetentionCount = *req.HistoryCount
		}
		if req.WatchDir != nil {
			wd := strings.TrimSpace(*req.WatchDir)
			if wd != "" {
				if err := watchDirOverlapsRoots(d.db, d.statePath, wd); err != nil {
					return err
				}
			}
			c.WatchDir = wd
		}
		if req.WatchInterval != nil {
			c.WatchIntervalSeconds = *req.WatchInterval
			if c.WatchIntervalSeconds == 10 {
				c.WatchIntervalSeconds = 0
			}
		}
		if req.WatchCategory != nil {
			c.WatchCategory = strings.TrimSpace(*req.WatchCategory)
		}
		if req.AllowPrivateURLs != nil {
			c.AllowPrivateURLs = *req.AllowPrivateURLs
		}
		if req.NewPassword != "" {
			if !verifyPassword(c.Auth.PasswordHash, req.CurrentPassword) {
				return errors.New("current password is incorrect")
			}
			hash, err := hashPassword(req.NewPassword)
			if err != nil {
				return err
			}
			c.Auth.PasswordHash = hash
			passwordChanged = true
		}
		return nil
	}); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	resp := map[string]any{"status": true}
	if passwordChanged {
		deleteAllSessions(d.db)
		if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
			if tok, csrf, err := createSession(d.db, curCfg.Auth.Username); err == nil {
				setSessionCookie(w, r, tok, false)
				w.Header().Set("X-New-CSRF-Token", csrf)
				resp["csrf_token"] = csrf
			}
		}
	}
	_, nextCfg := d.snapshot()
	resp["restart_required"] = nextCfg.listenAddr() != prevListen
	writeJSON(w, http.StatusOK, resp)
}

func (d *daemon) handleAPISettingsInitRoot(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := decodeJSON(r, &req, 4096); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	p, err := d.bindPathClean(req.Path)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := d.bindDownloadRoot(p); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"download_root": p})
}

func (d *daemon) handleAPIKeysGet(w http.ResponseWriter, r *http.Request) {
	_, cfg := d.snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"api_key": cfg.APIKey,
		"nzb_key": cfg.NZBKey,
	})
}

func (d *daemon) handleAPIKeysRegenerate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Which string `json:"which"`
	}
	if err := decodeJSON(r, &req, 1024); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	which := strings.ToLower(strings.TrimSpace(req.Which))
	if which == "" {
		which = "both"
	}
	if which != "api" && which != "nzb" && which != "both" {
		writeErr(w, http.StatusBadRequest, "which must be api, nzb or both")
		return
	}
	if err := d.updateConfig(func(c *config) error {
		if which == "api" || which == "both" {
			c.APIKey = randomHexKey(16)
		}
		if which == "nzb" || which == "both" {
			c.NZBKey = randomHexKey(16)
		}
		return nil
	}); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	_, cfg := d.snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"api_key": cfg.APIKey,
		"nzb_key": cfg.NZBKey,
	})
}

func (d *daemon) handleAPIImport(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Content string `json:"content"`
		Server  *int   `json:"server"`
		sabImportOptions
	}
	if err := decodeJSON(r, &req, 4<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var parse func(string) (sabImportResult, error)
	switch r.PathValue("source") {
	case "sab":
		parse = parseSABIni
	case "nzbget":
		parse = parseNZBGet
	default:
		writeErr(w, http.StatusNotFound, "unknown import source")
		return
	}
	parsed, err := parse(req.Content)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	switch r.PathValue("action") {
	case "preview":
		writeJSON(w, http.StatusOK, parsed)
		return
	case "test":
		if req.Server == nil || *req.Server < 0 || *req.Server >= len(parsed.Servers) {
			writeErr(w, http.StatusBadRequest, "select a server from the preview")
			return
		}
		writeServerTest(w, r, parsed.Servers[*req.Server].config())
		return
	case "apply":
	default:
		writeErr(w, http.StatusNotFound, "unknown import action")
		return
	}
	var added, skipped, notifsAdded int
	if err := d.updateConfig(func(c *config) (err error) {
		before := len(c.Notifications)
		added, skipped, err = applySABImportConfig(c, parsed, req.sabImportOptions)
		notifsAdded = len(c.Notifications) - before
		return err
	}); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":        true,
		"servers":       added,
		"skipped":       skipped,
		"notifications": notifsAdded,
		"warnings":      parsed.Warnings,
	})
}

// placeholder for Prometheus metrics handler implemented in metrics.go (Phase 4A).
var metricsHandlerHook = func(d *daemon, w http.ResponseWriter, r *http.Request) {
	writeErr(w, http.StatusNotFound, "metrics unavailable")
}

func (d *daemon) handleMetrics(w http.ResponseWriter, r *http.Request) {
	metricsHandlerHook(d, w, r)
}

// Keep unused import check satisfied if time/os needed in future edits.
var _ = time.Now
var _ = os.Stat
var _ = sql.ErrNoRows

func (d *daemon) handleAPIRebind(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Work    string            `json:"work"`
		Outputs map[string]string `json:"outputs"`
	}
	if err := decodeJSON(r, &req, 64<<10); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := d.rebind(req.Work, req.Outputs); err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"restart_required": true})
}
