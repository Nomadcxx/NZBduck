package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/javi11/nntppool/v5"
	"golang.org/x/sys/unix"
)

const maxArticle = 16 << 20

// segmentTimeout bounds each article fetch. checkpointEvery spaces segment
// checkpoints, each a data sync and a transaction. Tests shorten both.
var (
	segmentTimeout  = time.Minute
	checkpointEvery = time.Second
)

type articleBuffer struct{ bytes.Buffer }

func (b *articleBuffer) Write(p []byte) (int, error) {
	if len(p) > maxArticle-b.Len() {
		return 0, errors.New("article exceeds 16 MiB")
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
	size      int64    // yEnc file size, known from the first segment
	file      *os.File // the partial file, open for writing
	done      []span   // indexed by segment number - 1
	complete  bool
	allocated int64 // blocks in a resumed partial, in bytes
}

func newPart(i, segments int) *part { return &part{idx: i, done: make([]span, segments)} }

// load reads file i's recorded progress and opens a partial file for
// writing. A row whose file is missing was recorded just before a crash
// stopped the link, so it is dropped and the file fetched again.
func (j download) load(dir *os.File, i, segments int) (*part, error) {
	p := newPart(i, segments)
	var identity string
	err := j.db.QueryRow("SELECT name,identity,size,complete FROM files WHERE attempt=? AND idx=?", j.attempt, i).
		Scan(&p.name, &identity, &p.size, &p.complete)
	if err == sql.ErrNoRows {
		return p, nil
	}
	if err != nil {
		return nil, err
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
		case name == partName(i):
			// The rename happened. Only its record is missing.
			err = j.complete(p, f)
		default:
			if allocated < j.round(p.size) {
				// Reallocating a hole yields zeros. Forget the checkpoints
				// before fallocate, since a crash could hide the lost blocks.
				_, err = j.db.Exec("DELETE FROM segments WHERE attempt=? AND idx=?", j.attempt, i)
			} else {
				err = j.loadSegments(p)
			}
			if err == nil {
				p.file, p.allocated = f, allocated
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
	client   *nntppool.Client
	inflight int
	limit    *limiter
}

// fetched is one article on its way to the writer.
type fetched struct {
	s    segment
	m    nntppool.YEncMeta
	data []byte
	err  error
}

// writeFile fetches the file's unverified segments, up to f.inflight at a
// time, and returns the bytes it allocated. Parts land at their offsets in
// arrival order. remaining and done are the attempt's other outstanding and
// allocated bytes.
// ponytail: one file at a time, so the pipeline drains at each file boundary.
// Dispatch across files if that shows up in throughput.
func (j download) writeFile(ctx context.Context, f fetcher, dir *os.File, p *part, segments []segment, remaining, done int64) (int64, error) {
	var todo []segment
	gap := false
	for _, s := range segments {
		if j.missing[s.ID] {
			gap = true
			continue
		}
		if p.done[s.Number-1].size == 0 {
			todo = append(todo, s)
		}
	}
	fetch, stop := context.WithCancel(ctx)
	defer stop()
	// The writer frees a slot once it has handled each result, so at most
	// inflight articles sit in memory and none starts after a failure.
	slots := make(chan struct{}, f.inflight)
	results := make(chan fetched)
	go func() {
		var wg sync.WaitGroup
		for _, s := range todo {
			select {
			case slots <- struct{}{}:
			case <-fetch.Done():
			}
			if fetch.Err() != nil || f.limit.wait(fetch, s.Bytes) != nil {
				break
			}
			wg.Go(func() {
				m, data, err := article(fetch, f.client, s)
				results <- fetched{s, m, data, err}
			})
		}
		wg.Wait()
		close(results)
	}()
	var allocated int64
	var pending []int
	var failed error
	last := time.Now()
	for r := range results {
		if failed == nil {
			var n int64
			if n, failed = j.place(dir, p, r, len(segments), remaining, done); failed == nil {
				allocated += n
				pending = append(pending, r.s.Number)
				if time.Since(last) >= checkpointEvery {
					failed = j.checkpoint(p, pending)
					pending, last = nil, time.Now()
				}
			}
			if failed != nil {
				stop()
			}
		}
		<-slots
	}
	if failed == nil {
		failed = ctx.Err()
	}
	if failed != nil {
		return 0, failed
	}
	if gap {
		if p.file != nil && len(pending) > 0 {
			return allocated, j.checkpoint(p, pending)
		}
		return allocated, nil
	}
	return allocated, j.finish(dir, p)
}

// place checks a fetched part against the file and writes it at its offset.
// The first part creates the file. It returns the bytes that allocated.
func (j download) place(dir *os.File, p *part, r fetched, total int, remaining, done int64) (int64, error) {
	if r.err != nil {
		return 0, r.err
	}
	m := r.m
	if m.FileSize > int64(total)*maxArticle || (m.Total != 0 && m.Total != int64(total)) {
		return 0, fmt.Errorf("invalid yEnc data or CRC at segment %d", r.s.Number)
	}
	var allocated int64
	if p.file == nil {
		var err error
		if allocated, err = j.create(dir, p, m.FileName, m.FileSize, remaining, done); err != nil {
			return 0, err
		}
	} else if p.size != m.FileSize || p.name != m.FileName {
		return 0, errors.New("inconsistent yEnc file metadata")
	}
	at := span{m.PartBegin, m.PartSize}
	if !p.fits(r.s.Number, at) {
		return 0, fmt.Errorf("yEnc offset does not fit at segment %d", r.s.Number)
	}
	if err := failpoint("before-write"); err != nil {
		return 0, err
	}
	if _, err := p.file.WriteAt(r.data, at.begin); err != nil {
		return 0, err
	}
	p.done[r.s.Number-1] = at
	j.tracker.addBytes(at.size)
	return allocated, nil
}

// limiter spaces requests so their bytes average out to rate per second. A
// nil limiter never waits. One goroutine at a time uses it.
type limiter struct {
	rate float64
	next time.Time
}

func newLimiter(rate int64) *limiter {
	if rate <= 0 {
		return nil
	}
	return &limiter{rate: float64(rate)}
}

func (l *limiter) wait(ctx context.Context, bytes int64) error {
	if l == nil {
		return nil
	}
	at := l.next
	if now := time.Now(); at.Before(now) {
		at = now
	}
	l.next = at.Add(time.Duration(float64(bytes) / l.rate * float64(time.Second)))
	t := time.NewTimer(time.Until(at))
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// missingArticle means all providers confirmed absence during BODY.
type missingArticle struct{ segment }

func (m missingArticle) Error() string {
	return fmt.Sprintf("article unavailable at segment %d, repair coverage unknown", m.Number)
}

// article fetches and checks one segment. Errors name what holds the job.
func article(ctx context.Context, c *nntppool.Client, s segment) (nntppool.YEncMeta, []byte, error) {
	buf := new(articleBuffer)
	part, cancel := context.WithTimeout(ctx, segmentTimeout)
	body, err := c.Fetch(part, nntppool.Req{MessageID: s.ID, Writer: buf})
	cancel()
	if err != nil {
		if errors.Is(err, nntppool.ErrCRCMismatch) {
			return nntppool.YEncMeta{}, nil, errors.New("article CRC mismatch")
		}
		if errors.Is(err, nntppool.ErrArticleNotFound) {
			return nntppool.YEncMeta{}, nil, missingArticle{s}
		}
		return nntppool.YEncMeta{}, nil, providerError(fmt.Sprintf("NNTP fetch failed at segment %d", s.Number), err)
	}
	m := body.YEnc
	if body.Encoding != nntppool.EncodingYEnc || !body.CRCValid || m.FileSize <= 0 || m.PartSize != int64(buf.Len()) ||
		m.PartSize <= 0 || m.PartBegin < 0 || m.PartBegin > m.FileSize-m.PartSize || (m.Part != 0 && m.Part != int64(s.Number)) {
		return nntppool.YEncMeta{}, nil, fmt.Errorf("invalid yEnc data or CRC at segment %d", s.Number)
	}
	return m, buf.Bytes(), nil
}

// create preallocates the file once the first segment gives its size,
// records it and links it under its partial name. The row comes first, so a
// crash before the link leaves only a row that load drops.
func (j download) create(dir *os.File, p *part, name string, size, remaining, done int64) (int64, error) {
	f, err := openChild(dir, ".", unix.O_TMPFILE|unix.O_RDWR, 0600)
	if err != nil {
		return 0, err
	}
	need := j.round(size)
	err = j.allocate(f, size, need, remaining, done)
	var identity string
	if err == nil {
		identity, _, err = fileIdentity(f)
	}
	if err == nil {
		_, err = j.db.Exec("INSERT INTO files(attempt,idx,name,identity,size,complete) VALUES(?,?,?,?,?,0)",
			j.attempt, p.idx, name, inode(identity), size)
	}
	if err == nil {
		err = failpoint("file-recorded")
	}
	if err == nil {
		err = linkFile(f, dir, partialName(p.idx))
	}
	if err != nil {
		f.Close()
		return 0, err
	}
	p.file, p.name, p.size = f, name, size
	return need, nil
}

// allocate charges the new blocks before fallocate and releases that part
// of the reservation only once the filesystem accounts for them.
func (j download) allocate(f *os.File, size, need, remaining, done int64) error {
	if err := checkRoot(j.db, j.root); err != nil {
		return err
	}
	if need > math.MaxInt64-remaining {
		return errors.New("file size overflow")
	}
	if err := j.reserve("downloading", remaining+need, done); err != nil {
		return err
	}
	if err := failpoint("before-fallocate"); err != nil {
		return err
	}
	if err := unix.Fallocate(int(f.Fd()), 0, 0, size); err != nil {
		return err
	}
	return j.reserve("downloading", remaining, done+need)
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

// checkpoint syncs the file's data and then records the segments verified
// since the last checkpoint.
func (j download) checkpoint(p *part, numbers []int) error {
	if err := unix.Fdatasync(int(p.file.Fd())); err != nil {
		return err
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
// The data and the rename reach the disk before the record, so a restart
// finds the file under one of its names.
func (j download) finish(dir *os.File, p *part) error {
	for _, s := range p.done {
		if s.size == 0 {
			return errors.New("incomplete yEnc file")
		}
	}
	if err := unix.Fdatasync(int(p.file.Fd())); err != nil {
		return err
	}
	fd := int(dir.Fd())
	if err := unix.Renameat2(fd, partialName(p.idx), fd, partName(p.idx), unix.RENAME_NOREPLACE); err != nil {
		return fmt.Errorf("rename %s: %w", partialName(p.idx), err)
	}
	if err := dir.Sync(); err != nil {
		return err
	}
	if err := failpoint("file-renamed"); err != nil {
		return err
	}
	return j.complete(p, p.file)
}

// complete records a renamed file's full identity and drops its segment rows.
func (j download) complete(p *part, f *os.File) error {
	identity, _, err := fileIdentity(f)
	if err != nil {
		return err
	}
	err = inTx(j.db, func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE files SET identity=?,complete=1 WHERE attempt=? AND idx=?", identity, j.attempt, p.idx); err != nil {
			return err
		}
		_, err := tx.Exec("DELETE FROM segments WHERE attempt=? AND idx=?", j.attempt, p.idx)
		return err
	})
	p.complete = err == nil
	return err
}
