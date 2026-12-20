package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// warningTitles names each warning code in a few plain words.
var warningTitles = map[string]string{
	"uninitialized":       "Setup not finished",
	"root_offline":        "Download folder offline",
	"watch_error":         "Watch folder problem",
	"missing_tool":        "Missing tool",
	"low_space":           "Low disk space",
	"stalled_queue":       "Queue stalled",
	"pending_cleanup":     "Cleanup unfinished",
	"unresolved_files":    "Files need review",
	"output_root":         "Category folder unavailable",
	"unclaimed_threshold": "Files not picked up",
	"unknown_paths":       "Unknown files",
	"server_quota":        "Server quota",
	"server_expiry":       "Server account expiring",
}

const dismissedPrefix = "dismissed_warning/"

// warningKey identifies a warning across polls. Counts, sizes and ages in
// the message do not make it a new warning, as for alerts.
func warningKey(w systemWarning) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s %d %s", w.Code, w.Job, digits.ReplaceAllString(w.Message, "#")))
	return hex.EncodeToString(sum[:8])
}

// undismissed titles and keys the warnings, then drops those the owner
// dismissed. A dismissal lasts while its warning does: one that clears and
// returns, or changes its wording, shows again.
func undismissed(db *sql.DB, warnings []systemWarning) []systemWarning {
	active := map[string]bool{}
	for i := range warnings {
		w := &warnings[i]
		w.Title = warningTitles[w.Code]
		w.Key = warningKey(*w)
		active[w.Key] = true
	}
	rows, err := db.Query("SELECT substr(key,?) FROM runtime_state WHERE key>=? AND key<?", len(dismissedPrefix)+1, dismissedPrefix, dismissedPrefix+"\xff")
	if err != nil {
		return warnings
	}
	dismissed := map[string]bool{}
	var stale []any
	for rows.Next() {
		var key string
		if rows.Scan(&key) == nil {
			dismissed[key] = true
			if !active[key] {
				stale = append(stale, dismissedPrefix+key)
			}
		}
	}
	rows.Close()
	if len(stale) > 0 {
		_, _ = db.Exec("DELETE FROM runtime_state WHERE key IN (?"+strings.Repeat(",?", len(stale)-1)+")", stale...)
	}
	var out []systemWarning
	for _, w := range warnings {
		if !dismissed[w.Key] {
			out = append(out, w)
		}
	}
	return out
}

// dismissWarnings hides the active warnings with these keys, or all of them
// when no key is given.
func (d *daemon) dismissWarnings(keys ...string) error {
	_, warnings, _, _, err := d.buildDiskReport()
	if err != nil {
		return err
	}
	matched := 0
	err = inTx(d.db, func(tx *sql.Tx) error {
		for _, w := range warnings {
			if len(keys) > 0 && !slices.Contains(keys, w.Key) {
				continue
			}
			matched++
			if _, err := tx.Exec("INSERT INTO runtime_state(key,value) VALUES(?,unixepoch()) ON CONFLICT(key) DO NOTHING", dismissedPrefix+w.Key); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil && len(keys) > 0 && matched == 0 {
		err = errors.New("no such active warning")
	}
	return err
}

// plainAge says roughly how long secs is, in the largest whole unit.
func plainAge(secs int64) string {
	unit := func(n int64, name string) string {
		if n == 1 {
			return "1 " + name
		}
		return fmt.Sprintf("%d %ss", n, name)
	}
	switch {
	case secs >= 86400:
		return unit(secs/86400, "day")
	case secs >= 3600:
		return unit(secs/3600, "hour")
	default:
		return unit(max(1, secs/60), "minute")
	}
}
