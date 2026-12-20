package main

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/javi11/nntppool/v5"
)

type logEntry struct {
	Time    int64  `json:"time"`
	Level   string `json:"level"`
	Message string `json:"message"`
}

// logBuffer captures recent structured log entries in memory while forwarding
// lines to an underlying writer. Registered secrets are scrubbed before storing.
type logBuffer struct {
	mu      sync.RWMutex
	out     io.Writer
	entries []logEntry
	max     int
	secrets []string
}

func newLogBuffer(out io.Writer, maxEntries int) *logBuffer {
	if maxEntries <= 0 {
		maxEntries = 1000
	}
	return &logBuffer{out: out, max: maxEntries}
}

func (b *logBuffer) setSecrets(secrets ...string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.secrets = b.secrets[:0]
	for _, s := range secrets {
		if len(s) >= 4 {
			b.secrets = append(b.secrets, s)
		}
	}
}

func (b *logBuffer) scrub(s string) string {
	for _, sec := range b.secrets {
		if sec != "" && strings.Contains(s, sec) {
			s = strings.ReplaceAll(s, sec, "[REDACTED]")
		}
	}
	// Strip any inline {{password}} patterns if accidentally logged.
	for {
		i := strings.Index(s, "{{")
		if i < 0 {
			break
		}
		j := strings.Index(s[i+2:], "}}")
		if j < 0 {
			break
		}
		s = s[:i] + "[REDACTED]" + s[i+2+j+2:]
	}
	return s
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	text := b.scrub(string(p))
	for _, raw := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		level := "INFO"
		lower := strings.ToLower(line)
		switch {
		case strings.Contains(lower, "error") || strings.Contains(lower, "failed") || strings.Contains(lower, "refusing"):
			level = "ERROR"
		case strings.Contains(lower, "warn") || strings.Contains(lower, "paused") || strings.Contains(lower, "waiting for disk space") || strings.Contains(lower, "unavailable"):
			level = "WARNING"
		}
		b.entries = append(b.entries, logEntry{Time: time.Now().Unix(), Level: level, Message: line})
		if len(b.entries) > b.max {
			b.entries = b.entries[len(b.entries)-b.max:]
		}
	}
	if b.out != nil {
		if _, err := b.out.Write([]byte(text)); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (b *logBuffer) list(limit int, level string) []logEntry {
	b.mu.RLock()
	defer b.mu.RUnlock()
	level = strings.ToUpper(strings.TrimSpace(level))
	out := make([]logEntry, 0, len(b.entries))
	for i := len(b.entries) - 1; i >= 0; i-- {
		e := b.entries[i]
		if level != "" && e.Level != level {
			continue
		}
		out = append(out, e)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func (b *logBuffer) warnf(format string, args ...any) {
	fmt.Fprintf(b, "WARNING: "+format+"\n", args...)
}

type speedSample struct {
	at    time.Time
	bytes int64
}

// runtimeTracker holds live operational state shared between the worker loop,
// HTTP APIs and Prometheus metrics without blocking database transactions.
type runtimeTracker struct {
	mu                sync.RWMutex
	startedAt         time.Time
	activeJob         int64
	activeAttempt     int64
	activeTotal       int64
	activeDone        int64
	samples           []speedSample
	lowSpacePaused    bool
	lowSpaceUntil     time.Time
	rootOffline       bool
	rootOfflineReason string
	watchError        string
	watchScan         int64
	watchRejected     []watchRejectView
	postJob           int64
	cleanupRequested  bool
	onNotify          func(notifyEvent)
	rateLimit         atomic.Int64
	client            atomic.Pointer[nntppool.Client]
}

func newRuntimeTracker() *runtimeTracker {
	return &runtimeTracker{startedAt: time.Now()}
}

func (r *runtimeTracker) setRateLimit(bps int64) {
	if r == nil {
		return
	}
	if bps < 0 {
		bps = 0
	}
	r.rateLimit.Store(bps)
}

func (r *runtimeTracker) rateLimitBytes() int64 {
	if r == nil {
		return 0
	}
	return r.rateLimit.Load()
}

// setClient publishes the running download's client, or nil when it ends.
func (r *runtimeTracker) setClient(c *nntppool.Client) {
	if r != nil {
		r.client.Store(c)
	}
}

// serverStats returns live per-server statistics while a download runs.
func (r *runtimeTracker) serverStats() []nntppool.ProviderStats {
	if r == nil {
		return nil
	}
	if c := r.client.Load(); c != nil {
		return c.Stats().Providers
	}
	return nil
}

func (r *runtimeTracker) setNotifier(fn func(notifyEvent)) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.onNotify = fn
	r.mu.Unlock()
}

func (r *runtimeTracker) emitNotify(ev notifyEvent) {
	if r == nil {
		return
	}
	r.mu.RLock()
	fn := r.onNotify
	r.mu.RUnlock()
	if fn != nil {
		fn(ev)
	}
}

func (r *runtimeTracker) startJob(jobID, attemptID, totalBytes, doneBytes int64) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.activeJob = jobID
	r.activeAttempt = attemptID
	r.activeTotal = totalBytes
	r.activeDone = doneBytes
	r.samples = r.samples[:0]
}

func (r *runtimeTracker) setTotal(totalBytes int64) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.activeTotal = totalBytes
	r.mu.Unlock()
}

func (r *runtimeTracker) addBytes(n int64) {
	if r == nil || n <= 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.activeDone += n
	now := time.Now()
	r.samples = append(r.samples, speedSample{at: now, bytes: n})
	cutoff := now.Add(-5 * time.Second)
	i := 0
	for i < len(r.samples) && r.samples[i].at.Before(cutoff) {
		i++
	}
	if i > 0 {
		r.samples = append(r.samples[:0], r.samples[i:]...)
	}
}

func (r *runtimeTracker) endJob() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.activeJob = 0
	r.activeAttempt = 0
	r.activeTotal = 0
	r.activeDone = 0
	r.samples = r.samples[:0]
}

func (r *runtimeTracker) setPostJob(id int64) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.postJob = id
}

func (r *runtimeTracker) setLowSpace(until time.Time) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if until.IsZero() {
		r.lowSpacePaused = false
		r.lowSpaceUntil = time.Time{}
	} else {
		r.lowSpacePaused = true
		r.lowSpaceUntil = until
	}
}

func (r *runtimeTracker) setRootOffline(err error) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil {
		r.rootOffline = false
		r.rootOfflineReason = ""
	} else {
		r.rootOffline = true
		r.rootOfflineReason = err.Error()
	}
}

// setWatchScan records a watch folder scan: when, the files it refused, and
// any error reading the folder.
func (r *runtimeTracker) setWatchScan(at time.Time, rejected []watchRejectView, err error) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.watchScan, r.watchRejected = at.Unix(), rejected
	if err == nil {
		r.watchError = ""
	} else {
		r.watchError = err.Error()
	}
}

func (r *runtimeTracker) requestCleanup() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.cleanupRequested = true
	r.mu.Unlock()
}

func (r *runtimeTracker) takeCleanupRequested() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.cleanupRequested {
		return false
	}
	r.cleanupRequested = false
	return true
}

type runtimeSnapshot struct {
	UptimeSeconds     int64
	ActiveJob         int64
	ActiveAttempt     int64
	ActiveTotal       int64
	ActiveDone        int64
	SpeedBPS          float64
	LowSpacePaused    bool
	LowSpaceUntil     int64
	RootOffline       bool
	RootOfflineReason string
	WatchError        string
	WatchScan         int64
	WatchRejected     []watchRejectView
	PostJob           int64
}

func (r *runtimeTracker) snapshot() runtimeSnapshot {
	if r == nil {
		return runtimeSnapshot{}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	now := time.Now()
	cutoff := now.Add(-5 * time.Second)
	var sum int64
	var earliest time.Time
	for _, s := range r.samples {
		if !s.at.Before(cutoff) {
			sum += s.bytes
			if earliest.IsZero() {
				earliest = s.at
			}
		}
	}
	var bps float64
	if sum > 0 && r.activeJob != 0 {
		span := now.Sub(earliest).Seconds()
		if span < 1.0 {
			span = 1.0
		}
		bps = float64(sum) / span
	}
	var lowUntil int64
	if r.lowSpacePaused && !r.lowSpaceUntil.IsZero() {
		lowUntil = r.lowSpaceUntil.Unix()
	}
	return runtimeSnapshot{
		UptimeSeconds:     max(0, int64(time.Since(r.startedAt).Seconds())),
		ActiveJob:         r.activeJob,
		ActiveAttempt:     r.activeAttempt,
		ActiveTotal:       r.activeTotal,
		ActiveDone:        r.activeDone,
		SpeedBPS:          bps,
		LowSpacePaused:    r.lowSpacePaused,
		LowSpaceUntil:     lowUntil,
		RootOffline:       r.rootOffline,
		RootOfflineReason: r.rootOfflineReason,
		WatchError:        r.watchError,
		WatchScan:         r.watchScan,
		WatchRejected:     r.watchRejected,
		PostJob:           r.postJob,
	}
}
