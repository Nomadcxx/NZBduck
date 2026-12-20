package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/javi11/nntppool/v5"
	"golang.org/x/sys/unix"
)

// Run only by explicit request with go test -cpuprofile / -memprofile.
// Read a private benchmark config, never open its queue or start a daemon.
// The state and both roots belong to this run, even on a shared test disk.
func TestProfileDownload(t *testing.T) {
	path := os.Getenv("NZBDUCK_PROFILE_DIR")
	if path == "" {
		t.Skip("requires private benchmark directory with config.toml and reference.nzb")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir, err := openPrivate(path)
	must(err)
	defer dir.Close()
	cfg, err := loadConfig(dir)
	must(err)
	ref := filepath.Join(path, "reference.nzb")
	data, err := os.ReadFile(ref)
	must(err)
	n, err := parseNZB(data)
	must(err)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	if os.Getenv("NZBDUCK_PROFILE_POOL") == "1" {
		c, err := cfg.connect(ctx, nil, nil)
		must(err)
		defer c.Close()
		for _, pass := range []string{"cold", "warm"} {
			r, err := c.SpeedTest(ctx, nntppool.SpeedTestOptions{NZBReader: bytes.NewReader(data)})
			must(err)
			t.Logf("pool %s ms=%d decoded=%d wire=%d errors=%d missing=%d", pass, r.Elapsed.Milliseconds(), r.DecodedBytes, r.WireBytes, r.Errors, r.Missing)
			if r.Errors+r.Missing != 0 || r.SegmentsDone != n.Articles || r.DecodedBytes == 0 {
				t.Fatal("incomplete speed test")
			}
		}
		return
	}
	base, err := os.MkdirTemp(os.Getenv("NZBDUCK_PROFILE_DISK"), "nzbduck-profile-")
	must(err)
	defer func() { must(os.RemoveAll(base)) }()
	work, out := filepath.Join(base, "work"), filepath.Join(base, "complete")
	must(os.Mkdir(work, 0700))
	must(os.Mkdir(out, 0700))
	state, err := os.MkdirTemp(path, "state-")
	must(err)
	defer func() { must(os.RemoveAll(state)) }()
	must(run(state, []string{"init", work}, io.Discard))
	must(run(state, []string{"bind", "default", out}, io.Discard))
	must(run(state, []string{"add", ref}, io.Discard))
	db, err := openDB(state)
	must(err)
	defer db.Close()
	root, err := openRoot(db, state, true)
	must(err)
	defer root.Close()
	s, err := openPrivate(state)
	must(err)
	defer s.Close()
	defer cfg.closeRoots()
	must(cfg.openDestinations(db, true))
	j, _, err := next(db, root, s, cfg, 0)
	must(err)
	t.Setenv("NZBDUCK_FILE_TIMINGS", "1")
	cpu := func(who int) int64 {
		var u unix.Rusage
		must(unix.Getrusage(who, &u))
		return (u.Utime.Nano() + u.Stime.Nano()) / 1e6
	}
	start := time.Now()
	before := cpu(unix.RUSAGE_SELF)
	must(j.settle(j.run(ctx, cfg, n), ""))
	mid := cpu(unix.RUSAGE_SELF)
	t.Logf("download ms=%d cpu_ms=%d", time.Since(start).Milliseconds(), mid-before)
	must(j.process(ctx, cfg))
	t.Logf("total ms=%d post_go_cpu_ms=%d tool_cpu_ms=%d", time.Since(start).Milliseconds(), cpu(unix.RUSAGE_SELF)-mid, cpu(unix.RUSAGE_CHILDREN))
	var stages string
	var decoded, published int64
	must(db.QueryRow("SELECT stage_log FROM attempts WHERE id=?", j.attempt).Scan(&stages))
	must(db.QueryRow("SELECT sum(size) FROM files WHERE idx<? AND attempt=?", derivedBase, j.attempt).Scan(&decoded))
	must(db.QueryRow("SELECT sum(size) FROM manifest WHERE attempt=?", j.attempt).Scan(&published))
	fmt.Printf("decoded=%d published=%d stages=%s\n", decoded, published, stages)
}

// TestProfileExtract posts the archives in NZBDUCK_PROFILE_EXTRACT on the
// mock server, runs them as one job with its work root under
// NZBDUCK_PROFILE_DISK, and prints where extraction spent its time. It
// measures and checks nothing.
func TestProfileExtract(t *testing.T) {
	src, disk := os.Getenv("NZBDUCK_PROFILE_EXTRACT"), os.Getenv("NZBDUCK_PROFILE_DISK")
	if src == "" || disk == "" {
		t.Skip("requires NZBDUCK_PROFILE_EXTRACT (archives) and NZBDUCK_PROFILE_DISK")
	}
	base, err := os.MkdirTemp(disk, "nzbduck-extract-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(base)
	e := newEnvAt(t, base, filepath.Join(base, "root"))
	e.call("discard", "1")
	e.bind("movies")
	paths, err := filepath.Glob(filepath.Join(src, "*"))
	e.must(err)
	var files []string
	for _, p := range paths {
		data, err := os.ReadFile(p)
		e.must(err)
		var sizes []int
		for left := len(data); left > 0; left -= min(left, 700_000) {
			sizes = append(sizes, min(left, 700_000))
		}
		files = append(files, e.nntp.post(filepath.Base(p), data, sizes...))
	}
	id := e.post("movies", files...)
	e.call("fetch", id)
	var raw string
	e.must(e.db().QueryRow("SELECT stage_log FROM attempts WHERE job=? ORDER BY id DESC LIMIT 1", id).Scan(&raw))
	for _, line := range strings.Split(raw, "},{") {
		if strings.Contains(line, "extract_ms") || strings.Contains(line, `"Extract"`) {
			fmt.Println(line)
		}
	}
}

func TestProfileAccounting(t *testing.T) {
	a := newAPIEnv(t, false)
	d := a.daemon
	root, cfg := d.snapshot()
	file := a.nntp.post("test.mkv", []byte("onetwothree"), 3, 3, 5)
	file = strings.ReplaceAll(file, `bytes="3"`, `bytes="30"`)
	id, err := enqueueBytes(d.db, d.stateDir, "test.nzb", []byte("<nzb>"+file+"</nzb>"), "tv", 0, "", false)
	a.must(err)
	j, n, err := next(d.db, root, d.stateDir, cfg, id)
	a.must(err)
	t.Setenv("NZBDUCK_FILE_TIMINGS", "1")
	a.must(j.run(t.Context(), cfg, n))
	j.postStarted = time.Now().Add(-3 * time.Second)
	p := processing{download: j, ctx: t.Context(), policy: cfg.rules("tv")}
	defer p.close()
	published := false
	inject(t, func(point string) error {
		if point == "published" {
			h, err := d.listHistory("", "", false, nil)
			a.must(err)
			if len(h) != 1 || h[0].Bytes != 11 || h[0].PostprocSeconds < 3 {
				t.Fatal("incomplete accounting at publication")
			}
			published = true
		}
		return nil
	})
	a.must(p.run())
	h, err := d.listHistory("", "", false, nil)
	a.must(err)
	if !published || h[0].Bytes != 11 {
		t.Fatal("lost history after cleanup")
	}
	log := fmt.Sprint(h[0].StageLog)
	for _, want := range []string{"first_payload_ms=", "tls=", "slot_wait_us=", "file_wait_us=", "create_split_us(", "finish_split_us(", "file_us(", "checkpoint_us=", "finish_hash_us=", "parity_check_us=", "parity_skipped=", "ram=", "Verify", "Extract", "Publish"} {
		if !strings.Contains(log, want) {
			t.Errorf("missing %s", want)
		}
	}
}

func TestArticleBuffers(t *testing.T) {
	m := serveNNTP(t)
	cfg := config{Servers: []serverConfig{{Address: m.addr, Plaintext: true, Connections: 1}}}
	c, err := cfg.connect(t.Context(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	n, err := parseNZB([]byte("<nzb>" + m.post("a", []byte("abcXYZ"), 3, 3) + "</nzb>"))
	if err != nil {
		t.Fatal(err)
	}
	n.Files[0].Segments[0].Bytes = math.MaxInt64
	pl := (download{}).fetchAhead(t.Context(), fetcher{client: c, inflight: 1}, []*part{newPart(0, 2)}, n, nil)
	defer pl.close()
	first := <-pl.results
	if first.err != nil || string(first.data) != "abc" || cap(first.data) != reuseLimit {
		t.Fatal("unbounded or unused NZB size hint")
	}
	pl.slots <- first.data[:0]
	next := <-pl.results
	if next.err != nil || string(next.data) != "XYZ" || &first.data[0] != &next.data[0] {
		t.Fatal("slot did not reuse storage")
	}
}

func TestOverlappedWriterBackpressure(t *testing.T) {
	t.Run("straggler_does_not_block_later_files", func(t *testing.T) {
		release := make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()

		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close() })
		go func() {
			for {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					fmt.Fprint(c, "200 ready\r\n")
					s := bufio.NewScanner(c)
					for s.Scan() {
						cmd, id, _ := strings.Cut(s.Text(), " ")
						if cmd != "BODY" {
							continue
						}
						if id == "<s00-1@test>" {
							select {
							case <-release:
							case <-time.After(5 * time.Second):
							}
						}
						var fi, si int
						fmt.Sscanf(id, "<s%d-%d@test>", &fi, &si)
						data := fmt.Appendf(nil, "f%02ds%d", fi, si)
						enc := make([]byte, len(data))
						for i, b := range data {
							enc[i] = b + 42
						}
						begin := (si-1)*len(data) + 1
						end := si * len(data)
						fmt.Fprintf(c, "222 0 %s\r\n=ybegin part=%d total=2 line=128 size=%d name=f%02d.bin\r\n=ypart begin=%d end=%d\r\n%s\r\n=yend size=%d pcrc32=%08x\r\n.\r\n",
							id, si, 2*len(data), fi, begin, end, enc, len(data), crc32.ChecksumIEEE(data))
					}
				}(conn)
			}
		}()

		e := newEnv(t)
		e.call("discard", "1")
		e.must(os.WriteFile(filepath.Join(e.state, "config.toml"),
			fmt.Appendf(nil, "floor_bytes=%d\nprecheck=false\n[[server]]\naddress=%q\nplaintext=true\nconnections=4\n", 1<<20, l.Addr().String()), 0600))
		var b strings.Builder
		b.WriteString("<nzb>")
		for fi := range 4 {
			fmt.Fprintf(&b, `<file subject="f%02d"><segments>`, fi)
			for si := 1; si <= 2; si++ {
				fmt.Fprintf(&b, `<segment bytes="5" number="%d">s%02d-%d@test</segment>`, si, fi, si)
			}
			b.WriteString(`</segments></file>`)
		}
		b.WriteString("</nzb>")
		e.must(os.WriteFile(e.nzb, []byte(b.String()), 0600))
		id := strings.TrimSpace(e.call("add", e.nzb))
		t.Setenv("NZBDUCK_FILE_TIMINGS", "1")

		done := make(chan error, 1)
		go func() { done <- e.try("fetch", id) }()

		// Files 2 and 3 must finish completely on disk while file 1's first segment is still held.
		ws := filepath.Join(e.root, "attempt-2")
		deadline := time.Now().Add(3 * time.Second)
		for {
			_, err1 := os.Stat(filepath.Join(ws, partName(1)))
			_, err2 := os.Stat(filepath.Join(ws, partName(2)))
			if err1 == nil && err2 == nil {
				break
			}
			if time.Now().After(deadline) {
				entries, _ := os.ReadDir(ws)
				unblock()
				err := <-done
				t.Fatalf("later files did not finish while file 1 waited on a straggler (fetch err=%v, entries=%v)", err, entries)
			}
			time.Sleep(10 * time.Millisecond)
		}
		unblock()
		if err := <-done; err != nil {
			t.Fatalf("fetch failed: %v", err)
		}
		for fi := range 4 {
			want := fmt.Sprintf("f%02ds1f%02ds2", fi, fi)
			if got := e.read(filepath.Join(ws, partName(fi))); got != want {
				t.Fatalf("file %d = %q, want %q", fi, got, want)
			}
		}
	})

	t.Run("finish_overlaps_with_fetch_and_place", func(t *testing.T) {
		e := newEnv(t)
		e.call("discard", "1")
		m := e.nntp
		e.must(os.WriteFile(filepath.Join(e.state, "config.toml"),
			fmt.Appendf(nil, "floor_bytes=%d\nprecheck=false\n[[server]]\naddress=%q\nplaintext=true\nconnections=4\n", 1<<20, m.addr), 0600))
		var files []string
		for i := range 4 {
			files = append(files, m.post(fmt.Sprintf("p%d.bin", i), fmt.Appendf(nil, "file%d-AB", i), 4, 4))
		}
		e.must(os.WriteFile(e.nzb, []byte("<nzb>"+strings.Join(files, "")+"</nzb>"), 0600))
		id := strings.TrimSpace(e.call("add", e.nzb))

		inFinish := make(chan struct{}, 1)
		release := make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		var held atomic.Bool
		inject(t, func(point string) error {
			if point == "file-renamed" && held.CompareAndSwap(false, true) {
				inFinish <- struct{}{}
				select {
				case <-release:
				case <-time.After(5 * time.Second):
				}
			}
			return nil
		})

		done := make(chan error, 1)
		go func() { done <- e.try("fetch", id) }()

		select {
		case <-inFinish:
		case err := <-done:
			t.Fatalf("fetch ended before file-renamed: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for first finish")
		}

		// All 8 articles across all 4 files must be fetched and placed on disk while
		// the first file is still paused inside finish().
		ws := filepath.Join(e.root, "attempt-2")
		deadline := time.Now().Add(3 * time.Second)
		for {
			entries, _ := os.ReadDir(ws)
			if m.bodies.Load() == 8 && len(entries) == 4 {
				break
			}
			if time.Now().After(deadline) {
				unblock()
				<-done
				t.Fatalf("expected all 4 files fetched/placed during finish hold; bodies=%d entries=%d", m.bodies.Load(), len(entries))
			}
			time.Sleep(10 * time.Millisecond)
		}
		unblock()
		if err := <-done; err != nil {
			t.Fatalf("fetch failed: %v", err)
		}
		for i := range 4 {
			want := fmt.Sprintf("file%d-AB", i)
			if got := e.read(filepath.Join(ws, partName(i))); got != want {
				t.Fatalf("file %d = %q, want %q", i, got, want)
			}
		}
	})
}

func TestOverlappedWriterSafety(t *testing.T) {
	t.Run("cancellation_and_resume", func(t *testing.T) {
		e := newEnv(t)
		e.call("discard", "1")
		m := e.nntp
		e.must(os.WriteFile(filepath.Join(e.state, "config.toml"),
			fmt.Appendf(nil, "floor_bytes=%d\nprecheck=false\n[[server]]\naddress=%q\nplaintext=true\nconnections=4\n", 1<<20, m.addr), 0600))
		var files []string
		for i := range 6 {
			files = append(files, m.post(fmt.Sprintf("c%d.bin", i), fmt.Appendf(nil, "cancel%02d", i), 4, 4))
		}
		e.must(os.WriteFile(e.nzb, []byte("<nzb>"+strings.Join(files, "")+"</nzb>"), 0600))
		idStr := strings.TrimSpace(e.call("add", e.nzb))
		id, err := jobID(idStr)
		e.must(err)

		db, err := openDB(e.state)
		e.must(err)
		defer db.Close()
		root, err := openRoot(db, e.state, true)
		e.must(err)
		defer root.Close()
		stateDir, err := openPrivate(e.state)
		e.must(err)
		defer stateDir.Close()
		cfg, err := loadConfig(stateDir)
		e.must(err)
		j, n, err := next(db, root, stateDir, cfg, id)
		e.must(err)

		inFinish := make(chan struct{}, 1)
		release := make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		var held atomic.Bool
		var finished atomic.Int32
		inject(t, func(point string) error {
			if point == "file-renamed" {
				finished.Add(1)
				if held.CompareAndSwap(false, true) {
					inFinish <- struct{}{}
					select {
					case <-release:
					case <-time.After(5 * time.Second):
					}
				}
			}
			return nil
		})

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- j.run(ctx, cfg, n) }()

		<-inFinish
		ws := filepath.Join(e.root, fmt.Sprintf("attempt-%d", j.attempt))
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if entries, _ := os.ReadDir(ws); len(entries) >= 3 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
		unblock()
		err = <-done
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		e.must(j.transition("waiting", 0, "cancelled"))
		root.Close()
		stateDir.Close()
		db.Close()

		// Queued files after cancellation must not have been finished once ctx was cancelled.
		if got := finished.Load(); got >= 6 {
			t.Fatalf("finisher completed all %d files despite cancellation", got)
		}
		if d := e.disk(); d.Unresolved != 0 || len(d.Unknown) != 0 || d.Reserved != 0 {
			t.Fatalf("disk after cancel: %+v", d)
		}
		// Resume must complete all 6 files cleanly.
		inject(t, func(string) error { return nil })
		if e.call("fetch", idStr) != idStr+"\n" {
			t.Fatal("resume failed")
		}
		for i := range 6 {
			want := fmt.Sprintf("cancel%02d", i)
			if got := e.read(filepath.Join(ws, partName(i))); got != want {
				t.Fatalf("file %d = %q, want %q", i, got, want)
			}
		}
		if d := e.disk(); d.Unresolved != 0 || len(d.Unknown) != 0 {
			t.Fatalf("disk after resume: %+v", d)
		}
	})

	t.Run("partial_missing_recovery_and_reservations", func(t *testing.T) {
		e := newEnv(t)
		e.call("discard", "1")
		out := filepath.Join(e.base, "complete")
		e.must(os.Mkdir(out, 0700))
		e.call("bind", "default", out)
		m := e.nntp
		e.must(os.WriteFile(filepath.Join(e.state, "config.toml"),
			fmt.Appendf(nil, "floor_bytes=%d\nprecheck=false\n[[server]]\naddress=%q\nplaintext=true\nconnections=4\n", 1<<20, m.addr), 0600))

		const slice = 4096
		media := bytes.Repeat([]byte("M"), 4*slice)
		index := par2Index(slice, "media.bin", uint64(len(media)))
		vol := make([]byte, 2*(slice+68))
		nzb := "<nzb>" +
			m.post("a.txt", []byte("alpha-data"), 5, 5) +
			m.post("b.txt", []byte("bravo-data"), 5, 5) +
			m.post("media.bin", media, slice, slice, slice, slice) +
			m.post("c.txt", []byte("charlie123"), 5, 5) +
			m.post("media.par2", index, len(index)) +
			m.post(volumeFile(2), vol, len(vol)) +
			"</nzb>"
		m.lose("media.bin", 2)
		e.must(os.WriteFile(e.nzb, []byte(nzb), 0600))
		idStr := strings.TrimSpace(e.call("add", e.nzb))
		id, err := jobID(idStr)
		e.must(err)

		db, err := openDB(e.state)
		e.must(err)
		defer db.Close()
		root, err := openRoot(db, e.state, true)
		e.must(err)
		defer root.Close()
		stateDir, err := openPrivate(e.state)
		e.must(err)
		defer stateDir.Close()
		cfg, err := loadConfig(stateDir)
		e.must(err)
		defer cfg.closeRoots()
		e.must(cfg.openDestinations(db, true))
		j, n, err := next(db, root, stateDir, cfg, id)
		e.must(err)

		e.must(j.settle(j.run(t.Context(), cfg, n), ""))
		ws := filepath.Join(e.root, fmt.Sprintf("attempt-%d", j.attempt))

		// Intact files must be final; damaged media.bin (idx=2) must remain .partial with 3 checkpointed segments.
		for _, idx := range []int{0, 1, 3, 4, 5} {
			if _, err := os.Stat(filepath.Join(ws, partName(idx))); err != nil {
				t.Fatalf("intact file %d missing final name: %v", idx, err)
			}
		}
		if _, err := os.Stat(filepath.Join(ws, partialName(2))); err != nil {
			t.Fatalf("damaged file missing partial name: %v", err)
		}
		var segCount int
		e.must(db.QueryRow("SELECT count(*) FROM segments WHERE attempt=? AND idx=2", j.attempt).Scan(&segCount))
		if segCount != 3 {
			t.Fatalf("recorded %d segments for partial file, want 3", segCount)
		}
		var completeSegs int
		e.must(db.QueryRow("SELECT count(*) FROM segments WHERE attempt=? AND idx!=2", j.attempt).Scan(&completeSegs))
		if completeSegs != 0 {
			t.Fatalf("complete files kept %d stale segment rows", completeSegs)
		}
		// Reservation at verifying must equal 2 * sum(round(realSize)) across all 6 files.
		_, block, err := capacity(root)
		e.must(err)
		j.block = block
		wantDone := j.round(10) + j.round(10) + j.round(int64(len(media))) + j.round(10) + j.round(int64(len(index))) + j.round(int64(len(vol)))
		var reserved int64
		e.must(db.QueryRow("SELECT reserved FROM attempts WHERE id=?", j.attempt).Scan(&reserved))
		if reserved != 2*wantDone {
			t.Fatalf("reserved=%d, want %d (2*done)", reserved, 2*wantDone)
		}
		cfg.closeRoots()
		root.Close()
		stateDir.Close()
		db.Close()
		if d := e.disk(); d.Unresolved != 0 || len(d.Unknown) != 0 {
			t.Fatalf("disk after partial recovery: %+v", d)
		}
	})

	t.Run("reservation_underestimate_and_errSpace_mid_overlap", func(t *testing.T) {
		e := newEnv(t)
		e.call("discard", "1")
		m := e.nntp
		e.must(os.WriteFile(filepath.Join(e.state, "config.toml"),
			fmt.Appendf(nil, "floor_bytes=%d\nprecheck=false\n[[server]]\naddress=%q\nplaintext=true\nconnections=4\n", 1<<20, m.addr), 0600))
		payload := bytes.Repeat([]byte("Z"), 4096)
		var files []string
		for i := range 6 {
			f := m.post(fmt.Sprintf("r%d.bin", i), payload, 2048, 2048)
			// Deliberately underestimate segment bytes in the NZB.
			f = strings.ReplaceAll(f, `bytes="2048"`, `bytes="4"`)
			files = append(files, f)
		}
		e.must(os.WriteFile(e.nzb, []byte("<nzb>"+strings.Join(files, "")+"</nzb>"), 0600))
		id := strings.TrimSpace(e.call("add", e.nzb))

		var allocCalls atomic.Int32
		inject(t, func(point string) error {
			if point == "before-fallocate" && allocCalls.Add(1) == 3 {
				return errSpace
			}
			return nil
		})
		if err := e.try("fetch", id); !errors.Is(err, errSpace) {
			t.Fatalf("expected errSpace mid-overlap, got %v", err)
		}
		if d := e.disk(); d.Reserved != 0 || d.Unresolved != 0 || len(d.Unknown) != 0 {
			t.Fatalf("disk after errSpace: %+v", d)
		}
		inject(t, func(string) error { return nil })
		if e.call("fetch", id) != id+"\n" {
			t.Fatal("retry after errSpace failed")
		}
		d := e.disk()
		wantDone := 6 * ((4096 + d.Block - 1) / d.Block * d.Block)
		if d.Reserved != 2*wantDone || d.Unresolved != 0 || len(d.Unknown) != 0 {
			t.Fatalf("disk after underestimated overlap: %+v (want reserved %d)", d, 2*wantDone)
		}
	})

	t.Run("crash_recovery_under_overlap", func(t *testing.T) {
		for _, point := range []string{"file-recorded", "segments-recorded", "file-renamed"} {
			t.Run(point, func(t *testing.T) {
				e := newEnv(t)
				e.call("discard", "1")
				m := e.nntp
				e.must(os.WriteFile(filepath.Join(e.state, "config.toml"),
					fmt.Appendf(nil, "floor_bytes=%d\nprecheck=false\n[[server]]\naddress=%q\nplaintext=true\nconnections=4\n", 1<<20, m.addr), 0600))
				var files []string
				for i := range 4 {
					files = append(files, m.post(fmt.Sprintf("k%d.bin", i), fmt.Appendf(nil, "crash%02d!", i), 4, 4))
				}
				e.must(os.WriteFile(e.nzb, []byte("<nzb>"+strings.Join(files, "")+"</nzb>"), 0600))
				id := strings.TrimSpace(e.call("add", e.nzb))

				if !e.crash(point, "", "fetch", id) {
					t.Fatalf("never reached %s", point)
				}
				if point != "file-recorded" {
					if d := e.disk(); d.Unresolved != 0 || len(d.Unknown) != 0 {
						t.Fatalf("disk right after crash at %s: %+v", point, d)
					}
				}
				if e.call("fetch", id) != id+"\n" {
					t.Fatalf("restart after %s did not finish", point)
				}
				ws := filepath.Join(e.root, "attempt-2")
				for i := range 4 {
					want := fmt.Sprintf("crash%02d!", i)
					if got := e.read(filepath.Join(ws, partName(i))); got != want {
						t.Fatalf("file %d = %q, want %q", i, got, want)
					}
				}
				var segs int
				e.must(e.db().QueryRow("SELECT count(*) FROM segments").Scan(&segs))
				if d := e.disk(); segs != 0 || d.Unresolved != 0 || len(d.Unknown) != 0 {
					t.Fatalf("after restart segs=%d disk=%+v", segs, d)
				}
			})
		}
	})
}

func TestParallelVerifyDigest(t *testing.T) {
	dir := t.TempDir()
	p := &processing{ctx: t.Context()}
	want := make([][16]byte, 8)
	sizes := map[int64]bool{}
	for i := range 8 {
		data := bytes.Repeat([]byte{byte('a' + i)}, 256<<10+i*17)
		path := filepath.Join(dir, fmt.Sprintf("f%d.bin", i))
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		name := fmt.Sprintf("f%d.bin", i)
		if i == 7 {
			name = "skip.par2"
		} else if i != 6 {
			sizes[int64(len(data))] = true
			want[i] = md5.Sum(data)
		}
		p.inputs = append(p.inputs, payload{name: name, file: f, size: int64(len(data))})
	}
	sums, err := p.digestAll(sizes)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 8 {
		if sums[i] != want[i] {
			t.Fatalf("input %d digest = %x, want %x", i, sums[i], want[i])
		}
	}
	// Truncated file reports unexpected EOF instead of silently hashing partial bytes.
	p.inputs[2].size += 10
	sizes[p.inputs[2].size] = true
	if _, err := p.digestAll(sizes); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated input: got %v, want io.ErrUnexpectedEOF", err)
	}
	p.inputs[2].size -= 10
	// Cancelled context stops hashing cleanly.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	p.ctx = ctx
	if _, err := p.digestAll(sizes); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled context: got %v, want context.Canceled", err)
	}
}

func TestOverlappedNoSpuriousCheckpoints(t *testing.T) {
	t.Run("fast_overlap_zero_checkpoints", func(t *testing.T) {
		oldEvery := checkpointEvery
		checkpointEvery = 500 * time.Millisecond
		t.Cleanup(func() { checkpointEvery = oldEvery })

		e := newEnv(t)
		e.must(os.WriteFile(filepath.Join(e.state, "config.toml"), []byte(fmt.Sprintf("floor_bytes=%d\nprecheck=false\n[[server]]\naddress=%q\nplaintext=true\nconnections=4\n", 1<<20, e.nntp.addr)), 0600))
		e.nntp.delay.Store(int64(10 * time.Millisecond))
		var files []string
		for i := range 4 {
			name := fmt.Sprintf("part%02d.bin", i+1)
			files = append(files, e.nntp.post(name, bytes.Repeat([]byte{byte('a' + i)}, 32), 16, 16))
		}
		id := e.post("default", files...)
		e.call("fetch", id)
		var stages string
		e.must(e.db().QueryRow("SELECT stage_log FROM attempts ORDER BY id DESC LIMIT 1").Scan(&stages))
		if !strings.Contains(stages, "checkpoints=0 ") {
			t.Fatalf("expected zero checkpoints on fast overlapped download, got %s", stages)
		}
	})

	t.Run("slow_overlap_globally_spaced", func(t *testing.T) {
		oldEvery := checkpointEvery
		checkpointEvery = 40 * time.Millisecond
		t.Cleanup(func() { checkpointEvery = oldEvery })

		e := newEnv(t)
		e.must(os.WriteFile(filepath.Join(e.state, "config.toml"), []byte(fmt.Sprintf("floor_bytes=%d\nprecheck=false\n[[server]]\naddress=%q\nplaintext=true\nconnections=8\n", 1<<20, e.nntp.addr)), 0600))
		e.nntp.stagger.Store(int64(25 * time.Millisecond))
		var files []string
		for i := range 2 {
			name := fmt.Sprintf("slow%02d.bin", i+1)
			files = append(files, e.nntp.post(name, bytes.Repeat([]byte{byte('a' + i)}, 64), 16, 16, 16, 16))
		}
		id := e.post("default", files...)
		e.call("fetch", id)
		var stages string
		e.must(e.db().QueryRow("SELECT stage_log FROM attempts ORDER BY id DESC LIMIT 1").Scan(&stages))
		_, rest, ok := strings.Cut(stages, "checkpoints=")
		if !ok {
			t.Fatalf("missing checkpoints count in %s", stages)
		}
		var count int
		if _, err := fmt.Sscan(rest, &count); err != nil {
			t.Fatalf("parse checkpoints: %v", err)
		}
		if count != 1 {
			t.Fatalf("expected 1 globally spaced checkpoint across 2 simultaneous slow files, got %d (%s)", count, stages)
		}
	})
}

func TestLazyParity(t *testing.T) {
	setup := func(t *testing.T, how string) (*env, string, string, []byte, []string, string) {
		t.Helper()
		e := newEnv(t)
		out := e.bind("movies")
		e.call("discard", "1")
		if how == "keep-parity" {
			e.configure("precheck=false", "[category.movies]\nkeep_parity = true\nvideo_only = false")
		} else {
			e.configure("precheck=false")
		}
		dir := t.TempDir()
		name := "Film.2026.mkv"
		data := []byte("0123456789abcdefghijklmnopqrstuv")
		e.must(os.WriteFile(filepath.Join(dir, name), data, 0600))
		e.tool(dir, "par2", "c", "-q", "-t1", "-s4", "-c4", "-n2", "set.par2", name)

		posted := name
		if how == "obfuscated" {
			posted = "obfuscatedpayload"
		}
		upload := bytes.Clone(data)
		if how == "damaged" || how == "resume-damaged" {
			upload[0] ^= 1
		}
		if how == "missing" {
			e.nntp.lose(name, 2)
		}
		files := []string{e.nntp.post(posted, upload, 8, 8, 8, 8)}
		paths, err := filepath.Glob(filepath.Join(dir, "*.par2"))
		e.must(err)
		var volIDs []string
		for _, v := range paths {
			b := []byte(e.read(v))
			label := filepath.Base(v)
			files = append(files, e.nntp.post(label, b, len(b)))
			if volumeName.MatchString(label) {
				volIDs = append(volIDs, fmt.Sprintf("<%s.1@test>", label))
			}
		}
		if len(volIDs) == 0 {
			t.Fatal("expected PAR2 recovery volumes")
		}
		id := e.post("movies", files...)
		return e, out, name, data, volIDs, id
	}

	for _, how := range []string{"intact", "obfuscated", "damaged", "missing", "keep-parity"} {
		t.Run(how, func(t *testing.T) {
			e, out, name, data, volIDs, id := setup(t, how)
			e.call("fetch", id)
			if e.read(filepath.Join(out, "example", name)) != string(data) {
				t.Fatal("published content mismatch")
			}
			var volFetches int32
			for _, vid := range volIDs {
				volFetches += e.nntp.fetched(vid)
			}
			var stages string
			e.must(e.db().QueryRow("SELECT stage_log FROM attempts ORDER BY id DESC LIMIT 1").Scan(&stages))
			switch how {
			case "intact", "obfuscated":
				if volFetches != 0 {
					t.Fatalf("%s fetched %d recovery volumes, want 0", how, volFetches)
				}
				if !strings.Contains(stages, fmt.Sprintf("parity_skipped=%d", len(volIDs))) {
					t.Fatalf("%s missing parity_skipped=%d in %s", how, len(volIDs), stages)
				}
			case "damaged", "missing", "keep-parity":
				if volFetches != int32(len(volIDs)) {
					t.Fatalf("%s fetched %d recovery volumes, want %d", how, volFetches, len(volIDs))
				}
				if !strings.Contains(stages, "parity_skipped=0") {
					t.Fatalf("%s expected parity_skipped=0 in %s", how, stages)
				}
			}
			if how == "keep-parity" {
				entries, err := os.ReadDir(filepath.Join(out, "example"))
				e.must(err)
				volsPublished := 0
				for _, ent := range entries {
					if volumeName.MatchString(ent.Name()) {
						volsPublished++
					}
				}
				if volsPublished != len(volIDs) {
					t.Fatalf("keep_parity published %d volumes, want %d", volsPublished, len(volIDs))
				}
			}
		})
	}

	t.Run("resume_before_verifying_detects_damage", func(t *testing.T) {
		e, out, name, data, volIDs, id := setup(t, "resume-damaged")
		doneFiles := 0
		inject(t, func(point string) error {
			if point == "file-done" {
				doneFiles++
				if doneFiles == 2 {
					return errors.New("stop after payload and index")
				}
			}
			return nil
		})
		if err := e.try("fetch", id); err == nil {
			t.Fatal("expected injected stop")
		}
		inject(t, func(string) error { return nil })
		// Clear hold_until so the resumed fetch runs immediately without waiting for backoff.
		_, err := e.db().Exec("UPDATE jobs SET hold_until=NULL WHERE id=?", id)
		e.must(err)
		e.call("fetch", id)
		if e.read(filepath.Join(out, "example", name)) != string(data) {
			t.Fatal("resumed damaged job did not repair")
		}
		var volFetches int32
		for _, vid := range volIDs {
			volFetches += e.nntp.fetched(vid)
		}
		if volFetches != int32(len(volIDs)) {
			t.Fatalf("resumed damaged job fetched %d recovery volumes, want %d", volFetches, len(volIDs))
		}
	})
}

func TestBootScopedWorkspaceSafety(t *testing.T) {
	setBoot := func(t *testing.T, id string) {
		t.Helper()
		old := currentBoot
		currentBoot = func() string { return id }
		t.Cleanup(func() { currentBoot = old })
	}

	t.Run("reboot_mid_download_refetches_unflushed_rename", func(t *testing.T) {
		setBoot(t, "boot-A")
		e := newEnv(t)
		out := e.bind("movies")
		e.call("discard", "1")
		e.configure("precheck=false")
		want0 := bytes.Repeat([]byte("A"), 32)
		want1 := bytes.Repeat([]byte("B"), 32)
		id := e.post("movies",
			e.nntp.post("Film.2026.mkv", want0, 16, 16),
			e.nntp.post("Notes.srt", want1, 16, 16),
		)
		doneFiles := 0
		inject(t, func(point string) error {
			if point == "file-done" {
				doneFiles++
				if doneFiles == 1 {
					return errors.New("power cut after first file")
				}
			}
			return nil
		})
		if err := e.try("fetch", id); err == nil {
			t.Fatal("expected injected stop")
		}
		inject(t, func(string) error { return nil })
		// Simulate hard power loss where SQLite recorded complete=1 for file 0
		// while the rename did not survive and the file's blocks zeroed out.
		var ws string
		e.must(e.db().QueryRow("SELECT workspace FROM attempts ORDER BY id DESC LIMIT 1").Scan(&ws))
		wsDir := filepath.Join(e.root, ws)
		binPath := filepath.Join(wsDir, partName(0))
		partPath := filepath.Join(wsDir, partialName(0))
		e.must(os.Rename(binPath, partPath))
		e.must(os.WriteFile(partPath, make([]byte, len(want0)), 0600))
		before0 := e.nntp.fetched("<Film.2026.mkv.1@test>")

		// Simulate reboot with a new kernel boot ID.
		currentBoot = func() string { return "boot-B" }
		_, err := e.db().Exec("UPDATE jobs SET hold_until=NULL WHERE id=?", id)
		e.must(err)
		e.call("fetch", id)
		if e.nntp.fetched("<Film.2026.mkv.1@test>") <= before0 {
			t.Fatal("file 0 was not refetched after reboot")
		}
		if e.read(filepath.Join(out, "example", "Film.2026.mkv")) != string(want0) {
			t.Fatal("published file 0 mismatch after reboot recovery")
		}
		if e.read(filepath.Join(out, "example", "Notes.srt")) != string(want1) {
			t.Fatal("published file 1 mismatch after reboot recovery")
		}
		rep := e.disk()
		if rep.Allocated != 0 || rep.Unresolved != 0 || len(rep.Unknown) != 0 {
			t.Fatalf("dirty disk after reboot recovery: %+v", rep)
		}
	})

	t.Run("reboot_in_verifying_redownloads_non_par2", func(t *testing.T) {
		setBoot(t, "boot-A")
		e := newEnv(t)
		out := e.bind("movies")
		e.call("discard", "1")
		e.configure("precheck=false")
		want := bytes.Repeat([]byte("M"), 48)
		id := e.post("movies", e.nntp.post("Solo.2026.mkv", want, 24, 24))
		// Download directly into verifying state, without running process yet.
		db := e.db()
		root, err := openRoot(db, e.state, true)
		e.must(err)
		s, err := openPrivate(e.state)
		e.must(err)
		cfg, err := loadConfig(s)
		e.must(err)
		e.must(cfg.openDestinations(db, true))
		j, n, err := next(db, root, s, cfg, 2)
		e.must(err)
		e.must(j.settle(j.run(t.Context(), cfg, n), ""))
		var ws string
		e.must(db.QueryRow("SELECT workspace FROM attempts WHERE id=?", j.attempt).Scan(&ws))
		// Corrupt the unsynced file on disk as if power died before writeback.
		e.must(os.WriteFile(filepath.Join(e.root, ws, partName(0)), make([]byte, len(want)), 0600))

		// Reboot: process must reject the stale unsynced file and requeue to waiting.
		currentBoot = func() string { return "boot-B" }
		e.must(j.process(t.Context(), cfg))
		cfg.closeRoots()
		root.Close()
		s.Close()
		var state string
		e.must(db.QueryRow("SELECT state FROM jobs WHERE id=?", id).Scan(&state))
		if state != "waiting" {
			t.Fatalf("job state after reboot in verifying = %q, want waiting", state)
		}
		// Now fetch completes cleanly by redownloading and publishing valid bytes.
		e.call("fetch", id)
		if e.read(filepath.Join(out, "example", "Solo.2026.mkv")) != string(want) {
			t.Fatal("published content corrupted after reboot in verifying")
		}
	})

	t.Run("reboot_before_disk_and_discard", func(t *testing.T) {
		setBoot(t, "boot-A")
		e := newEnv(t)
		e.configure("precheck=false")
		id := e.post("default",
			e.nntp.post("a.bin", bytes.Repeat([]byte("a"), 32), 16, 16),
			e.nntp.post("b.bin", bytes.Repeat([]byte("b"), 32), 16, 16),
			e.nntp.post("c.bin", bytes.Repeat([]byte("c"), 32), 16, 16),
		)
		doneFiles := 0
		inject(t, func(point string) error {
			if point == "file-done" {
				doneFiles++
				if doneFiles == 2 {
					return errors.New("power cut")
				}
			}
			return nil
		})
		if err := e.try("fetch", id); err == nil {
			t.Fatal("expected injected stop")
		}
		inject(t, func(string) error { return nil })
		var ws string
		e.must(e.db().QueryRow("SELECT workspace FROM attempts ORDER BY id DESC LIMIT 1").Scan(&ws))
		wsDir := filepath.Join(e.root, ws)
		// File 0: rename didn't survive reboot. File 1: linkat didn't survive reboot.
		e.must(os.Rename(filepath.Join(wsDir, partName(0)), filepath.Join(wsDir, partialName(0))))
		e.must(os.Remove(filepath.Join(wsDir, partName(1))))

		currentBoot = func() string { return "boot-B" }
		rep := e.disk()
		if rep.Unresolved != 0 || len(rep.Unknown) != 0 {
			t.Fatalf("disk report after reboot: unresolved=%d unknown=%v", rep.Unresolved, rep.Unknown)
		}
		e.call("discard", id)
		rep = e.disk()
		if rep.Allocated != 0 || rep.Unresolved != 0 || len(rep.Unknown) != 0 || rep.Pending != 0 {
			t.Fatalf("disk report after discard: %+v", rep)
		}
	})

	t.Run("strict_fallback_when_boot_id_empty", func(t *testing.T) {
		setBoot(t, "")
		e := newEnv(t)
		e.configure("precheck=false")
		want0 := bytes.Repeat([]byte("S"), 32)
		want1 := bytes.Repeat([]byte("T"), 32)
		id := e.post("default",
			e.nntp.post("s0.bin", want0, 16, 16),
			e.nntp.post("s1.bin", want1, 16, 16),
		)
		doneFiles := 0
		inject(t, func(point string) error {
			if point == "file-done" {
				doneFiles++
				if doneFiles == 1 {
					return errors.New("stop after synced file 0")
				}
			}
			return nil
		})
		if err := e.try("fetch", id); err == nil {
			t.Fatal("expected injected stop")
		}
		inject(t, func(string) error { return nil })
		var boot string
		e.must(e.db().QueryRow("SELECT boot_id FROM files WHERE idx=0 ORDER BY attempt DESC LIMIT 1").Scan(&boot))
		if boot != "" {
			t.Fatalf("strict fallback stored boot_id=%q, want empty", boot)
		}
		before0 := e.nntp.fetched("<s0.bin.1@test>")
		// A strict-synced file (boot_id=='') must survive a reboot without refetching.
		currentBoot = func() string { return "boot-C" }
		_, err := e.db().Exec("UPDATE jobs SET hold_until=NULL WHERE id=?", id)
		e.must(err)
		e.call("fetch", id)
		if e.nntp.fetched("<s0.bin.1@test>") != before0 {
			t.Fatal("strict-synced file was unnecessarily refetched after reboot")
		}
	})
}

func TestLimitedOutputWritebackChunk(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "wb-")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	total := int64(writebackChunk + (2 << 20))
	out := &limitedOutput{w: f, left: total}
	block := bytes.Repeat([]byte("Z"), 1<<20)
	for written := int64(0); written < total; written += int64(len(block)) {
		if _, err := out.Write(block); err != nil {
			t.Fatal(err)
		}
	}
	if out.left != 0 || out.written != total || out.synced < writebackChunk {
		t.Fatalf("unexpected writeback state: left=%d written=%d synced=%d", out.left, out.written, out.synced)
	}
}

func TestRamWorkspace(t *testing.T) {
	setupRam := func(t *testing.T, bootID string) string {
		t.Helper()
		dir := t.TempDir()
		oldBase, oldCheck, oldBoot := ramBase, ramCheckTmpfs, currentBoot
		ramBase, ramCheckTmpfs = dir, false
		currentBoot = func() string { return bootID }
		t.Cleanup(func() { ramBase, ramCheckTmpfs, currentBoot = oldBase, oldCheck, oldBoot })
		return dir
	}

	t.Run("archived_job_uses_ram_and_cleans_up", func(t *testing.T) {
		ramDir := setupRam(t, "boot-ram-1")
		e := newEnv(t)
		out := e.bind("tv")
		e.call("discard", "1")
		e.configure("precheck=false", "ram_cache_bytes=1073741824")
		wantVideo := bytes.Repeat([]byte("V"), 64)
		wantSub := []byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n")
		arc := zipFile(t, "Show.S01E01.mkv", wantVideo)
		id := e.post("tv",
			e.nntp.post("release.zip", arc, len(arc)),
			e.nntp.post("Show.S01E01.srt", wantSub, len(wantSub)),
		)
		e.call("fetch", id)
		if e.read(filepath.Join(out, "example", "Show.S01E01.mkv")) != string(wantVideo) {
			t.Fatal("extracted video mismatch")
		}
		if e.read(filepath.Join(out, "example", "Show.S01E01.srt")) != string(wantSub) {
			t.Fatal("sidecar subtitle mismatch")
		}
		var stages, ramID string
		e.must(e.db().QueryRow("SELECT stage_log,ram_directory FROM attempts ORDER BY id DESC LIMIT 1").Scan(&stages, &ramID))
		if !strings.Contains(stages, "ram=true") || ramID == "" {
			t.Fatalf("expected RAM workspace to be used, ram_directory=%q stages=%s", ramID, stages)
		}
		entries, err := os.ReadDir(ramDir)
		e.must(err)
		if len(entries) != 0 {
			t.Fatalf("leftover RAM staging entries after cleanup: %v", entries)
		}
		rep := e.disk()
		if rep.Allocated != 0 || rep.Unresolved != 0 || len(rep.Unknown) != 0 {
			t.Fatalf("dirty disk report: %+v", rep)
		}
	})

	t.Run("reboot_wipes_ram_workspace_and_redownloads", func(t *testing.T) {
		ramDir := setupRam(t, "boot-ram-A")
		e := newEnv(t)
		out := e.bind("tv")
		e.call("discard", "1")
		e.configure("precheck=false", "ram_cache_bytes=1073741824")
		wantVideo := bytes.Repeat([]byte("R"), 64)
		arc := zipFile(t, "Show.S01E02.mkv", wantVideo)
		id := e.post("tv", e.nntp.post("release.zip", arc, len(arc)))
		db := e.db()
		root, err := openRoot(db, e.state, true)
		e.must(err)
		s, err := openPrivate(e.state)
		e.must(err)
		cfg, err := loadConfig(s)
		e.must(err)
		e.must(cfg.openDestinations(db, true))
		j, n, err := next(db, root, s, cfg, 2)
		e.must(err)
		e.must(j.settle(j.run(t.Context(), cfg, n), ""))
		var ramID string
		e.must(db.QueryRow("SELECT ram_directory FROM attempts WHERE id=?", j.attempt).Scan(&ramID))
		if ramID == "" {
			t.Fatal("expected ram_directory to be recorded")
		}
		cfg.closeRoots()
		root.Close()
		s.Close()
		// Simulate reboot wiping tmpfs completely.
		entries, err := os.ReadDir(ramDir)
		e.must(err)
		for _, ent := range entries {
			e.must(os.RemoveAll(filepath.Join(ramDir, ent.Name())))
		}
		currentBoot = func() string { return "boot-ram-B" }
		rep := e.disk()
		if rep.Unresolved != 0 || len(rep.Unknown) != 0 {
			t.Fatalf("unexpected unresolved/unknown after tmpfs reboot wipe: %+v", rep)
		}
		e.call("process")
		var state string
		e.must(db.QueryRow("SELECT state FROM jobs WHERE id=?", id).Scan(&state))
		if state != "waiting" {
			t.Fatalf("state after tmpfs reboot wipe = %q, want waiting", state)
		}
		e.call("fetch", id)
		if e.read(filepath.Join(out, "example", "Show.S01E02.mkv")) != string(wantVideo) {
			t.Fatal("published content mismatch after tmpfs reboot recovery")
		}
		entries, err = os.ReadDir(ramDir)
		e.must(err)
		if len(entries) != 0 {
			t.Fatalf("leftover RAM entries after recovery: %v", entries)
		}
	})

	t.Run("same_boot_discard_cleans_ram_workspace", func(t *testing.T) {
		ramDir := setupRam(t, "boot-ram-2")
		e := newEnv(t)
		e.bind("tv")
		e.call("discard", "1")
		e.configure("precheck=false", "ram_cache_bytes=1073741824")
		arc := zipFile(t, "Show.S01E03.mkv", bytes.Repeat([]byte("D"), 64))
		id := e.post("tv",
			e.nntp.post("release.zip", arc, len(arc)),
			e.nntp.post("extra.srt", []byte("sub"), 3),
		)
		doneFiles := 0
		inject(t, func(point string) error {
			if point == "file-done" {
				doneFiles++
				if doneFiles == 1 {
					return errors.New("stop mid-download")
				}
			}
			return nil
		})
		if err := e.try("fetch", id); err == nil {
			t.Fatal("expected injected stop")
		}
		inject(t, func(string) error { return nil })
		rep := e.disk()
		if rep.Unresolved != 0 || len(rep.Unknown) != 0 || rep.Allocated == 0 {
			t.Fatalf("unexpected disk report while staged in RAM: %+v", rep)
		}
		e.call("discard", id)
		entries, err := os.ReadDir(ramDir)
		e.must(err)
		if len(entries) != 0 {
			t.Fatalf("leftover RAM entries after discard: %v", entries)
		}
		rep = e.disk()
		if rep.Allocated != 0 || rep.Unresolved != 0 || len(rep.Unknown) != 0 || rep.Pending != 0 {
			t.Fatalf("dirty disk report after discard: %+v", rep)
		}
	})

	t.Run("disabled_when_zero_or_non_archive", func(t *testing.T) {
		setupRam(t, "boot-ram-3")
		e := newEnv(t)
		e.bind("tv")
		e.call("discard", "1")
		e.configure("precheck=false", "ram_cache_bytes=0")
		arc := zipFile(t, "Show.S01E04.mkv", bytes.Repeat([]byte("Z"), 32))
		id1 := e.post("tv", e.nntp.post("release.zip", arc, len(arc)))
		e.call("fetch", id1)
		var stages1 string
		e.must(e.db().QueryRow("SELECT stage_log FROM attempts ORDER BY id DESC LIMIT 1").Scan(&stages1))
		if !strings.Contains(stages1, "ram=false") {
			t.Fatalf("ram_cache_bytes=0 still used RAM: %s", stages1)
		}

		e.configure("precheck=false", "ram_cache_bytes=1073741824")
		id2 := e.post("tv", e.nntp.post("Direct.S01E05.mkv", bytes.Repeat([]byte("M"), 32), 32))
		e.call("fetch", id2)
		var stages2 string
		e.must(e.db().QueryRow("SELECT stage_log FROM attempts ORDER BY id DESC LIMIT 1").Scan(&stages2))
		if !strings.Contains(stages2, "ram=false") {
			t.Fatalf("non-archive direct video should stay on disk: %s", stages2)
		}
	})
}

func TestPerArticleObfuscatedYEncAndPAR2(t *testing.T) {
	postPerSeg := func(m *mockNNTP, subject string, segNames []string, data []byte, sizes []int, segFileSizes []int) string {
		var segments strings.Builder
		begin := 0
		for k, size := range sizes {
			chunk := data[begin : begin+size]
			id := fmt.Sprintf("%s.%d@obf.test", subject, k+1)
			fsize := len(data)
			if len(segFileSizes) > k && segFileSizes[k] > 0 {
				fsize = segFileSizes[k]
			}
			header := fmt.Sprintf("line=128 size=%d name=%s", fsize, segNames[k])
			if len(sizes) > 1 {
				header = fmt.Sprintf("part=%d total=%d %s\r\n=ypart begin=%d end=%d", k+1, len(sizes), header, begin+1, begin+size)
			}
			m.posts.Store("<"+id+">", mockPost{header: header, data: chunk, after: len(sizes) - k - 1})
			fmt.Fprintf(&segments, `<segment number="%d" bytes="%d">%s</segment>`, k+1, size, id)
			begin += size
		}
		return fmt.Sprintf(`<file subject="[1/1] - &quot;%s&quot; yEnc (1/%d)"><segments>%s</segments></file>`, subject, len(sizes), segments.String())
	}

	buildSet := func(t *testing.T, e *env, damage bool) (string, []byte, []string) {
		t.Helper()
		dir := t.TempDir()
		name := "Film.2024.mkv"
		data := bytes.Repeat([]byte("ABCDEFGHIJKLMNOPQRSTUVWXYZ012345"), 128) // 4096 B
		e.must(os.WriteFile(filepath.Join(dir, name), data, 0600))
		e.tool(dir, "par2", "c", "-q", "-t1", "-s64", "-c8", "-n1", "set.par2", name)
		upload := bytes.Clone(data)
		if damage {
			upload[123] ^= 0xff
		}
		payloadFile := postPerSeg(e.nntp, "a1b2c3d4e5f6g7h8i9j0k1l2m3n4o5p6",
			[]string{
				"9f8e7d6c5b4a39281726354453627180",
				"1a2b3c4d5e6f708192a3b4c5d6e7f809",
				"z9y8x7w6v5u4t3s2r1q0p9o8n7m6l5k4",
				"550e8400-e29b-41d4-a716-446655440000",
			},
			upload, []int{1024, 1024, 1024, 1024}, nil)
		files := []string{payloadFile}
		paths, err := filepath.Glob(filepath.Join(dir, "*.par2"))
		e.must(err)
		if len(paths) < 2 {
			t.Fatalf("expected index + recovery par2, got %v", paths)
		}
		for i, p := range paths {
			b := []byte(e.read(p))
			subj := fmt.Sprintf("obfpar2token%02d%024d", i, i+100)
			if len(b) >= 128 {
				half := len(b) / 2
				files = append(files, postPerSeg(e.nntp, subj,
					[]string{
						fmt.Sprintf("p%02dseg1rand00000000000000000000", i),
						fmt.Sprintf("p%02dseg2rand00000000000000000000", i),
					},
					b, []int{half, len(b) - half}, nil))
			} else {
				files = append(files, postPerSeg(e.nntp, subj, []string{subj}, b, []int{len(b)}, nil))
			}
		}
		return name, data, files
	}

	t.Run("per_article_obfuscated_names_with_extensionless_par2", func(t *testing.T) {
		e := newEnv(t)
		out := e.bind("movies")
		e.call("discard", "1")
		e.configure("precheck=false")
		name, want, files := buildSet(t, e, false)
		id := e.post("movies", files...)
		e.call("fetch", id)
		pubDir := filepath.Join(out, "example")
		if e.read(filepath.Join(pubDir, name)) != string(want) {
			t.Fatal("published content mismatch")
		}
		entries, err := os.ReadDir(pubDir)
		e.must(err)
		if len(entries) != 1 || entries[0].Name() != name {
			t.Fatalf("unexpected published files (leaked obfuscated par2?): %v", entries)
		}
		rep := e.disk()
		if rep.Allocated != 0 || rep.Unresolved != 0 || len(rep.Unknown) != 0 {
			t.Fatalf("dirty disk report: %+v", rep)
		}
	})

	t.Run("extensionless_par2_repair", func(t *testing.T) {
		e := newEnv(t)
		out := e.bind("movies")
		e.call("discard", "1")
		e.configure("precheck=false")
		name, want, files := buildSet(t, e, true)
		id := e.post("movies", files...)
		e.call("fetch", id)
		pubDir := filepath.Join(out, "example")
		if e.read(filepath.Join(pubDir, name)) != string(want) {
			t.Fatal("repaired content mismatch")
		}
		entries, err := os.ReadDir(pubDir)
		e.must(err)
		if len(entries) != 1 || entries[0].Name() != name {
			t.Fatalf("unexpected published files after repair: %v", entries)
		}
	})

	// A served article that is damaged never reaches the file. PAR2 rebuilds
	// it as it would a missing one, instead of the job retrying the same bad
	// article until it waits for the owner.
	t.Run("damaged_article_repaired_by_par2", func(t *testing.T) {
		e := newEnv(t)
		out := e.bind("movies")
		e.call("discard", "1")
		e.configure("precheck=false")
		dir := t.TempDir()
		name := "Film.2024.mkv"
		data := bytes.Repeat([]byte("ABCDEFGHIJKLMNOPQRSTUVWXYZ012345"), 128)
		e.must(os.WriteFile(filepath.Join(dir, name), data, 0600))
		e.tool(dir, "par2", "c", "-q", "-t1", "-s64", "-c24", "-n1", "set.par2", name)
		files := []string{postPerSeg(e.nntp, name, []string{name, name, name, name}, data, []int{1024, 1024, 1024, 1024}, nil)}
		post, _ := e.nntp.posts.Load("<" + name + ".2@obf.test>")
		bad := post.(mockPost)
		bad.badCRC = true
		e.nntp.posts.Store("<"+name+".2@obf.test>", bad)
		paths, err := filepath.Glob(filepath.Join(dir, "*.par2"))
		e.must(err)
		for _, p := range paths {
			b := []byte(e.read(p))
			files = append(files, postPerSeg(e.nntp, filepath.Base(p), []string{filepath.Base(p)}, b, []int{len(b)}, nil))
		}
		id := e.post("movies", files...)
		e.call("fetch", id)
		if e.read(filepath.Join(out, "example", name)) != string(data) {
			t.Fatal("repaired content mismatch")
		}
	})

	// Without PAR2 the damaged article fails the job with a reason.
	t.Run("non_obfuscated_name_mismatch_is_damaged", func(t *testing.T) {
		e := newEnv(t)
		e.bind("movies")
		e.call("discard", "1")
		e.configure("precheck=false")
		f := postPerSeg(e.nntp, "movie.part01.rar",
			[]string{"movie.part01.rar", "movie.part02.rar"},
			[]byte("0123456789abcdef"), []int{8, 8}, nil)
		id := e.post("movies", f)
		if err := e.try("fetch", id); err == nil || !strings.Contains(err.Error(), "arrived damaged (1 damaged)") {
			t.Fatalf("expected a damaged-article failure, got %v", err)
		}
	})

	// The obfuscated file is incomplete and unprotected, so nothing publishes.
	t.Run("size_mismatch_is_damaged", func(t *testing.T) {
		e := newEnv(t)
		e.bind("movies")
		e.call("discard", "1")
		e.configure("precheck=false")
		f := postPerSeg(e.nntp, "obfsizecheck00000000000000000000",
			[]string{"obfsize1rand00000000000000000000", "obfsize2rand00000000000000000000", "obfsize3rand00000000000000000000"},
			[]byte("0123456789abcdef01234567"), []int{8, 8, 8}, []int{24, 32, 24})
		id := e.post("movies", f)
		if _, ok := errors.AsType[failure](e.try("fetch", id)); !ok {
			t.Fatal("expected the job to fail")
		}
	})
}
