package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/javi11/nntppool/v5"
)

// Job control commands change only the database. Clients of a running worker
// may use them. A running job stops through a request that the worker carries
// out after joining its writers.

func inTx(db *sql.DB, f func(*sql.Tx) error) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func affected(result sql.Result, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// Each attempt gets a fresh workspace, so stale cleanup cannot reach a retry.
func newAttempt(tx *sql.Tx, job int64) error {
	var attempt int64
	if err := tx.QueryRow("INSERT INTO attempts(job) VALUES(?) RETURNING id", job).Scan(&attempt); err != nil {
		return err
	}
	_, err := tx.Exec("UPDATE jobs SET attempt=? WHERE id=?", attempt, job)
	return err
}

// enqueueBytes validates and atomically commits an NZB from any intake path
// (CLI file, SAB addfile/addurl, native API, or watch folder).
func resolveBoundCategory(tx *sql.Tx, cat string) (string, error) {
	cat = strings.TrimSpace(cat)
	if cat == "" || cat == "*" || strings.EqualFold(cat, "default") {
		return "default", nil
	}
	if !categoryName.MatchString(cat) {
		return "", errors.New("invalid category")
	}
	var resolved string
	err := tx.QueryRow("SELECT category FROM roots WHERE category=? AND ready=1 LIMIT 1", cat).Scan(&resolved)
	if err == sql.ErrNoRows {
		err = tx.QueryRow("SELECT category FROM roots WHERE lower(category)=lower(?) AND ready=1 ORDER BY category LIMIT 1", cat).Scan(&resolved)
	}
	if err == sql.ErrNoRows {
		return "", errors.New("category is not bound")
	}
	if err != nil {
		return "", err
	}
	return resolved, nil
}

func enqueueBytes(db *sql.DB, state *os.File, name string, data []byte, cat string, priority int, password string, paused bool) (int64, error) {
	cat = strings.TrimSpace(cat)
	if cat == "" || cat == "*" || strings.EqualFold(cat, "default") {
		cat = "default"
	}
	if !categoryName.MatchString(cat) {
		return 0, errors.New("invalid category")
	}
	if priority < -1 || priority > 1 {
		return 0, errors.New("priority must be -1, 0 or 1")
	}
	if password != "" && !validPassword(password) {
		return 0, errors.New("invalid archive password")
	}
	n, err := parseNZB(data)
	if err != nil {
		return 0, err
	}
	cfg, err := loadConfig(state)
	if err != nil {
		return 0, err
	}
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	cat, err = resolveBoundCategory(tx, cat)
	if err != nil {
		return 0, err
	}
	if err = checkIntake(tx, state, int64(len(data))); err != nil {
		return 0, fmt.Errorf("state database: %w", err)
	}
	if strings.TrimSpace(name) == "" {
		name = "unnamed.nzb"
	}
	var id int64
	hash := contentHash(n)
	err = tx.QueryRow(`INSERT INTO jobs(name, files, articles, bytes, nzb, category, priority, password, nzb_hash)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`, name, len(n.Files), n.Articles, n.Bytes, data, cat, priority, password, hash).Scan(&id)
	if err != nil {
		return 0, err
	}
	if _, err = tx.Exec("UPDATE jobs SET position=? WHERE id=?", id, id); err != nil {
		return 0, err
	}
	if err = newAttempt(tx, id); err != nil {
		return 0, err
	}
	if exactMode, smartMode := cfg.duplicateMode(), cfg.smartDuplicateMode(); exactMode != "off" || smartMode != "off" {
		dup, exact, err := findDuplicate(tx, id, name, hash, cfg.duplicateWindow(), exactMode != "off", smartMode != "off")
		if err != nil {
			return 0, err
		}
		if dup != 0 {
			mode, reason := smartMode, fmt.Sprintf("duplicate of job %d (same episode or movie)", dup)
			if exact {
				mode, reason = exactMode, fmt.Sprintf("duplicate of job %d (same NZB)", dup)
			}
			switch mode {
			case "ignore":
				return 0, errors.New(reason)
			case "pause":
				_, err = tx.Exec("UPDATE jobs SET state='held',reason=? WHERE id=?", reason+"; resume to download it anyway", id)
			case "fail":
				// The attempt never ran, so nothing needs cleanup, and its
				// outcome stays out of the repeat-failure cap.
				if _, err = tx.Exec("UPDATE jobs SET state='failed',reason=? WHERE id=?", reason, id); err == nil {
					_, err = tx.Exec(`UPDATE attempts SET outcome='duplicate',ended_at=unixepoch(),cleanup_reason=?,cleaned_at=unixepoch()
						WHERE id=(SELECT attempt FROM jobs WHERE id=?)`, reason, id)
				}
			}
			if err == nil {
				err = tx.Commit()
			}
			return id, err
		}
	}
	until, reason, err := capHoldWith(tx, name, cfg.failureCap(), cfg.failureWindowSeconds())
	if err == nil && until > 0 {
		_, err = tx.Exec("UPDATE jobs SET state='held',reason=?,hold_until=? WHERE id=?", reason, until, id)
	} else if err == nil && paused {
		_, err = tx.Exec("UPDATE jobs SET state='held',reason='paused by user' WHERE id=?", id)
	}
	if err == nil {
		err = tx.Commit()
	}
	return id, err
}

// retry starts a new attempt for a failed job. Cleanup of earlier attempts
// continues independently.
func retry(db *sql.DB, arg string) error {
	return retryWithPassword(db, arg, "")
}

func retryWithPassword(db *sql.DB, arg, password string) error {
	id, err := jobID(arg)
	if err != nil {
		return err
	}
	if password != "" && !validPassword(password) {
		return errors.New("invalid password")
	}
	return inTx(db, func(tx *sql.Tx) error {
		var nzbLen int
		if err := tx.QueryRow("SELECT length(nzb) FROM jobs WHERE id=? AND state='failed'", id).Scan(&nzbLen); err != nil {
			if err == sql.ErrNoRows {
				return errors.New("no such failed job")
			}
			return err
		}
		if nzbLen == 0 {
			return errors.New("original NZB expired and is no longer available for retry")
		}
		n, err := affected(tx.Exec("UPDATE jobs SET state='waiting',reason='',hidden=0,hold_until=NULL,password=?,password_until=NULL WHERE id=? AND state='failed'", password, id))
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("no such failed job")
		}
		return newAttempt(tx, id)
	})
}

// force lets a queued job's current attempt start once despite the
// repeat-failure cap. A failure still counts toward the cap.
func force(db *sql.DB, arg string) error {
	id, err := jobID(arg)
	if err != nil {
		return err
	}
	return inTx(db, func(tx *sql.Tx) error {
		n, err := affected(tx.Exec("UPDATE jobs SET state='waiting',reason='',hold_until=NULL WHERE id=? AND password_until IS NULL AND state IN ('waiting','held')", id))
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("no such waiting or held job")
		}
		_, err = tx.Exec("UPDATE attempts SET forced=1 WHERE id=(SELECT attempt FROM jobs WHERE id=?)", id)
		return err
	})
}

// forget hides a finished or failed job's history entry. Attempts keep their
// cleanup duties and still count toward the repeat-failure cap.
func forget(db *sql.DB, arg string) error {
	id, err := jobID(arg)
	if err != nil {
		return err
	}
	n, err := affected(db.Exec("UPDATE jobs SET hidden=1 WHERE id=? AND state IN ('failed','completed','claimed')", id))
	if err == nil && n != 1 {
		err = errors.New("no such history entry")
	}
	return err
}

// claimJob marks a completed job's published files for explicit removal.
func claimJob(db *sql.DB, id int64) error {
	n, err := affected(db.Exec("UPDATE publications SET cleanup='explicit receipt' WHERE claimed IS NULL AND published IS NOT NULL AND attempt=(SELECT attempt FROM jobs WHERE id=? AND state='completed')", id))
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("no such unclaimed job")
	}
	return nil
}

// deleteHistory hides a history row and, when delFiles is true, authorizes
// explicit disposal of any remaining unclaimed published output.
func deleteHistory(db *sql.DB, id int64, delFiles bool) error {
	return inTx(db, func(tx *sql.Tx) error {
		var state string
		var attempt int64
		if err := tx.QueryRow("SELECT state,attempt FROM jobs WHERE id=?", id).Scan(&state, &attempt); err != nil {
			if err == sql.ErrNoRows {
				return errors.New("no such history entry")
			}
			return err
		}
		if state != "failed" && state != "completed" && state != "claimed" {
			return errors.New("no such history entry")
		}
		if delFiles && state == "completed" {
			if _, err := tx.Exec("UPDATE publications SET cleanup='explicit receipt' WHERE attempt=? AND claimed IS NULL AND published IS NOT NULL", attempt); err != nil {
				return err
			}
		}
		_, err := tx.Exec("UPDATE jobs SET hidden=1 WHERE id=?", id)
		return err
	})
}

// holdPaused holds a job that has no running writer. Its finished files stay
// and its reservation goes.
func holdPaused(tx *sql.Tx, job int64) error {
	if _, err := tx.Exec("UPDATE jobs SET state='held',reason='paused by user',hold_until=NULL,request='' WHERE id=?", job); err != nil {
		return err
	}
	_, err := tx.Exec("UPDATE attempts SET reserved=0,destination_reserved=0 WHERE id=(SELECT attempt FROM jobs WHERE id=?)", job)
	return err
}

// pause holds a job. A client asks the worker to stop a running job. The
// state lock's owner knows no writer runs, so it holds an interrupted job at once.
func pause(db *sql.DB, arg string, owner bool) error {
	id, err := jobID(arg)
	if err != nil {
		return err
	}
	return inTx(db, func(tx *sql.Tx) error {
		var state string
		err := tx.QueryRow("SELECT state FROM jobs WHERE id=?", id).Scan(&state)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		running := state == "checking" || state == "downloading"
		switch {
		case state == "waiting" || state == "held" || (owner && running):
			return holdPaused(tx, id)
		case running:
			_, err = tx.Exec("UPDATE jobs SET request='pause' WHERE id=?", id)
			return err
		}
		return errors.New("no such waiting or active job")
	})
}

// resume returns a held job to the queue, or withdraws a pending pause. The
// repeat-failure cap still applies at dispatch.
func resume(db *sql.DB, arg string) error {
	id, err := jobID(arg)
	if err != nil {
		return err
	}
	return inTx(db, func(tx *sql.Tx) error {
		n, err := affected(tx.Exec("UPDATE jobs SET state='waiting',reason='',hold_until=NULL WHERE id=? AND password_until IS NULL AND state='held'", id))
		if err == nil && n == 0 {
			n, err = affected(tx.Exec("UPDATE jobs SET request='' WHERE id=? AND request='pause'", id))
		}
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("no such held job")
		}
		_, err = tx.Exec("UPDATE attempts SET retries=0 WHERE id=(SELECT attempt FROM jobs WHERE id=?)", id)
		return err
	})
}

// setPriority orders dispatch: 1 high, 0 normal, -1 low.
func setPriority(db *sql.DB, arg, value string) error {
	id, err := jobID(arg)
	if err != nil {
		return err
	}
	p, err := strconv.Atoi(value)
	if err != nil || p < -1 || p > 1 {
		return errors.New("priority must be -1, 0 or 1")
	}
	n, err := affected(db.Exec("UPDATE jobs SET priority=? WHERE id=? AND state NOT IN ('failed','discarded','completed','claimed')", p, id))
	if err == nil && n != 1 {
		err = errors.New("no such queued job")
	}
	return err
}

// changeCategory reassigns a queued job's category when no download or
// post-processing worker actively owns it and publication has not started.
func changeCategory(db *sql.DB, id int64, cat string) error {
	return inTx(db, func(tx *sql.Tx) error {
		resolved, err := resolveBoundCategory(tx, cat)
		if err != nil {
			return err
		}
		n, err := affected(tx.Exec(`UPDATE jobs SET category=? WHERE id=?
			AND (state IN ('waiting','held') OR (state='verifying' AND category NOT IN (SELECT category FROM roots WHERE staging=0 AND ready=1)))
			AND NOT EXISTS(SELECT 1 FROM publications p WHERE p.attempt=jobs.attempt)`, resolved, id))
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("job cannot change category in its current state")
		}
		return nil
	})
}

// renameJob updates a queued job's display name (and optionally its archive password).
func renameJob(db *sql.DB, id int64, name, password string) error {
	if strings.TrimSpace(name) == "" {
		return errors.New("invalid job name")
	}
	name = cleanJobName(name)
	if name == "" || len(name) > 240 || strings.ContainsAny(name, "\x00\r\n") {
		return errors.New("invalid job name")
	}
	if password != "" && !validPassword(password) {
		return errors.New("invalid password")
	}
	return inTx(db, func(tx *sql.Tx) error {
		var res sql.Result
		var err error
		if password != "" {
			res, err = tx.Exec("UPDATE jobs SET name=?,password=? WHERE id=? AND state NOT IN ('failed','discarded','completed','claimed')", name, password, id)
		} else {
			res, err = tx.Exec("UPDATE jobs SET name=? WHERE id=? AND state NOT IN ('failed','discarded','completed','claimed')", name, id)
		}
		n, err := affected(res, err)
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("no such queued job")
		}
		return nil
	})
}

// jobFile is one NZB file of a job with its download progress.
type jobFile struct {
	Index  int    `json:"index"`
	Name   string `json:"name"`
	Bytes  int64  `json:"bytes"`
	Done   int64  `json:"done_bytes"`
	Status string `json:"status"` // queued, downloading or finished
	Parity bool   `json:"parity"`
}

// jobFiles lists a job's files in NZB order. Progress counts finished files
// and the verified segments of unfinished ones.
func jobFiles(db queryer, id int64) ([]jobFile, error) {
	var data []byte
	var attempt int64
	if err := db.QueryRow("SELECT coalesce(attempt,0), nzb FROM jobs WHERE id=?", id).Scan(&attempt, &data); err != nil {
		if err == sql.ErrNoRows {
			return nil, errors.New("job not found")
		}
		return nil, err
	}
	n, err := parseNZB(data)
	if err != nil {
		return nil, errors.New("NZB unavailable")
	}
	complete, partial := map[int]bool{}, map[int]int64{}
	rows, err := db.Query("SELECT idx, complete FROM files WHERE attempt=? AND idx<? AND disposed_at IS NULL", attempt, derivedBase)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var idx int
		var comp bool
		if err = rows.Scan(&idx, &comp); err != nil {
			rows.Close()
			return nil, err
		}
		complete[idx] = comp
	}
	rows.Close()
	rows, err = db.Query("SELECT idx, sum(size) FROM segments WHERE attempt=? GROUP BY idx", attempt)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var idx int
		var size int64
		if err = rows.Scan(&idx, &size); err != nil {
			rows.Close()
			return nil, err
		}
		partial[idx] = size
	}
	rows.Close()
	files := make([]jobFile, 0, len(n.Files))
	for i, f := range n.Files {
		var total int64
		for _, seg := range f.Segments {
			total += seg.Bytes
		}
		name := cleanJobName(subjectName(f.Subject))
		if name == "" {
			name = fmt.Sprintf("file-%03d", i+1)
		}
		jf := jobFile{Index: i, Name: name, Bytes: total, Status: "queued", Parity: isPAR2VolumeName(name) || strings.HasSuffix(strings.ToLower(name), ".par2")}
		switch {
		case complete[i]:
			jf.Done, jf.Status = total, "finished"
		case partial[i] > 0:
			jf.Done, jf.Status = min(partial[i], total), "downloading"
		}
		files = append(files, jf)
	}
	return files, nil
}

// reorderJob moves job id to 0-based targetIdx in the active queue order,
// returning its final index and priority.
func reorderJob(db *sql.DB, id int64, targetIdx int) (int, int, error) {
	var finalIdx, prio int
	err := inTx(db, func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT id, priority FROM jobs
			WHERE state NOT IN ('failed','discarded','completed','claimed')
			ORDER BY state IN ('waiting','held'), priority DESC, position ASC, id ASC`)
		if err != nil {
			return err
		}
		type item struct {
			id   int64
			prio int
		}
		var list []item
		cur := -1
		for rows.Next() {
			var it item
			if err = rows.Scan(&it.id, &it.prio); err != nil {
				rows.Close()
				return err
			}
			if it.id == id {
				cur = len(list)
			}
			list = append(list, it)
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return err
		}
		if cur < 0 {
			return errors.New("no such queued job")
		}
		if targetIdx < 0 {
			targetIdx = 0
		}
		if targetIdx >= len(list) {
			targetIdx = len(list) - 1
		}
		moving := list[cur]
		list = append(list[:cur], list[cur+1:]...)
		// Adopt target neighbour's priority if crossing priority bands so the
		// visual order matches dispatch order.
		if targetIdx < len(list) {
			moving.prio = list[targetIdx].prio
		} else if len(list) > 0 {
			moving.prio = list[len(list)-1].prio
		}
		head := append([]item(nil), list[:targetIdx]...)
		head = append(head, moving)
		list = append(head, list[targetIdx:]...)
		for i, it := range list {
			if _, err = tx.Exec("UPDATE jobs SET position=?, priority=? WHERE id=?", i+1, it.prio, it.id); err != nil {
				return err
			}
		}
		finalIdx = targetIdx
		prio = moving.prio
		return nil
	})
	return finalIdx, prio, err
}

// setQueueOrder renumbers queue positions in the given job order. Priority
// is untouched, so it still groups ahead of position.
func setQueueOrder(db *sql.DB, ids []int64) error {
	return inTx(db, func(tx *sql.Tx) error {
		for i, id := range ids {
			if _, err := tx.Exec("UPDATE jobs SET position=? WHERE id=? AND state NOT IN ('failed','discarded','completed','claimed')", i+1, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// queuePostDates gives each queued job's mean posting time, from its NZB's
// file dates, for sorting by age. A job with no dates gets 0.
func queuePostDates(db *sql.DB) (map[int64]int64, error) {
	rows, err := db.Query("SELECT id, nzb FROM jobs WHERE state NOT IN ('failed','discarded','completed','claimed')")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int64{}
	for rows.Next() {
		var id int64
		var data []byte
		if err := rows.Scan(&id, &data); err != nil {
			return nil, err
		}
		n, err := parseNZB(data)
		if err != nil {
			continue
		}
		var sum, count int64
		for _, f := range n.Files {
			if date := f.Segments[0].Date; date > 0 {
				sum += date
				count++
			}
		}
		if count > 0 {
			out[id] = sum / count
		}
	}
	return out, rows.Err()
}

// requestDiscard asks the worker to discard a job.
func requestDiscard(db *sql.DB, arg string) error {
	id, err := jobID(arg)
	if err != nil {
		return err
	}
	n, err := affected(db.Exec("UPDATE jobs SET request='discard' WHERE id=? AND state NOT IN ('failed','discarded','completed','claimed')", id))
	if err == nil && n != 1 {
		err = errors.New("no such queued job")
	}
	return err
}

// Global runtime state helpers (stored in runtime_state table).
func setRuntimeState(db *sql.DB, key, value string) error {
	_, err := db.Exec("INSERT INTO runtime_state(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", key, value)
	return err
}

func getRuntimeState(db queryer, key string) string {
	var val string
	if err := db.QueryRow("SELECT value FROM runtime_state WHERE key=?", key).Scan(&val); err != nil {
		return ""
	}
	return val
}

func setGlobalPause(db *sql.DB, paused bool, minutes int) error {
	return inTx(db, func(tx *sql.Tx) error {
		val := "0"
		until := "0"
		if paused {
			val = "1"
			if minutes > 0 {
				until = strconv.FormatInt(time.Now().Unix()+int64(minutes)*60, 10)
			}
		}
		if _, err := tx.Exec("INSERT INTO runtime_state(key,value) VALUES('paused',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", val); err != nil {
			return err
		}
		_, err := tx.Exec("INSERT INTO runtime_state(key,value) VALUES('pause_until',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", until)
		return err
	})
}

func getGlobalPause(db *sql.DB) (paused bool, until int64) {
	if getRuntimeState(db, "paused") != "1" {
		return false, 0
	}
	u, _ := strconv.ParseInt(getRuntimeState(db, "pause_until"), 10, 64)
	if u > 0 && time.Now().Unix() >= u {
		// Timer elapsed; clear pause automatically.
		_ = setGlobalPause(db, false, 0)
		return false, 0
	}
	return true, u
}

func setGlobalPausePP(db *sql.DB, paused bool) error {
	val := "0"
	if paused {
		val = "1"
	}
	return setRuntimeState(db, "paused_pp", val)
}

func getGlobalPausePP(db queryer) bool {
	return getRuntimeState(db, "paused_pp") == "1"
}

func validEndOfQueueAction(action string) bool {
	switch action {
	case "none", "pause_queue", "notify":
		return true
	default:
		return false
	}
}

func getEndOfQueueAction(db queryer) string {
	v := strings.ToLower(strings.TrimSpace(getRuntimeState(db, "end_of_queue_action")))
	if validEndOfQueueAction(v) {
		return v
	}
	return "none"
}

func setEndOfQueueAction(db *sql.DB, action string) error {
	a := strings.ToLower(strings.TrimSpace(action))
	if a == "" {
		a = "none"
	}
	if !validEndOfQueueAction(a) {
		return errors.New("end_of_queue_action must be none, pause_queue, or notify")
	}
	return setRuntimeState(db, "end_of_queue_action", a)
}

type stageEntry struct {
	Stage   string `json:"stage"`
	Time    int64  `json:"time"`
	Message string `json:"message"`
}

func appendStageLog(db *sql.DB, attempt int64, stage, message string) {
	if attempt <= 0 || db == nil {
		return
	}
	_, _ = addStageEntry(db, attempt, stage, message, false)
}

// importerStage marks stage-log lines in which an importer such as
// Plex2Jellyfin reports what it did with a published job.
const importerStage = "Import"

// addStageEntry appends one stage-log line. With skipRepeat it leaves the log
// alone when the stage's previous line says the same thing.
func addStageEntry(db *sql.DB, attempt int64, stage, message string, skipRepeat bool) (bool, error) {
	added := false
	err := inTx(db, func(tx *sql.Tx) error {
		var raw string
		if err := tx.QueryRow("SELECT stage_log FROM attempts WHERE id=?", attempt).Scan(&raw); err != nil {
			return err
		}
		var entries []stageEntry
		_ = json.Unmarshal([]byte(raw), &entries)
		if skipRepeat {
			if last := lastStageMessage(entries, stage); last == message {
				return nil
			}
		}
		entries = append(entries, stageEntry{Stage: stage, Time: time.Now().Unix(), Message: message})
		if len(entries) > 64 {
			entries = entries[len(entries)-64:]
		}
		b, err := json.Marshal(entries)
		if err != nil {
			return err
		}
		if _, err = tx.Exec("UPDATE attempts SET stage_log=? WHERE id=?", string(b), attempt); err != nil {
			return err
		}
		added = true
		return nil
	})
	return added, err
}

func lastStageMessage(entries []stageEntry, stage string) string {
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Stage == stage {
			return entries[i].Message
		}
	}
	return ""
}

// latestImporterNote returns the last thing an importer reported about the
// job's current attempt, or "".
func latestImporterNote(db *sql.DB, job int64) string {
	var raw string
	if db.QueryRow("SELECT coalesce(a.stage_log,'[]') FROM jobs j JOIN attempts a ON a.id=j.attempt WHERE j.id=?", job).Scan(&raw) != nil {
		return ""
	}
	var entries []stageEntry
	_ = json.Unmarshal([]byte(raw), &entries)
	return lastStageMessage(entries, importerStage)
}

func recordProviderStats(db *sql.DB, stats nntppool.ClientStats) error {
	if len(stats.Providers) == 0 {
		return nil
	}
	day := time.Now().UTC().Format(time.DateOnly)
	return inTx(db, func(tx *sql.Tx) error {
		for _, p := range stats.Providers {
			if p.BytesConsumed == 0 && p.Missing == 0 && p.Errors == 0 {
				continue
			}
			_, err := tx.Exec(`INSERT INTO provider_stats(day,server,bytes,missing,errors) VALUES(?,?,?,?,?)
				ON CONFLICT(day,server) DO UPDATE SET bytes=bytes+excluded.bytes, missing=missing+excluded.missing, errors=errors+excluded.errors`,
				day, p.Name, p.BytesConsumed, p.Missing, p.Errors)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// pruneRetainedNZBs discards stored NZB blobs after the retry window closes
// while keeping history rows and disposal records intact.
func pruneRetainedNZBs(db *sql.DB, retentionDays int) error {
	if retentionDays <= 0 {
		return nil
	}
	cutoff := time.Now().Unix() - int64(retentionDays)*86400
	_, err := db.Exec(`UPDATE jobs SET nzb=X'' WHERE length(nzb)>0 AND state IN ('failed','claimed','discarded')
		AND coalesce((SELECT ended_at FROM attempts WHERE id=jobs.attempt), added_at) < ?`, cutoff)
	return err
}

// setJobPP sets a queued job's post-processing mode before its post-processing
// starts. It reports whether the job was still eligible.
func setJobPP(db *sql.DB, id int64, pp int) (bool, error) {
	n, err := affected(db.Exec("UPDATE jobs SET pp=? WHERE id=? AND state IN ('waiting','checking','downloading','held','verifying')", pp, id))
	return n == 1, err
}

// pruneHistory hides finished history rows older than days or beyond the
// newest count. Only rows with nothing left on disk qualify: claimed output
// has moved, and failed or discarded jobs published nothing. Completed jobs
// whose output still waits for an importer stay visible.
func pruneHistory(db *sql.DB, days, count int) error {
	const done = "hidden=0 AND state IN ('failed','claimed','discarded')"
	if days > 0 {
		cutoff := time.Now().Unix() - int64(days)*86400
		if _, err := db.Exec(`UPDATE jobs SET hidden=1 WHERE `+done+`
			AND coalesce((SELECT ended_at FROM attempts WHERE id=jobs.attempt), added_at) < ?`, cutoff); err != nil {
			return err
		}
	}
	if count > 0 {
		if _, err := db.Exec(`UPDATE jobs SET hidden=1 WHERE `+done+` AND id NOT IN
			(SELECT id FROM jobs WHERE hidden=0 AND state IN ('failed','completed','claimed','discarded') ORDER BY id DESC LIMIT ?)`, count); err != nil {
			return err
		}
	}
	return nil
}

// attemptDownloadedBytes estimates already-downloaded bytes for an attempt from
// completed files and verified segments.
func attemptDownloadedBytes(db queryer, attempt int64) int64 {
	var done int64
	_ = db.QueryRow(`SELECT
		coalesce((SELECT sum(size) FROM files WHERE attempt=? AND idx<? AND disposed_at IS NULL AND complete=1), 0) +
		coalesce((SELECT sum(size) FROM segments WHERE attempt=?), 0)`,
		attempt, derivedBase, attempt).Scan(&done)
	return done
}
