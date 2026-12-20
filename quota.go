package main

import (
	"fmt"
	"time"
)

// quotaCycleStart is the first UTC day of a server's current quota cycle, or
// "" when the quota never resets. A reset day past the month's end falls on
// its last day.
func quotaCycleStart(resetDay int, now time.Time) string {
	if resetDay <= 0 {
		return ""
	}
	now = now.UTC()
	start := func(y int, m time.Month) time.Time {
		last := time.Date(y, m+1, 0, 0, 0, 0, 0, time.UTC).Day()
		return time.Date(y, m, min(resetDay, last), 0, 0, 0, 0, time.UTC)
	}
	at := start(now.Year(), now.Month())
	if now.Before(at) {
		at = start(now.Year(), now.Month()-1)
	}
	return at.Format(time.DateOnly)
}

// quotaUsed sums each quota server's bytes in its current cycle from the
// daily provider statistics, keyed by server label.
func quotaUsed(db queryer, cfg config, now time.Time) (map[string]int64, error) {
	used := map[string]int64{}
	for i, s := range cfg.Servers {
		if s.QuotaBytes <= 0 {
			continue
		}
		var n int64
		if err := db.QueryRow("SELECT coalesce(sum(bytes),0) FROM provider_stats WHERE server=? AND day>=?",
			s.label(i), quotaCycleStart(s.QuotaResetDay, now)).Scan(&n); err != nil {
			return nil, err
		}
		used[s.label(i)] = n
	}
	return used, nil
}

// unavailable explains why a server must sit out, or returns "". An expired
// account stops after its last day; a spent quota waits for the next cycle.
func (s serverConfig) unavailable(used int64, now time.Time) string {
	if s.ExpireDate != "" {
		if end, err := time.Parse(time.DateOnly, s.ExpireDate); err == nil && !now.UTC().Before(end.AddDate(0, 0, 1)) {
			return "account expired on " + s.ExpireDate
		}
	}
	if s.QuotaBytes > 0 && used >= s.QuotaBytes {
		if s.QuotaResetDay > 0 {
			return fmt.Sprintf("quota of %s used, resets on day %d", formatBytesHuman(s.QuotaBytes), s.QuotaResetDay)
		}
		return fmt.Sprintf("quota of %s used", formatBytesHuman(s.QuotaBytes))
	}
	return ""
}

// serverWarnings flags a quota nine-tenths spent or an account within a week
// of expiry, and escalates once the server has to sit out.
func serverWarnings(db queryer, cfg config, now time.Time) []systemWarning {
	used, err := quotaUsed(db, cfg, now)
	if err != nil {
		return nil
	}
	var out []systemWarning
	add := func(code, level, msg string) {
		out = append(out, systemWarning{Code: code, Level: level, Message: msg, Time: now.Unix()})
	}
	for i, s := range cfg.Servers {
		if !s.isEnabled() {
			continue
		}
		name := s.label(i)
		if s.QuotaBytes > 0 {
			u := used[name]
			switch {
			case u >= s.QuotaBytes:
				add("server_quota", "ERROR", fmt.Sprintf("Server %s has used its whole %s quota, so downloads skip it until the quota resets.", name, formatBytesHuman(s.QuotaBytes)))
			case u*10 >= s.QuotaBytes*9:
				add("server_quota", "WARNING", fmt.Sprintf("Server %s has used %s of its %s quota.", name, formatBytesHuman(u), formatBytesHuman(s.QuotaBytes)))
			}
		}
		if end, err := time.Parse(time.DateOnly, s.ExpireDate); err == nil {
			switch left := end.AddDate(0, 0, 1).Sub(now.UTC()); {
			case left <= 0:
				add("server_expiry", "ERROR", fmt.Sprintf("Server %s's account expired on %s, so downloads skip it.", name, s.ExpireDate))
			case left <= 7*24*time.Hour:
				add("server_expiry", "WARNING", fmt.Sprintf("Server %s's account expires on %s.", name, s.ExpireDate))
			}
		}
	}
	return out
}
