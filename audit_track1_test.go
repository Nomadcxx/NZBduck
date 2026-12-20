package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAuditChangeCategoryBlockedWhileActive(t *testing.T) {
	a := newAPIEnv(t, false)
	// Waiting job can change category (including case-insensitive "MOVIES" -> "movies").
	id1, err := enqueueBytes(a.daemon.db, a.daemon.stateDir, "Show.S01E01.nzb", []byte(sample), "tv", 0, "", false)
	a.must(err)
	if err := changeCategory(a.daemon.db, id1, "MOVIES"); err != nil {
		t.Fatalf("expected waiting job category change to succeed: %v", err)
	}
	var gotCat string
	a.must(a.daemon.db.QueryRow("SELECT category FROM jobs WHERE id=?", id1).Scan(&gotCat))
	if gotCat != "movies" {
		t.Fatalf("got category %q, want movies", gotCat)
	}

	// Held job can change category.
	a.must(a.daemon.pauseJob(id1))
	if err := changeCategory(a.daemon.db, id1, "tv"); err != nil {
		t.Fatalf("expected held job category change to succeed: %v", err)
	}

	// Active states (checking, downloading, bound verifying, repairing, extracting, publishing) MUST reject changeCategory.
	for _, st := range []string{"checking", "downloading", "verifying", "repairing", "extracting", "publishing"} {
		_, err := a.daemon.db.Exec("UPDATE jobs SET state=?, category='tv' WHERE id=?", st, id1)
		a.must(err)
		if err := changeCategory(a.daemon.db, id1, "movies"); err == nil {
			t.Fatalf("changeCategory unexpectedly succeeded while state=%s on bound category tv", st)
		}
	}

	// Unbound category stuck at verifying (e.g. default before default is bound) may be reassigned if no publication row exists.
	_, err = a.daemon.db.Exec("DELETE FROM roots WHERE category='default'")
	a.must(err)
	_, err = a.daemon.db.Exec("UPDATE jobs SET state='verifying', category='default' WHERE id=?", id1)
	a.must(err)
	if err := changeCategory(a.daemon.db, id1, "tv"); err != nil {
		t.Fatalf("expected unbound verifying job category rescue to succeed: %v", err)
	}

	// Even if state were held/waiting, any job with an existing publication row must reject category change.
	var att int64
	a.must(a.daemon.db.QueryRow("SELECT attempt FROM jobs WHERE id=?", id1).Scan(&att))
	_, err = a.daemon.db.Exec("INSERT INTO publications(attempt,stage,target) VALUES(?,'.publish-x','job-1')", att)
	a.must(err)
	_, err = a.daemon.db.Exec("UPDATE jobs SET state='held' WHERE id=?", id1)
	a.must(err)
	if err := changeCategory(a.daemon.db, id1, "movies"); err == nil {
		t.Fatal("changeCategory succeeded despite existing publication row")
	}
}

func TestAuditDiscardJobPreservesCleanupForWorkspaceHolder(t *testing.T) {
	a := newAPIEnv(t, false)
	vid := a.nntp.post("Held.S01E01.mkv", []byte("partial-data"), 12)
	id, err := enqueueBytes(a.daemon.db, a.daemon.stateDir, "Held.S01E01.nzb", []byte("<nzb>"+vid+"</nzb>"), "tv", 0, "", false)
	a.must(err)

	var att int64
	a.must(a.daemon.db.QueryRow("SELECT attempt FROM jobs WHERE id=?", id).Scan(&att))
	wsName := workspaceName(att, 1)
	wsPath := filepath.Join(a.root, wsName)
	a.must(os.Mkdir(wsPath, 0700))
	wsFile, err := openChild(a.daemon.root, wsName, 0, 0)
	a.must(err)
	wsID, err := dirIdentity(wsFile)
	a.must(err)
	wsFile.Close()

	// Simulate a paused-mid-download job (state='held', directory != '') with a recorded partial file on disk.
	partPath := filepath.Join(wsPath, partName(0))
	a.must(os.WriteFile(partPath, []byte("partial-data"), 0600))
	pf, err := os.Open(partPath)
	a.must(err)
	fID, _, err := fileIdentity(pf)
	a.must(err)
	pf.Close()
	_, err = a.daemon.db.Exec("UPDATE attempts SET workspace=?, directory=? WHERE id=?", wsName, wsID, att)
	a.must(err)
	_, err = a.daemon.db.Exec("INSERT INTO files(attempt,idx,name,identity,size,complete) VALUES(?,0,'Held.S01E01.mkv',?,12,1)", att, fID)
	a.must(err)
	_, err = a.daemon.db.Exec("UPDATE jobs SET state='held', reason='paused by user' WHERE id=?", id)
	a.must(err)

	// discardJob MUST NOT short-circuit and mark cleaned_at without removing workspace.
	a.must(a.daemon.discardJob(id))
	if _, err := os.Stat(wsPath); !os.IsNotExist(err) {
		t.Fatalf("workspace %s survived discardJob: %v", wsPath, err)
	}
	rep, _, _, _, err := a.daemon.buildDiskReport()
	a.must(err)
	if len(rep.Unknown) != 0 || rep.Pending != 0 || rep.Allocated != 0 {
		t.Fatalf("unexpected leftover disk report after discardJob: %+v", rep)
	}
}

func TestAuditWatchFolderQuarantineIdentityAndOverlap(t *testing.T) {
	a := newAPIEnv(t, false)

	// Reject watch_dir overlapping state, download_root, or category roots.
	for _, bad := range []string{
		a.state,
		filepath.Join(a.state, "sub"),
		a.root,
		filepath.Join(a.root, "sub"),
		a.tvOut,
		filepath.Join(a.tvOut, "sub"),
	} {
		_, cfg := a.daemon.snapshot()
		cfg.WatchDir = bad
		if err := scanWatchDir(a.daemon.db, a.daemon.stateDir, cfg, nil, watchRejects{}); err == nil {
			t.Fatalf("scanWatchDir unexpectedly accepted overlapping watch_dir %s", bad)
		}
	}

	watchDir := filepath.Join(a.base, "watch-audit")
	a.must(os.MkdirAll(filepath.Join(watchDir, "TV"), 0700))

	// A pre-existing ".discard-" collision must NOT be overwritten during quarantine removal!
	collision := filepath.Join(watchDir, "keepme.nzb")
	quarantineBlocker := filepath.Join(watchDir, ".discard-keepme.nzb")
	a.must(os.WriteFile(collision, []byte(sample), 0600))
	a.must(os.WriteFile(quarantineBlocker, []byte("stranger-do-not-overwrite"), 0600))

	// Case-insensitive category subdirectory ("TV" -> "tv") works and removes via removeOwned.
	tvNZB := filepath.Join(watchDir, "TV", "Episode.S01E01.nzb")
	a.must(os.WriteFile(tvNZB, []byte(sample), 0600))

	// Partial/broken file rejected first, then succeeds when rewritten with new size (same mtime simulated).
	growing := filepath.Join(watchDir, "growing.nzb")
	a.must(os.WriteFile(growing, []byte("<nzb>partial"), 0600))
	origInfo, err := os.Stat(growing)
	a.must(err)

	_, cfg := a.daemon.snapshot()
	cfg.WatchDir = watchDir
	rejected := watchRejects{}
	a.must(scanWatchDir(a.daemon.db, a.daemon.stateDir, cfg, nil, rejected))

	// Quarantine collision file was NOT overwritten; original kept intact because RENAME_NOREPLACE refused.
	if got := a.read(quarantineBlocker); got != "stranger-do-not-overwrite" {
		t.Fatalf("quarantine collision overwritten: %q", got)
	}
	if _, err := os.Stat(tvNZB); !os.IsNotExist(err) {
		t.Fatalf("TV/Episode.S01E01.nzb not removed: %v", err)
	}
	if _, err := os.Stat(growing); err != nil {
		t.Fatalf("broken growing.nzb should remain: %v", err)
	}

	// Finish writing growing.nzb keeping the exact same mtime -> size changed, so rejected cache must NOT skip it!
	a.must(os.WriteFile(growing, []byte(sample), 0600))
	a.must(os.Chtimes(growing, origInfo.ModTime(), origInfo.ModTime()))
	// Remove collision blocker so second scan cleans cleanly.
	a.must(os.Remove(collision))
	a.must(os.Remove(quarantineBlocker))
	a.must(scanWatchDir(a.daemon.db, a.daemon.stateDir, cfg, nil, rejected))
	if _, err := os.Stat(growing); !os.IsNotExist(err) {
		t.Fatalf("completed growing.nzb should be ingested and removed even with identical mtime: %v", err)
	}
	if len(rejected) != 0 {
		t.Fatalf("stale entries not pruned from rejected map: %+v", rejected)
	}
}

func TestAuditReservationMathAndOverflow(t *testing.T) {
	a := newAPIEnv(t, false)
	j := download{db: a.daemon.db, root: a.daemon.root, state: a.daemon.stateDir, floor: 1 << 20, block: 4096}

	// Overflow and negative guards in reserve().
	for _, tc := range []struct {
		rem, done int64
	}{
		{-1, 0},
		{0, -1},
		{math.MaxInt64/3 + 1, 0},
		{math.MaxInt64 / 3, 10},
		{0, math.MaxInt64/2 + 1},
	} {
		if err := j.reserve("downloading", tc.rem, tc.done); err == nil {
			t.Fatalf("reserve(%d, %d) should fail with overflow/invalid", tc.rem, tc.done)
		}
	}

	// round() edge cases.
	if got := j.round(0); got != 0 {
		t.Fatalf("round(0) = %d", got)
	}
	if got := j.round(-5); got != 0 {
		t.Fatalf("round(-5) = %d", got)
	}
	if got := j.round(math.MaxInt64); got != math.MaxInt64 {
		t.Fatalf("round(MaxInt64) = %d", got)
	}
	if got := (download{block: 0}).round(123); got != 123 {
		t.Fatalf("round with block=0 = %d", got)
	}

	// diskReport.check() boundary and shared vs separate headroom math.
	base := diskReport{Available: 100 << 20, Floor: 20 << 20, Reserved: 30 << 20, StateAvailable: 20 << 20, StateHeadroom: 16 << 20, Shared: false}
	if err := base.check(50 << 20); err != nil {
		t.Fatalf("expected exact fit on separate device: %v", err)
	}
	if err := base.check((50 << 20) + 1); !errors.Is(err, errSpace) {
		t.Fatalf("expected errSpace 1 byte over on separate device, got %v", err)
	}
	if err := base.check(-1); !errors.Is(err, errSpace) {
		t.Fatalf("expected errSpace on negative need, got %v", err)
	}
	shared := base
	shared.Shared = true
	if err := shared.check(34 << 20); err != nil {
		t.Fatalf("expected exact fit on shared device: %v", err)
	}
	if err := shared.check((34 << 20) + 1); !errors.Is(err, errSpace) {
		t.Fatalf("expected errSpace 1 byte over on shared device, got %v", err)
	}
	lowState := base
	lowState.StateAvailable = (16 << 20) - 1
	if err := lowState.check(0); !errors.Is(err, errSpace) {
		t.Fatalf("expected errSpace when state below headroom, got %v", err)
	}
}

func TestAuditConcurrentHTTPMutationsAndReloads(t *testing.T) {
	a := newAPIEnv(t, true)

	// Prepare several real video articles so downloads & post-processing run concurrently.
	var nzbs []string
	for i := range 8 {
		vid := a.nntp.post(fmt.Sprintf("RaceShow.S01E%02d.mkv", i+1), bytes.Repeat([]byte("V"), 4096), 4096)
		nzbs = append(nzbs, "<nzb>"+vid+"</nzb>")
	}

	// Start concurrent HTTP mutators, readers, and config reloads (simulating SIGHUP + UI + Arr).
	var wg sync.WaitGroup
	stop := make(chan struct{})
	defer func() {
		close(stop)
		wg.Wait()
	}()

	// Config reloader & settings updater goroutine (exercises boundRoots & snapshot safety).
	wg.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			_ = a.daemon.reloadConfig()
			_ = a.daemon.updateConfig(func(c *config) error {
				c.RateLimit = int64((i % 3) * (10 << 20))
				return nil
			})
			time.Sleep(10 * time.Millisecond)
		}
	})

	// Disk report + metrics + queue + history reader goroutine (exercises SQLite single-conn non-deadlock).
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			_, _, _, _, err := a.daemon.buildDiskReport()
			if err != nil {
				t.Errorf("buildDiskReport failed under concurrency: %v", err)
				return
			}
			_ = a.sabGet("mode=queue&output=json&apikey=" + a.apiKey)
			_ = a.sabGet("mode=history&output=json&apikey=" + a.apiKey)
			resp, err := http.Get(a.ts.URL + "/metrics")
			if err == nil {
				resp.Body.Close()
			}
			time.Sleep(15 * time.Millisecond)
		}
	})

	// Submit jobs and concurrently mutate queue order, pause/resume, category, discard, and claim.
	var ids []string
	for i, doc := range nzbs {
		res := a.sabAddFile(a.apiKey, fmt.Sprintf("RaceShow.S01E%02d.nzb", i+1), "tv", "0", doc)
		if res["status"] != true {
			t.Fatalf("addfile %d: %+v", i, res)
		}
		ids = append(ids, res["nzo_ids"].([]any)[0].(string))
	}

	wg.Go(func() {
		for i := range 20 {
			id := ids[i%len(ids)]
			_ = a.sabGet("mode=queue&name=priority&value=" + id + "&value2=1&apikey=" + a.apiKey)
			_ = a.sabGet("mode=queue&name=switch&value=" + id + "&value2=0&apikey=" + a.apiKey)
			_ = a.sabGet("mode=change_cat&value=" + id + "&value2=movies&apikey=" + a.apiKey)
			if i%5 == 0 {
				_ = a.sabGet("mode=queue&name=pause&value=" + id + "&apikey=" + a.apiKey)
				_ = a.sabGet("mode=queue&name=resume&value=" + id + "&apikey=" + a.apiKey)
			}
			time.Sleep(8 * time.Millisecond)
		}
	})

	// Discard the last two jobs mid-flight and wait for everything else to drain.
	_ = a.sabGet("mode=queue&name=delete&value=" + ids[len(ids)-1] + "," + ids[len(ids)-2] + "&apikey=" + a.apiKey)

	a.eventually("all concurrent jobs finish or discard", func() bool {
		q := a.sabGet("mode=queue&output=json&apikey=" + a.apiKey)
		return len(q["queue"].(map[string]any)["slots"].([]any)) == 0
	})

	// Explicitly delete all completed history with del_files=1 and verify immediate cleanup via wakeCleanup.
	_ = a.sabGet("mode=history&name=delete&del_files=1&value=all&apikey=" + a.apiKey)
	a.eventually("all claimed outputs cleaned with zero orphans", func() bool {
		rep, _, _, _, err := a.daemon.buildDiskReport()
		if err != nil {
			return false
		}
		if rep.Allocated != 0 || rep.Pending != 0 || len(rep.Unknown) != 0 {
			return false
		}
		for _, o := range rep.Outputs {
			if o.Allocated != 0 || len(o.Unknown) != 0 || len(o.Items) != 0 {
				return false
			}
		}
		return true
	})

}

func TestAuditServeRootOfflineGuard(t *testing.T) {
	a := newAPIEnv(t, true)
	markerPath := filepath.Join(a.root, marker)
	origToken := a.read(markerPath)

	// Remove the download root marker while daemon is live.
	a.must(os.Remove(markerPath))
	a.daemon.wake()

	a.eventually("root offline warning surfaced", func() bool {
		_, warnings, _, _, err := a.daemon.buildDiskReport()
		if err != nil {
			return false
		}
		for _, w := range warnings {
			if w.Code == "root_offline" {
				return true
			}
		}
		return false
	})

	// Submit a job while root is offline: it must remain queued and NOT start downloading.
	vid := a.nntp.post("OfflineTest.S01E01.mkv", []byte("after-restore"), 13)
	res := a.sabAddFile(a.apiKey, "OfflineTest.S01E01.nzb", "tv", "0", "<nzb>"+vid+"</nzb>")
	if res["status"] != true {
		t.Fatalf("addfile while offline: %+v", res)
	}
	time.Sleep(150 * time.Millisecond)
	q := a.sabGet("mode=queue&output=json&apikey=" + a.apiKey)
	slots := q["queue"].(map[string]any)["slots"].([]any)
	if len(slots) != 1 || slots[0].(map[string]any)["status"] != "Queued" {
		t.Fatalf("job should stay Queued while download root offline: %+v", slots)
	}

	// Restore marker: worker detects recovery and completes the job.
	a.must(os.WriteFile(markerPath, []byte(origToken), 0600))
	a.daemon.wake()
	a.eventually("job completes after download root marker restored", func() bool {
		h := a.sabGet("mode=history&output=json&category=tv&apikey=" + a.apiKey)
		return len(h["history"].(map[string]any)["slots"].([]any)) == 1
	})
}

func TestAuditUnknownAndReplacedFilesUntouched(t *testing.T) {
	a := newAPIEnv(t, true)

	// Drop a stranger file directly in the download root and in the tv completion root.
	strangerDL := filepath.Join(a.root, "stranger.txt")
	strangerTV := filepath.Join(a.tvOut, "precious.mkv")
	a.must(os.WriteFile(strangerDL, []byte("do not touch dl"), 0600))
	a.must(os.WriteFile(strangerTV, []byte("do not touch tv"), 0600))

	// Complete a job in tv, then drop a stranger file inside its published folder and try explicit del_files=1.
	vid := a.nntp.post("Protected.S01E01.mkv", []byte("owned-video"), 11)
	add := a.sabAddFile(a.apiKey, "Protected.S01E01.nzb", "tv", "0", "<nzb>"+vid+"</nzb>")
	nzo := add["nzo_ids"].([]any)[0].(string)
	var storage string
	a.eventually("job completes", func() bool {
		h := a.sabGet("mode=history&output=json&category=tv&apikey=" + a.apiKey)
		slots := h["history"].(map[string]any)["slots"].([]any)
		if len(slots) != 1 {
			return false
		}
		storage = slots[0].(map[string]any)["storage"].(string)
		return true
	})

	// Replace owned video with a different file (same name, different content/identity).
	ownedFile := filepath.Join(storage, "Protected.S01E01.mkv")
	a.must(os.Remove(ownedFile))
	a.must(os.WriteFile(ownedFile, []byte("user-replaced-video-content"), 0600))

	// Request explicit delete with del_files=1: MUST refuse to delete the replaced file and warn!
	_ = a.sabGet("mode=history&name=delete&del_files=1&value=" + nzo + "&apikey=" + a.apiKey)
	a.eventually("replacement mismatch surfaces warning", func() bool {
		rep, _, _, _, err := a.daemon.buildDiskReport()
		if err != nil {
			return false
		}
		for _, o := range rep.Outputs {
			for _, it := range o.Items {
				if strings.Contains(it.Cleanup, "changed") || strings.Contains(it.Cleanup, "review") {
					return true
				}
			}
		}
		return false
	})

	// Stranger files and replaced file MUST all still exist completely intact!
	if a.read(strangerDL) != "do not touch dl" || a.read(strangerTV) != "do not touch tv" || a.read(ownedFile) != "user-replaced-video-content" {
		t.Fatal("NZBduck modified or deleted non-owned or replaced files")
	}
	// Disk report MUST report stranger paths as unknown.
	rep, warnings, _, _, err := a.daemon.buildDiskReport()
	a.must(err)
	rawRep, _ := json.Marshal(rep)
	if !strings.Contains(string(rawRep), "stranger.txt") || !strings.Contains(string(rawRep), "precious.mkv") {
		t.Fatalf("unknown paths missing from disk report: %s", rawRep)
	}
	hasUnknownWarn := false
	for _, w := range warnings {
		if w.Code == "unknown_paths" {
			hasUnknownWarn = true
		}
	}
	if !hasUnknownWarn {
		t.Fatalf("expected unknown_paths warning, got %+v", warnings)
	}
}

func TestAuditRunDaemonCleanShutdown(t *testing.T) {
	base := t.TempDir()
	statePath := filepath.Join(base, "state")
	if err := os.MkdirAll(statePath, 0700); err != nil {
		t.Fatal(err)
	}
	stateDir, err := openPrivate(statePath)
	if err != nil {
		t.Fatal(err)
	}
	defer stateDir.Close()
	db, err := openDB(statePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := migrate(db, nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	var out bytes.Buffer
	if err := runDaemon(ctx, db, stateDir, statePath, "127.0.0.1:0", &out); err != nil {
		t.Fatalf("runDaemon failed: %v", err)
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestDaemonListensOnEveryAddress serves loopback plus a bridge address that
// is not up yet, as docker0 can be when the user service starts first.
func TestDaemonListensOnEveryAddress(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(statePath, 0700); err != nil {
		t.Fatal(err)
	}
	stateDir, err := openPrivate(statePath)
	if err != nil {
		t.Fatal(err)
	}
	defer stateDir.Close()
	db, err := openDB(statePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := migrate(db, nil); err != nil {
		t.Fatal(err)
	}
	if validateConfig(config{Floor: 1, Listen: "127.0.0.1:8080,,192.0.2.1:8080"}) == nil {
		t.Fatal("accepted an empty listen entry")
	}
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	probe.Close()
	addrs := fmt.Sprintf("127.0.0.1:%d, 192.0.2.1:%d", port, port)
	if err := runDaemon(context.Background(), db, stateDir, statePath, addrs, io.Discard); err == nil {
		t.Fatal("listened beyond loopback before setup")
	}
	cfg, err := loadConfig(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Auth.SetupComplete = true
	if err := saveConfig(stateDir, cfg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var out syncBuffer
	done := make(chan error, 1)
	go func() { done <- runDaemon(ctx, db, stateDir, statePath, addrs, &out) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/api?mode=version", port))
		if err == nil {
			resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil || !strings.Contains(out.String(), fmt.Sprintf("192.0.2.1:%d", port)) {
		t.Fatalf("listeners %v: %s", err, out.String())
	}
}

func TestAuditPauseWithdrawnByResumeDoesNotStickHeld(t *testing.T) {
	a := newAPIEnv(t, false)
	vid := a.nntp.post("ResumeRace.S01E01.mkv", bytes.Repeat([]byte("R"), 4096), 4096)
	id, err := enqueueBytes(a.daemon.db, a.daemon.stateDir, "ResumeRace.S01E01.nzb", []byte("<nzb>"+vid+"</nzb>"), "tv", 0, "", false)
	a.must(err)

	var att int64
	a.must(a.daemon.db.QueryRow("SELECT attempt FROM jobs WHERE id=?", id).Scan(&att))
	// Simulate worker mid-download with pending pause that was withdrawn by resume().
	_, err = a.daemon.db.Exec("UPDATE jobs SET state='downloading', request='pause' WHERE id=?", id)
	a.must(err)
	a.must(resume(a.daemon.db, fmt.Sprintf("%d", id)))

	j := download{db: a.daemon.db, root: a.daemon.root, state: a.daemon.stateDir, id: id, attempt: att}
	a.must(j.settle(context.Canceled, "pause"))

	var state, reason string
	a.must(a.daemon.db.QueryRow("SELECT state, reason FROM jobs WHERE id=?", id).Scan(&state, &reason))
	if state != "waiting" {
		t.Fatalf("withdrawn pause left job in state=%q reason=%q, want waiting", state, reason)
	}

	// Verify concurrent discard request is not wiped when err == nil settles.
	_, err = a.daemon.db.Exec("UPDATE jobs SET state='verifying', request='discard' WHERE id=?", id)
	a.must(err)
	a.must(j.settle(nil, ""))
	var req string
	a.must(a.daemon.db.QueryRow("SELECT request FROM jobs WHERE id=?", id).Scan(&req))
	if req != "discard" {
		t.Fatalf("settle(nil, \"\") wiped concurrent discard request: got %q", req)
	}
}
