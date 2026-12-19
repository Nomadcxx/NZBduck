package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

func init() {
	sdNotifyHook = sendSDNotify
	startSystemdNotifyHook = runSystemdNotify
}

// sendSDNotify sends a systemd sd_notify datagram over NOTIFY_SOCKET without
// external dependencies. Supports filesystem paths and Linux @abstract sockets.
func sendSDNotify(state string) {
	sock := os.Getenv("NOTIFY_SOCKET")
	if sock == "" || state == "" {
		return
	}
	if strings.HasPrefix(sock, "@") {
		sock = "\x00" + sock[1:]
	}
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: sock, Net: "unixgram"})
	if err != nil {
		return
	}
	defer conn.Close()
	_, _ = conn.Write([]byte(state))
}

func runSystemdNotify(ctx context.Context, logger *log.Logger) func() {
	sendSDNotify("READY=1\nSTATUS=NZBduck running")
	usecRaw := strings.TrimSpace(os.Getenv("WATCHDOG_USEC"))
	if usecRaw == "" {
		return func() {}
	}
	if pidRaw := strings.TrimSpace(os.Getenv("WATCHDOG_PID")); pidRaw != "" {
		if pid, err := strconv.Atoi(pidRaw); err == nil && pid != os.Getpid() {
			return func() {}
		}
	}
	usec, err := strconv.ParseInt(usecRaw, 10, 64)
	if err != nil || usec <= 0 {
		return func() {}
	}
	interval := max(50*time.Millisecond, time.Duration(usec)*time.Microsecond/2)
	done := make(chan struct{})
	go func() {
		tick := time.NewTicker(interval)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-tick.C:
				sendSDNotify("WATCHDOG=1")
			}
		}
	}()
	if logger != nil {
		logger.Printf("systemd watchdog enabled (interval %v)", interval)
	}
	return func() { close(done) }
}

// warningSettle is how long a warning must last before it is sent, so a
// queue that stalls briefly between jobs stays quiet.
const warningSettle = 10 * time.Minute

var digits = regexp.MustCompile(`[0-9]+`)

type alert struct {
	first time.Time
	sent  bool
}

type alerter struct {
	active map[string]*alert
	failed bool
	client *http.Client
}

func (d *daemon) alertLoop(ctx context.Context, logger *log.Logger) {
	a := &alerter{active: map[string]*alert{}, client: &http.Client{Timeout: 10 * time.Second}}
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			d.alertWarnings(ctx, a, now, logger)
		}
	}
}

// alertWarnings sends each warning once to notify_url after it has lasted
// warningSettle. A warning that clears and returns is sent again. Counts and
// ages in a message do not make it a new warning.
func (d *daemon) alertWarnings(ctx context.Context, a *alerter, now time.Time, logger *log.Logger) {
	_, cfg := d.snapshot()
	if cfg.NotifyURL == "" {
		return
	}
	_, warnings, _, _, err := d.buildDiskReport()
	if err != nil {
		return
	}
	seen := map[string]bool{}
	for _, w := range warnings {
		key := fmt.Sprintf("%s %d %s", w.Code, w.Job, digits.ReplaceAllString(w.Message, "#"))
		seen[key] = true
		s := a.active[key]
		if s == nil {
			s = &alert{first: now}
			a.active[key] = s
		}
		if s.sent || now.Sub(s.first) < warningSettle {
			continue
		}
		if err := postWarning(ctx, a.client, cfg.NotifyURL, w); err != nil {
			if !a.failed {
				logger.Printf("warning notification failed: %v", err)
			}
			a.failed = true
			continue
		}
		if a.failed {
			logger.Printf("warning notifications delivered again")
		}
		a.failed = false
		s.sent = true
	}
	for key := range a.active {
		if !seen[key] {
			delete(a.active, key)
		}
	}
}

// postWarning sends the message as plain text with ntfy's Title and Priority
// headers. Errors never include the URL, which may carry a token.
func postWarning(ctx context.Context, client *http.Client, target string, w systemWarning) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(w.Message))
	if err != nil {
		return errors.New("invalid notify_url")
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	req.Header.Set("Title", "NZBduck "+strings.ToLower(w.Level))
	if w.Level == "ERROR" {
		req.Header.Set("Priority", "high")
	}
	resp, err := client.Do(req)
	if ue, ok := errors.AsType[*url.Error](err); ok {
		err = ue.Err
	}
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("notify_url answered %s", resp.Status)
	}
	return nil
}
