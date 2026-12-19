package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A health abort or content rule will report outcomes like this one. No
// provider error alone proves that a PAR2 set cannot recover.
const injected = "injected: recovery impossible for this PAR2 set"

// TestMain doubles as the child process for crash replays.
func TestMain(m *testing.M) {
	if spec := os.Getenv("NZBDUCK_CHILD"); spec != "" {
		os.Exit(child(spec))
	}
	dir, err := trustTestCertificate()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type childSpec struct {
	State                  string
	Args                   []string
	Kill, Fail             string
	Poll, Tidy, SpaceRetry time.Duration
}

// child runs one CLI invocation. It kills itself at the Kill failpoint, so the
// next invocation replays a real process death.
func child(spec string) int {
	var c childSpec
	if err := json.Unmarshal([]byte(spec), &c); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if c.Poll > 0 {
		pollEvery, tidyEvery = c.Poll, c.Tidy
	}
	if c.SpaceRetry > 0 {
		spaceRetry = c.SpaceRetry
	}
	// Replays kill at segment boundaries, so checkpoint every segment.
	checkpointEvery = 0
	fail := failAt(c.Fail)
	failpoint = func(name string) error {
		if name == c.Kill {
			unix.Kill(os.Getpid(), unix.SIGKILL)
			for {
				time.Sleep(time.Second)
			}
		}
		return fail(name)
	}
	if err := run(c.State, c.Args, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// failAt reports the injected terminal failure the first time point is reached.
func failAt(point string) func(string) error {
	fired := false
	return func(name string) error {
		if name == point && !fired {
			fired = true
			return failure{injected}
		}
		return nil
	}
}

func inject(t *testing.T, fp func(string) error) {
	old := failpoint
	failpoint = fp
	t.Cleanup(func() { failpoint = old })
}

type env struct {
	t                      *testing.T
	base, state, root, nzb string
	nntp                   *mockNNTP
}

// newEnv binds a download root and queues the sample NZB as job 1.
func newEnv(t *testing.T) *env {
	base := t.TempDir()
	return newEnvAt(t, base, filepath.Join(base, "root"))
}

func newEnvAt(t *testing.T, base, root string) *env {
	e := &env{t: t, base: base, nntp: serveNNTP(t)}
	e.state, e.root, e.nzb = filepath.Join(e.base, "state"), root, filepath.Join(e.base, "example.nzb")
	e.must(os.Mkdir(e.root, 0700))
	e.must(os.WriteFile(e.nzb, []byte(sample), 0600))
	e.call("init", e.root)
	e.configure()
	e.call("add", e.nzb)
	return e
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

// configure points config.toml at the mock server. Each setting line goes
// before the [[server]] block.
func (e *env) configure(settings ...string) {
	e.t.Helper()
	data := fmt.Sprintf("floor_bytes=%d\n%s\n[[server]]\naddress=%q\nplaintext=true\n", 1<<20, strings.Join(settings, "\n"), e.nntp.addr)
	e.must(os.WriteFile(filepath.Join(e.state, "config.toml"), []byte(data), 0600))
}

func (e *env) try(args ...string) error { return run(e.state, args, io.Discard) }

func (e *env) call(args ...string) string {
	e.t.Helper()
	var out bytes.Buffer
	if err := run(e.state, args, &out); err != nil {
		e.t.Fatalf("%v: %v", args, err)
	}
	return out.String()
}

// crash runs one invocation in a child process that dies at the kill
// failpoint. It reports whether the child reached that point.
func (e *env) crash(kill, fail string, args ...string) bool {
	e.t.Helper()
	spec, err := json.Marshal(childSpec{State: e.state, Args: args, Kill: kill, Fail: fail})
	e.must(err)
	// A worker that never reaches the failpoint gets SIGTERM, which reads as
	// a clean exit rather than the kill.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^$")
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.Env = append(os.Environ(), "NZBDUCK_CHILD="+string(spec))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err = cmd.Run()
	if ctx.Err() != nil {
		e.t.Logf("child %v: no kill within 30 s", args)
		return false
	}
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() && ws.Signal() == syscall.SIGKILL {
			return true
		}
		e.t.Logf("child %v: %s", args, bytes.TrimSpace(stderr.Bytes()))
		return false
	}
	e.must(err)
	return false
}

type entry struct {
	ID       int64
	State    string
	Reason   string
	Reserved int64
	Cleanup  string
	Priority int
}

func (e *env) list(command string) []entry {
	e.t.Helper()
	var jobs []entry
	d := json.NewDecoder(strings.NewReader(e.call(command)))
	for d.More() {
		var j entry
		e.must(d.Decode(&j))
		jobs = append(jobs, j)
	}
	return jobs
}

func (e *env) disk() diskReport {
	e.t.Helper()
	var d diskReport
	e.must(json.Unmarshal([]byte(e.call("disk")), &d))
	return d
}

func (e *env) db() *sql.DB {
	db, err := sql.Open("sqlite", filepath.Join(e.state, "queue.db"))
	e.must(err)
	e.t.Cleanup(func() { db.Close() })
	return db
}

func (e *env) read(path string) string {
	e.t.Helper()
	data, err := os.ReadFile(path)
	e.must(err)
	return string(data)
}

// failedCleanly checks the end state after the injected failure: one history
// entry with the original reason, nothing reserved, no owned payload and one
// disposal record per removed path.
func (e *env) failedCleanly() {
	e.t.Helper()
	h := e.list("history")
	if len(h) != 1 || h[0].ID != 1 || h[0].State != "failed" || h[0].Reason != injected || h[0].Reserved != 0 || h[0].Cleanup != "" {
		e.t.Fatalf("history %+v", h)
	}
	if q := e.list("queue"); len(q) != 0 {
		e.t.Fatalf("failed job still queued: %+v", q)
	}
	d := e.disk()
	if d.Reserved != 0 || d.Allocated != 0 || d.Unresolved != 0 || d.Pending != 0 || len(d.Items) != 0 || len(d.Unknown) != 0 {
		e.t.Fatalf("disk %+v", d)
	}
	entries, err := os.ReadDir(e.root)
	if err != nil || len(entries) != 1 || entries[0].Name() != marker {
		e.t.Fatalf("root holds %v: %v", entries, err)
	}
	rows, err := e.db().Query("SELECT path, reason FROM disposals ORDER BY id")
	e.must(err)
	defer rows.Close()
	disposed := map[string]int{}
	for rows.Next() {
		var path, reason string
		e.must(rows.Scan(&path, &reason))
		if reason != injected {
			e.t.Fatalf("disposal of %s recorded reason %q", path, reason)
		}
		disposed[path]++
	}
	e.must(rows.Err())
	want := map[string]int{"attempt-1/" + partName(0): 1, "attempt-1": 1}
	if !maps.Equal(disposed, want) {
		e.t.Fatalf("disposals %v", disposed)
	}
}

func TestTerminalFailure(t *testing.T) {
	e := newEnv(t)
	// The first file finishes before the job learns it cannot succeed.
	inject(t, failAt("file-done"))
	if err := e.try("fetch"); err == nil || !strings.Contains(err.Error(), injected) {
		t.Fatalf("fetch: %v", err)
	}
	e.failedCleanly()
	// A restart neither repeats the failure nor duplicates its history.
	if err := e.try("fetch"); err == nil || !strings.Contains(err.Error(), "no eligible job") {
		t.Fatalf("restart: %v", err)
	}
	e.failedCleanly()
}

func TestCrashDuringCleanup(t *testing.T) {
	// kills counts the deaths at each boundary before a restart completes.
	for _, tc := range []struct {
		point string
		kills int
	}{{"terminal-committed", 1}, {"quarantined", 2}, {"unlinked", 2}} {
		t.Run(tc.point, func(t *testing.T) {
			e := newEnv(t)
			fail := "file-done"
			kills := 0
			for kills < 5 && e.crash(tc.point, fail, "fetch") {
				kills++
				fail = ""
				h := e.list("history")
				d := e.disk()
				if len(h) != 1 || h[0].Reason != injected || !strings.HasPrefix(h[0].Cleanup, "cleanup pending") {
					t.Fatalf("after %d kills: history %+v", kills, h)
				}
				// Retained bytes stay explained while cleanup is pending.
				if d.Reserved != 0 || d.Unresolved != 0 || len(d.Unknown) != 0 || d.Pending != 1 {
					t.Fatalf("after %d kills: disk %+v", kills, d)
				}
			}
			if kills != tc.kills {
				t.Fatalf("killed %d times, want %d", kills, tc.kills)
			}
			e.failedCleanly()
		})
	}
}

func TestCrashDuringDownload(t *testing.T) {
	for _, tc := range []struct {
		point   string
		unknown []string
	}{
		// Mkdirat cannot tell a crashed attempt's directory from a stranger's.
		{"workspace-created", []string{"attempt-1", "attempt-1.2"}},
		{"file-recorded", nil},
	} {
		t.Run(tc.point, func(t *testing.T) {
			e := newEnv(t)
			for range 2 {
				if !e.crash(tc.point, "", "fetch") {
					t.Fatal("never reached the boundary")
				}
			}
			if e.call("fetch") != "1\n" {
				t.Fatal("restart did not finish the download")
			}
			if d := e.disk(); d.Unresolved != 0 || d.Allocated == 0 || !slices.Equal(d.Unknown, tc.unknown) {
				t.Fatalf("disk %+v", d)
			}
			e.call("discard", "1")
			if d := e.disk(); d.Allocated != 0 || d.Reserved != 0 || !slices.Equal(d.Unknown, tc.unknown) {
				t.Fatalf("disk after discard %+v", d)
			}
			for _, name := range tc.unknown {
				if entries, err := os.ReadDir(filepath.Join(e.root, name)); err != nil || len(entries) != 0 {
					t.Fatalf("unknown %s changed: %v %v", name, entries, err)
				}
			}
		})
	}
}

func TestFailureKeepsReplacement(t *testing.T) {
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
	if err := e.try("fetch"); err == nil || !strings.Contains(err.Error(), injected) || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("fetch: %v", err)
	}
	for range 2 {
		h := e.list("history")
		if len(h) != 1 || h[0].State != "failed" || h[0].Reason != injected || !strings.HasPrefix(h[0].Cleanup, "cleanup pending: ") {
			t.Fatalf("history %+v", h)
		}
		if e.read(part) != "stranger" {
			t.Fatal("replacement changed")
		}
		if d := e.disk(); d.Reserved != 0 || d.Unresolved != 1 || d.Pending != 1 || !slices.Equal(d.Unknown, []string{"attempt-1/" + partName(0)}) {
			t.Fatalf("disk %+v", d)
		}
		e.try("fetch")
	}

	// A retry gets its own workspace. The old attempt's cleanup never touches it.
	e.call("retry", "1")
	if e.call("fetch") != "1\n" {
		t.Fatal("retry did not download")
	}
	if h := e.list("history"); len(h) != 0 {
		t.Fatalf("retried job still in history: %+v", h)
	}
	q := e.list("queue")
	if len(q) != 1 || q[0].State != "verifying" || !strings.HasPrefix(q[0].Cleanup, "cleanup pending") {
		t.Fatalf("queue %+v", q)
	}
	e.must(os.Remove(part))
	e.try("fetch")
	if q = e.list("queue"); len(q) != 1 || q[0].Cleanup != "" {
		t.Fatalf("queue after cleanup %+v", q)
	}
	if _, err := os.Stat(filepath.Join(e.root, "attempt-1")); !os.IsNotExist(err) {
		t.Fatal("old workspace survived", err)
	}
	for i, want := range []string{"abcdef", "xyz"} {
		if got := e.read(filepath.Join(e.root, "attempt-2", partName(i))); got != want {
			t.Fatalf("retry file %d: %q", i, got)
		}
	}
	if d := e.disk(); d.Unresolved != 0 || d.Pending != 0 || len(d.Unknown) != 0 || len(d.Items) != 1 || d.Items[0].Attempt != 2 {
		t.Fatalf("disk %+v", d)
	}
}

func TestCleanupWaitsForRoot(t *testing.T) {
	e := newEnv(t)
	if !e.crash("terminal-committed", "file-done", "fetch") {
		t.Fatal("never reached the boundary")
	}
	// A missing mount says nothing about the job.
	away := e.root + "-unmounted"
	e.must(os.Rename(e.root, away))
	e.must(os.Mkdir(e.root, 0700))
	if err := e.try("fetch"); err == nil || !strings.Contains(err.Error(), "download root") {
		t.Fatalf("fetch on a replaced root: %v", err)
	}
	if h := e.list("history"); len(h) != 1 || h[0].Reason != injected || h[0].Cleanup != "cleanup pending" {
		t.Fatalf("history %+v", h)
	}
	if e.read(filepath.Join(away, "attempt-1", partName(0))) != "abcdef" {
		t.Fatal("cleanup ran without its root")
	}
	e.must(os.Remove(e.root))
	e.must(os.Rename(away, e.root))
	e.try("fetch")
	e.failedCleanly()
}

func TestUpgrade(t *testing.T) {
	nntp := serveNNTP(t)
	base := t.TempDir()
	e := &env{t: t, base: base, nntp: nntp, state: filepath.Join(base, "state"), root: filepath.Join(base, "root")}
	e.must(os.Mkdir(e.state, 0700))
	e.must(os.Mkdir(e.root, 0700))

	// Build a version 0 queue: a held job whose first file finished before a
	// CRC error, a waiting job and a discard interrupted during cleanup.
	db, err := sql.Open("sqlite", filepath.Join(e.state, "queue.db"))
	e.must(err)
	_, err = db.Exec(migrations[0])
	e.must(err)
	e.must(bindRoot(db, e.state, e.root))
	workspace, discarding := filepath.Join(e.root, "job-1"), filepath.Join(e.root, "job-3")
	for _, dir := range []string{workspace, discarding} {
		e.must(os.Mkdir(dir, 0700))
		e.must(os.WriteFile(filepath.Join(dir, partName(0)), []byte("abcdef"), 0600))
	}
	identity := func(path string, directory bool) string {
		f, err := os.Open(path)
		e.must(err)
		defer f.Close()
		if directory {
			id, err := dirIdentity(f)
			e.must(err)
			return id
		}
		id, _, err := fileIdentity(f)
		e.must(err)
		return id
	}
	for _, q := range []string{
		`INSERT INTO jobs(name,state,files,articles,bytes,nzb) VALUES('held.nzb','held',2,3,42,?)`,
		`INSERT INTO jobs(name,state,files,articles,bytes,nzb) VALUES('waiting.nzb','waiting',2,3,42,?)`,
		`INSERT INTO jobs(name,state,files,articles,bytes,nzb) VALUES('gone.nzb','discarding',2,3,42,?)`,
	} {
		_, err = db.Exec(q, sample)
		e.must(err)
	}
	_, err = db.Exec(`INSERT INTO work VALUES(1,?,0,'article CRC mismatch')`, identity(workspace, true))
	e.must(err)
	_, err = db.Exec(`INSERT INTO files VALUES(1,0,'../unsafe',?,6,NULL)`, identity(filepath.Join(workspace, partName(0)), false))
	e.must(err)
	_, err = db.Exec(`INSERT INTO work VALUES(3,?,0,'cleanup pending: interrupted')`, identity(discarding, true))
	e.must(err)
	_, err = db.Exec(`INSERT INTO files VALUES(3,0,'../unsafe',?,6,NULL)`, identity(filepath.Join(discarding, partName(0)), false))
	e.must(err)
	e.must(db.Close())
	e.configure()

	q := e.list("queue")
	if len(q) != 3 || q[0].State != "held" || q[0].Reason != "article CRC mismatch" || q[1].State != "waiting" ||
		q[2].State != "discarding" || q[2].Cleanup != "cleanup pending" {
		t.Fatalf("queue after upgrade %+v", q)
	}
	var version int
	e.must(e.db().QueryRow("PRAGMA user_version").Scan(&version))
	if version != len(migrations) {
		t.Fatalf("user_version %d", version)
	}
	// The finished file survives the upgrade and the retry reuses it. The
	// reconciler finishes the interrupted discard first.
	if e.call("fetch", "1") != "1\n" || nntp.bodies.Load() != 1 {
		t.Fatalf("resume fetched %d bodies", nntp.bodies.Load())
	}
	if _, err := os.Stat(discarding); !os.IsNotExist(err) || len(e.list("queue")) != 2 {
		t.Fatal("interrupted discard did not resume", err)
	}
	for i, want := range []string{"abcdef", "xyz"} {
		if got := e.read(filepath.Join(workspace, partName(i))); got != want {
			t.Fatalf("file %d: %q", i, got)
		}
	}
	if d := e.disk(); d.Unresolved != 0 || len(d.Unknown) != 0 || d.Allocated == 0 {
		t.Fatalf("disk %+v", d)
	}
	e.call("discard", "1")
	if _, err := os.Stat(workspace); !os.IsNotExist(err) {
		t.Fatal("upgraded workspace survived discard", err)
	}
	if e.call("fetch") != "2\n" {
		t.Fatal("waiting job did not run")
	}
	if _, err := os.Stat(filepath.Join(e.root, "attempt-2")); err != nil {
		t.Fatal(err)
	}
}

func TestCrashKeepsSegments(t *testing.T) {
	e := newEnv(t)
	workspace := filepath.Join(e.root, "attempt-1")
	partial, final := filepath.Join(workspace, partName(0)+".partial"), filepath.Join(workspace, partName(0))
	// Kill the worker once the first verified segment is recorded. Parts
	// arrive in either order.
	if !e.crash("segments-recorded", "", "worker") {
		t.Fatal("never recorded a segment")
	}
	var number int
	e.must(e.db().QueryRow("SELECT number FROM segments WHERE attempt=1 AND idx=0").Scan(&number))
	ids := []string{"<a@example>", "<b@example>"}
	if got := e.read(partial); len(got) != 6 || got[3*(number-1):3*number] != []string{"abc", "def"}[number-1] {
		t.Fatalf("partial file %q with part %d recorded", got, number)
	}
	if d := e.disk(); d.Unresolved != 0 || len(d.Unknown) != 0 || d.Allocated == 0 {
		t.Fatalf("disk after the first kill %+v", d)
	}
	// The next death comes after the rename and before its record.
	if !e.crash("file-renamed", "", "fetch") {
		t.Fatal("never renamed the file")
	}
	if _, err := os.Stat(partial); !os.IsNotExist(err) || e.read(final) != "abcdef" {
		t.Fatal("rename did not finish", err)
	}
	if d := e.disk(); d.Unresolved != 0 || len(d.Unknown) != 0 || d.Allocated == 0 {
		t.Fatalf("disk after the second kill %+v", d)
	}
	// Recorded segments are never fetched again.
	if n := e.nntp.fetched(ids[number-1]); n != 1 {
		t.Fatalf("recorded part %d fetched %d times", number, n)
	}
	// The killed run may already have prefetched the second file.
	a, b, c := e.nntp.fetched(ids[0]), e.nntp.fetched(ids[1]), e.nntp.fetched("<c@example>")
	if e.call("fetch") != "1\n" || e.nntp.fetched(ids[0]) != a || e.nntp.fetched(ids[1]) != b || e.nntp.fetched("<c@example>") != c+1 {
		t.Fatalf("restart fetched the finished file again or the second file %d times", e.nntp.fetched("<c@example>")-c)
	}
	if e.read(final) != "abcdef" || e.read(filepath.Join(workspace, partName(1))) != "xyz" {
		t.Fatal("wrong payload")
	}
	if d := e.disk(); d.Unresolved != 0 || len(d.Unknown) != 0 || len(d.Items) != 1 {
		t.Fatalf("disk after the restart %+v", d)
	}

	// A stranger at the final name survives the rename.
	e.call("add", e.nzb)
	if !e.crash("segments-recorded", "", "fetch", "2") {
		t.Fatal("job 2 never recorded a segment")
	}
	stranger := filepath.Join(e.root, "attempt-2", partName(0))
	e.must(os.WriteFile(stranger, []byte("stranger"), 0600))
	if err := e.try("fetch", "2"); err == nil || !strings.Contains(err.Error(), "file exists") || e.read(stranger) != "stranger" {
		t.Fatalf("rename over a stranger: %v", err)
	}
	e.must(os.Remove(stranger))
	// Cleanup removes a partial file like a finished one.
	e.call("discard", "2")
	if _, err := os.Stat(filepath.Join(e.root, "attempt-2")); !os.IsNotExist(err) {
		t.Fatal("partial workspace survived", err)
	}
	var disposed int
	e.must(e.db().QueryRow("SELECT count(*) FROM disposals WHERE path=?", "attempt-2/"+partName(0)+".partial").Scan(&disposed))
	if d := e.disk(); disposed != 1 || d.Unresolved != 0 || len(d.Unknown) != 0 || len(d.Items) != 1 {
		t.Fatalf("%d disposals, disk %+v", disposed, d)
	}
	// It journals a renamed file that a crash left unrecorded by its new name.
	e.call("add", e.nzb)
	if !e.crash("file-renamed", "", "fetch", "3") {
		t.Fatal("job 3 never renamed a file")
	}
	e.call("discard", "3")
	e.must(e.db().QueryRow("SELECT count(*) FROM disposals WHERE path=?", "attempt-3/"+partName(0)).Scan(&disposed))
	if d := e.disk(); disposed != 1 || d.Unresolved != 0 || len(d.Unknown) != 0 || len(d.Items) != 1 {
		t.Fatalf("%d disposals, disk %+v", disposed, d)
	}
	// Finished and disposed files keep no segment rows.
	var segments int
	e.must(e.db().QueryRow("SELECT count(*) FROM segments").Scan(&segments))
	if segments != 0 {
		t.Fatalf("%d segment rows remain", segments)
	}
}
