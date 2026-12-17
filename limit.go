package main

import (
	"database/sql"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	failureLimit  = 3
	failureWindow = 24 * 60 * 60
)

var (
	nameToken = regexp.MustCompile(`[[:alnum:]]+`)
	episode   = regexp.MustCompile(`^s(\d{1,3})e(\d{1,4})(?:e\d{1,4})*$`)
	season    = regexp.MustCompile(`^s(\d{1,3})$`)
	year      = regexp.MustCompile(`^(?:19|20)\d\d$`)
	twoDigits = regexp.MustCompile(`^\d\d$`)
)

// mediaKey names what a release is for: series and episode, season or air
// date for TV, title and year for movies, otherwise the normalised name.
// ponytail: name heuristics only. Prefer Arr-supplied IDs if SAB clients pass them.
func mediaKey(name string) string {
	name, _, _ = strings.Cut(name, "{{")
	name = strings.TrimSpace(name)
	if len(name) > 4 && strings.EqualFold(name[len(name)-4:], ".nzb") {
		name = name[:len(name)-4]
	}
	tokens := nameToken.FindAllString(strings.ToLower(name), -1)
	title := func(i int) string { return strings.Join(tokens[:i], " ") }
	for i, t := range tokens {
		if i == 0 {
			continue
		}
		if m := episode.FindStringSubmatch(t); m != nil {
			s, _ := strconv.Atoi(m[1])
			e, _ := strconv.Atoi(m[2])
			return fmt.Sprintf("tv:%s:s%02de%02d", title(i), s, e)
		}
		if m := season.FindStringSubmatch(t); m != nil {
			s, _ := strconv.Atoi(m[1])
			return fmt.Sprintf("tv:%s:s%02d", title(i), s)
		}
		if i+2 < len(tokens) && year.MatchString(t) && twoDigits.MatchString(tokens[i+1]) && twoDigits.MatchString(tokens[i+2]) {
			date := strings.Join(tokens[i:i+3], "-")
			if _, err := time.Parse(time.DateOnly, date); err == nil {
				return fmt.Sprintf("tv:%s:%s", title(i), date)
			}
		}
	}
	// The last year wins, so a title containing a year keeps it.
	for i := len(tokens) - 1; i > 0; i-- {
		if year.MatchString(tokens[i]) {
			return fmt.Sprintf("movie:%s:%s", title(i), tokens[i])
		}
	}
	return "name:" + strings.Join(tokens, " ")
}

// queryer is a *sql.DB or a *sql.Tx.
type queryer interface {
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

func capHold(db queryer, name string) (until int64, reason string, err error) {
	return capHoldWith(db, name, failureLimit, failureWindow)
}

// capHoldWith reports when a new attempt for name's media key may start, or zero
// if it may start now. It counts failed attempts rather than history rows, so
// deleting history keeps the count. Holds, discards and provider errors never
// end an attempt as failed.
func capHoldWith(db queryer, name string, limit int, window int64) (until int64, reason string, err error) {
	if limit <= 0 || window <= 0 {
		return 0, "", nil
	}
	key := mediaKey(name)
	rows, err := db.Query(`SELECT j.name, a.ended_at FROM attempts a JOIN jobs j ON j.id=a.job
		WHERE a.outcome='failed' AND a.ended_at>unixepoch()-? ORDER BY a.ended_at DESC`, window)
	if err != nil {
		return 0, "", err
	}
	defer rows.Close()
	var ended []int64
	for rows.Next() {
		var other string
		var at int64
		if err = rows.Scan(&other, &at); err != nil {
			return 0, "", err
		}
		if mediaKey(other) == key {
			ended = append(ended, at)
		}
	}
	if err = rows.Err(); err != nil || len(ended) < limit {
		return 0, "", err
	}
	// The count drops below the limit when the limit-th newest failure expires.
	until = ended[limit-1] + window
	hours := max(1, window/3600)
	reason = fmt.Sprintf("repeat-failure cap: %d failures for %s within %dh, eligible after %s",
		limit, key, hours, time.Unix(until, 0).UTC().Format(time.RFC3339))
	return until, reason, nil
}
