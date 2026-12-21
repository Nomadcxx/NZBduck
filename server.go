package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const sabVersion = "4.5.0"

type systemWarning struct {
	Code    string `json:"code"`
	Level   string `json:"level"`
	Title   string `json:"title"`
	Message string `json:"message"`
	Time    int64  `json:"time"`
	Job     int64  `json:"job,omitempty"`
	// Key stays the same while the warning does; dismissals use it.
	Key string `json:"key"`
}

type daemon struct {
	db            *sql.DB
	stateDir      *os.File
	statePath     string
	mu            sync.RWMutex
	setupMu       sync.Mutex
	root          *os.File
	cfg           config
	boundRoots    map[string]*destination
	tracker       *runtimeTracker
	logs          *logBuffer
	loginLimiter  *loginRateLimiter
	notifier      *notifier
	scheduler     *scheduler
	rss           *rssReader
	wakeCh        chan struct{}
	workerRunning atomic.Bool
	httpMux       *http.ServeMux
	webHandler    http.Handler
}

func newDaemon(db *sql.DB, stateDir *os.File, statePath string, root *os.File, cfg config, out io.Writer) (*daemon, error) {
	d := &daemon{
		db:           db,
		stateDir:     stateDir,
		statePath:    statePath,
		root:         root,
		cfg:          cfg,
		boundRoots:   map[string]*destination{},
		tracker:      newRuntimeTracker(),
		logs:         newLogBuffer(out, 2000),
		loginLimiter: newLoginRateLimiter(),
		wakeCh:       make(chan struct{}, 1),
	}
	if err := d.refreshDestinationsLocked(true); err != nil {
		return nil, err
	}
	d.syncLogSecretsLocked()
	d.notifier = newNotifier(d.snapshot, d.logs)
	d.tracker.setNotifier(d.emitNotification)
	d.scheduler = newScheduler()
	d.rss = newRSSReader()
	d.tracker.setRateLimit(cfg.effectiveRateLimit())
	d.buildRoutes()
	return d, nil
}

func (d *daemon) close() {
	d.notifier.close()
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, dest := range d.boundRoots {
		for _, r := range []*boundRoot{dest.out, dest.stage, dest.work} {
			if r == nil {
				continue
			}
			r.mu.Lock()
			if r.dir != nil {
				r.dir.Close()
				r.dir = nil
			}
			r.mu.Unlock()
		}
	}
	if d.root != nil {
		d.root.Close()
		d.root = nil
	}
}

func (d *daemon) wake() {
	select {
	case d.wakeCh <- struct{}{}:
	default:
	}
}

func (d *daemon) wakeCleanup() {
	d.tracker.requestCleanup()
	d.wake()
}

func (d *daemon) emitNotification(ev notifyEvent) {
	if d.notifier != nil {
		d.notifier.emit(ev)
	}
}

func (d *daemon) notifyJobAdded(id int64) {
	if d.notifier == nil {
		return
	}
	var name, cat string
	var bytes int64
	if err := d.db.QueryRow("SELECT name,category,bytes FROM jobs WHERE id=?", id).Scan(&name, &cat, &bytes); err != nil {
		return
	}
	title := cleanDisplayTitle(name)
	d.emitNotification(notifyEvent{
		Type:     "add",
		Title:    "NZB queued: " + title,
		Message:  buildJobAddedMessage(title, cat, bytes),
		Severity: "info",
		JobID:    id,
		JobName:  title,
		Category: cat,
		Bytes:    bytes,
		Status:   "queued",
	})
}

func (d *daemon) snapshot() (*os.File, config) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	cfg := d.cfg
	roots := make(map[string]*destination, len(d.boundRoots))
	for k, v := range d.boundRoots {
		roots[k] = v
	}
	cfg.roots = roots
	return d.root, cfg
}

func (d *daemon) syncLogSecretsLocked() {
	secrets := []string{d.cfg.APIKey, d.cfg.NZBKey}
	if d.cfg.Auth.PasswordHash != "" {
		secrets = append(secrets, d.cfg.Auth.PasswordHash)
	}
	for _, s := range d.cfg.Servers {
		if s.Password != "" {
			secrets = append(secrets, s.Password)
		}
	}
	if d.cfg.NotifyURL != "" {
		secrets = append(secrets, d.cfg.NotifyURL)
	}
	for _, n := range d.cfg.Notifications {
		for _, sec := range []string{n.URL, n.Token, n.SMTPPass} {
			if sec != "" {
				secrets = append(secrets, sec)
			}
		}
		if isSecretUserKey(n.Type) && n.UserKey != "" {
			secrets = append(secrets, n.UserKey)
		}
	}
	for _, p := range d.cfg.Categories {
		for _, sec := range []string{p.PostWebhookURL, p.PostWebhookSecret} {
			if sec != "" {
				secrets = append(secrets, sec)
			}
		}
	}
	for _, f := range d.cfg.RSS {
		if f.URL != "" {
			secrets = append(secrets, f.URL)
			if u, err := url.Parse(f.URL); err == nil && u.RawQuery != "" {
				secrets = append(secrets, u.RawQuery)
			}
		}
	}
	d.logs.setSecrets(secrets...)
}

// refreshDestinationsLocked opens any newly bound category roots without
// closing existing open descriptors that an active post-processor may hold.
func (d *daemon) refreshDestinationsLocked(lock bool) error {
	rows, err := d.db.Query("SELECT category,staging,path,identity,token,device FROM roots WHERE ready=1")
	if err != nil {
		return err
	}
	type row struct {
		cat, path, identity, token, device string
		kind                               int
	}
	var all []row
	for rows.Next() {
		var r row
		if err = rows.Scan(&r.cat, &r.kind, &r.path, &r.identity, &r.token, &r.device); err != nil {
			rows.Close()
			return err
		}
		all = append(all, r)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	// Build immutable *destination snapshots so concurrent readers never race
	// with struct field writes while preserving existing open boundRoot FDs.
	updated := make(map[string]*destination, len(d.boundRoots)+len(all))
	for cat, existing := range d.boundRoots {
		updated[cat] = &destination{out: existing.out, stage: existing.stage, work: existing.work}
	}
	for _, r := range all {
		dest := updated[r.cat]
		if dest == nil {
			dest = &destination{}
			updated[r.cat] = dest
		}
		var cur *boundRoot
		switch r.kind {
		case rootOutput:
			cur = dest.out
		case rootStage:
			cur = dest.stage
		case rootWork:
			cur = dest.work
		}
		if cur != nil && cur.path == r.path && cur.identity == r.identity {
			continue
		}
		br := &boundRoot{
			path: r.path, identity: r.identity, token: r.token, device: r.device,
			shared: r.kind == rootOutput, lock: lock,
		}
		if _, err = br.open(); errors.Is(err, unix.EWOULDBLOCK) {
			return err
		}
		switch r.kind {
		case rootOutput:
			dest.out = br
		case rootStage:
			dest.stage = br
		case rootWork:
			dest.work = br
		}
	}
	d.boundRoots = updated
	roots := make(map[string]*destination, len(d.boundRoots))
	for k, v := range d.boundRoots {
		roots[k] = v
	}
	d.cfg.roots = roots
	return nil
}

func (d *daemon) reloadConfig() error {
	cfg, err := loadConfig(d.stateDir)
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cfg = cfg
	if err := d.refreshDestinationsLocked(true); err != nil {
		return err
	}
	d.syncLogSecretsLocked()
	d.tracker.setRateLimit(d.cfg.effectiveRateLimit())
	d.wake()
	return nil
}

func (d *daemon) updateConfig(fn func(*config) error) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	next := d.cfg
	if next.Categories != nil {
		copied := make(map[string]policy, len(next.Categories))
		for k, v := range next.Categories {
			copied[k] = v
		}
		next.Categories = copied
	}
	next.Servers = append([]serverConfig(nil), next.Servers...)
	next.AllowPrivateURLs = append([]string(nil), next.AllowPrivateURLs...)
	if len(next.Notifications) > 0 {
		copied := make([]notificationConfig, len(next.Notifications))
		for i, n := range next.Notifications {
			copied[i] = n.clone()
		}
		next.Notifications = copied
	}
	if len(next.Schedules) > 0 {
		copied := make([]scheduleConfig, len(next.Schedules))
		for i, s := range next.Schedules {
			copied[i] = s.clone()
		}
		next.Schedules = copied
	}
	if next.RateLimitPercent != nil {
		v := *next.RateLimitPercent
		next.RateLimitPercent = &v
	}
	if err := fn(&next); err != nil {
		return err
	}
	if err := saveConfig(d.stateDir, next); err != nil {
		return err
	}
	d.cfg = next
	if err := d.refreshDestinationsLocked(true); err != nil {
		return err
	}
	d.syncLogSecretsLocked()
	d.tracker.setRateLimit(d.cfg.effectiveRateLimit())
	d.wake()
	return nil
}

func (d *daemon) bindDownloadRoot(path string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := bindRoot(d.db, d.statePath, path); err != nil {
		return err
	}
	if d.root == nil {
		r, err := openRoot(d.db, d.statePath, true)
		if err != nil {
			return err
		}
		d.root = r
	}
	d.wake()
	return nil
}

func (d *daemon) bindCategoryRoot(cat string, paths []string) error {
	if len(paths) == 1 {
		return d.bindCategoryRootWithWork(cat, paths[0], "", "")
	}
	if len(paths) == 2 {
		return d.bindCategoryRootWithWork(cat, paths[0], paths[1], "")
	}
	return errors.New("supply completion path and optional staging path")
}

func (d *daemon) bindCategoryRootWithWork(cat, outPath, stagePath, workPath string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.root == nil {
		return errors.New("bind download root before binding category roots")
	}
	if err := checkRoot(d.db, d.root); err != nil {
		return err
	}
	if err := bindCategoryWithWork(d.db, d.statePath, d.root, cat, outPath, stagePath, workPath); err != nil {
		return err
	}
	if err := d.refreshDestinationsLocked(true); err != nil {
		return err
	}
	d.wake()
	return nil
}

func (d *daemon) buildRoutes() {
	mux := http.NewServeMux()
	mux.HandleFunc("/api", d.handleSAB)
	mux.HandleFunc("/sabnzbd/api", d.handleSAB)
	mux.HandleFunc("/metrics", d.handleMetrics)
	d.registerNativeAPI(mux)
	mux.HandleFunc("/", d.handleWeb)
	d.httpMux = mux
}

func (d *daemon) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		d.httpMux.ServeHTTP(w, r)
	})
}

func (d *daemon) handleWeb(w http.ResponseWriter, r *http.Request) {
	if d.webHandler != nil {
		d.webHandler.ServeHTTP(w, r)
		return
	}
	if h := embeddedWebHandler(); h != nil {
		h.ServeHTTP(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "NZBduck API server running\n")
}

// buildDiskReport collects the exact disk accounting and the active,
// undismissed operational warnings shared across the native API, Web UI, SAB
// warnings, alerts and Prometheus.
func (d *daemon) buildDiskReport() (diskReport, []systemWarning, bool, bool, error) {
	root, cfg := d.snapshot()
	snap := d.tracker.snapshot()
	now := time.Now().Unix()
	var warnings []systemWarning
	lowSpace := snap.LowSpacePaused
	stalled := false

	var rep diskReport
	if root != nil {
		var err error
		rep, err = diskStatus(d.db, root, d.stateDir, cfg.Floor, 0)
		if err != nil {
			return rep, nil, false, false, err
		}
		rep.ToolErrors = toolProblems()
		if err = rep.measure(d.db, root, cfg); err != nil {
			return rep, nil, false, false, err
		}
		if err = rep.outputs(d.db, root, d.stateDir, cfg); err != nil {
			return rep, nil, false, false, err
		}
	} else {
		var err error
		rep, err = stateSpace(d.db, d.stateDir)
		if err != nil {
			return rep, nil, false, false, err
		}
		rep.ToolErrors = toolProblems()
		warnings = append(warnings, systemWarning{
			Code: "uninitialized", Level: "WARNING",
			Message: "The download folder is not set up yet. Finish setup to start downloading.", Time: now,
		})
	}

	if snap.RootOffline {
		warnings = append(warnings, systemWarning{
			Code: "root_offline", Level: "ERROR",
			Message: "The download folder is offline: " + snap.RootOfflineReason, Time: now,
		})
	}
	if snap.WatchError != "" {
		warnings = append(warnings, systemWarning{
			Code: "watch_error", Level: "WARNING",
			Message: "The watch folder could not be read: " + snap.WatchError, Time: now,
		})
	}
	for _, te := range rep.ToolErrors {
		warnings = append(warnings, systemWarning{
			Code: "missing_tool", Level: "ERROR",
			Message: "A tool needed to check or unpack downloads is missing: " + te, Time: now,
		})
	}

	// Check queue state for low-space pauses and stalled queues.
	var unfinished, activeCount int
	var spaceJob int64
	var spaceReason string
	_ = d.db.QueryRow("SELECT id, reason FROM jobs WHERE state='waiting' AND reason LIKE ? ORDER BY priority DESC, position, id LIMIT 1", errSpace.Error()+"%").Scan(&spaceJob, &spaceReason)
	_ = d.db.QueryRow("SELECT count(*) FROM jobs WHERE state NOT IN ('failed','discarded','completed','claimed')").Scan(&unfinished)
	_ = d.db.QueryRow("SELECT count(*) FROM jobs WHERE state IN ('checking','downloading','repairing','extracting','publishing')").Scan(&activeCount)
	switch {
	case lowSpace:
		warnings = append(warnings, systemWarning{
			Code: "low_space", Level: "WARNING",
			Message: "Downloads are paused because no queued job fits in the free space above the download disk's safety floor. Cleanup keeps running and downloads resume when space frees up.", Time: now,
		})
	case spaceJob != 0:
		// One job is too big for now. Jobs behind it that fit still download.
		warnings = append(warnings, systemWarning{
			Code: "low_space", Level: "WARNING", Job: spaceJob,
			Message: fmt.Sprintf("Job %d is %s. Smaller jobs still download, and it starts once space frees up or the floor is lowered.", spaceJob, spaceReason), Time: now,
		})
	}

	globalPaused, _ := getGlobalPause(d.db)
	enabledServers := 0
	for _, s := range cfg.Servers {
		if s.isEnabled() {
			enabledServers++
		}
	}
	if unfinished > 0 && !globalPaused && snap.ActiveJob == 0 && snap.PostJob == 0 && activeCount == 0 {
		if enabledServers == 0 {
			stalled = true
			warnings = append(warnings, systemWarning{
				Code: "stalled_queue", Level: "WARNING",
				Message: "Jobs are waiting, but no Usenet server is enabled.", Time: now,
			})
		} else {
			var dispatchable int
			_ = d.db.QueryRow(`SELECT count(*) FROM jobs WHERE request='' AND (state='waiting' OR (state='held' AND hold_until<=unixepoch()))`).Scan(&dispatchable)
			if dispatchable == 0 {
				stalled = true
				warnings = append(warnings, systemWarning{
					Code: "stalled_queue", Level: "WARNING",
					Message: "Nothing can download: every waiting job is on hold, needs a password, or has a category without a folder.", Time: now,
				})
			}
		}
	}

	if rep.Pending > 0 {
		warnings = append(warnings, systemWarning{
			Code: "pending_cleanup", Level: "ERROR",
			Message: fmt.Sprintf("%d deletions have not finished yet. NZBduck keeps retrying them.", rep.Pending), Time: now,
		})
	}
	if rep.Unresolved > 0 {
		warnings = append(warnings, systemWarning{
			Code: "unresolved_files", Level: "ERROR",
			Message: fmt.Sprintf("%d files that NZBduck recorded are missing or were changed by something else. Review them on this page.", rep.Unresolved), Time: now,
		})
	}
	unknownCount := len(rep.Unknown)
	for _, out := range rep.Outputs {
		if out.Warning != "" {
			warnings = append(warnings, systemWarning{
				Code: "output_root", Level: "ERROR",
				Message: fmt.Sprintf("The %s category folder is unavailable: %s", out.Category, out.Warning), Time: now,
			})
		}
		unknownCount += len(out.Unknown)
		for _, item := range out.Items {
			if strings.HasPrefix(item.Reason, "warning:") {
				message := fmt.Sprintf("Job %d (%s) finished %s ago, but nothing has picked up its %s of files from the category folder.", item.Job, out.Category, plainAge(item.Age), formatBytesHuman(item.Allocated))
				if note := latestImporterNote(d.db, item.Job); note != "" {
					message += " " + strings.TrimRight(note, ".") + "."
				}
				warnings = append(warnings, systemWarning{
					Code: "unclaimed_threshold", Level: "WARNING",
					Message: message, Time: now,
					Job: item.Job,
				})
			}
		}
	}
	if unknownCount > 0 {
		warnings = append(warnings, systemWarning{
			Code: "unknown_paths", Level: "WARNING",
			Message: fmt.Sprintf("%d files or folders that NZBduck did not create are inside its folders. NZBduck leaves them alone.", unknownCount), Time: now,
		})
	}
	warnings = append(warnings, serverWarnings(d.db, cfg, time.Unix(now, 0))...)
	return rep, undismissed(d.db, warnings), lowSpace, stalled, nil
}

type providerStatsSummary struct {
	Day     int64                       `json:"day"`
	Week    int64                       `json:"week"`
	Month   int64                       `json:"month"`
	Total   int64                       `json:"total"`
	Servers map[string]*serverStatEntry `json:"servers"`
	Missing int64                       `json:"missing"`
	Errors  int64                       `json:"errors"`
}

type serverStatEntry struct {
	Day     int64            `json:"day"`
	Week    int64            `json:"week"`
	Month   int64            `json:"month"`
	Total   int64            `json:"total"`
	Missing int64            `json:"missing"`
	Errors  int64            `json:"errors"`
	Daily   map[string]int64 `json:"daily"`
}

func (d *daemon) buildProviderStats() (providerStatsSummary, error) {
	_, cfg := d.snapshot()
	summary := providerStatsSummary{Servers: map[string]*serverStatEntry{}}
	for i, s := range cfg.Servers {
		name := s.label(i)
		summary.Servers[name] = &serverStatEntry{Daily: map[string]int64{}}
	}
	now := time.Now().UTC()
	today := now.Format(time.DateOnly)
	weekCutoff := now.AddDate(0, 0, -6).Format(time.DateOnly)
	monthCutoff := now.AddDate(0, 0, -29).Format(time.DateOnly)

	rows, err := d.db.Query("SELECT day,server,bytes,missing,errors FROM provider_stats ORDER BY day")
	if err != nil {
		return summary, err
	}
	defer rows.Close()
	for rows.Next() {
		var day, srv string
		var bytes, missing, errs int64
		if err = rows.Scan(&day, &srv, &bytes, &missing, &errs); err != nil {
			return summary, err
		}
		entry := summary.Servers[srv]
		if entry == nil {
			entry = &serverStatEntry{Daily: map[string]int64{}}
			summary.Servers[srv] = entry
		}
		entry.Total += bytes
		entry.Missing += missing
		entry.Errors += errs
		entry.Daily[day] += bytes
		summary.Total += bytes
		summary.Missing += missing
		summary.Errors += errs
		if day == today {
			entry.Day += bytes
			summary.Day += bytes
		}
		if day >= weekCutoff {
			entry.Week += bytes
			summary.Week += bytes
		}
		if day >= monthCutoff {
			entry.Month += bytes
			summary.Month += bytes
		}
	}
	return summary, rows.Err()
}

type queueJobView struct {
	ID                  int64  `json:"id"`
	NZOID               string `json:"nzo_id"`
	Category            string `json:"category"`
	Name                string `json:"name"`
	State               string `json:"state"`
	SABStatus           string `json:"sab_status"`
	AddedAt             int64  `json:"added_at"`
	Files               int    `json:"files"`
	Articles            int    `json:"articles"`
	Bytes               int64  `json:"bytes"`
	DoneBytes           int64  `json:"done_bytes"`
	RemainingBytes      int64  `json:"remaining_bytes"`
	Percentage          int    `json:"percentage"`
	ETASeconds          int64  `json:"eta_seconds"`
	Reason              string `json:"reason,omitempty"`
	HoldUntil           *int64 `json:"hold_until,omitempty"`
	PasswordUntil       *int64 `json:"password_until,omitempty"`
	Priority            int    `json:"priority"`
	Position            int    `json:"position"`
	Index               int    `json:"index"`
	Request             string `json:"request,omitempty"`
	Reserved            int64  `json:"reserved"`
	DestinationReserved int64  `json:"destination_reserved"`
	Cleanup             string `json:"cleanup,omitempty"`
	Warning             string `json:"warning,omitempty"`
	Attempt             int64  `json:"attempt"`
	// PP is the effective post-processing mode, 0-3, from the job or its category.
	PP int `json:"pp"`
}

type historyJobView struct {
	ID              int64        `json:"id"`
	NZOID           string       `json:"nzo_id"`
	Category        string       `json:"category"`
	Name            string       `json:"name"`
	State           string       `json:"state"`
	SABStatus       string       `json:"sab_status"`
	AddedAt         int64        `json:"added_at"`
	CompletedAt     int64        `json:"completed_at"`
	Files           int          `json:"files"`
	Articles        int          `json:"articles"`
	Bytes           int64        `json:"bytes"`
	DownloadSeconds int64        `json:"download_seconds"`
	PostprocSeconds int64        `json:"postproc_seconds"`
	Storage         string       `json:"storage,omitempty"`
	Reason          string       `json:"reason,omitempty"`
	Cleanup         string       `json:"cleanup,omitempty"`
	Warning         string       `json:"warning,omitempty"`
	CanRetry        bool         `json:"can_retry"`
	CanClaim        bool         `json:"can_claim"`
	DisposedBytes   int64        `json:"disposed_bytes"`
	StageLog        []stageEntry `json:"stage_log,omitempty"`
}

func sabStatusFor(state string) string {
	switch state {
	case "waiting":
		return "Queued"
	case "held":
		return "Paused"
	case "checking":
		return "Checking"
	case "downloading":
		return "Downloading"
	case "verifying":
		return "Verifying"
	case "repairing":
		return "Repairing"
	case "extracting":
		return "Extracting"
	case "publishing":
		return "Moving"
	case "completed", "claimed":
		return "Completed"
	case "discarding":
		return "Paused"
	case "discarded":
		return "Deleted"
	case "failed":
		return "Failed"
	default:
		return "Queued"
	}
}

func (d *daemon) listQueue(catFilter string) ([]queueJobView, error) {
	snap := d.tracker.snapshot()
	_, cfg := d.snapshot()
	rows, err := d.db.Query(`SELECT j.id,j.attempt,j.category,j.name,j.state,j.added_at,j.files,j.articles,j.bytes,
		j.reason,j.hold_until,j.password_until,j.priority,j.position,j.request,j.pp,
		coalesce(a.reserved,0),coalesce(a.destination_reserved,0),coalesce(pub.problem,''),
		(SELECT count(*) FROM attempts p WHERE p.job=j.id AND ` + cleanupPending + `)+coalesce(pub.cleanup!='' AND pub.claimed IS NULL,0),
		(SELECT coalesce(max(cleanup_error),'') FROM attempts p WHERE p.job=j.id AND ` + cleanupPending + `)
	FROM jobs j LEFT JOIN attempts a ON a.id=j.attempt LEFT JOIN publications pub ON pub.attempt=j.attempt
	WHERE j.state NOT IN ('failed','discarded','completed','claimed')
	ORDER BY j.state IN ('waiting','held'), j.priority DESC, j.position ASC, j.id ASC`)
	if err != nil {
		return nil, err
	}
	var out []queueJobView
	for rows.Next() {
		var it queueJobView
		var rawName, problem string
		var pending int
		var holdUntil, pwUntil, pp sql.NullInt64
		if err = rows.Scan(&it.ID, &it.Attempt, &it.Category, &rawName, &it.State, &it.AddedAt, &it.Files, &it.Articles, &it.Bytes,
			&it.Reason, &holdUntil, &pwUntil, &it.Priority, &it.Position, &it.Request, &pp, &it.Reserved, &it.DestinationReserved,
			&it.Warning, &pending, &problem); err != nil {
			rows.Close()
			return nil, err
		}
		if catFilter != "" && catFilter != "*" && !strings.EqualFold(it.Category, catFilter) {
			continue
		}
		it.NZOID = fmt.Sprintf("SABnzbd_nzo_%d", it.ID)
		it.Name = cleanJobName(rawName)
		it.SABStatus = sabStatusFor(it.State)
		it.Cleanup = cleanupStatus(pending, problem)
		it.PP = *cfg.rules(it.Category).PPMode
		if pp.Valid {
			it.PP = int(pp.Int64)
		}
		if holdUntil.Valid {
			it.HoldUntil = &holdUntil.Int64
		}
		if pwUntil.Valid {
			it.PasswordUntil = &pwUntil.Int64
		}
		out = append(out, it)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		it := &out[i]
		it.Index = i
		switch {
		case it.State == "verifying" || it.State == "repairing" || it.State == "extracting" || it.State == "publishing":
			it.DoneBytes = it.Bytes
		case snap.ActiveJob == it.ID && snap.ActiveAttempt == it.Attempt:
			it.DoneBytes = min(it.Bytes, snap.ActiveDone)
		default:
			it.DoneBytes = min(it.Bytes, attemptDownloadedBytes(d.db, it.Attempt))
		}
		it.RemainingBytes = max(0, it.Bytes-it.DoneBytes)
		if it.Bytes > 0 {
			it.Percentage = int(min(100, (it.DoneBytes*100)/it.Bytes))
		}
		if snap.ActiveJob == it.ID && snap.SpeedBPS > 0 && it.RemainingBytes > 0 {
			it.ETASeconds = int64(float64(it.RemainingBytes) / snap.SpeedBPS)
		}
	}
	return out, nil
}

func (d *daemon) listHistory(catFilter, stateFilter string, failedOnly bool, idsFilter []int64) ([]historyJobView, error) {
	rows, err := d.db.Query(`SELECT j.id,j.category,` + publishedPath + `,
		j.name,j.state,j.added_at,coalesce(pub.published, a.ended_at, j.added_at),
		j.files,j.articles,j.bytes,coalesce(a.download_seconds,0),coalesce(a.postproc_seconds,0),
		j.reason,coalesce(pub.problem,''),length(j.nzb),coalesce(pub.published IS NOT NULL AND pub.claimed IS NULL, 0),
		coalesce(a.stage_log,'[]'),
		(SELECT count(*) FROM attempts p WHERE p.job=j.id AND ` + cleanupPending + `)+coalesce(pub.cleanup!='' AND pub.claimed IS NULL,0),
		(SELECT coalesce(max(cleanup_error),'') FROM attempts p WHERE p.job=j.id AND ` + cleanupPending + `),
		(SELECT coalesce(sum(dp.bytes),0) FROM disposals dp JOIN attempts ap ON ap.id=dp.attempt WHERE ap.job=j.id)
	FROM jobs j LEFT JOIN attempts a ON a.id=j.attempt LEFT JOIN publications pub ON pub.attempt=j.attempt
	LEFT JOIN roots r ON r.category=j.category AND r.staging=0
	WHERE j.state IN ('failed','completed','claimed') AND NOT j.hidden
	ORDER BY coalesce(pub.published, a.ended_at, j.added_at) DESC, j.id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []historyJobView
	for rows.Next() {
		var it historyJobView
		var rawName, problem, stageRaw string
		var nzbLen, pending int
		var unclaimed bool
		if err = rows.Scan(&it.ID, &it.Category, &it.Storage, &rawName, &it.State, &it.AddedAt, &it.CompletedAt,
			&it.Files, &it.Articles, &it.Bytes, &it.DownloadSeconds, &it.PostprocSeconds,
			&it.Reason, &it.Warning, &nzbLen, &unclaimed, &stageRaw, &pending, &problem, &it.DisposedBytes); err != nil {
			return nil, err
		}
		if catFilter != "" && catFilter != "*" && !strings.EqualFold(it.Category, catFilter) {
			continue
		}
		if failedOnly && it.State != "failed" {
			continue
		}
		if stateFilter != "" && !strings.EqualFold(it.State, stateFilter) {
			continue
		}
		if len(idsFilter) > 0 && !slices.Contains(idsFilter, it.ID) {
			continue
		}
		it.NZOID = fmt.Sprintf("SABnzbd_nzo_%d", it.ID)
		it.Name = cleanJobName(rawName)
		it.SABStatus = sabStatusFor(it.State)
		it.Cleanup = cleanupStatus(pending, problem)
		it.CanRetry = it.State == "failed" && nzbLen > 0
		it.CanClaim = it.State == "completed" && unclaimed
		_ = json.Unmarshal([]byte(stageRaw), &it.StageLog)
		out = append(out, it)
	}
	return out, rows.Err()
}

// discardJob handles queue deletion uniformly whether or not a worker loop is
// actively running. Jobs without a workspace terminate immediately; active or
// workspace-holding jobs signal the worker (or dispose directly if idle).
func (d *daemon) discardJob(id int64) error {
	idStr := fmt.Sprintf("%d", id)
	discarded := false
	err := inTx(d.db, func(tx *sql.Tx) error {
		var state, directory string
		var attempt int64
		err := tx.QueryRow(`SELECT j.state, j.attempt, coalesce(a.directory,'') FROM jobs j
			LEFT JOIN attempts a ON a.id=j.attempt WHERE j.id=?`, id).Scan(&state, &attempt, &directory)
		if err == sql.ErrNoRows || state == "failed" || state == "discarded" || state == "completed" || state == "claimed" || state == "publishing" {
			return errors.New("no such queued job")
		}
		if err != nil {
			return err
		}
		if (state == "waiting" || state == "held") && directory == "" {
			n, err := affected(tx.Exec(`UPDATE jobs SET state='discarded',reason='user requested discard',request='',password='',password_until=NULL
				WHERE id=? AND state IN ('waiting','held') AND EXISTS(SELECT 1 FROM attempts a WHERE a.id=jobs.attempt AND a.directory='')`, id))
			if err != nil {
				return err
			}
			if n == 1 {
				if _, err = tx.Exec(`UPDATE attempts SET outcome='discarded',ended_at=unixepoch(),reserved=0,destination_reserved=0,
					cleanup_reason='user requested discard',cleaned_at=unixepoch() WHERE id=? AND outcome=''`, attempt); err != nil {
					return err
				}
				discarded = true
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if discarded {
		return nil
	}
	if !d.workerRunning.Load() {
		root, cfg := d.snapshot()
		if root != nil {
			return discard(d.db, root, cfg, idStr)
		}
	}
	if err := requestDiscard(d.db, idStr); err != nil {
		return err
	}
	d.wake()
	return nil
}

func (d *daemon) pauseJob(id int64) error {
	if err := pause(d.db, fmt.Sprintf("%d", id), !d.workerRunning.Load()); err != nil {
		return err
	}
	d.wake()
	return nil
}

func (d *daemon) resumeJob(id int64) error {
	if err := resume(d.db, fmt.Sprintf("%d", id)); err != nil {
		return err
	}
	d.wake()
	return nil
}

func (d *daemon) completeDirPath() string {
	root, cfg := d.snapshot()
	if dest := cfg.roots["default"]; dest != nil && dest.out != nil {
		return dest.out.path
	}
	var cats []string
	for cat := range cfg.roots {
		cats = append(cats, cat)
	}
	slices.Sort(cats)
	for _, cat := range cats {
		if dest := cfg.roots[cat]; dest != nil && dest.out != nil {
			return dest.out.path
		}
	}
	if root != nil {
		return root.Name()
	}
	return d.statePath
}

func (d *daemon) downloadDirPath() string {
	root, _ := d.snapshot()
	if root != nil {
		return root.Name()
	}
	return ""
}

// runDaemon starts the HTTP server, background worker loop, SIGHUP reloader
// and optional systemd readiness/watchdog notifications.
func runDaemon(ctx context.Context, db *sql.DB, stateDir *os.File, statePath string, listenOverride string, out io.Writer) error {
	cfg, err := loadConfig(stateDir)
	if err != nil {
		return err
	}
	if _, err = ensureAPIKeys(stateDir, &cfg); err != nil {
		return err
	}
	listen := cfg
	if strings.TrimSpace(listenOverride) != "" {
		listen.Listen = listenOverride
	}
	addrs := listen.listenAddrs()
	for _, addr := range addrs {
		if !cfg.Auth.SetupComplete && !isLoopbackAddr(addr) {
			return errors.New("refusing to listen on a non-loopback address before first-run setup configures authentication")
		}
	}

	var root *os.File
	var hasRoot bool
	if err = db.QueryRow("SELECT EXISTS(SELECT 1 FROM download_root WHERE id=1)").Scan(&hasRoot); err != nil {
		return err
	}
	if hasRoot {
		root, err = openRoot(db, statePath, true)
		if err != nil {
			// Allow daemon to boot even if the download root is temporarily offline
			// so the disk report, warnings and UI stay reachable.
			fmt.Fprintf(out, "WARNING: %v\n", err)
		}
	}

	d, err := newDaemon(db, stateDir, statePath, root, cfg, out)
	if err != nil {
		if root != nil {
			root.Close()
		}
		return err
	}
	defer d.close()

	if root != nil {
		_, snapCfg := d.snapshot()
		if err = reconcile(db, root, snapCfg, 0); err != nil {
			d.logs.warnf("startup reconcile: %v", err)
		}
		if err = applyRequests(db, root, snapCfg, 0, 0); err != nil {
		}
		if err = reconcileOutputs(db, root, snapCfg, 0); err != nil {
			d.logs.warnf("startup reconcileOutputs: %v", err)
		}
	}

	// FREEBIND lets a bridge address such as docker0's bind before Docker
	// brings the interface up, so a late bridge never stops the downloader.
	lc := net.ListenConfig{Control: func(network, _ string, c syscall.RawConn) error {
		var serr error
		err := c.Control(func(fd uintptr) {
			if network == "tcp4" {
				serr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_FREEBIND, 1)
			} else {
				serr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_FREEBIND, 1)
			}
		})
		return errors.Join(err, serr)
	}}
	var lns []net.Listener
	var bound []string
	for _, addr := range addrs {
		ln, err := lc.Listen(ctx, "tcp", addr)
		if err != nil {
			for _, l := range lns {
				l.Close()
			}
			return fmt.Errorf("listen %s: %w", addr, err)
		}
		lns = append(lns, ln)
		bound = append(bound, ln.Addr().String())
	}
	srv := &http.Server{
		Handler:           d.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	logger := log.New(d.logs, "", log.LstdFlags)
	logger.Printf("NZBduck HTTP server listening on %s (setup_complete=%v)", strings.Join(bound, ", "), cfg.Auth.SetupComplete)

	// SIGHUP reloads config.toml without restarting the daemon.
	sighup := make(chan os.Signal, 1)
	signal.Notify(sighup, unix.SIGHUP)
	defer signal.Stop(sighup)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-sighup:
				if err := d.reloadConfig(); err != nil {
					logger.Printf("config reload failed: %v", err)
				} else {
					logger.Printf("config reloaded via SIGHUP")
				}
			}
		}
	}()

	workerCtx, stopWorker := context.WithCancel(ctx)
	workerDone := make(chan error, 1)
	d.workerRunning.Store(true)
	go func() {
		defer d.workerRunning.Store(false)
		r, c := d.snapshot()
		workerDone <- serveManaged(workerCtx, db, r, stateDir, c, d.logs, d.tracker, d.workerSnapshot, d.wakeCh)
	}()

	httpErr := make(chan error, len(lns))
	for _, ln := range lns {
		go func() {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				httpErr <- err
			}
		}()
	}

	stopNotify := startSystemdNotify(ctx, logger)
	defer stopNotify()
	go d.alertLoop(ctx, logger)
	go d.scheduleLoop(ctx, logger)
	go d.rssLoop(ctx, logger)
	d.emitNotification(notifyEvent{
		Type:     "startup",
		Title:    "NZBduck started",
		Message:  fmt.Sprintf("NZBduck daemon started and is listening on %s.", strings.Join(bound, ", ")),
		Severity: "info",
		Status:   "running",
	})

	var runErr error
	workerExited := false
	select {
	case <-ctx.Done():
	case err := <-httpErr:
		runErr = err
	case err := <-workerDone:
		runErr = err
		workerExited = true
	}

	sdNotify("STOPPING=1")
	stopWorker()
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = srv.Shutdown(shutCtx)
	cancel()
	if !workerExited {
		if wErr := <-workerDone; wErr != nil && runErr == nil {
			runErr = wErr
		}
	}
	return runErr
}

// placeholder for systemd notify implemented in notify.go (Phase 5A).
var sdNotifyHook = func(state string) {}
var startSystemdNotifyHook = func(ctx context.Context, logger *log.Logger) func() { return func() {} }

func sdNotify(state string) { sdNotifyHook(state) }
func startSystemdNotify(ctx context.Context, logger *log.Logger) func() {
	return startSystemdNotifyHook(ctx, logger)
}

// embeddedWebHandler returns the embedded SPA handler when built with web assets.
var embeddedWebHandler = func() http.Handler { return nil }

func (d *daemon) bindPathClean(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", errors.New("directory path is required")
	}
	return filepath.Abs(p)
}

// workerSnapshot returns the current root and config, retrying openRoot if a
// previously bound download root was offline at daemon startup.
func (d *daemon) workerSnapshot() (*os.File, config) {
	r, cfg := d.snapshot()
	if r != nil {
		return r, cfg
	}
	var hasRoot bool
	if err := d.db.QueryRow("SELECT EXISTS(SELECT 1 FROM download_root WHERE id=1)").Scan(&hasRoot); err != nil || !hasRoot {
		return nil, cfg
	}
	opened, err := openRoot(d.db, d.statePath, true)
	if err != nil {
		d.tracker.setRootOffline(err)
		return nil, cfg
	}
	d.mu.Lock()
	if d.root == nil {
		d.root = opened
		d.tracker.setRootOffline(nil)
	} else {
		opened.Close()
	}
	d.mu.Unlock()
	return d.snapshot()
}
