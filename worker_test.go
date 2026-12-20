package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A stalled fetch gives up after several seconds by itself, so cancellation
// has to beat this.
const promptly = 3 * time.Second

// eventually polls until ok holds. The worker runs in another process.
func (e *env) eventually(what string, ok func() bool) {
	e.t.Helper()
	e.within(15*time.Second, what, ok)
}

func (e *env) within(limit time.Duration, what string, ok func() bool) {
	e.t.Helper()
	for deadline := time.Now().Add(limit); !ok(); {
		if time.Now().After(deadline) {
			e.t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (e *env) job(id int64) entry {
	e.t.Helper()
	for _, j := range e.list("queue") {
		if j.ID == id {
			return j
		}
	}
	return entry{}
}

// startWorker runs the worker in a child process with short timers. stop
// sends SIGTERM, requires a clean exit and returns the worker's log.
func (e *env) startWorker() (stop func() string) {
	e.t.Helper()
	spec, err := json.Marshal(childSpec{State: e.state, Args: []string{"worker"}, Poll: 20 * time.Millisecond, Tidy: 100 * time.Millisecond, SpaceRetry: 300 * time.Millisecond})
	e.must(err)
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), "NZBDUCK_CHILD="+string(spec))
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	e.must(cmd.Start())
	stopped := false
	e.t.Cleanup(func() {
		if !stopped {
			cmd.Process.Kill()
			cmd.Wait()
			e.t.Logf("worker log:\n%s", output.Bytes())
		}
	})
	state, err := os.Open(e.state)
	e.must(err)
	defer state.Close()
	e.eventually("the worker to take the state lock", func() bool {
		err := unix.Flock(int(state.Fd()), unix.LOCK_SH|unix.LOCK_NB)
		unix.Flock(int(state.Fd()), unix.LOCK_UN)
		return errors.Is(err, unix.EWOULDBLOCK)
	})
	return func() string {
		e.t.Helper()
		stopped = true
		start := time.Now()
		e.must(cmd.Process.Signal(syscall.SIGTERM))
		if err := cmd.Wait(); err != nil || time.Since(start) > promptly {
			e.t.Fatalf("worker exit after %v: %v\n%s", time.Since(start), err, output.Bytes())
		}
		return output.String()
	}
}

func TestWorker(t *testing.T) {
	e := newEnv(t)
	e.nntp.stall.Store(true)
	stop := e.startWorker()

	// The worker owns the roots. Clients still read and queue work.
	if err := e.try("fetch"); !errors.Is(err, unix.EWOULDBLOCK) {
		t.Fatalf("fetch beside a worker: %v", err)
	}
	if err := e.try("init", e.root); !errors.Is(err, unix.EWOULDBLOCK) {
		t.Fatalf("init beside a worker: %v", err)
	}

	// Pause mid-download. The finished first file stays, nothing stays reserved.
	first := filepath.Join(e.root, "attempt-1", partName(0))
	e.eventually("the first file", func() bool { _, err := os.Stat(first); return err == nil })
	before, err := os.Stat(first)
	e.must(err)
	e.call("pause", "1")
	e.within(promptly, "the pause", func() bool { return e.job(1).State == "held" })
	if j := e.job(1); j.Reason != "paused by user" || j.Reserved != 0 {
		t.Fatalf("paused job %+v", j)
	}
	if d := e.disk(); d.Reserved != 0 || d.Allocated == 0 || d.Unresolved != 0 || len(d.Unknown) != 0 {
		t.Fatalf("disk while paused %+v", d)
	}

	// Discard the active job. The worker stops it and removes its workspace.
	if out := e.call("add", e.nzb); out != "2\n" {
		t.Fatalf("add beside a worker: %q", out)
	}
	second := filepath.Join(e.root, "attempt-2", partName(0))
	e.eventually("job 2 to start", func() bool { _, err := os.Stat(second); return err == nil })
	e.call("discard", "2")
	e.within(promptly, "the discard", func() bool { return e.job(2).ID == 0 })
	if _, err := os.Stat(filepath.Dir(second)); !os.IsNotExist(err) {
		t.Fatal("discarded workspace survived", err)
	}

	// Resume reuses the finished file.
	e.nntp.stall.Store(false)
	e.call("resume", "1")
	e.eventually("job 1 to finish", func() bool { return e.job(1).State == "verifying" })
	after, err := os.Stat(first)
	e.must(err)
	if !os.SameFile(before, after) {
		t.Fatal("resume refetched the finished file")
	}

	// A queued job can be discarded while another downloads.
	e.nntp.stall.Store(true)
	e.call("add", e.nzb)
	e.eventually("job 3 to start", func() bool {
		_, err := os.Stat(filepath.Join(e.root, "attempt-3", partName(0)))
		return err == nil
	})
	e.call("add", e.nzb)
	e.call("discard", "4")
	e.within(promptly, "the queued discard", func() bool { return e.job(4).ID == 0 })
	if j := e.job(3); j.State != "downloading" {
		t.Fatalf("active job disturbed: %+v", j)
	}

	// Shutdown interrupts the active job and releases its reservation.
	stop()
	if j := e.job(3); j.State != "waiting" || j.Reason != "interrupted by worker shutdown" || j.Reserved != 0 {
		t.Fatalf("interrupted job %+v", j)
	}
	e.nntp.stall.Store(false)
}

func TestWorkerRetriesCleanup(t *testing.T) {
	e := newEnv(t)
	part := filepath.Join(e.root, "attempt-1", partName(0))
	fail, replaced := failAt("file-done"), false
	inject(t, func(name string) error {
		if name == "terminal-committed" && !replaced {
			replaced = true
			e.must(os.Rename(part, filepath.Join(e.base, "moved")))
			e.must(os.WriteFile(part, []byte("stranger"), 0600))
		}
		return fail(name)
	})
	e.try("fetch")
	inject(t, func(string) error { return nil })

	stop := e.startWorker()
	e.call("add", e.nzb)
	// The queue drains without manual fetches.
	e.eventually("job 2 to finish", func() bool { return e.job(2).State == "verifying" })
	if h := e.list("history"); len(h) != 1 || !strings.HasPrefix(h[0].Cleanup, "cleanup pending: ") {
		t.Fatalf("history %+v", h)
	}
	// Once the owner removes the stranger, the worker's timer finishes the
	// cleanup. No further command runs.
	e.must(os.Remove(part))
	e.eventually("the cleanup", func() bool { return e.list("history")[0].Cleanup == "" })
	if _, err := os.Stat(filepath.Dir(part)); !os.IsNotExist(err) {
		t.Fatal("workspace survived", err)
	}
	// Each attempt logs what its providers did.
	if log := stop(); !strings.Contains(log, "job 2: server-1 sent ") || !strings.Contains(log, ", 0 missing\n") || strings.Contains(log, "0 errors") {
		t.Fatal("no provider statistics in the log, or a zero error count that the log buffer would grade ERROR")
	}
}

func TestDispatch(t *testing.T) {
	e := newEnv(t)
	e.call("add", e.nzb)
	// Priority beats age.
	e.call("priority", "2", "1")
	if out := e.call("fetch"); out != "2\n" || e.job(2).Priority != 1 {
		t.Fatalf("dispatched %q first", out)
	}

	// A client pause that lands between the dispatcher's read and its claim
	// wins, and the job waits until resumed.
	paused := false
	inject(t, func(name string) error {
		if name == "job-picked" && !paused {
			paused = true
			e.call("pause", "1")
		}
		return nil
	})
	if err := e.try("fetch"); err == nil || !strings.Contains(err.Error(), "no eligible job") {
		t.Fatalf("fetch with paused job: %v", err)
	}
	if j := e.job(1); !paused || j.State != "held" || j.Reason != "paused by user" {
		t.Fatalf("pause lost: %+v", j)
	}
	e.call("resume", "1")

	// Provider errors back off, then stop retrying by themselves.
	db := e.db()
	e.nntp.missing.Store(true)
	for i := range maxRetries {
		if err := e.try("fetch"); err == nil || !strings.Contains(err.Error(), "article unavailable") {
			t.Fatalf("retry %d: %v", i, err)
		}
		if j := e.job(1); j.State != "held" || !strings.Contains(j.Reason, "retrying after") {
			t.Fatalf("retry %d: %+v", i, j)
		}
		if err := e.try("fetch"); err == nil || !strings.Contains(err.Error(), "no eligible job") {
			t.Fatalf("dispatched before the backoff ended: %v", err)
		}
		_, err := db.Exec("UPDATE jobs SET hold_until=unixepoch()-1 WHERE id=1")
		e.must(err)
	}
	e.try("fetch")
	if j := e.job(1); j.State != "held" || !strings.Contains(j.Reason, "retries exhausted") {
		t.Fatalf("exhausted job %+v", j)
	}
	// Pausing a held job turns it into an owner's hold.
	e.call("pause", "1")
	if j := e.job(1); j.State != "held" || j.Reason != "paused by user" {
		t.Fatalf("paused held job %+v", j)
	}
	_, err := db.Exec("UPDATE jobs SET hold_until=unixepoch()-1 WHERE hold_until IS NOT NULL")
	e.must(err)
	if err := e.try("fetch"); err == nil || !strings.Contains(err.Error(), "no eligible job") {
		t.Fatalf("exhausted job dispatched: %v", err)
	}
	e.nntp.missing.Store(false)
	if out := e.call("fetch", "1"); out != "1\n" {
		t.Fatalf("explicit retry %q", out)
	}
}

func TestWorkerRoot(t *testing.T) {
	e := newEnv(t)
	e.nntp.stall.Store(true)
	stop := e.startWorker()
	first := filepath.Join(e.root, "attempt-1", partName(0))
	e.eventually("first file", func() bool { return e.nntp.fetched("<c@example>") > 0 })
	path := filepath.Join(e.root, marker)
	saved := filepath.Join(e.base, "marker")
	e.must(os.Rename(path, saved))
	e.within(promptly, "pause on lost root", func() bool {
		j := e.job(1)
		return j.State == "waiting" && j.Reserved == 0 && strings.Contains(j.Reason, "root")
	})
	e.call("discard", "1")
	e.within(promptly, "discard intent", func() bool { return e.job(1).State == "discarding" || e.job(1).ID == 0 })
	if j := e.job(1); j.State != "discarding" || !strings.Contains(j.Cleanup, "root") || e.read(first) != "abcdef" {
		t.Fatalf("cleanup without marker: %+v", j)
	}
	e.must(os.WriteFile(path, []byte("stranger"), 0600))
	e.nntp.stall.Store(false)
	e.call("add", e.nzb)
	time.Sleep(250 * time.Millisecond)
	if e.job(2).State != "waiting" || e.read(first) != "abcdef" || e.nntp.bodies.Load() != 3 {
		t.Fatal("worker used a mismatched root")
	}
	e.must(os.Rename(path, filepath.Join(e.base, "wrong")))
	e.must(os.Rename(saved, path))
	e.eventually("root recovery", func() bool { return e.job(2).State == "verifying" && e.job(1).ID == 0 })
	stop()
	if d := e.disk(); d.Pending != 0 || len(d.Items) != 1 || len(d.Unknown) > 0 {
		t.Fatalf("disk after recovery %+v", d)
	}
}

// A job too big for the space above the floor no longer blocks smaller jobs
// behind it, and its reason gives the numbers.
func TestSpaceSkipsToSmallerJob(t *testing.T) {
	a := newAPIEnv(t, true)
	rep, _, _, _, err := a.daemon.buildDiskReport()
	a.must(err)
	a.must(a.daemon.updateConfig(func(c *config) error {
		c.Floor = rep.Available - 64<<20
		return nil
	}))
	big := a.sabAddFile(a.apiKey, "Big.Movie.2024.nzb", "movies", "0",
		`<nzb><file subject="&quot;Big.Movie.2024.mkv&quot; yEnc (1/1)"><segments><segment number="1" bytes="1073741824">big.1@test</segment></segments></file></nzb>`)
	small := a.sabAddFile(a.apiKey, "Small.Show.S01E01.nzb", "tv", "0", "<nzb>"+a.nntp.post("Small.Show.S01E01.mkv", []byte("small episode"), 13)+"</nzb>")
	bigID, _ := jobID(big["nzo_ids"].([]any)[0].(string))
	smallID, _ := jobID(small["nzo_ids"].([]any)[0].(string))
	a.eventually("the smaller job downloads", func() bool {
		items, err := a.daemon.listHistory("", "", false, []int64{smallID})
		return err == nil && len(items) == 1 && items[0].State != "failed"
	})
	items, err := a.daemon.listQueue("")
	a.must(err)
	if len(items) != 1 || items[0].ID != bigID || items[0].State != "waiting" ||
		!strings.HasPrefix(items[0].Reason, "waiting for disk space: it needs ") || !strings.Contains(items[0].Reason, "beyond the") {
		t.Fatalf("big job %+v", items)
	}
}
