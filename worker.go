package main

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log"
	"os"
	"time"

	"github.com/javi11/nntppool/v5"
)

// pollEvery paces checks for new jobs and client requests. tidyEvery paces
// cleanup retries. spaceRetry delays admission after the disk fills. Tests
// shorten all three.
var (
	pollEvery  = time.Second
	tidyEvery  = time.Minute
	spaceRetry = 30 * time.Second
)

type worker struct {
	db                 *sql.DB
	root               *os.File
	cfg                config
	log                *log.Logger
	tidied             time.Time
	ctx                context.Context
	state              *os.File
	post               int64
	postRoot           *os.File
	cancel             context.CancelFunc
	finished           chan error
	tracker            *runtimeTracker
	reload             func() (*os.File, config)
	wake               <-chan struct{}
	watchRejected      watchRejects
	watched            time.Time
	postDigestsAttempt int64
	postDigests        map[string][16]byte
	hadActiveWork      bool
	notifiedPassword   map[int64]bool
}

// serve downloads one job at a time until ctx ends. It owns the roots and
// learns about client changes from the database.
// One post-processing job can run alongside the current download.
func serve(ctx context.Context, db *sql.DB, root, state *os.File, cfg config, out io.Writer) error {
	return serveManaged(ctx, db, root, state, cfg, out, nil, nil, nil)
}

func serveManaged(ctx context.Context, db *sql.DB, root, state *os.File, cfg config, out io.Writer, tracker *runtimeTracker, reload func() (*os.File, config), wake <-chan struct{}) error {
	// The caller has just reconciled.
	w := &worker{
		ctx: ctx, state: state, db: db, root: root, cfg: cfg,
		log: log.New(out, "", log.LstdFlags), tidied: time.Now(),
		tracker: tracker, reload: reload, wake: wake,
		watchRejected:    watchRejects{},
		notifiedPassword: map[int64]bool{},
	}
	defer func() {
		if w.post != 0 {
			w.cancel()
			w.report(w.post, <-w.finished)
			w.tracker.setPostJob(0)
		}
	}()
	for _, problem := range toolProblems() {
		w.log.Printf("post-processing error: %s", problem)
	}
	w.log.Printf("worker started")
	var admitAfter time.Time
	// noRoom holds jobs that just failed admission for space, so smaller
	// ones behind them can start. Once a job runs, or nothing fits, it
	// empties and the queue order applies again.
	var noRoom []int64
	offline := false
	for ctx.Err() == nil {
		if w.reload != nil {
			prevRoot := w.root
			w.root, w.cfg = w.reload()
			if prevRoot == nil && w.root != nil {
				w.tidied = time.Time{}
			}
		}
		if w.root == nil {
			// Waiting for first-run setup or offline download root to appear.
			select {
			case <-ctx.Done():
			case <-w.wake:
			case <-time.After(pollEvery):
			}
			continue
		}
		err := checkRoot(db, w.root)
		if !offline && err != nil {
			w.log.Printf("worker paused: %v", err)
		} else if offline && err == nil {
			w.log.Print("download root available")
			w.tidied = time.Time{}
		}
		offline = err != nil
		w.tracker.setRootOffline(err)
		// Requests still commit while offline. Cleanup rechecks the binding
		// and leaves its intent pending until the root returns.
		if err := w.tidy(0); err != nil {
			return err
		}
		if !admitAfter.IsZero() && !time.Now().Before(admitAfter) {
			w.tracker.setLowSpace(time.Time{})
		}
		if !offline && time.Now().After(admitAfter) {
			j, n, err := next(db, w.root, state, w.cfg, 0, noRoom...)
			if err != nil && !errors.Is(err, errNoJob) {
				return err
			}
			if errors.Is(err, errNoJob) && len(noRoom) > 0 {
				noRoom = nil
				admitAfter = time.Now().Add(spaceRetry)
				w.tracker.setLowSpace(admitAfter)
			}
			if err == nil {
				w.hadActiveWork = true
				j.tracker = w.tracker
				w.log.Printf("job %d: attempt %d started", j.id, j.attempt)
				// A different job can win dispatch during the cooldown.
				j.resuming = j.resuming || !admitAfter.IsZero()
				admitAfter = time.Time{}
				w.tracker.setLowSpace(time.Time{})
				err = w.supervise(ctx, j, n)
				if err == nil && len(j.digests) > 0 {
					w.postDigestsAttempt, w.postDigests = j.attempt, j.digests
				}
				if errors.Is(err, errSpace) {
					noRoom = append(noRoom, j.id)
				} else {
					noRoom = nil
				}
				w.report(j.id, err)
				w.notifyJobOutcome(j.id)
				w.checkQueueDone()
				continue
			}
		}
		select {
		case <-ctx.Done():
		case <-w.wake:
		case <-time.After(pollEvery):
		}
	}
	w.log.Printf("worker stopped")
	return nil
}

// supervise runs one attempt. A client's discard or pause, global pause, or shutdown,
// cancels it. settle records the outcome only after run returns, so the
// attempt's writers have stopped.
func (w *worker) supervise(ctx context.Context, j download, n *nzb) error {
	attempt, cancel := context.WithCancel(ctx)
	defer cancel()
	var stats nntppool.ClientStats
	j.stats = &stats
	defer func() {
		for _, p := range stats.Providers {
			// The log buffer grades a line containing "error" as ERROR, so
			// the count only appears when there were some.
			if p.Errors > 0 {
				w.log.Printf("job %d: %s sent %d bytes, %d missing, %d errors", j.id, p.Name, p.BytesConsumed, p.Missing, p.Errors)
			} else {
				w.log.Printf("job %d: %s sent %d bytes, %d missing", j.id, p.Name, p.BytesConsumed, p.Missing)
			}
		}
		if err := recordProviderStats(w.db, stats); err != nil {
			w.log.Printf("record provider stats: %v", err)
		}
	}()
	done := make(chan error, 1)
	go func() { done <- j.run(attempt, w.cfg, n) }()
	var request string
	var rootErr error
	globalPaused := false
	tick := time.NewTicker(pollEvery)
	defer tick.Stop()
	checkControl := func() {
		var curReq string
		if err := w.db.QueryRow("SELECT request FROM jobs WHERE id=?", j.id).Scan(&curReq); err != nil {
			w.log.Printf("job %d: %v", j.id, err)
		} else if curReq != "" {
			request = curReq
		}
		if rootErr == nil {
			rootErr = checkRoot(w.db, j.root)
			if rootErr == nil && j.root != w.root {
				rootErr = checkRoot(w.db, w.root)
			}
		}
		if !globalPaused {
			if paused, _ := getGlobalPause(w.db); paused {
				globalPaused = true
			}
		}
		if request != "" || rootErr != nil || globalPaused {
			cancel()
		}
		if err := w.tidy(j.id); err != nil {
			w.log.Printf("tidy: %v", err)
		}
	}
	for {
		select {
		case err := <-done:
			// Re-read authoritative request so a withdrawn pause (resume) or a
			// newly arrived discard during cancellation is never missed.
			var curReq string
			if qerr := w.db.QueryRow("SELECT request FROM jobs WHERE id=?", j.id).Scan(&curReq); qerr == nil {
				if curReq == "discard" || curReq == "pause" {
					request = curReq
				} else if request == "pause" && curReq == "" {
					if err != nil {
						return j.transition("waiting", 0, "")
					}
					request = ""
				}
			}
			if err != nil && request == "" && ctx.Err() != nil {
				return j.transition("waiting", 0, "interrupted by worker shutdown")
			}
			if err != nil && request == "" && globalPaused {
				return j.transition("waiting", 0, "paused globally")
			}
			if err != nil && request == "" && rootErr != nil {
				return j.transition("waiting", 0, rootErr.Error())
			}
			return j.settle(err, request)
		case <-w.wake:
			checkControl()
		case <-tick.C:
			checkControl()
		}
	}
}

// report logs where an attempt left its job.
func (w *worker) report(id int64, err error) {
	var state, reason string
	if e := w.db.QueryRow("SELECT state,reason FROM jobs WHERE id=?", id).Scan(&state, &reason); e != nil {
		err = errors.Join(err, e)
	}
	switch {
	case err != nil:
		w.log.Printf("job %d: %s: %v", id, state, err)
	case reason != "":
		w.log.Printf("job %d: %s: %s", id, state, reason)
	default:
		w.log.Printf("job %d: %s", id, state)
	}
}

func (w *worker) emitNotification(ev notifyEvent) {
	w.tracker.emitNotify(ev)
}

func (w *worker) notifyJobAdded(id int64) {
	if w.tracker == nil {
		return
	}
	var name, cat string
	var bytes int64
	if err := w.db.QueryRow("SELECT name,category,bytes FROM jobs WHERE id=?", id).Scan(&name, &cat, &bytes); err != nil {
		return
	}
	title := cleanDisplayTitle(name)
	w.emitNotification(notifyEvent{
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

func (w *worker) notifyJobOutcome(id int64) {
	if w.tracker == nil {
		return
	}
	var name, cat, state, reason string
	var bytes, attempt, pwUntil, dlSecs, ppSecs int64
	err := w.db.QueryRow(`SELECT j.name,j.category,j.state,j.bytes,j.reason,j.attempt,
		coalesce(j.password_until,0),coalesce(a.download_seconds,0),coalesce(a.postproc_seconds,0)
		FROM jobs j LEFT JOIN attempts a ON a.id=j.attempt WHERE j.id=?`, id).
		Scan(&name, &cat, &state, &bytes, &reason, &attempt, &pwUntil, &dlSecs, &ppSecs)
	if err != nil {
		return
	}
	title := cleanDisplayTitle(name)
	switch state {
	case "completed", "claimed":
		delete(w.notifiedPassword, attempt)
		duration := dlSecs + ppSecs
		status := "published"
		if state == "claimed" {
			status = "handed off to library"
		} else if w.cfg.rules(cat).Library != "" {
			status = "published (library handoff pending)"
		}
		if state == "completed" {
			if h, err := publishedHook(w.db, w.cfg, id); err != nil {
				w.log.Printf("post-publish webhook for job %d: %v", id, err)
			} else if h != nil {
				w.emitNotification(notifyEvent{Type: "published", Hook: h})
			}
		}
		w.emitNotification(notifyEvent{
			Type:            "complete",
			Title:           "Download complete: " + title,
			Message:         buildJobCompleteMessage(title, cat, bytes, duration, status),
			Severity:        "success",
			JobID:           id,
			JobName:         title,
			Category:        cat,
			Bytes:           bytes,
			DurationSeconds: duration,
			Status:          status,
		})
	case "failed":
		delete(w.notifiedPassword, attempt)
		w.emitNotification(notifyEvent{
			Type:     "failed",
			Title:    "Download failed: " + title,
			Message:  buildJobFailedMessage(title, cat, reason),
			Severity: "error",
			JobID:    id,
			JobName:  title,
			Category: cat,
			Bytes:    bytes,
			Status:   "failed",
			Reason:   reason,
		})
	case "held":
		if pwUntil > 0 && !w.notifiedPassword[attempt] {
			w.notifiedPassword[attempt] = true
			w.emitNotification(notifyEvent{
				Type:     "password",
				Title:    "Password required: " + title,
				Message:  buildJobPasswordMessage(title, cat, pwUntil),
				Severity: "warning",
				JobID:    id,
				JobName:  title,
				Category: cat,
				Bytes:    bytes,
				Status:   "password_required",
				Reason:   reason,
			})
		}
	}
}

func (w *worker) checkQueueDone() {
	if !w.hadActiveWork || w.post != 0 {
		return
	}
	var active int
	if err := w.db.QueryRow(`SELECT count(*) FROM jobs WHERE state IN ('waiting','checking','downloading','verifying','repairing','extracting','publishing')`).Scan(&active); err != nil {
		return
	}
	if active == 0 {
		w.hadActiveWork = false
		endAction := getEndOfQueueAction(w.db)
		if endAction == "pause_queue" {
			if err := setGlobalPause(w.db, true, 0); err != nil {
				w.log.Printf("end-of-queue pause failed: %v", err)
			} else {
				w.log.Printf("end-of-queue action: queue paused")
			}
			_ = setEndOfQueueAction(w.db, "none")
		} else if endAction == "notify" {
			_ = setEndOfQueueAction(w.db, "none")
		}
		msg := "All active downloads and post-processing jobs have finished."
		if endAction == "pause_queue" {
			msg = "All active downloads finished; queue has been paused by end-of-queue action."
		}
		w.emitNotification(notifyEvent{
			Type:            "queue_done",
			Title:           "Queue completed",
			Message:         msg,
			Severity:        "success",
			Status:          "idle",
			ForceAllEnabled: endAction == "notify",
		})
	}
}

// tidy retries pending cleanup when due, scans watch_dir and applies client
// requests for jobs other than the active one.
func (w *worker) tidy(active int64) error {
	if w.reload != nil {
		_, w.cfg = w.reload()
	}
	if w.post != 0 {
		select {
		case err := <-w.finished:
			w.cancel()
			finishedID := w.post
			w.report(finishedID, err)
			w.post, w.postRoot = 0, nil
			w.tracker.setPostJob(0)
			w.notifyJobOutcome(finishedID)
			// Reconcile now so a failure retries and a library handoff runs.
			w.tidied = time.Time{}
		default:
			var request string
			if err := w.db.QueryRow("SELECT request FROM jobs WHERE id=?", w.post).Scan(&request); err != nil {
				return err
			}
			if request != "" || checkRoot(w.db, w.root) != nil || (w.postRoot != nil && w.postRoot != w.root && checkRoot(w.db, w.postRoot) != nil) {
				w.cancel()
			}
		}
	}
	if w.cfg.WatchDir != "" && time.Since(w.watched) >= w.cfg.watchInterval() {
		w.watched = time.Now()
		err := scanWatchDirNotify(w.db, w.state, w.cfg, w.log, w.watchRejected, w.notifyJobAdded)
		w.tracker.setWatchScan(w.watched, w.watchRejected.list(), err)
	}
	if time.Since(w.tidied) >= tidyEvery || w.tracker.takeCleanupRequested() {
		if err := reconcile(w.db, w.root, w.cfg, w.post); err != nil {
			return err
		}
		if err := reconcileOutputsNotify(w.db, w.root, w.cfg, w.post, w.notifyJobOutcome); err != nil {
			return err
		}
		if err := pruneRetainedNZBs(w.db, w.cfg.nzbRetentionDays()); err != nil {
			w.log.Printf("prune retained NZBs: %v", err)
		}
		if err := pruneHistory(w.db, w.cfg.HistoryRetentionDays, w.cfg.HistoryRetentionCount); err != nil {
			w.log.Printf("prune history: %v", err)
		}
		w.tidied = time.Now()
	}
	if err := applyRequests(w.db, w.root, w.cfg, active, w.post); err != nil {
		return err
	}
	if w.post != 0 || len(w.cfg.roots) == 0 || w.ctx.Err() != nil || checkRoot(w.db, w.root) != nil {
		return nil
	}
	j, err := ready(w.db, w.root, w.state, w.cfg, 0, active, false)
	if err == sql.ErrNoRows {
		w.checkQueueDone()
		return nil
	}
	if err != nil {
		return err
	}
	w.hadActiveWork = true
	ctx, cancel := context.WithCancel(w.ctx)
	done := make(chan error, 1)
	if j.attempt == w.postDigestsAttempt {
		j.digests, w.postDigests, w.postDigestsAttempt = w.postDigests, nil, 0
	}
	w.post, w.postRoot, w.cancel, w.finished = j.id, j.root, cancel, done
	w.tracker.setPostJob(j.id)
	go func() { done <- j.process(ctx, w.cfg) }()
	return nil
}

// applyRequests carries out client requests for jobs that are not running.
// Requests for finished or departing jobs lapse.
func applyRequests(db *sql.DB, root *os.File, cfg config, active, post int64) error {
	type pending struct {
		j              download
		state, request string
	}
	rows, err := db.Query("SELECT id,attempt,category,state,request FROM jobs WHERE request!='' AND id NOT IN (?,?)", active, post)
	if err != nil {
		return err
	}
	var requests []pending
	for rows.Next() {
		p := pending{j: download{db: db, root: root}}
		if err = rows.Scan(&p.j.id, &p.j.attempt, &p.j.cat, &p.state, &p.request); err != nil {
			rows.Close()
			return err
		}
		requests = append(requests, p)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	for _, p := range requests {
		switch {
		case p.state == "publishing":
			continue
		case p.state == "completed" && p.request == "discard":
			_, err = db.Exec("UPDATE publications SET cleanup='explicit receipt' WHERE attempt=?", p.j.attempt)
			if err == nil {
				_, err = db.Exec("UPDATE jobs SET request='' WHERE id=?", p.j.id)
			}
		case p.state == "claimed" || p.state == "failed" || p.state == "discarded" || p.state == "discarding":
			_, err = db.Exec("UPDATE jobs SET request='' WHERE id=?", p.j.id)
		case p.request == "discard":
			if wRoot, werr := cfg.workRoot(p.j.cat, root); werr == nil {
				p.j.root = wRoot
				// A cleanup problem stays recorded on the attempt.
				_, err = p.j.terminate("discarding", "discarded", "user requested discard")
			} else {
				continue
			}
		case p.request == "pause" && p.state != "verifying":
			err = inTx(db, func(tx *sql.Tx) error {
				var cur string
				if e := tx.QueryRow("SELECT request FROM jobs WHERE id=?", p.j.id).Scan(&cur); e != nil {
					return e
				}
				if cur != "pause" {
					return nil
				}
				return holdPaused(tx, p.j.id)
			})
		default:
			_, err = db.Exec("UPDATE jobs SET request='' WHERE id=? AND request='pause'", p.j.id)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
