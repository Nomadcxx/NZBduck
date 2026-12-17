package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookieName = "nzbduck_session"
	sessionLifetime   = 7 * 24 * time.Hour
	maxTrackedLoginIP = 4096
)

type sessionInfo struct {
	Username  string
	CSRFToken string
	ExpiresAt int64
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func createSession(db *sql.DB, username string) (token string, csrf string, err error) {
	token = randomHexKey(32)
	csrf = randomHexKey(32)
	expires := time.Now().Add(sessionLifetime).Unix()
	err = inTx(db, func(tx *sql.Tx) error {
		if _, err := tx.Exec("DELETE FROM sessions WHERE expires_at<=unixepoch()"); err != nil {
			return err
		}
		_, err := tx.Exec("INSERT INTO sessions(token_hash,username,csrf_token,expires_at) VALUES(?,?,?,?)",
			hashToken(token), username, csrf, expires)
		return err
	})
	return token, csrf, err
}

func lookupSession(db *sql.DB, token string) (sessionInfo, bool) {
	if len(token) < 16 {
		return sessionInfo{}, false
	}
	var info sessionInfo
	err := db.QueryRow("SELECT username,csrf_token,expires_at FROM sessions WHERE token_hash=? AND expires_at>unixepoch()",
		hashToken(token)).Scan(&info.Username, &info.CSRFToken, &info.ExpiresAt)
	if err != nil {
		return sessionInfo{}, false
	}
	return info, true
}

func deleteSession(db *sql.DB, token string) {
	if token == "" {
		return
	}
	_, _ = db.Exec("DELETE FROM sessions WHERE token_hash=?", hashToken(token))
}

func deleteAllSessions(db *sql.DB) {
	_, _ = db.Exec("DELETE FROM sessions")
}

func matchSecret(got, want string) bool {
	if got == "" || want == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func requestIsHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if xfp := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); xfp != "" {
		first, _, _ := strings.Cut(xfp, ",")
		if strings.EqualFold(strings.TrimSpace(first), "https") {
			return true
		}
	}
	if fwd := strings.ToLower(r.Header.Get("Forwarded")); strings.Contains(fwd, "proto=https") {
		return true
	}
	return false
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, token string, clear bool) {
	c := &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   requestIsHTTPS(r),
		MaxAge:   int(sessionLifetime.Seconds()),
	}
	if clear {
		c.Value = ""
		c.MaxAge = -1
	}
	http.SetCookie(w, c)
}

func requestRemoteLoopback(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(strings.TrimSpace(host))
	return ip != nil && ip.IsLoopback()
}

// requestDirectLoopback requires a loopback peer AND rejects requests carrying
// reverse-proxy forwarding headers so a local proxy cannot expose localhost-only
// setup or metrics endpoints to remote callers.
func requestDirectLoopback(r *http.Request) bool {
	if !requestRemoteLoopback(r) {
		return false
	}
	if strings.TrimSpace(r.Header.Get("X-Forwarded-For")) != "" ||
		strings.TrimSpace(r.Header.Get("Forwarded")) != "" ||
		strings.TrimSpace(r.Header.Get("X-Real-IP")) != "" {
		return false
	}
	return true
}

type loginRateLimiter struct {
	mu       sync.Mutex
	failures map[string][]time.Time
}

func newLoginRateLimiter() *loginRateLimiter {
	return &loginRateLimiter{failures: map[string][]time.Time{}}
}

func normalizeRemoteIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	return strings.TrimSpace(host)
}

func (l *loginRateLimiter) sweepLocked(cutoff time.Time) {
	for h, times := range l.failures {
		kept := times[:0]
		for _, t := range times {
			if t.After(cutoff) {
				kept = append(kept, t)
			}
		}
		if len(kept) == 0 {
			delete(l.failures, h)
		} else {
			l.failures[h] = kept
		}
	}
}

func (l *loginRateLimiter) allow(remoteAddr string) bool {
	host := normalizeRemoteIP(remoteAddr)
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	cutoff := now.Add(-time.Minute)
	if len(l.failures) > maxTrackedLoginIP/2 {
		l.sweepLocked(cutoff)
	}
	times := l.failures[host]
	kept := times[:0]
	for _, t := range times {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		delete(l.failures, host)
	} else {
		l.failures[host] = kept
	}
	return len(kept) < 10
}

func (l *loginRateLimiter) recordFailure(remoteAddr string) {
	host := normalizeRemoteIP(remoteAddr)
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	cutoff := now.Add(-time.Minute)
	if len(l.failures) >= maxTrackedLoginIP {
		l.sweepLocked(cutoff)
		// If still at capacity under an active distributed flood, evict oldest entries.
		for len(l.failures) >= maxTrackedLoginIP {
			var oldestKey string
			var oldestTime time.Time
			for k, ts := range l.failures {
				last := ts[len(ts)-1]
				if oldestKey == "" || last.Before(oldestTime) {
					oldestKey, oldestTime = k, last
				}
			}
			if oldestKey == "" {
				break
			}
			delete(l.failures, oldestKey)
		}
	}
	times := l.failures[host]
	if len(times) >= 32 {
		times = times[len(times)-31:]
	}
	l.failures[host] = append(times, now)
}

func (l *loginRateLimiter) reset(remoteAddr string) {
	host := normalizeRemoteIP(remoteAddr)
	l.mu.Lock()
	delete(l.failures, host)
	l.mu.Unlock()
}
