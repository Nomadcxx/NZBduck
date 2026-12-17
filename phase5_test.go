package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSystemdNotifyWatchdog(t *testing.T) {
	base := t.TempDir()
	sockPath := filepath.Join(base, "notify.sock")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sockPath, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	received := make(chan string, 32)
	go func() {
		buf := make([]byte, 512)
		for {
			n, err := conn.Read(buf)
			if err != nil {
				return
			}
			received <- string(buf[:n])
		}
	}()

	t.Setenv("NOTIFY_SOCKET", sockPath)
	t.Setenv("WATCHDOG_USEC", "160000") // 160ms -> ~80ms watchdog pings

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

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	var out bytes.Buffer
	go func() {
		done <- runDaemon(ctx, db, stateDir, statePath, "127.0.0.1:0", &out)
	}()

	gotReady := false
	gotWatchdog := false
	gotStopping := false
	deadline := time.After(5 * time.Second)
	for !gotReady || !gotWatchdog {
		select {
		case msg := <-received:
			if strings.Contains(msg, "READY=1") {
				gotReady = true
			}
			if strings.Contains(msg, "WATCHDOG=1") {
				gotWatchdog = true
			}
		case <-deadline:
			cancel()
			t.Fatalf("timed out waiting for READY/WATCHDOG (ready=%v watchdog=%v)", gotReady, gotWatchdog)
		}
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("daemon shutdown error: %v", err)
	}
	drainDeadline := time.After(2 * time.Second)
	for !gotStopping {
		select {
		case msg := <-received:
			if strings.Contains(msg, "STOPPING=1") {
				gotStopping = true
			}
		case <-drainDeadline:
			t.Fatal("missing STOPPING=1 sd_notify on shutdown")
		}
	}
}

func TestWorkerExpiredCapHold(t *testing.T) {
	a := newAPIEnv(t, true)
	// Submit 3 doomed disc-image releases for the same episode, then a 4th valid
	// video release for the same episode. The worker must cap-hold job 4 until
	// the failure window passes, then automatically dispatch and publish job 4.
	badISO := "<nzb>" + a.nntp.post("Bad.iso", []byte("iso"), 3) + "</nzb>"
	for i := 1; i <= 3; i++ {
		res := a.sabAddFile(a.apiKey, fmt.Sprintf("CapShow.S02E05.Release%d.nzb", i), "tv", "0", badISO)
		if res["status"] != true {
			t.Fatalf("add %d: %+v", i, res)
		}
	}
	a.eventually("3 failures recorded", func() bool {
		h := a.sabGet("mode=history&output=json&failed_only=1&apikey=" + a.apiKey)
		return len(h["history"].(map[string]any)["slots"].([]any)) == 3
	})

	goodVid := "<nzb>" + a.nntp.post("CapShow.S02E05.mkv", []byte("good-video"), 10) + "</nzb>"
	res4 := a.sabAddFile(a.apiKey, "CapShow.S02E05.Release4.nzb", "tv", "0", goodVid)
	if res4["status"] != true {
		t.Fatalf("add 4: %+v", res4)
	}
	nzo4 := res4["nzo_ids"].([]any)[0].(string)
	q := a.sabGet("mode=queue&output=json&category=tv&apikey=" + a.apiKey)
	slots := q["queue"].(map[string]any)["slots"].([]any)
	if len(slots) != 1 || slots[0].(map[string]any)["status"] != "Paused" {
		t.Fatalf("job 4 should be cap-held paused: %+v", slots)
	}
	// Verify zero bytes allocated for the cap-held job.
	if rep, _, _, _, err := a.daemon.buildDiskReport(); err != nil || rep.Allocated != 0 || rep.Reserved != 0 {
		t.Fatalf("cap-held job allocated disk: rep=%+v err=%v", rep, err)
	}

	// Expire the 24h window and verify the running worker automatically picks up job 4.
	_, err := a.daemon.db.Exec("UPDATE attempts SET ended_at=ended_at-90000 WHERE outcome='failed'")
	a.must(err)
	_, err = a.daemon.db.Exec("UPDATE jobs SET hold_until=unixepoch()-1 WHERE hold_until IS NOT NULL")
	a.must(err)
	a.daemon.wake()

	a.eventually("worker auto-dispatches after cap window expires", func() bool {
		h := a.sabGet("mode=history&output=json&category=tv&apikey=" + a.apiKey)
		for _, raw := range h["history"].(map[string]any)["slots"].([]any) {
			s := raw.(map[string]any)
			if s["nzo_id"] == nzo4 && s["status"] == "Completed" {
				return true
			}
		}
		return false
	})
}

func TestAcceptanceReplaysViaDaemon(t *testing.T) {
	a := newAPIEnv(t, true)

	// Replay A: Encrypted archive without password -> clear failure reason, zero retained bytes.
	dir := t.TempDir()
	a.must(os.WriteFile(filepath.Join(dir, "Secret.mkv"), []byte("secret-film"), 0600))
	a.tool(dir, "7z", "a", "-plockedpw", "-mhe=on", "enc.7z", "Secret.mkv")
	encData := []byte(a.read(filepath.Join(dir, "enc.7z")))
	addEnc := a.sabAddFile(a.apiKey, "Locked.Movie.2025.nzb", "movies", "0", "<nzb>"+a.nntp.post("enc.7z", encData, len(encData))+"</nzb>")
	encNZO := addEnc["nzo_ids"].([]any)[0].(string)
	a.eventually("encrypted archive fails cleanly", func() bool {
		h := a.sabGet("mode=history&output=json&failed_only=1&apikey=" + a.apiKey)
		for _, raw := range h["history"].(map[string]any)["slots"].([]any) {
			s := raw.(map[string]any)
			if s["nzo_id"] == encNZO && strings.Contains(strings.ToLower(s["fail_message"].(string)), "password") {
				return true
			}
		}
		return false
	})

	// Replay B: Disc image in tv -> rejected with clear reason, zero bytes retained.
	addISO := a.sabAddFile(a.apiKey, "DiscShow.S01E01.nzb", "tv", "0", "<nzb>"+a.nntp.post("Disc.iso", []byte("iso-payload"), 11)+"</nzb>")
	isoNZO := addISO["nzo_ids"].([]any)[0].(string)
	a.eventually("disc image fails cleanly", func() bool {
		h := a.sabGet("mode=history&output=json&failed_only=1&apikey=" + a.apiKey)
		for _, raw := range h["history"].(map[string]any)["slots"].([]any) {
			s := raw.(map[string]any)
			if s["nzo_id"] == isoNZO && strings.Contains(strings.ToLower(s["fail_message"].(string)), "disc image") {
				return true
			}
		}
		return false
	})

	// Replay C: Multi-episode pack + P2J absent (unclaimed kept intact, counted in disk & metrics)
	// then partial import keeps pack & sidecar, full import claims and removes sidecar!
	packNZB := "<nzb>" +
		a.nntp.post("Pack.S01E01.mkv", []byte("ep1-video"), 9) +
		a.nntp.post("Pack.S01E02.mkv", []byte("ep2-video"), 9) +
		a.nntp.post("Pack.S01E01.srt", []byte("ep1-sub"), 7) +
		"</nzb>"
	addPack := a.sabAddFile(a.apiKey, "Pack.S01.COMPLETE.nzb", "tv", "0", packNZB)
	packNZO := addPack["nzo_ids"].([]any)[0].(string)
	var packStorage string
	a.eventually("pack completes", func() bool {
		h := a.sabGet("mode=history&output=json&category=tv&apikey=" + a.apiKey)
		for _, raw := range h["history"].(map[string]any)["slots"].([]any) {
			s := raw.(map[string]any)
			if s["nzo_id"] == packNZO && s["status"] == "Completed" {
				packStorage = s["storage"].(string)
				return true
			}
		}
		return false
	})

	// With P2J absent, completed output stays intact and is counted in disk report.
	// Wait briefly for post-publish workspace disposal to record cleaned_at.
	var rep diskReport
	a.eventually("download root clean after publication", func() bool {
		var derr error
		rep, _, _, _, derr = a.daemon.buildDiskReport()
		return derr == nil && rep.Allocated == 0 && rep.Pending == 0 && rep.Unresolved == 0
	})
	foundPack := false
	for _, o := range rep.Outputs {
		if o.Category == "tv" && len(o.Items) == 1 && o.Allocated > 0 {
			foundPack = true
		}
	}
	if !foundPack {
		t.Fatalf("unclaimed pack missing from disk report: %+v", rep.Outputs)
	}

	// Partial import (move only ep1): ep2 and sidecar MUST remain untouched.
	a.must(os.Rename(filepath.Join(packStorage, "Pack.S01E01.mkv"), filepath.Join(a.base, "ep1.mkv")))
	time.Sleep(200 * time.Millisecond)
	if a.read(filepath.Join(packStorage, "Pack.S01E01.srt")) != "ep1-sub" || a.read(filepath.Join(packStorage, "Pack.S01E02.mkv")) != "ep2-video" {
		t.Fatal("partial pack import lost remaining files")
	}

	// Move final primary file (ep2): worker automatically cleans leftover sidecar and marks job claimed!
	a.must(os.Rename(filepath.Join(packStorage, "Pack.S01E02.mkv"), filepath.Join(a.base, "ep2.mkv")))
	a.eventually("pack claimed after last video moved", func() bool {
		_, err := os.Stat(packStorage)
		return os.IsNotExist(err)
	})
}

func TestDaemonDiskFilledByOtherProcess(t *testing.T) {
	if !inMountNamespace(t) {
		return
	}
	base := t.TempDir()
	workMount := mount(t, 4)
	dlRoot := filepath.Join(workMount, "root")
	e := newEnvAt(t, base, dlRoot)
	e.call("discard", "1")
	tvOut := filepath.Join(workMount, "tv")
	e.must(os.Mkdir(tvOut, 0700))
	e.call("bind", "tv", tvOut)

	stateDir, err := openPrivate(e.state)
	e.must(err)
	defer stateDir.Close()
	db, err := openDB(e.state)
	e.must(err)
	defer db.Close()
	root, err := openRoot(db, e.state, true)
	e.must(err)
	cfg, err := loadConfig(stateDir)
	e.must(err)
	hash, err := hashPassword("supersecretpass")
	e.must(err)
	cfg.Auth = authConfig{Username: "admin", PasswordHash: hash, SetupComplete: true}
	cfg.APIKey = "fullkey0123456789abcdef0123456789"
	cfg.NZBKey = "nzbkey0123456789abcdef0123456789a"
	e.must(saveConfig(stateDir, cfg))

	var logBuf bytes.Buffer
	d, err := newDaemon(db, stateDir, e.state, root, cfg, &logBuf)
	e.must(err)
	defer d.close()

	oldPoll, oldTidy, oldSpace := pollEvery, tidyEvery, spaceRetry
	pollEvery, tidyEvery, spaceRetry = 20*time.Millisecond, 80*time.Millisecond, 150*time.Millisecond
	defer func() { pollEvery, tidyEvery, spaceRetry = oldPoll, oldTidy, oldSpace }()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	d.workerRunning.Store(true)
	go func() {
		defer d.workerRunning.Store(false)
		r, c := d.snapshot()
		done <- serveManaged(ctx, db, r, stateDir, c, d.logs, d.tracker, d.workerSnapshot, d.wakeCh)
	}()
	defer func() {
		cancel()
		<-done
	}()

	// Competing writer pushes the 4 MiB tmpfs below the 1 MiB floor.
	fill := competingWriter(t, workMount)
	e.must(fill(512 << 10))

	vid := e.nntp.post("SpaceShow.S01E01.mkv", []byte("video-after-space-returns"), 25)
	_, err = enqueueBytes(db, stateDir, "SpaceShow.S01E01.nzb", []byte("<nzb>"+vid+"</nzb>"), "tv", 0, "", false)
	e.must(err)
	d.wake()

	// Wait until low-space pause warning is surfaced in both disk report and Prometheus metrics.
	e.eventually("low-space pause visible", func() bool {
		_, warnings, lowSpace, _, err := d.buildDiskReport()
		if err != nil || !lowSpace {
			return false
		}
		for _, w := range warnings {
			if w.Code == "low_space" {
				return true
			}
		}
		return false
	})

	// Confirm Prometheus exposes nzbduck_low_space_paused 1.
	srv := http.NewServeMux()
	srv.HandleFunc("/metrics", d.handleMetrics)
	req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1/metrics", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	rec := newResponseCapture()
	srv.ServeHTTP(rec, req)
	if !strings.Contains(rec.body.String(), "nzbduck_low_space_paused 1") {
		t.Fatalf("expected low_space metric = 1, got:\n%s", rec.body.String())
	}

	// Free space: worker resumes automatically and publishes the video!
	e.must(fill(4 << 20))
	e.eventually("worker auto-resumes and publishes", func() bool {
		items, err := d.listHistory("tv", "completed", false, nil)
		return err == nil && len(items) == 1 && e.read(filepath.Join(tvOut, "job-"+fmt.Sprint(items[0].ID), "SpaceShow.S01E01.mkv")) == "video-after-space-returns"
	})
}

type responseCapture struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func newResponseCapture() *responseCapture {
	return &responseCapture{header: http.Header{}, code: http.StatusOK}
}
func (r *responseCapture) Header() http.Header         { return r.header }
func (r *responseCapture) WriteHeader(code int)        { r.code = code }
func (r *responseCapture) Write(b []byte) (int, error) { return r.body.Write(b) }

func TestUpgradePopulatedAndRollbackGuard(t *testing.T) {
	base := t.TempDir()
	statePath := filepath.Join(base, "state")
	dlRoot := filepath.Join(base, "root")
	tvOut := filepath.Join(base, "tv")
	for _, p := range []string{statePath, dlRoot, tvOut} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
	}

	// Build a populated schema version 6 database (pre-Phase 3).
	dbPath := filepath.Join(statePath, "queue.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for v := range 6 {
		if _, err := db.Exec(migrations[v]); err != nil {
			t.Fatalf("migration %d: %v", v, err)
		}
	}
	if _, err := db.Exec("PRAGMA user_version=6"); err != nil {
		t.Fatal(err)
	}
	if err := bindRoot(db, statePath, dlRoot); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO jobs(id,name,state,files,articles,bytes,nzb,attempt,category,reason)
		VALUES(1,'Existing.S01E01.nzb','waiting',1,1,10,?,1,'tv','')`, sample)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO attempts(id,job) VALUES(1,1)`)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	// Backup before upgrade to simulate rollback snapshot.
	backupPath := filepath.Join(base, "queue.db.v6.bak")
	origBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backupPath, origBytes, 0600); err != nil {
		t.Fatal(err)
	}

	// Upgrade in place to latest version via normal CLI open.
	var out bytes.Buffer
	if err := run(statePath, []string{"queue"}, &out); err != nil {
		t.Fatalf("upgrade run failed: %v", err)
	}
	var job struct {
		ID       int64  `json:"id"`
		Name     string `json:"name"`
		Category string `json:"category"`
		State    string `json:"state"`
	}
	if err := json.Unmarshal(out.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	if job.ID != 1 || job.Name != "Existing.S01E01.nzb" || job.Category != "tv" || job.State != "waiting" {
		t.Fatalf("job lost or altered during upgrade: %+v", job)
	}

	// Simulate an older binary attempting to open a newer schema version: must refuse safely!
	db2, err := openDB(statePath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db2.Exec(fmt.Sprintf("PRAGMA user_version=%d", len(migrations)+1))
	if err != nil {
		t.Fatal(err)
	}
	db2.Close()
	if err := run(statePath, []string{"queue"}, io.Discard); err == nil || !strings.Contains(err.Error(), "newer NZBduck") {
		t.Fatalf("expected newer-schema refusal, got %v", err)
	}

	// Rollback restore from backup snapshot recovers cleanly.
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(dbPath + suffix)
	}
	if err := os.WriteFile(dbPath, origBytes, 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := run(statePath, []string{"queue"}, &out); err != nil {
		t.Fatalf("rollback restore failed: %v", err)
	}
	if !strings.Contains(out.String(), "Existing.S01E01.nzb") {
		t.Fatalf("job missing after rollback restore: %s", out.String())
	}
}
