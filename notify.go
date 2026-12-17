package main

import (
	"context"
	"log"
	"net"
	"os"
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
