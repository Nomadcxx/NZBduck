package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/javi11/nntppool/v5"
	"golang.org/x/sys/unix"
)

const maxArticle = 16 << 20

// An NZB size is only a hint. Don't reserve or retain a giant buffer on
// every connection just because the document advertises oversized parts.
const reuseLimit = 1 << 20

// segmentTimeout bounds each article fetch. checkpointEvery spaces segment
// checkpoints, each a data sync and a transaction. Tests shorten both.
var (
	segmentTimeout  = time.Minute
	checkpointEvery = 5 * time.Second
)

type articleBuffer struct {
	bytes.Buffer
	timing *downloadTiming
}

func (b *articleBuffer) Write(p []byte) (int, error) {
	if len(p) > maxArticle-b.Len() {
		return 0, errors.New("article exceeds 16 MiB")
	}
	if b.timing != nil && b.Len() == 0 && len(p) > 0 {
		b.timing.once.Do(func() { b.timing.first = time.Since(b.timing.start) })
	}
	return b.Buffer.Write(p)
}

func partName(i int) string { return fmt.Sprintf("%06d.bin", i+1) }

// partialName holds file i until all its segments are verified.
func partialName(i int) string { return partName(i) + ".partial" }

// fileNames lists where a recorded file may be. A crash can fall between a
// partial file's rename and its record.
func fileNames(i int, complete bool) []string {
	if complete {
		return []string{partName(i)}
	}
	return []string{partialName(i), partName(i)}
}

// sameFile compares an open file's identity with a recorded one. A partial
// file records only its device and inode, since every write changes its size
// and mtime.
func sameFile(actual, expected string) bool {
	return actual == expected || inode(actual) == expected
}

// inode keeps the device and inode of a file identity.
func inode(identity string) string {
	dev, rest, _ := strings.Cut(identity, ":")
	ino, _, _ := strings.Cut(rest, ":")
	return dev + ":" + ino
}

// span places a verified segment in its file. A zero size means unverified.
type span struct{ begin, size int64 }

// part is one NZB file's progress in the current attempt.
type part struct {
	idx       int
	name      string   // yEnc file name
	identity  string   // verified file identity once complete
	size      int64    // yEnc file size, known from the first segment
	file      *os.File // the partial file, open for writing
	done      []span   // indexed by segment number - 1
	pending   []int    // segments written since the last checkpoint
	complete  bool
	dirSynced bool  // true once partialName's directory entry is durable
	allocated int64 // blocks in a resumed partial, in bytes
}

func newPart(i, segments int) *part { return &part{idx: i, done: make([]span, segments)} }

// load reads file i's recorded progress and opens a partial file for
// writing. A row whose file is missing was recorded just before a crash
// stopped the link, so it is dropped and the file fetched again.
func (j download) load(dir *os.File, i, segments int) (*part, error) {
	p := newPart(i, segments)
	var identity, boot string
	err := j.db.QueryRow("SELECT name,identity,size,complete,boot_id FROM files WHERE attempt=? AND idx=?", j.attempt, i).
		Scan(&p.name, &identity, &p.size, &p.complete, &boot)
	if err == sql.ErrNoRows {
		return p, nil
	}
	if err != nil {
		return nil, err
	}
	if bootStale(boot) {
		if dir != nil {
			for _, name := range fileNames(i, false) {
				if err := removeOwned(dir, name, inode(identity), false); err != nil {
					return nil, err
				}
			}
		}
		err = inTx(j.db, func(tx *sql.Tx) error {
			if _, err := tx.Exec("DELETE FROM files WHERE attempt=? AND idx=?", j.attempt, i); err != nil {
				return err
			}
			_, err := tx.Exec("DELETE FROM segments WHERE attempt=? AND idx=?", j.attempt, i)
			return err
		})
		return newPart(i, segments), err
	}
	if dir == nil {
		return nil, errors.New("RAM workspace unavailable or replaced")
	}
	for _, name := range fileNames(i, p.complete) {
		flags := unix.O_RDONLY
		if name == partialName(i) {
			flags = unix.O_RDWR
		}
		f, err := openChild(dir, name, flags, 0)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		actual, allocated, err := fileIdentity(f)
		if err == nil && !sameFile(actual, identity) {
			err = errors.New("downloaded file changed, refusing to resume")
		}
		switch {
		case err != nil || p.complete:
			if err == nil {
				p.identity = actual
			}
		case name == partName(i):
			// The rename happened. Only its record is missing.
			err = j.complete(context.Background(), p, f, boot, nil)
		default:
			if allocated < j.round(p.size) {
				// Reallocating a hole yields zeros. Forget the checkpoints
				// before fallocate, since a crash could hide the lost blocks.
				_, err = j.db.Exec("DELETE FROM segments WHERE attempt=? AND idx=?", j.attempt, i)
			} else {
				err = j.loadSegments(p)
			}
			if err == nil {
				p.file, p.allocated, p.dirSynced = f, allocated, true
				return p, nil
			}
		}
		f.Close()
		return p, err
	}
	err = inTx(j.db, func(tx *sql.Tx) error {
		if _, err := tx.Exec("DELETE FROM files WHERE attempt=? AND idx=?", j.attempt, i); err != nil {
			return err
		}
		_, err := tx.Exec("DELETE FROM segments WHERE attempt=? AND idx=?", j.attempt, i)
		return err
	})
	return newPart(i, segments), err
}

func (j download) loadSegments(p *part) error {
	rows, err := j.db.Query("SELECT number,begin,size FROM segments WHERE attempt=? AND idx=?", j.attempt, p.idx)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var n int
		var s span
		if err = rows.Scan(&n, &s.begin, &s.size); err != nil {
			return err
		}
		if n < 1 || n > len(p.done) || s.size <= 0 {
			return errors.New("segment record does not match the NZB")
		}
		p.done[n-1] = s
	}
	return rows.Err()
}

// fetcher fetches articles for a download.
type fetcher struct {
	client      *nntppool.Client
	inflight    int
	activeFiles int
	limit       *limiter
}

// pipeline fetches outstanding articles in file order bounded by both inflight
// article buffers and activeFiles open files. Results land on one shared
// channel so writeFiles places any arrived segment and returns its slot right
// away, without blocking behind one slow article or one file's fdatasync.
type pipeline struct {
	todo      [][]segment
	results   chan fetched
	slots     chan []byte
	fileSlots chan struct{}
	ctx       context.Context
	stop      context.CancelFunc
	wg        sync.WaitGroup
}

func (j download) fetchAhead(ctx context.Context, f fetcher, parts []*part, n *nzb, deferred []bool) *pipeline {
	todo := make([][]segment, len(parts))
	total := 0
	for k := range parts {
		if parts[k].complete || (k < len(deferred) && deferred[k]) {
			continue
		}
		for _, s := range n.Files[k].Segments {
			if !j.missing[s.ID] && parts[k].done[s.Number-1].size == 0 {
				todo[k] = append(todo[k], s)
			}
		}
		total += len(todo[k])
	}
	slotCap := max(1, min(total, f.inflight))
	fileCap := max(1, f.activeFiles)
	pl := &pipeline{
		todo:      todo,
		results:   make(chan fetched, slotCap),
		slots:     make(chan []byte, slotCap),
		fileSlots: make(chan struct{}, fileCap),
	}
	// A slot owns its storage until WriteAt finishes. The next fetch can
	// reuse the backing array, and closing the pipeline releases the pool.
	for range slotCap {
		pl.slots <- nil
	}
	for range fileCap {
		pl.fileSlots <- struct{}{}
	}
	pl.ctx, pl.stop = context.WithCancel(ctx)
	pl.wg.Go(func() {
		for k, segs := range pl.todo {
			if len(segs) == 0 {
				continue
			}
			at := time.Now()
			select {
			case <-pl.fileSlots:
				if j.timing != nil {
					j.timing.fileWait.Add(int64(time.Since(at)))
				}
			case <-pl.ctx.Done():
				return
			}
			for _, s := range segs {
				var space []byte
				at := time.Now()
				select {
				case space = <-pl.slots:
					if j.timing != nil {
						j.timing.slotWait.Add(int64(time.Since(at)))
					}
				case <-pl.ctx.Done():
					return
				}
				if pl.ctx.Err() != nil || f.limit.wait(pl.ctx, s.Bytes) != nil {
					return
				}
				pl.wg.Go(func() {
					m, data, err := article(pl.ctx, f.client, s, j.timing, space)
					pl.results <- fetched{k, s, m, data, err}
				})
			}
		}
	})
	return pl
}

// close cancels outstanding fetches and waits until none is running.
func (pl *pipeline) close() {
	pl.stop()
	pl.wg.Wait()
}

// fetched is one article on its way to the writer.
type fetched struct {
	idx  int
	s    segment
	m    nntppool.YEncMeta
	data []byte
	err  error
}

type finishResult struct {
	idx int
	err error
}

// writeFiles places arrived articles into up to f.activeFiles active files and
// hands completed files to a single background finisher so fdatasync, rename,
// directory sync and SQLite commit overlap with network fetches and WriteAt.
// Every file still commits data sync -> no-replace rename -> dir sync -> DB.
func (j download) writeFiles(ctx context.Context, f fetcher, dir *os.File, parts []*part, n *nzb, deferred []bool, sizes []int64, remaining, done *int64) error {
	gap := make([]bool, len(parts))
	rem := make([]int, len(parts))
	last := make([]time.Time, len(parts))
	lastCheckpoint := time.Now()
	totalRem := 0
	for k, file := range n.Files {
		if parts[k].complete || (k < len(deferred) && deferred[k]) {
			continue
		}
		gap[k] = slices.ContainsFunc(file.Segments, func(s segment) bool { return j.missing[s.ID] })
		for _, s := range file.Segments {
			if !j.missing[s.ID] && parts[k].done[s.Number-1].size == 0 {
				rem[k]++
			}
		}
		totalRem += rem[k]
		if rem[k] != 0 {
			continue
		}
		if parts[k].file == nil && sizes[k] > 0 {
			*remaining -= sizes[k]
			sizes[k] = 0
		}
		if gap[k] {
			if parts[k].file != nil && len(parts[k].pending) > 0 {
				if err := j.checkpoint(dir, parts[k], parts[k].pending); err != nil {
					return fmt.Errorf("file %d: %w", k+1, err)
				}
				parts[k].pending = nil
			}
		} else if parts[k].file != nil {
			at := time.Now()
			err := j.finish(ctx, dir, parts[k], nil)
			if j.timing != nil {
				d := time.Since(at)
				j.timing.finish += d
				if k < len(j.timing.files) {
					j.timing.files[k].finish += d
				}
			}
			if err != nil {
				return fmt.Errorf("file %d: %w", k+1, err)
			}
			parts[k].file.Close()
			parts[k].file = nil
			if err := failpoint("file-done"); err != nil {
				return err
			}
		}
	}
	if totalRem == 0 {
		return ctx.Err()
	}
	pl := j.fetchAhead(ctx, f, parts, n, deferred)

	finishCtx, finishCancel := context.WithCancel(ctx)
	finishCh := make(chan *part, cap(pl.fileSlots))
	finishDone := make(chan finishResult, cap(pl.fileSlots))
	var finishWG sync.WaitGroup
	// ponytail: single finisher goroutine keeps HDD fdatasync sequential and
	// owns finish* timing fields without locks. If NVMe with fast pSLC ever
	// saturates on dir.Sync/SQLite between files, raise to 2 with atomics.
	finishWG.Go(func() {
		var hashBuf []byte
		if j.hashOnFinish {
			hashBuf = make([]byte, 128<<10)
		}
		for p := range finishCh {
			if finishCtx.Err() != nil {
				finishDone <- finishResult{p.idx, finishCtx.Err()}
				continue
			}
			at := time.Now()
			err := j.finish(finishCtx, dir, p, hashBuf)
			if j.timing != nil {
				d := time.Since(at)
				j.timing.finish += d
				if p.idx < len(j.timing.files) {
					j.timing.files[p.idx].finish += d
				}
			}
			if err == nil {
				p.file.Close()
				p.file = nil
			}
			finishDone <- finishResult{p.idx, err}
		}
	})
	closedFinish := false
	stopAll := func(cancelFinish bool) {
		pl.stop()
		if cancelFinish {
			finishCancel()
		}
		if !closedFinish {
			closedFinish = true
			close(finishCh)
			finishWG.Wait()
		}
		finishCancel()
		pl.close()
	}
	defer func() { stopAll(true) }()

	t := j.timing
	inFinish := 0
	handleFinish := func(res finishResult) error {
		inFinish--
		if res.err != nil {
			return fmt.Errorf("file %d: %w", res.idx+1, res.err)
		}
		if err := failpoint("file-done"); err != nil {
			return err
		}
		pl.fileSlots <- struct{}{}
		return nil
	}

	for totalRem > 0 || inFinish > 0 {
		select {
		case res := <-finishDone:
			if err := handleFinish(res); err != nil {
				return err
			}
			continue
		default:
		}

		at := time.Now()
		var r fetched
		if totalRem == 0 {
			select {
			case res := <-finishDone:
				if t != nil {
					t.finishWait += time.Since(at)
				}
				if err := handleFinish(res); err != nil {
					return err
				}
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		select {
		case res := <-finishDone:
			if t != nil {
				t.finishWait += time.Since(at)
			}
			if err := handleFinish(res); err != nil {
				return err
			}
			continue
		case r = <-pl.results:
			if t != nil {
				t.wait += time.Since(at)
			}
		case <-ctx.Done():
			return ctx.Err()
		}

		p := parts[r.idx]
		if last[r.idx].IsZero() {
			last[r.idx] = time.Now()
		}
		placeAt := time.Now()
		err := j.place(dir, p, r, len(n.Files[r.idx].Segments), sizes, remaining, done)
		if t != nil {
			d := time.Since(placeAt)
			t.place += d
			if r.idx < len(t.files) {
				t.files[r.idx].place += d
			}
		}
		if err != nil {
			if lost, damaged, ok := j.lostArticle(err); ok {
				if j.missing != nil && j.dest != nil {
					j.missing[lost.ID] = true
					if err := j.short.lose(lost.ID, damaged); err != nil {
						return err
					}
					gap[r.idx] = true
					totalRem--
					rem[r.idx]--
					if cap(r.data) > reuseLimit {
						r.data = nil
					}
					pl.slots <- r.data[:0]
					if rem[r.idx] == 0 {
						if p.file == nil && sizes[r.idx] > 0 {
							*remaining -= sizes[r.idx]
							sizes[r.idx] = 0
						}
						if p.file != nil && len(p.pending) > 0 {
							if err := j.checkpoint(dir, p, p.pending); err != nil {
								return fmt.Errorf("file %d: %w", r.idx+1, err)
							}
							p.pending = nil
						}
						if err := failpoint("file-done"); err != nil {
							return err
						}
						pl.fileSlots <- struct{}{}
					}
					continue
				}
				// Stop fetching, let already-complete files finish cleanly, then return missingArticle.
				pl.stop()
				for inFinish > 0 {
					select {
					case res := <-finishDone:
						inFinish--
						if res.err != nil {
							return fmt.Errorf("file %d: %w", res.idx+1, res.err)
						}
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				stopAll(false)
			}
			return fmt.Errorf("file %d: %w", r.idx+1, err)
		}

		totalRem--
		rem[r.idx]--
		p.pending = append(p.pending, r.s.Number)
		if (rem[r.idx] > 0 || gap[r.idx] || checkpointEvery == 0) && (checkpointEvery == 0 || (time.Since(last[r.idx]) >= checkpointEvery && time.Since(lastCheckpoint) >= checkpointEvery)) {
			if err := j.checkpoint(dir, p, p.pending); err != nil {
				return fmt.Errorf("file %d: %w", r.idx+1, err)
			}
			now := time.Now()
			p.pending, last[r.idx], lastCheckpoint = nil, now, now
		}
		if cap(r.data) > reuseLimit {
			r.data = nil
		}
		pl.slots <- r.data[:0]

		if rem[r.idx] == 0 {
			if gap[r.idx] {
				if p.file != nil && len(p.pending) > 0 {
					if err := j.checkpoint(dir, p, p.pending); err != nil {
						return fmt.Errorf("file %d: %w", r.idx+1, err)
					}
					p.pending = nil
				}
				if err := failpoint("file-done"); err != nil {
					return err
				}
				pl.fileSlots <- struct{}{}
			} else {
				p.pending = nil
				finishCh <- p
				inFinish++
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	stopAll(false)
	return nil
}

// place checks a fetched part against the file and writes it at its offset.
// The first part creates the file (or reallocates a resumed partial with holes).
func (j download) place(dir *os.File, p *part, r fetched, total int, sizes []int64, remaining, done *int64) error {
	if r.err != nil {
		return r.err
	}
	m := r.m
	if m.FileSize > int64(total)*maxArticle || (m.Total != 0 && m.Total != int64(total)) {
		return damagedArticle{r.s, "invalid yEnc data or CRC"}
	}
	if p.file == nil {
		*remaining -= sizes[p.idx]
		sizes[p.idx] = 0
		at := time.Now()
		allocated, err := j.create(dir, p, m.FileName, m.FileSize, *remaining, *done)
		if j.timing != nil {
			d := time.Since(at)
			j.timing.create += d
			if p.idx < len(j.timing.files) {
				j.timing.files[p.idx].create += d
			}
		}
		if err != nil {
			return err
		}
		*done += allocated
	} else {
		if p.size != m.FileSize {
			return damagedArticle{r.s, "inconsistent yEnc file size"}
		}
		if p.name != m.FileName && (!obfuscatedYEnc.MatchString(p.name) || !obfuscatedYEnc.MatchString(m.FileName) || !validName(m.FileName)) {
			return damagedArticle{r.s, "inconsistent yEnc file name"}
		}
		if sizes[p.idx] > 0 {
			need := sizes[p.idx]
			*remaining -= need
			sizes[p.idx] = 0
			if err := j.allocate(p.file, p.size, need, *remaining, *done, nil); err != nil {
				return err
			}
			*done += need
		}
	}
	at := span{m.PartBegin, m.PartSize}
	if !p.fits(r.s.Number, at) {
		return damagedArticle{r.s, "yEnc offset does not fit"}
	}
	if err := failpoint("before-write"); err != nil {
		return err
	}
	if _, err := p.file.WriteAt(r.data, at.begin); err != nil {
		return err
	}
	p.done[r.s.Number-1] = at
	j.tracker.addBytes(at.size)
	return nil
}

// limiter spaces requests so their bytes average out to rate per second. A
// nil limiter never waits. One goroutine at a time uses it.
type limiter struct {
	rateFn func() int64
	next   time.Time
}

func newLimiter(rate int64) *limiter {
	if rate <= 0 {
		return nil
	}
	return &limiter{rateFn: func() int64 { return rate }}
}

func newDynamicLimiter(rateFn func() int64) *limiter {
	if rateFn == nil {
		return nil
	}
	return &limiter{rateFn: rateFn}
}

func (l *limiter) wait(ctx context.Context, bytes int64) error {
	if l == nil || l.rateFn == nil {
		return nil
	}
	rate := l.rateFn()
	if rate <= 0 {
		l.next = time.Time{}
		return nil
	}
	now := time.Now()
	at := l.next
	if at.Before(now) {
		at = now
	}
	step := time.Duration(float64(bytes) / float64(rate) * float64(time.Second))
	l.next = at.Add(step)
	for {
		wait := time.Until(at)
		if wait <= 0 {
			return nil
		}
		slice := min(wait, 100*time.Millisecond)
		t := time.NewTimer(slice)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		}
		curRate := l.rateFn()
		if curRate <= 0 {
			l.next = time.Time{}
			return nil
		}
		if curRate > rate {
			rem := time.Until(at)
			if rem > 0 {
				scaled := time.Duration(float64(rem) * float64(rate) / float64(curRate))
				at = time.Now().Add(scaled)
				l.next = at.Add(time.Duration(float64(bytes) / float64(curRate) * float64(time.Second)))
			}
			rate = curRate
		}
	}
}

// missingArticle means all providers confirmed absence during BODY.
type missingArticle struct{ segment }

func (m missingArticle) Error() string {
	return fmt.Sprintf("article unavailable at segment %d, repair coverage unknown", m.Number)
}

// damagedArticle means a provider served the article but its data is
// unusable: a bad CRC, a broken yEnc header, or parts that belong elsewhere.
// It never reaches the file.
type damagedArticle struct {
	segment
	why string
}

func (d damagedArticle) Error() string { return fmt.Sprintf("%s at segment %d", d.why, d.Number) }

// lostArticle reports the segment an error proves unusable: one every
// provider lacks or, for a job with a destination, one served too damaged to
// use. Either way repair decides. A job without a destination holds on a
// damaged article instead.
func (j download) lostArticle(err error) (s segment, damaged, ok bool) {
	if m, ok := errors.AsType[missingArticle](err); ok {
		return m.segment, false, true
	}
	if d, ok := errors.AsType[damagedArticle](err); ok && j.dest != nil {
		return d.segment, true, true
	}
	return segment{}, false, false
}

// fetchTries bounds BODY attempts for one segment. A dropped connection or
// unanswered provider usually clears on another connection, so only an
// error that outlasts every try holds the job.
const fetchTries = 3

// article fetches and checks one segment. Errors name what holds the job.
func article(ctx context.Context, c *nntppool.Client, s segment, timing *downloadTiming, space []byte) (nntppool.YEncMeta, []byte, error) {
	buf := &articleBuffer{Buffer: *bytes.NewBuffer(space), timing: timing}
	if buf.Cap() == 0 {
		buf.Grow(int(min(s.Bytes, reuseLimit)))
	}
	var body *nntppool.ArticleBody
	var err error
	for try := range fetchTries {
		if try > 0 {
			buf.Reset()
			if timing != nil {
				timing.retries.Add(1)
			}
			t := time.NewTimer(time.Duration(try) * 200 * time.Millisecond)
			select {
			case <-t.C:
			case <-ctx.Done():
				t.Stop()
				return nntppool.YEncMeta{}, nil, ctx.Err()
			}
		}
		part, cancel := context.WithTimeout(ctx, segmentTimeout)
		req := nntppool.Req{MessageID: s.ID, Writer: buf}
		if s.Date > 0 {
			req.ArticleDate = time.Unix(s.Date, 0)
		}
		body, err = c.Fetch(part, req)
		cancel()
		if err == nil || ctx.Err() != nil || errors.Is(err, nntppool.ErrCRCMismatch) || errors.Is(err, nntppool.ErrArticleNotFound) {
			break
		}
		if !errors.Is(err, nntppool.ErrMaxConnections) && providerRefusal(err) != nil {
			break
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return nntppool.YEncMeta{}, nil, ctx.Err()
		}
		if errors.Is(err, nntppool.ErrCRCMismatch) {
			return nntppool.YEncMeta{}, nil, damagedArticle{s, "article CRC mismatch"}
		}
		if errors.Is(err, nntppool.ErrArticleNotFound) {
			return nntppool.YEncMeta{}, nil, missingArticle{segment: s}
		}
		cause := err.Error()
		if errors.Is(err, context.DeadlineExceeded) {
			cause = fmt.Sprintf("no reply within %v", segmentTimeout)
		}
		return nntppool.YEncMeta{}, nil, providerError(fmt.Sprintf("NNTP fetch failed at segment %d after %d tries: %s", s.Number, fetchTries, cause), err)
	}
	m := body.YEnc
	if body.Encoding != nntppool.EncodingYEnc || !body.CRCValid || m.FileSize <= 0 || m.PartSize != int64(buf.Len()) ||
		m.PartSize <= 0 || m.PartBegin < 0 || m.PartBegin > m.FileSize-m.PartSize || (m.Part != 0 && m.Part != int64(s.Number)) {
		return nntppool.YEncMeta{}, nil, damagedArticle{s, "invalid yEnc data or CRC"}
	}
	return m, buf.Bytes(), nil
}

// create preallocates the file once the first segment gives its size,
// records it in the post-allocation reservation transaction, and links it
// under its partial name without extra fsyncs (checkpoint and finish sync
// before any segment or completion record commits).
func (j download) create(dir *os.File, p *part, name string, size, remaining, done int64) (int64, error) {
	f, err := openChild(dir, ".", unix.O_TMPFILE|unix.O_RDWR, 0600)
	if err != nil {
		return 0, err
	}
	need := j.round(size)
	err = j.allocate(f, size, need, remaining, done, func(tx *sql.Tx, identity string) error {
		_, err := tx.Exec("INSERT INTO files(attempt,idx,name,identity,size,complete,boot_id) VALUES(?,?,?,?,?,0,?)",
			j.attempt, p.idx, name, inode(identity), size, currentBoot())
		return err
	})
	if err == nil {
		err = failpoint("file-recorded")
	}
	if err == nil {
		at := time.Now()
		err = unix.Linkat(int(f.Fd()), "", int(dir.Fd()), partialName(p.idx), unix.AT_EMPTY_PATH)
		if j.timing != nil {
			j.timing.createLink += time.Since(at)
		}
		if err != nil {
			err = fmt.Errorf("link %s: %w", partialName(p.idx), err)
		}
	}
	if err != nil {
		f.Close()
		return 0, err
	}
	p.file, p.name, p.size, p.dirSynced = f, name, size, false
	return need, nil
}

// allocate charges the new blocks before fallocate and releases that part
// of the reservation only once the filesystem accounts for them. When record
// is non-nil, it runs in the post-fallocate reservation transaction.
func (j download) allocate(f *os.File, size, need, remaining, done int64, record func(*sql.Tx, string) error) error {
	if err := checkRoot(j.db, j.root); err != nil {
		return err
	}
	if need > math.MaxInt64-remaining {
		return errors.New("file size overflow")
	}
	at := time.Now()
	err := j.reserve("downloading", remaining+need, done)
	if j.timing != nil {
		j.timing.createReserve += time.Since(at)
	}
	if err != nil {
		return err
	}
	if err := failpoint("before-fallocate"); err != nil {
		return err
	}
	at = time.Now()
	err = unix.Fallocate(int(f.Fd()), 0, 0, size)
	if j.timing != nil {
		j.timing.createAlloc += time.Since(at)
	}
	if err != nil {
		return err
	}
	var extra func(*sql.Tx) error
	if record != nil {
		identity, _, err := fileIdentity(f)
		if err != nil {
			return err
		}
		extra = func(tx *sql.Tx) error { return record(tx, identity) }
	}
	at = time.Now()
	err = j.reserveWith("downloading", remaining, done+need, extra)
	if j.timing != nil {
		j.timing.createReserve += time.Since(at)
	}
	return err
}

// fits reports whether a segment sits flush against its nearest verified
// neighbours. Segments tile the file in number order, so this keeps each
// write inside its own gap, and the last check of each pair proves the tiling.
func (p *part) fits(number int, at span) bool {
	lo, hi := int64(0), p.size
	exactLo, exactHi := number == 1, number == len(p.done)
	for n := number - 1; n >= 1; n-- {
		if s := p.done[n-1]; s.size != 0 {
			lo, exactLo = s.begin+s.size, n == number-1
			break
		}
	}
	for n := number + 1; n <= len(p.done); n++ {
		if s := p.done[n-1]; s.size != 0 {
			hi, exactHi = s.begin, n == number+1
			break
		}
	}
	end := at.begin + at.size
	return at.begin >= lo && end <= hi && (!exactLo || at.begin == lo) && (!exactHi || end == hi)
}

// checkpoint syncs the partial file's directory entry (once) and data, then
// records the segments verified since the last checkpoint.
func (j download) checkpoint(dir *os.File, p *part, numbers []int) error {
	at := time.Now()
	defer func() {
		if j.timing != nil {
			d := time.Since(at)
			j.timing.checkpoints++
			j.timing.checkpoint += d
			if p.idx < len(j.timing.files) {
				j.timing.files[p.idx].checkpoint += d
			}
		}
	}()
	if currentBoot() == "" {
		if !p.dirSynced {
			if err := dir.Sync(); err != nil {
				return err
			}
			p.dirSynced = true
		}
		if err := unix.Fdatasync(int(p.file.Fd())); err != nil {
			return err
		}
	}
	err := inTx(j.db, func(tx *sql.Tx) error {
		for _, n := range numbers {
			s := p.done[n-1]
			if _, err := tx.Exec("INSERT INTO segments(attempt,idx,number,begin,size) VALUES(?,?,?,?,?)",
				j.attempt, p.idx, n, s.begin, s.size); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return failpoint("segments-recorded")
}

// finish moves a fully verified file to its final name without replacement.
// When a kernel boot ID is available, temporary workspace files skip per-file
// fdatasync and directory sync so Linux page cache keeps them in RAM through
// verification and extraction; a reboot discards unsynced rows and refetches,
// while final published outputs still fsync before publication commits.
func (j download) finish(ctx context.Context, dir *os.File, p *part, hashBuf []byte) error {
	for _, s := range p.done {
		if s.size == 0 {
			return errors.New("incomplete yEnc file")
		}
	}
	boot := currentBoot()
	if boot == "" {
		at := time.Now()
		err := unix.Fdatasync(int(p.file.Fd()))
		if j.timing != nil {
			d := time.Since(at)
			j.timing.finishSync += d
			if p.idx < len(j.timing.files) {
				j.timing.files[p.idx].sync += d
			}
		}
		if err != nil {
			return err
		}
	}
	fd := int(dir.Fd())
	at := time.Now()
	err := unix.Renameat2(fd, partialName(p.idx), fd, partName(p.idx), unix.RENAME_NOREPLACE)
	if j.timing != nil {
		d := time.Since(at)
		j.timing.finishRename += d
		if p.idx < len(j.timing.files) {
			j.timing.files[p.idx].rename += d
		}
	}
	if err != nil {
		return fmt.Errorf("rename %s: %w", partialName(p.idx), err)
	}
	if boot == "" {
		at = time.Now()
		err = dir.Sync()
		if j.timing != nil {
			d := time.Since(at)
			j.timing.finishDirSync += d
			if p.idx < len(j.timing.files) {
				j.timing.files[p.idx].dirSync += d
			}
		}
		if err != nil {
			return err
		}
	}
	if err := failpoint("file-renamed"); err != nil {
		return err
	}
	return j.complete(ctx, p, p.file, boot, hashBuf)
}

// complete records a renamed file's full identity and drops its segment rows.
func (j download) complete(ctx context.Context, p *part, f *os.File, boot string, hashBuf []byte) error {
	at := time.Now()
	identity, _, err := fileIdentity(f)
	if j.timing != nil {
		d := time.Since(at)
		j.timing.finishStat += d
		if p.idx < len(j.timing.files) {
			j.timing.files[p.idx].stat += d
		}
	}
	if err != nil {
		return err
	}
	if j.hashOnFinish && hashBuf != nil && !strings.HasSuffix(strings.ToLower(p.name), ".par2") && !hasPAR2Magic(f, p.size) {
		at = time.Now()
		sum, err := digestFile(ctx, payload{name: p.name, file: f, size: p.size}, hashBuf)
		if j.timing != nil {
			d := time.Since(at)
			j.timing.finishHash += d
			if p.idx < len(j.timing.files) {
				j.timing.files[p.idx].hash += d
			}
		}
		if err != nil {
			return err
		}
		j.digests[identity] = sum
	}
	at = time.Now()
	err = inTx(j.db, func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE files SET identity=?,complete=1,boot_id=? WHERE attempt=? AND idx=?", identity, boot, j.attempt, p.idx); err != nil {
			return err
		}
		_, err := tx.Exec("DELETE FROM segments WHERE attempt=? AND idx=?", j.attempt, p.idx)
		return err
	})
	if j.timing != nil {
		d := time.Since(at)
		j.timing.finishSQL += d
		if p.idx < len(j.timing.files) {
			j.timing.files[p.idx].sql += d
		}
	}
	if err == nil {
		p.identity, p.complete = identity, true
	}
	return err
}
