package main

import (
	"crypto/tls"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type fileTiming struct {
	place, create, checkpoint                      time.Duration
	finish, sync, rename, dirSync, stat, hash, sql time.Duration
}

// Writer owns wait/place/create*/checkpoint*/finishWait and files[i].{place,create,checkpoint}.
// Single finisher owns finish* and files[i].{finish,sync,rename,dirSync,stat,hash,sql}.
// Single dispatcher updates slotWait and fileWait via atomic.
// TLS and first payload callbacks run on the pool's reader and dial goroutines.
type downloadTiming struct {
	start                                                                      time.Time
	mu                                                                         sync.Mutex
	tlsMS                                                                      []int64
	first                                                                      time.Duration
	once                                                                       sync.Once
	slotWait, fileWait                                                         atomic.Int64
	retries                                                                    atomic.Int64 // segment BODY retries
	wait, place, create, checkpoint, finish, finishWait                        time.Duration
	createReserve, createAlloc, createLink                                     time.Duration
	finishSync, finishRename, finishDirSync, finishStat, finishHash, finishSQL time.Duration
	parityCheck                                                                time.Duration
	checkpoints, paritySkipped                                                 int
	ram                                                                        bool
	files                                                                      []fileTiming
}

func (t *downloadTiming) verified(tls.ConnectionState) error {
	t.mu.Lock()
	t.tlsMS = append(t.tlsMS, time.Since(t.start).Milliseconds())
	t.mu.Unlock()
	return nil
}

func (t *downloadTiming) log(j download) {
	t.mu.Lock()
	defer t.mu.Unlock()
	ramp := "none"
	if n := len(t.tlsMS); n > 0 {
		ramp = fmt.Sprintf("%d first/median/last_ms=%d/%d/%d", n, t.tlsMS[0], t.tlsMS[n/2], t.tlsMS[n-1])
	}
	var perFile strings.Builder
	if len(t.files) > 0 {
		perFile.WriteString(" file_us(index/place/create/checkpoint/finish/sync/rename/dirsync/stat/sql)=")
		for i, f := range t.files {
			fmt.Fprintf(&perFile, "%d/%d/%d/%d/%d/%d/%d/%d/%d/%d,", i+1,
				f.place.Microseconds(), f.create.Microseconds(), f.checkpoint.Microseconds(),
				f.finish.Microseconds(), f.sync.Microseconds(), f.rename.Microseconds(),
				f.dirSync.Microseconds(), f.stat.Microseconds(), f.sql.Microseconds())
		}
	}
	appendStageLog(j.db, j.attempt, "Timing", fmt.Sprintf(
		"download_ms=%d first_payload_ms=%d tls=%s wait_us=%d slot_wait_us=%d file_wait_us=%d place_us=%d create_us=%d create_split_us(reserve/alloc/link)=%d/%d/%d checkpoints=%d checkpoint_us=%d finish_us=%d finish_wait_us=%d finish_split_us(sync/rename/dirsync/stat/sql)=%d/%d/%d/%d/%d finish_hash_us=%d parity_check_us=%d parity_skipped=%d segment_retries=%d ram=%t%s",
		time.Since(t.start).Milliseconds(), t.first.Milliseconds(), ramp,
		t.wait.Microseconds(), time.Duration(t.slotWait.Load()).Microseconds(), time.Duration(t.fileWait.Load()).Microseconds(),
		t.place.Microseconds(), t.create.Microseconds(),
		t.createReserve.Microseconds(), t.createAlloc.Microseconds(), t.createLink.Microseconds(),
		t.checkpoints, t.checkpoint.Microseconds(), t.finish.Microseconds(), t.finishWait.Microseconds(),
		t.finishSync.Microseconds(), t.finishRename.Microseconds(), t.finishDirSync.Microseconds(), t.finishStat.Microseconds(), t.finishSQL.Microseconds(),
		t.finishHash.Microseconds(), t.parityCheck.Microseconds(), t.paritySkipped, t.retries.Load(), t.ram,
		perFile.String()))
}

// extractTiming splits archive extraction between the tool and the disk.
// Members extract one at a time; a member's copy goroutine finishes before
// the tool runner returns, so no field needs a lock.
type extractTiming struct {
	start                                 time.Time
	members, bytes                        int64
	firstByte, readWait, write, syncRange time.Duration
	fsync, fallocate, link, list, budget  time.Duration
}

func (t *extractTiming) String() string {
	total := time.Since(t.start)
	rate := 0.0
	if total > 0 {
		rate = float64(t.bytes) / (1 << 20) / total.Seconds()
	}
	return fmt.Sprintf("extract_ms=%d members=%d bytes=%d mib_s=%.0f first_byte_ms=%d read_wait_ms=%d write_ms=%d sync_range_ms=%d fsync_ms=%d fallocate_ms=%d link_ms=%d list_ms=%d budget_ms=%d",
		total.Milliseconds(), t.members, t.bytes, rate, t.firstByte.Milliseconds(), t.readWait.Milliseconds(), t.write.Milliseconds(),
		t.syncRange.Milliseconds(), t.fsync.Milliseconds(), t.fallocate.Milliseconds(), t.link.Milliseconds(), t.list.Milliseconds(),
		t.budget.Milliseconds())
}

// timedReader charges the wait for a member's first bytes, which covers
// starting the sandbox and the tool, to firstByte and later waits to
// readWait. It also hides the pipe's WriteTo, so copies use the caller's
// buffer.
type timedReader struct {
	r       io.Reader
	since   time.Time
	started bool
	t       *extractTiming
}

func (r *timedReader) Read(b []byte) (int, error) {
	at := time.Now()
	n, err := r.r.Read(b)
	switch {
	case r.started:
		r.t.readWait += time.Since(at)
	case n > 0:
		r.started = true
		r.t.firstByte += time.Since(r.since)
	}
	return n, err
}
