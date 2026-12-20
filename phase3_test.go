package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type apiEnv struct {
	*env
	daemon  *daemon
	ts      *httptest.Server
	apiKey  string
	nzbKey  string
	tvOut   string
	movOut  string
	defOut  string
	stopSrv func()
}

func newAPIEnv(t *testing.T, withWorker bool) *apiEnv {
	t.Helper()
	e := newEnv(t)
	e.call("discard", "1")
	defOut := e.bind("default")
	tvOut := e.bind("tv")
	movOut := e.bind("movies")

	stateDir, err := openPrivate(e.state)
	e.must(err)
	t.Cleanup(func() { stateDir.Close() })

	db, err := openDB(e.state)
	e.must(err)
	t.Cleanup(func() { db.Close() })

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

	var logOut bytes.Buffer
	d, err := newDaemon(db, stateDir, e.state, root, cfg, &logOut)
	e.must(err)
	t.Cleanup(func() { d.close() })

	var cancel context.CancelFunc
	var done chan error
	if withWorker {
		oldPoll, oldTidy, oldSpace := pollEvery, tidyEvery, spaceRetry
		pollEvery, tidyEvery, spaceRetry = 20*time.Millisecond, 80*time.Millisecond, 200*time.Millisecond
		t.Cleanup(func() { pollEvery, tidyEvery, spaceRetry = oldPoll, oldTidy, oldSpace })
		var ctx context.Context
		ctx, cancel = context.WithCancel(context.Background())
		done = make(chan error, 1)
		d.workerRunning.Store(true)
		go func() {
			defer d.workerRunning.Store(false)
			r, c := d.snapshot()
			done <- serveManaged(ctx, db, r, stateDir, c, d.logs, d.tracker, d.workerSnapshot, d.wakeCh)
		}()
	}

	ts := httptest.NewServer(d.Handler())
	stopFn := func() {
		ts.Close()
		if cancel != nil {
			cancel()
			<-done
			cancel = nil
		}
	}
	t.Cleanup(stopFn)

	return &apiEnv{
		env:     e,
		daemon:  d,
		ts:      ts,
		apiKey:  cfg.APIKey,
		nzbKey:  cfg.NZBKey,
		tvOut:   tvOut,
		movOut:  movOut,
		defOut:  defOut,
		stopSrv: stopFn,
	}
}

func (a *apiEnv) sabGet(q string) map[string]any {
	a.t.Helper()
	resp, err := http.Get(a.ts.URL + "/api?" + q)
	a.must(err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	a.must(err)
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		a.t.Fatalf("GET /api?%s -> %q: %v", q, body, err)
	}
	return m
}

func (a *apiEnv) sabAddFile(key, filename, cat, priority, content string) map[string]any {
	a.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("name", filename)
	a.must(err)
	_, err = fw.Write([]byte(content))
	a.must(err)
	if cat != "" {
		a.must(mw.WriteField("cat", cat))
	}
	if priority != "" {
		a.must(mw.WriteField("priority", priority))
	}
	a.must(mw.Close())

	u := a.ts.URL + "/api?mode=addfile&output=json"
	if key != "" {
		u += "&apikey=" + url.QueryEscape(key)
	}
	resp, err := http.Post(u, mw.FormDataContentType(), &buf)
	a.must(err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	a.must(err)
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		a.t.Fatalf("addfile -> %q: %v", body, err)
	}
	return m
}

func TestSABAuthAndKeys(t *testing.T) {
	a := newAPIEnv(t, false)

	// version and auth work without an API key.
	v := a.sabGet("mode=version&output=json")
	if v["version"] != sabVersion {
		t.Fatalf("version %+v", v)
	}
	authResp := a.sabGet("mode=auth&output=json")
	if authResp["auth"] != "apikey" {
		t.Fatalf("auth %+v", authResp)
	}

	// Missing or invalid key fails on all protected modes.
	for _, mode := range []string{"queue", "history", "get_config", "fullstatus", "status", "warnings", "server_stats", "get_cats", "pause", "resume"} {
		for k, want := range map[string]string{"": "API Key Required", "wrongkey": "API Key Incorrect"} {
			r := a.sabGet("mode=" + mode + "&apikey=" + k)
			if r["status"] != false || r["error"] != want {
				t.Fatalf("mode=%s key=%q unexpectedly succeeded: %+v", mode, k, r)
			}
		}
	}

	// Add-only NZB key allows addfile, refuses queue/history/config/admin modes.
	addRes := a.sabAddFile(a.nzbKey, "Show.S01E01.nzb", "tv", "0", sample)
	if addRes["status"] != true {
		t.Fatalf("nzb_key addfile failed: %+v", addRes)
	}
	for _, mode := range []string{"queue", "history", "get_config", "fullstatus", "status", "server_stats", "warnings", "get_cats", "pause", "retry"} {
		r := a.sabGet("mode=" + mode + "&apikey=" + a.nzbKey)
		if r["status"] != false || r["error"] != "API Key Incorrect" {
			t.Fatalf("nzb_key should not access mode=%s: %+v", mode, r)
		}
	}
	// Reject queue delete with nzb_key too.
	r := a.sabGet("mode=queue&name=delete&value=all&apikey=" + a.nzbKey)
	if r["status"] != false {
		t.Fatalf("nzb_key deleted queue: %+v", r)
	}
}

func TestSABArrContract(t *testing.T) {
	a := newAPIEnv(t, true)

	// 1. version
	ver := a.sabGet("mode=version&output=json")
	if ver["version"] != "4.5.0" {
		t.Fatalf("version = %v", ver)
	}

	// 2. get_config (verify every Sonarr/Radarr connection test rule)
	cfgResp := a.sabGet("mode=get_config&output=json&apikey=" + a.apiKey)
	cfgMap := cfgResp["config"].(map[string]any)
	misc := cfgMap["misc"].(map[string]any)
	if misc["complete_dir"] == "" || misc["enable_tv_sorting"] != false || misc["enable_movie_sorting"] != false || misc["enable_date_sorting"] != false {
		t.Fatalf("bad misc config: %+v", misc)
	}
	if misc["history_retention_option"] != "all" || misc["pre_check"] != true {
		t.Fatalf("bad retention/precheck: %+v", misc)
	}
	if len(cfgMap["sorters"].([]any)) != 0 {
		t.Fatalf("sorters not empty: %+v", cfgMap["sorters"])
	}
	cats := cfgMap["categories"].([]any)
	foundTV := false
	for _, raw := range cats {
		c := raw.(map[string]any)
		dir := c["dir"].(string)
		if strings.HasSuffix(dir, "*") {
			t.Fatalf("category dir ends in *: %+v", c)
		}
		if c["name"] == "tv" && dir == a.tvOut {
			foundTV = true
		}
	}
	if !foundTV {
		t.Fatalf("tv category missing in get_config: %+v", cats)
	}

	// 3. fullstatus&skip_dashboard=1
	fs := a.sabGet("mode=fullstatus&skip_dashboard=1&output=json&apikey=" + a.apiKey)
	statusObj := fs["status"].(map[string]any)
	if statusObj["completedir"] != a.defOut {
		t.Fatalf("fullstatus completedir = %v, want %s", statusObj["completedir"], a.defOut)
	}

	// 4. addfile with embedded {{password}} secret and real video payload
	vid := a.nntp.post("Show.S01E01.mkv", []byte("episode-video-bytes"), 19)
	sub := a.nntp.post("Show.S01E01.srt", []byte("subtitle-bytes"), 14)
	nzbDoc := "<nzb>" + vid + sub + "</nzb>"
	add := a.sabAddFile(a.apiKey, "Show.S01E01.1080p {{topsecretpw}}.nzb", "tv", "1", nzbDoc)
	if add["status"] != true {
		t.Fatalf("addfile failed: %+v", add)
	}
	nzoID := add["nzo_ids"].([]any)[0].(string)
	if !strings.HasPrefix(nzoID, "SABnzbd_nzo_") {
		t.Fatalf("unexpected nzo_id %q", nzoID)
	}

	// Wait for completion and publication via worker.
	a.eventually("job completes via SAB history", func() bool {
		h := a.sabGet("mode=history&output=json&category=tv&apikey=" + a.apiKey)
		slots := h["history"].(map[string]any)["slots"].([]any)
		return len(slots) == 1 && slots[0].(map[string]any)["status"] == "Completed"
	})

	// 5. history contract & secret scrubbing
	h := a.sabGet("mode=history&output=json&start=0&limit=0&category=tv&apikey=" + a.apiKey)
	rawHist, _ := json.Marshal(h)
	if strings.Contains(string(rawHist), "topsecretpw") {
		t.Fatalf("password leaked into history response: %s", rawHist)
	}
	slot := h["history"].(map[string]any)["slots"].([]any)[0].(map[string]any)
	if slot["nzo_id"] != nzoID || slot["category"] != "tv" || slot["status"] != "Completed" || slot["fail_message"] != "" {
		t.Fatalf("unexpected history slot: %+v", slot)
	}
	if _, ok := slot["bytes"].(float64); !ok {
		t.Fatalf("bytes should be numeric: %T", slot["bytes"])
	}
	if _, ok := slot["download_time"].(float64); !ok {
		t.Fatalf("download_time should be numeric: %T", slot["download_time"])
	}
	storage := slot["storage"].(string)
	if !strings.HasPrefix(storage, a.tvOut+"/") || a.read(filepath.Join(storage, "Show.S01E01.mkv")) != "episode-video-bytes" {
		t.Fatalf("unexpected storage %q", storage)
	}

	// 6. history&name=delete with del_files=0 hides history, keeps unclaimed output intact.
	del0 := a.sabGet("mode=history&name=delete&del_files=0&value=" + nzoID + "&apikey=" + a.apiKey)
	if del0["status"] != true {
		t.Fatalf("history delete del_files=0: %+v", del0)
	}
	hAfter0 := a.sabGet("mode=history&output=json&apikey=" + a.apiKey)
	if len(hAfter0["history"].(map[string]any)["slots"].([]any)) != 0 {
		t.Fatalf("history row not hidden: %+v", hAfter0)
	}
	if a.read(filepath.Join(storage, "Show.S01E01.mkv")) != "episode-video-bytes" {
		t.Fatal("del_files=0 deleted published file")
	}

	// 7. Submit another job and test del_files=1 (explicit disposal) + queue delete + retry.
	add2 := a.sabAddFile(a.apiKey, "Movie.2024.1080p.nzb", "movies", "0", "<nzb>"+a.nntp.post("Movie.2024.mkv", []byte("film"), 4)+"</nzb>")
	nzo2 := add2["nzo_ids"].([]any)[0].(string)
	a.eventually("movie completes", func() bool {
		h := a.sabGet("mode=history&output=json&category=movies&apikey=" + a.apiKey)
		slots := h["history"].(map[string]any)["slots"].([]any)
		return len(slots) == 1 && slots[0].(map[string]any)["status"] == "Completed"
	})
	hMov := a.sabGet("mode=history&output=json&category=movies&apikey=" + a.apiKey)
	movStorage := hMov["history"].(map[string]any)["slots"].([]any)[0].(map[string]any)["storage"].(string)

	del1 := a.sabGet("mode=history&name=delete&del_files=1&value=" + nzo2 + "&apikey=" + a.apiKey)
	if del1["status"] != true {
		t.Fatalf("history delete del_files=1: %+v", del1)
	}
	a.eventually("del_files=1 cleans published directory", func() bool {
		_, err := os.Stat(movStorage)
		return os.IsNotExist(err)
	})

	// 8. Pause globally, add two jobs, verify queue contract, delete one via queue&name=delete.
	a.sabGet("mode=pause&apikey=" + a.apiKey)
	addQ1 := a.sabAddFile(a.apiKey, "Queued.S01E01 {{hidden}}.nzb", "tv", "0", nzbDoc)
	qID1 := addQ1["nzo_ids"].([]any)[0].(string)
	qResp := a.sabGet("mode=queue&output=json&start=0&limit=0&category=tv&apikey=" + a.apiKey)
	rawQ, _ := json.Marshal(qResp)
	if strings.Contains(string(rawQ), "hidden") {
		t.Fatalf("password leaked into queue: %s", rawQ)
	}
	qObj := qResp["queue"].(map[string]any)
	if qObj["paused"] != true || qObj["my_home"] != a.defOut {
		t.Fatalf("queue header: %+v", qObj)
	}
	qSlots := qObj["slots"].([]any)
	if len(qSlots) != 1 {
		t.Fatalf("expected 1 queue slot, got %+v", qSlots)
	}
	qs := qSlots[0].(map[string]any)
	if qs["nzo_id"] != qID1 || qs["cat"] != "tv" || qs["status"] != "Queued" || qs["timeleft"] != "0:00:00" || qs["priority"] != "Normal" {
		t.Fatalf("unexpected queue slot: %+v", qs)
	}
	qDel := a.sabGet("mode=queue&name=delete&del_files=1&value=" + qID1 + "&apikey=" + a.apiKey)
	if qDel["status"] != true {
		t.Fatalf("queue delete: %+v", qDel)
	}
	qAfterDel := a.sabGet("mode=queue&output=json&apikey=" + a.apiKey)
	if len(qAfterDel["queue"].(map[string]any)["slots"].([]any)) != 0 {
		t.Fatalf("queue not empty after delete: %+v", qAfterDel)
	}

	// 9. Failed job (disc image in tv category) -> retry + history delete with archive=0.
	a.sabGet("mode=resume&apikey=" + a.apiKey)
	badNZB := "<nzb>" + a.nntp.post("Disc.iso", []byte("iso-data"), 8) + "</nzb>"
	addBad := a.sabAddFile(a.apiKey, "Bad.Show.S01E05.nzb", "tv", "0", badNZB)
	badNZO := addBad["nzo_ids"].([]any)[0].(string)
	a.eventually("disc image fails", func() bool {
		h := a.sabGet("mode=history&output=json&failed_only=1&apikey=" + a.apiKey)
		slots := h["history"].(map[string]any)["slots"].([]any)
		return len(slots) == 1 && slots[0].(map[string]any)["nzo_id"] == badNZO
	})
	hFail := a.sabGet("mode=history&output=json&failed_only=1&apikey=" + a.apiKey)
	fSlot := hFail["history"].(map[string]any)["slots"].([]any)[0].(map[string]any)
	if fSlot["status"] != "Failed" || !strings.Contains(fSlot["fail_message"].(string), "disc image") {
		t.Fatalf("unexpected failed slot: %+v", fSlot)
	}
	a.sabGet("mode=pause&apikey=" + a.apiKey)
	ret := a.sabGet("mode=retry&value=" + badNZO + "&apikey=" + a.apiKey)
	if ret["status"] != true || ret["nzo_id"] != badNZO {
		t.Fatalf("retry failed: %+v", ret)
	}
	qRetry := a.sabGet("mode=queue&output=json&apikey=" + a.apiKey)
	if len(qRetry["queue"].(map[string]any)["slots"].([]any)) != 1 {
		t.Fatalf("retried job not in queue: %+v", qRetry)
	}
}

func TestSABExtraClientCalls(t *testing.T) {
	a := newAPIEnv(t, false)

	// Alias /sabnzbd/api works too.
	resp, err := http.Get(a.ts.URL + "/sabnzbd/api?mode=get_cats&output=json&apikey=" + a.apiKey)
	a.must(err)
	defer resp.Body.Close()
	var catsResp struct {
		Categories []string `json:"categories"`
	}
	a.must(json.NewDecoder(resp.Body).Decode(&catsResp))
	if len(catsResp.Categories) < 3 || catsResp.Categories[0] != "*" {
		t.Fatalf("get_cats: %+v", catsResp)
	}

	// Add three jobs and exercise switch, priority, pause/resume, change_cat, rename, get_files.
	r1 := a.sabAddFile(a.apiKey, "First.nzb", "tv", "0", sample)
	r2 := a.sabAddFile(a.apiKey, "Second.nzb", "tv", "0", sample)
	r3 := a.sabAddFile(a.apiKey, "Third.nzb", "tv", "0", sample)
	id1 := r1["nzo_ids"].([]any)[0].(string)
	id2 := r2["nzo_ids"].([]any)[0].(string)
	id3 := r3["nzo_ids"].([]any)[0].(string)

	// Move job 3 to index 0 via switch.
	sw := a.sabGet("mode=queue&name=switch&value=" + id3 + "&value2=0&apikey=" + a.apiKey)
	if sw["status"] != true {
		t.Fatalf("switch failed: %+v", sw)
	}
	q := a.sabGet("mode=queue&output=json&apikey=" + a.apiKey)
	slots := q["queue"].(map[string]any)["slots"].([]any)
	if slots[0].(map[string]any)["nzo_id"] != id3 {
		t.Fatalf("expected %s at index 0, got %+v", id3, slots)
	}

	// Move job 2 onto job 3 via top-level switch with nzo_id target.
	sw2 := a.sabGet("mode=switch&value=" + id2 + "&value2=" + id3 + "&apikey=" + a.apiKey)
	if sw2["status"] != true {
		t.Fatalf("top-level switch failed: %+v", sw2)
	}
	q = a.sabGet("mode=queue&output=json&apikey=" + a.apiKey)
	slots = q["queue"].(map[string]any)["slots"].([]any)
	if slots[0].(map[string]any)["nzo_id"] != id2 {
		t.Fatalf("expected %s at index 0 after target switch, got %+v", id2, slots)
	}

	// Change category, priority, pause, resume, rename, get_files.
	if r := a.sabGet("mode=change_cat&value=" + id1 + "&value2=movies&apikey=" + a.apiKey); r["status"] != true {
		t.Fatalf("change_cat: %+v", r)
	}
	if r := a.sabGet("mode=queue&name=priority&value=" + id1 + "&value2=1&apikey=" + a.apiKey); r["status"] != true {
		t.Fatalf("priority: %+v", r)
	}
	if r := a.sabGet("mode=queue&name=pause&value=" + id1 + "&apikey=" + a.apiKey); r["status"] != true {
		t.Fatalf("pause: %+v", r)
	}
	if r := a.sabGet("mode=queue&name=resume&value=" + id1 + "&apikey=" + a.apiKey); r["status"] != true {
		t.Fatalf("resume: %+v", r)
	}
	if r := a.sabGet("mode=queue&name=rename&value=" + id1 + "&value2=Renamed.Release&apikey=" + a.apiKey); r["status"] != true {
		t.Fatalf("rename: %+v", r)
	}
	files := a.sabGet("mode=get_files&value=" + id1 + "&apikey=" + a.apiKey)
	if len(files["files"].([]any)) != 2 {
		t.Fatalf("get_files: %+v", files)
	}

	// Timed pause, speedlimit, warnings, server_stats.
	if r := a.sabGet("mode=config&name=set_pause&value=5&apikey=" + a.apiKey); r["status"] != true {
		t.Fatalf("set_pause: %+v", r)
	}
	q = a.sabGet("mode=queue&output=json&apikey=" + a.apiKey)
	if q["queue"].(map[string]any)["paused"] != true || q["queue"].(map[string]any)["pause_int"] == "0" {
		t.Fatalf("timed pause not reflected: %+v", q["queue"])
	}
	if r := a.sabGet("mode=config&name=speedlimit&value=500K&apikey=" + a.apiKey); r["status"] != true {
		t.Fatalf("speedlimit: %+v", r)
	}
	_, cfg := a.daemon.snapshot()
	if cfg.RateLimit != 500*1024 {
		t.Fatalf("rate limit = %d, want %d", cfg.RateLimit, 500*1024)
	}
	w := a.sabGet("mode=warnings&output=json&apikey=" + a.apiKey)
	if _, ok := w["warnings"].([]any); !ok {
		t.Fatalf("warnings: %+v", w)
	}
	ss := a.sabGet("mode=server_stats&output=json&apikey=" + a.apiKey)
	if _, ok := ss["servers"].(map[string]any); !ok {
		t.Fatalf("server_stats: %+v", ss)
	}

	// Parity with SABnzbd 5.2 for calls that clients make.
	if r := a.sabGet("mode=get_scripts&apikey=" + a.apiKey); fmt.Sprint(r["scripts"]) != "[None]" {
		t.Fatalf("get_scripts: %+v", r)
	}
	servers := a.sabGet("mode=get_config&section=servers&apikey=" + a.apiKey)["config"].(map[string]any)["servers"].([]any)
	if srv := servers[0].(map[string]any); len(servers) != 1 || srv["port"].(float64) == 0 || srv["ssl"] != 0.0 || srv["enable"] != 1.0 {
		t.Fatalf("get_config servers: %+v", servers)
	}
	if r := a.sabGet("mode=get_config&section=misc&keyword=pre_check&apikey=" + a.apiKey); fmt.Sprint(r) != "map[config:map[misc:map[pre_check:true]]]" {
		t.Fatalf("get_config keyword: %+v", r)
	}
	if r := a.sabGet("mode=get_config&section=misc&keyword=nope&apikey=" + a.apiKey); fmt.Sprint(r) != "map[config:map[]]" {
		t.Fatalf("get_config unknown keyword: %+v", r)
	}
	a.sabGet("mode=pause_pp&apikey=" + a.apiKey)
	if q := a.sabGet("mode=queue&apikey=" + a.apiKey)["queue"].(map[string]any); q["paused_all"] != true {
		t.Fatalf("paused_all: %+v", q)
	}
	h := a.sabGet("mode=history&apikey=" + a.apiKey)["history"].(map[string]any)
	if r := a.sabGet(fmt.Sprintf("mode=history&last_history_update=%.0f&apikey=%s", h["last_history_update"], a.apiKey)); r["history"] != false {
		t.Fatalf("unchanged history resent: %+v", r)
	}
	for q, want := range map[string]any{
		"mode=change_opts&value2=3&value=" + id1:                 true,
		"mode=queue&name=change_opts&value2=3&value=" + id1:      true,
		"mode=change_opts&value2=3&value=SABnzbd_nzo_999":        false,
		"mode=change_opts&value2=1&value=" + id1:                 true,
		"mode=change_opts&value2=7&value=" + id1:                 false,
		"mode=change_script&value2=None&value=" + id1:            true,
		"mode=change_script&value2=notify.py&value=" + id1:       false,
		"mode=queue&name=change_script&value2=x.sh&value=" + id1: false,
	} {
		if r := a.sabGet(q + "&apikey=" + a.apiKey); r["status"] != want {
			t.Fatalf("%s: %+v", q, r)
		}
	}
}

func TestURLIntakeSSRF(t *testing.T) {
	a := newAPIEnv(t, false)

	// Serve a valid gzip NZB and an oversized response on loopback.
	nzbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok.nzb":
			w.Header().Set("Content-Disposition", `attachment; filename="Fetched.Show.S01E01.nzb"`)
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			_, _ = gz.Write([]byte(sample))
			_ = gz.Close()
		case "/redirect-meta":
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
		case "/redirect-file":
			http.Redirect(w, r, "file:///etc/passwd", http.StatusFound)
		case "/bomb.nzb":
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			chunk := bytes.Repeat([]byte("A"), 1<<20)
			for range 34 {
				_, _ = gz.Write(chunk)
			}
			_ = gz.Close()
		}
	}))
	defer nzbSrv.Close()

	// By default, loopback & private addresses and non-HTTP schemes are blocked.
	for _, blocked := range []string{
		"file:///etc/passwd",
		"ftp://example.com/a.nzb",
		nzbSrv.URL + "/ok.nzb",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/test.nzb",
		"http://192.168.1.1/test.nzb",
		"http://[::1]:8080/test.nzb",
	} {
		res := a.sabGet("mode=addurl&name=" + url.QueryEscape(blocked) + "&apikey=" + a.nzbKey)
		if res["status"] != false {
			t.Fatalf("blocked URL %q unexpectedly succeeded: %+v", blocked, res)
		}
	}

	// Explicitly allow loopback (e.g. local Prowlarr), still block metadata/file redirects & gzip bombs.
	a.must(a.daemon.updateConfig(func(c *config) error {
		c.AllowPrivateURLs = []string{"127.0.0.1"}
		return nil
	}))
	okRes := a.sabGet("mode=addurl&cat=tv&name=" + url.QueryEscape(nzbSrv.URL+"/ok.nzb") + "&apikey=" + a.nzbKey)
	if okRes["status"] != true {
		t.Fatalf("allowed addurl failed: %+v", okRes)
	}
	for _, badPath := range []string{"/redirect-meta", "/redirect-file", "/bomb.nzb"} {
		res := a.sabGet("mode=addurl&name=" + url.QueryEscape(nzbSrv.URL+badPath) + "&apikey=" + a.nzbKey)
		if res["status"] != false {
			t.Fatalf("expected failure for %s, got %+v", badPath, res)
		}
	}
}

func TestWatchFolder(t *testing.T) {
	a := newAPIEnv(t, false)
	watchDir := filepath.Join(a.base, "watch")
	a.must(os.MkdirAll(filepath.Join(watchDir, "tv"), 0700))

	goodRoot := filepath.Join(watchDir, "RootJob.nzb")
	goodTV := filepath.Join(watchDir, "tv", "Show.S01E01.nzb")
	badNZB := filepath.Join(watchDir, "broken.nzb")
	otherTxt := filepath.Join(watchDir, "notes.txt")
	target := filepath.Join(a.base, "outside.nzb")
	linkNZB := filepath.Join(watchDir, "symlink.nzb")

	a.must(os.WriteFile(goodRoot, []byte(sample), 0600))
	a.must(os.WriteFile(goodTV, []byte(sample), 0600))
	a.must(os.WriteFile(badNZB, []byte("<nzb>broken"), 0600))
	a.must(os.WriteFile(otherTxt, []byte("keep me"), 0600))
	a.must(os.WriteFile(target, []byte(sample), 0600))
	a.must(os.Symlink(target, linkNZB))

	a.must(a.daemon.updateConfig(func(c *config) error {
		c.WatchDir = watchDir
		c.WatchCategory = "default"
		return nil
	}))
	_, cfg := a.daemon.snapshot()
	rejected := watchRejects{}
	a.must(scanWatchDir(a.daemon.db, a.daemon.stateDir, cfg, nil, rejected))

	// Valid NZBs are committed and consumed.
	if _, err := os.Stat(goodRoot); !os.IsNotExist(err) {
		t.Fatalf("goodRoot not consumed: %v", err)
	}
	if _, err := os.Stat(goodTV); !os.IsNotExist(err) {
		t.Fatalf("goodTV not consumed: %v", err)
	}
	// Invalid NZB, non-NZB file and symlink stay untouched.
	for _, keep := range []string{badNZB, otherTxt, linkNZB, target} {
		if _, err := os.Lstat(keep); err != nil {
			t.Fatalf("should not delete %s: %v", keep, err)
		}
	}
	items, err := a.daemon.listQueue("")
	a.must(err)
	if len(items) != 2 {
		t.Fatalf("expected 2 watched jobs, got %+v", items)
	}
	cats := map[string]bool{}
	for _, it := range items {
		cats[it.Category] = true
	}
	if !cats["default"] || !cats["tv"] {
		t.Fatalf("unexpected watch categories: %+v", items)
	}
}

func TestSABIniImport(t *testing.T) {
	const ini = `
[misc]
api_key = sabfullkey123456
nzb_key = sabnzbkey654321
pre_check = 0
bandwidth_max = 25M
download_dir = /old/sab/incomplete
complete_dir = /old/sab/complete

[servers]
[[primary.usenet.example]]
name = Primary
host = news.primary.example
port = 563
username = alice
password = secretpass
connections = 12
ssl = 1
priority = 0
enable = 1
retention = 3500
[[backup.usenet.example]]
name = BackupBlock
host = news.backup.example
port = 563
username = bob
password = blockpass
connections = 4
ssl = 1
priority = 1
optional = 1
enable = 1

[categories]
[[*]]
name = *
dir = /old/sab/default
priority = 0
[[tv]]
name = tv
dir = /old/sab/tv
priority = 1
[[movies]]
name = movies
dir = /old/sab/movies
priority = -1
`
	parsed, err := parseSABIni(ini)
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed.Servers) != 2 || parsed.Servers[0].Backup || !parsed.Servers[1].Backup || parsed.Servers[0].Address != "news.primary.example:563" {
		t.Fatalf("parsed servers: %+v", parsed.Servers)
	}
	if !parsed.HasAPIKey || !parsed.HasNZBKey || parsed.Precheck == nil || *parsed.Precheck {
		t.Fatalf("parsed misc: %+v", parsed)
	}
	if len(parsed.Warnings) < 4 {
		t.Fatalf("expected directory ignore warnings, got %+v", parsed.Warnings)
	}
	// JSON preview must NEVER contain server passwords or API keys.
	rawPreview, _ := json.Marshal(parsed)
	for _, secret := range []string{"secretpass", "blockpass", "sabfullkey123456", "sabnzbkey654321"} {
		if strings.Contains(string(rawPreview), secret) {
			t.Fatalf("secret %q leaked into SAB import preview", secret)
		}
	}

	e := newEnv(t)
	iniPath := filepath.Join(e.base, "sabnzbd.ini")
	e.must(os.WriteFile(iniPath, []byte(ini), 0600))
	out := e.call("import-sab", iniPath, "--import-keys")
	if !strings.Contains(out, "imported 2 server(s)") || !strings.Contains(out, "Ignored SAB") {
		t.Fatalf("unexpected CLI import output: %s", out)
	}
	stateDir, err := openPrivate(e.state)
	e.must(err)
	defer stateDir.Close()
	cfg, err := loadConfig(stateDir)
	e.must(err)
	if cfg.APIKey != "sabfullkey123456" || cfg.NZBKey != "sabnzbkey654321" || len(cfg.Servers) != 3 {
		t.Fatalf("imported config unexpected: api=%s servers=%d", cfg.APIKey, len(cfg.Servers))
	}
	// Verify SAB directories were NEVER adopted into roots table!
	var adopted int
	e.must(e.db().QueryRow("SELECT count(*) FROM roots WHERE path LIKE '/old/sab%'").Scan(&adopted))
	if adopted != 0 {
		t.Fatalf("SAB directories were adopted!")
	}
}

func TestNativeAPIAuthSetupAndCSRF(t *testing.T) {
	base := t.TempDir()
	statePath := filepath.Join(base, "state")
	dlRoot := filepath.Join(base, "work")
	tvRoot := filepath.Join(base, "tv")
	for _, p := range []string{statePath, dlRoot, tvRoot} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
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
	cfg, err := loadConfig(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	var logBuf bytes.Buffer
	d, err := newDaemon(db, stateDir, statePath, nil, cfg, &logBuf)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	ts := httptest.NewServer(d.Handler())
	defer ts.Close()

	// Before setup: protected endpoints reject; auth/status reports setup_complete=false.
	resp, err := http.Get(ts.URL + "/api/v1/queue")
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("queue before setup: status=%v err=%v", resp, err)
	}
	resp.Body.Close()

	// Complete first-run setup from localhost.
	setupBody, _ := json.Marshal(map[string]any{
		"username":      "operator",
		"password":      "correct-horse-battery",
		"listen":        "0.0.0.0:8080",
		"download_root": dlRoot,
		"floor_bytes":   2 << 20,
		"categories":    []map[string]string{{"name": "tv", "path": tvRoot}},
	})
	resp, err = http.Post(ts.URL+"/api/v1/setup", "application/json", bytes.NewReader(setupBody))
	if err != nil || resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("setup failed: %d %s %v", resp.StatusCode, body, err)
	}
	var setupRes struct {
		Username        string `json:"username"`
		CSRFToken       string `json:"csrf_token"`
		APIKey          string `json:"api_key"`
		NZBKey          string `json:"nzb_key"`
		RestartRequired bool   `json:"restart_required"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&setupRes); err != nil {
		t.Fatal(err)
	}
	cookies := resp.Cookies()
	resp.Body.Close()
	if setupRes.Username != "operator" || setupRes.CSRFToken == "" || setupRes.APIKey == "" || !setupRes.RestartRequired {
		t.Fatalf("unexpected setup result: %+v", setupRes)
	}

	// Second setup call must be rejected.
	resp, _ = http.Post(ts.URL+"/api/v1/setup", "application/json", bytes.NewReader(setupBody))
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("second setup returned %d", resp.StatusCode)
	}
	resp.Body.Close()

	// Mutating request with cookie but NO CSRF header must return 403.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/queue/pause", strings.NewReader("{}"))
	for _, c := range cookies {
		req.AddCookie(c)
	}
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("missing CSRF should return 403, got %d %v", resp.StatusCode, err)
	}
	resp.Body.Close()

	// With valid CSRF header, mutation succeeds.
	req, _ = http.NewRequest(http.MethodPost, ts.URL+"/api/v1/queue/pause", strings.NewReader("{}"))
	for _, c := range cookies {
		req.AddCookie(c)
	}
	req.Header.Set("X-CSRF-Token", setupRes.CSRFToken)
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("valid CSRF pause failed: %d %v", resp.StatusCode, err)
	}
	resp.Body.Close()

	// Disk, settings, servers test, keys regenerate, logs all succeed with session.
	nntp := serveNNTP(t)
	testBody, _ := json.Marshal(map[string]any{
		"address":   nntp.addr,
		"plaintext": true,
	})
	req, _ = http.NewRequest(http.MethodPost, ts.URL+"/api/v1/servers/test", bytes.NewReader(testBody))
	for _, c := range cookies {
		req.AddCookie(c)
	}
	req.Header.Set("X-CSRF-Token", setupRes.CSRFToken)
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("server test failed: %v", err)
	}
	var testRes struct {
		OK bool `json:"ok"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&testRes)
	resp.Body.Close()
	if !testRes.OK {
		t.Fatal("server connection test returned ok=false against mock NNTP")
	}

	// Keys regeneration updates key and invalidates old key.
	req, _ = http.NewRequest(http.MethodPost, ts.URL+"/api/v1/keys/regenerate", strings.NewReader(`{"which":"api"}`))
	for _, c := range cookies {
		req.AddCookie(c)
	}
	req.Header.Set("X-CSRF-Token", setupRes.CSRFToken)
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("regenerate keys failed: %d %v", resp.StatusCode, err)
	}
	var keyRes struct {
		APIKey string `json:"api_key"`
		NZBKey string `json:"nzb_key"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&keyRes)
	resp.Body.Close()
	if keyRes.APIKey == setupRes.APIKey || keyRes.NZBKey != setupRes.NZBKey {
		t.Fatalf("key regeneration mismatch: old=%s new=%+v", setupRes.APIKey, keyRes)
	}

	// Check logs never leak secrets even if logged.
	fmt.Fprintf(d.logs, "debug %s %s file {{mysecret}}.nzb\n", keyRes.APIKey, keyRes.NZBKey)
	for _, entry := range d.logs.list(10, "") {
		for _, sec := range []string{keyRes.APIKey, keyRes.NZBKey, "mysecret"} {
			if strings.Contains(entry.Message, sec) {
				t.Fatalf("secret %q leaked in log entry: %+v", sec, entry)
			}
		}
	}
}

func TestProviderImport(t *testing.T) {
	a := newAPIEnv(t, false)
	_, port, _ := strings.Cut(a.nntp.addr, ":")
	conf := "Server1.Host=127.0.0.1\nServer1.Port=" + port + `
Server1.Encryption=no
Server2.Host=news.example.org
Server2.Active=no
Server2.Name=Block
Server2.Encryption=yes
Server2.Username=user
Server2.Password=private=value
Server2.Connections=600
Server2.Level=2
ControlPassword=ignored-control
Category1.Name=Audio
Category1.DestDir=/existing/audio
`
	post := func(action string, params map[string]any, code int) string {
		t.Helper()
		params["content"] = conf
		body, err := json.Marshal(params)
		a.must(err)
		req, err := http.NewRequest("POST", a.ts.URL+"/api/v1/import/nzbget/"+action, bytes.NewReader(body))
		a.must(err)
		req.Header.Set("X-Api-Key", a.apiKey)
		resp, err := http.DefaultClient.Do(req)
		a.must(err)
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		a.must(err)
		s := string(raw)
		if resp.StatusCode != code || strings.Contains(s, "private=value") || strings.Contains(s, "ignored-control") || strings.Contains(s, "/existing/audio") {
			t.Fatalf("unexpected %s response (%d)", action, resp.StatusCode)
		}
		return s
	}
	if !strings.Contains(post("preview", map[string]any{}, 200), `"name":"audio"`) ||
		!strings.Contains(post("test", map[string]any{"server": 0}, 200), `"ok":true`) {
		t.Fatal("missing category or failed connection probe")
	}
	post("test", map[string]any{"server": -1}, 400)
	post("test", map[string]any{}, 400)
	_, before := a.daemon.snapshot()
	if len(before.Servers) != 1 {
		t.Fatal("preview changed providers")
	}
	a.must(a.daemon.updateConfig(func(c *config) error {
		c.Categories = map[string]policy{"audio": {Priority: 1}}
		return nil
	}))
	post("apply", map[string]any{"import_servers": true, "replace_servers": true, "import_categories": true, "import_api_key": true}, 200)
	_, cfg := a.daemon.snapshot()
	if cfg.Categories["audio"].Priority != 1 {
		t.Fatal("NZBGet import reset an existing category priority")
	}
	if !strings.Contains(post("apply", map[string]any{"import_servers": true}, 200), `"skipped":2`) {
		t.Fatal("reimport did not skip configured providers")
	}
	if _, again := a.daemon.snapshot(); len(again.Servers) != 2 {
		t.Fatal("reimport duplicated providers")
	}
	if len(cfg.Servers) != 2 || cfg.APIKey != a.apiKey || !cfg.Servers[0].Plaintext {
		t.Fatal("wrong imported settings")
	}
	s := cfg.Servers[1]
	if s.Address != "news.example.org:563" || !s.Backup || s.isEnabled() || s.Connections != maxConnections || s.Password != "private=value" || s.Plaintext {
		t.Fatal("wrong backup provider")
	}
	if _, ok := cfg.Categories["audio"]; !ok {
		t.Fatal("category not imported")
	}
	conf = "Category1.Name=books"
	post("apply", map[string]any{"import_servers": true, "replace_servers": true}, 200)
	_, cfg = a.daemon.snapshot()
	if len(cfg.Servers) != 2 {
		t.Fatal("empty import erased existing providers")
	}
	for _, bad := range []string{"1.Host=localhost", "Server1.Host=h\nServer1.Port=0", "Server1.Host=h\nServer1.Level=wrong", "Server1.Host=h\nServer1.Connections=-1",
		"Server1.Host=h\nServer1.Encryption=maybe", "Server1.Host=h\nServer1.Active=sometimes"} {
		if _, err := parseNZBGet(bad); err == nil {
			t.Fatal("accepted invalid configuration")
		}
	}
	forced, err := parseNZBGet("Server1.Host=h\nServer1.Username=u\nServer1.Password=p")
	if err != nil || forced.Servers[0].Address != "h:563" || forced.Servers[0].Plaintext {
		t.Fatalf("credentials without encryption: %+v %v", forced.Servers, err)
	}
	sab, err := parseSABIni("[servers]\n[[test]]\nhost = news.example.org\nusername = user\npassword = !!!encoded!!!612362\n")
	a.must(err)
	if sab.Servers[0].Password != "a#b" {
		t.Fatal("encoded password lost")
	}
}

func TestRebind(t *testing.T) {
	a := newAPIEnv(t, false)
	d := a.daemon
	work := t.TempDir()
	outputs := map[string]string{"tv": t.TempDir(), "movies": t.TempDir(), "default": t.TempDir()}
	for _, path := range []string{work, outputs["tv"], outputs["movies"], outputs["default"]} {
		a.must(os.Chmod(path, 0700))
	}
	refuse := func(why string) {
		t.Helper()
		if err := d.rebind(work, outputs); err == nil {
			t.Fatalf("accepted %s", why)
		}
		a.must(checkRoot(d.db, d.root))
	}
	sql := func(q string) {
		t.Helper()
		_, err := d.db.Exec(q)
		a.must(err)
	}
	refuse("running queue")
	a.must(setGlobalPause(d.db, true, 0))
	sql("UPDATE jobs SET state='held'")
	refuse("held job")
	sql("UPDATE jobs SET state='discarded'; UPDATE attempts SET cleaned_at=NULL,cleanup_reason=NULL,workspace='attempt-1'")
	refuse("unresolved workspace")
	sql("UPDATE attempts SET workspace='',cleanup_reason='discarded'")
	refuse("pending disposal")
	sql("UPDATE attempts SET cleaned_at=unixepoch(); INSERT INTO publications(attempt,stage,target,published) VALUES(1,'test','example',unixepoch())")
	refuse("unclaimed output")
	sql("UPDATE publications SET claimed=unixepoch(); UPDATE jobs SET state='claimed',hidden=0")
	for _, path := range []string{a.root, a.tvOut, work, outputs["tv"]} {
		f := filepath.Join(path, "unknown")
		a.must(os.WriteFile(f, []byte("untouched"), 0600))
		refuse("nonempty " + path)
		if _, err := os.Lstat(filepath.Join(work, marker)); !os.IsNotExist(err) {
			t.Fatal("wrote markers before validating all destinations")
		}
		if a.read(f) != "untouched" {
			t.Fatal("changed unknown file")
		}
		a.must(os.Remove(f))
	}
	a.must(os.WriteFile(filepath.Join(work, marker), []byte("foreign"), 0600))
	refuse("foreign marker")
	a.must(os.Remove(filepath.Join(work, marker)))
	old := outputs["tv"]
	outputs["tv"] = work
	refuse("overlap")
	outputs["tv"] = old
	for _, point := range []string{"rebind-intent", "rebind-marker"} {
		t.Run(point, func(t *testing.T) {
			hit := false
			inject(t, func(name string) error {
				if name == point {
					hit = true
					return io.ErrUnexpectedEOF
				}
				return nil
			})
			if err := d.rebind(work, outputs); err != io.ErrUnexpectedEOF || !hit {
				t.Fatalf("interruption: %v", err)
			}
			a.must(checkRoot(d.db, d.root))
			if d.completeDirPath() != a.defOut {
				t.Fatal("partial move")
			}
		})
	}
	data, err := json.Marshal(map[string]any{"work": work, "outputs": outputs})
	a.must(err)
	for _, key := range []string{a.nzbKey, a.apiKey} {
		req, err := http.NewRequest("POST", a.ts.URL+"/api/v1/settings/rebind", bytes.NewReader(data))
		a.must(err)
		req.Header.Set("X-Api-Key", key)
		res, err := http.DefaultClient.Do(req)
		a.must(err)
		res.Body.Close()
		if (res.StatusCode == 200) != (key == a.apiKey) {
			t.Fatalf("rebind status %d", res.StatusCode)
		}
	}
	if checkRoot(d.db, d.root) == nil {
		t.Fatal("old worker still eligible")
	}
	d.close()
	root, err := openRoot(d.db, a.state, true)
	a.must(err)
	defer root.Close()
	if root.Name() != work {
		t.Fatal("wrong work root")
	}
	cfg := config{}
	defer cfg.closeRoots()
	a.must(cfg.openDestinations(d.db, true))
	for cat, path := range outputs {
		_, out, err := cfg.roots[cat].dirs(root)
		a.must(err)
		if out.Name() != path {
			t.Fatal("wrong output root")
		}
	}
	hist, err := d.listHistory("", "", false, nil)
	a.must(err)
	if len(hist) != 1 || hist[0].Storage != filepath.Join(a.defOut, "example") {
		t.Fatal("changed history")
	}
}
