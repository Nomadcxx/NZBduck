package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAuditSABMobileAndEdgeCases(t *testing.T) {
	a := newAPIEnv(t, false)

	// 1. Empty states must return JSON arrays [], never null.
	for _, q := range []string{
		"mode=queue&output=json&apikey=" + a.apiKey,
		"mode=history&output=json&apikey=" + a.apiKey,
		"mode=queue&name=delete&value=all&apikey=" + a.apiKey,
		"mode=history&name=delete&value=all&apikey=" + a.apiKey,
		"mode=history&name=delete&value=failed&apikey=" + a.apiKey,
	} {
		resp, err := http.Get(a.ts.URL + "/api?" + q)
		a.must(err)
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if strings.Contains(string(raw), `"slots":null`) || strings.Contains(string(raw), `"nzo_ids":null`) {
			t.Fatalf("GET /api?%s returned null array: %s", q, raw)
		}
	}

	// 2. Case-insensitive categories (TV, Movies, Default, *) + paging (start/limit=0) + search.
	r1 := a.sabAddFile(a.apiKey, "Alpha.Show.S01E01.nzb", "TV", "0", sample)
	r2 := a.sabAddFile(a.apiKey, "Beta.Show.S01E02.nzb", "tv", "0", sample)
	r3 := a.sabAddFile(a.apiKey, "Gamma.Movie.2025.nzb", "Movies", "0", sample)
	r4 := a.sabAddFile(a.apiKey, "Delta.Misc.nzb", "Default", "0", sample)
	for i, r := range []map[string]any{r1, r2, r3, r4} {
		if r["status"] != true {
			t.Fatalf("add %d failed: %+v", i+1, r)
		}
	}
	id1 := r1["nzo_ids"].([]any)[0].(string)
	id2 := r2["nzo_ids"].([]any)[0].(string)
	id4 := r4["nzo_ids"].([]any)[0].(string)

	// start=0&limit=0 returns all; start=1&limit=1 returns 1; start=99 returns empty [].
	qAll := a.sabGet("mode=queue&start=0&limit=0&category=*&apikey=" + a.apiKey)["queue"].(map[string]any)
	if len(qAll["slots"].([]any)) != 4 || qAll["noofslots"].(float64) != 4 {
		t.Fatalf("queue start=0 limit=0: %+v", qAll)
	}
	qPage := a.sabGet("mode=queue&start=1&limit=1&apikey=" + a.apiKey)["queue"].(map[string]any)
	if len(qPage["slots"].([]any)) != 1 {
		t.Fatalf("queue start=1 limit=1: %+v", qPage)
	}
	qPast := a.sabGet("mode=queue&start=99&limit=5&apikey=" + a.apiKey)["queue"].(map[string]any)
	if len(qPast["slots"].([]any)) != 0 {
		t.Fatalf("queue start=99: %+v", qPast)
	}
	qTV := a.sabGet("mode=queue&category=TV&apikey=" + a.apiKey)["queue"].(map[string]any)
	if len(qTV["slots"].([]any)) != 2 {
		t.Fatalf("case-insensitive category=TV filter: %+v", qTV)
	}
	qSearch := a.sabGet("mode=queue&search=beta&apikey=" + a.apiKey)["queue"].(map[string]any)
	if len(qSearch["slots"].([]any)) != 1 {
		t.Fatalf("queue search=beta: %+v", qSearch)
	}

	// 3. Top-level priority & rename aliases (nzb360/LunaSea) + comma-separated nzo_id ops!
	if r := a.sabGet("mode=priority&value=" + id1 + "," + id2 + "&value2=1&apikey=" + a.apiKey); r["status"] != true {
		t.Fatalf("top-level comma priority failed: %+v", r)
	}
	if r := a.sabGet("mode=change_cat&value=" + id1 + "," + id2 + "&value2=MOVIES&apikey=" + a.apiKey); r["status"] != true {
		t.Fatalf("comma change_cat failed: %+v", r)
	}
	qMov := a.sabGet("mode=queue&category=movies&apikey=" + a.apiKey)["queue"].(map[string]any)
	if len(qMov["slots"].([]any)) != 3 {
		t.Fatalf("expected 3 jobs in movies after comma change_cat, got %+v", qMov["slots"])
	}
	if r := a.sabGet("mode=rename&value=" + id4 + "&value2=Delta.Renamed&value3=pw123&apikey=" + a.apiKey); r["status"] != true {
		t.Fatalf("top-level rename failed: %+v", r)
	}
	if r := a.sabGet("mode=queue&name=pause&value=" + id1 + "," + id2 + "&apikey=" + a.apiKey); r["status"] != true {
		t.Fatalf("comma pause failed: %+v", r)
	}
	if r := a.sabGet("mode=queue&name=resume&value=" + id1 + "," + id2 + "&apikey=" + a.apiKey); r["status"] != true {
		t.Fatalf("comma resume failed: %+v", r)
	}

	// 4. pause_pp / resume_pp, status / fullstatus speedlimit alignment (MB/KB units), warnings clear.
	if r := a.sabGet("mode=pause_pp&apikey=" + a.apiKey); r["status"] != true {
		t.Fatalf("pause_pp: %+v", r)
	}
	if !getGlobalPausePP(a.daemon.db) {
		t.Fatal("pause_pp did not persist")
	}
	if r := a.sabGet("mode=resume_pp&apikey=" + a.apiKey); r["status"] != true {
		t.Fatalf("resume_pp: %+v", r)
	}
	if r := a.sabGet("mode=config&name=speedlimit&value=2MB&apikey=" + a.apiKey); r["status"] != true {
		t.Fatalf("speedlimit 2MB: %+v", r)
	}
	st := a.sabGet("mode=status&output=json&apikey=" + a.apiKey)["status"].(map[string]any)
	if st["speedlimit"] != "100" || st["speedlimit_abs"] != "2097152" {
		t.Fatalf("status speedlimit mismatch: %+v", st)
	}
	if r := a.sabGet("mode=warnings&name=clear&apikey=" + a.apiKey); r["status"] != true {
		t.Fatalf("warnings clear: %+v", r)
	}

	// 5. Malformed multipart uploads return clean SAB JSON errors without crashing or leaving partial rows.
	badReq, _ := http.NewRequest(http.MethodPost, a.ts.URL+"/api?mode=addfile&apikey="+a.apiKey, strings.NewReader("--broken-boundary-body"))
	badReq.Header.Set("Content-Type", "multipart/form-data; boundary=xyz")
	badResp, err := http.DefaultClient.Do(badReq)
	a.must(err)
	var badMap map[string]any
	a.must(json.NewDecoder(badResp.Body).Decode(&badMap))
	badResp.Body.Close()
	if badMap["status"] != false {
		t.Fatalf("malformed multipart should return status=false, got %+v", badMap)
	}

	// 6. Comma delete & value=all delete.
	if r := a.sabGet("mode=queue&name=delete&value=" + id1 + "," + id2 + "&apikey=" + a.apiKey); r["status"] != true {
		t.Fatalf("comma queue delete failed: %+v", r)
	}
	if r := a.sabGet("mode=queue&name=delete&value=all&apikey=" + a.apiKey); r["status"] != true {
		t.Fatalf("queue delete value=all failed: %+v", r)
	}
	qEmpty := a.sabGet("mode=queue&apikey=" + a.apiKey)["queue"].(map[string]any)
	if len(qEmpty["slots"].([]any)) != 0 {
		t.Fatalf("expected empty queue, got %+v", qEmpty["slots"])
	}

	// 7. Also verify /sabnzbd/api alias handles addurl & retry_all.
	nzbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(sample))
	}))
	defer nzbSrv.Close()
	a.must(a.daemon.updateConfig(func(c *config) error {
		c.AllowPrivateURLs = []string{"127.0.0.1"}
		return nil
	}))
	resp, err := http.Get(a.ts.URL + "/sabnzbd/api?mode=addurl&cat=TV&name=" + url.QueryEscape(nzbSrv.URL+"/dl.nzb") + "&apikey=" + a.nzbKey)
	a.must(err)
	var urlRes map[string]any
	a.must(json.NewDecoder(resp.Body).Decode(&urlRes))
	resp.Body.Close()
	if urlRes["status"] != true {
		t.Fatalf("/sabnzbd/api addurl failed: %+v", urlRes)
	}
	if r := a.sabGet("mode=retry_all&apikey=" + a.apiKey); r["status"] != true {
		t.Fatalf("retry_all failed: %+v", r)
	}
}

func TestAuditSABDelFilesZeroPreservesOutputAfterCleanupPass(t *testing.T) {
	a := newAPIEnv(t, true)
	vid := a.nntp.post("KeepOutput.S01E01.mkv", bytes.Repeat([]byte("K"), 64), 64)
	add := a.sabAddFile(a.apiKey, "KeepOutput.S01E01.nzb", "tv", "0", "<nzb>"+vid+"</nzb>")
	if add["status"] != true {
		t.Fatalf("addfile: %+v", add)
	}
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

	// Delete history row with del_files=0.
	del := a.sabGet("mode=history&name=delete&del_files=0&value=" + nzo + "&apikey=" + a.apiKey)
	if del["status"] != true {
		t.Fatalf("del_files=0 failed: %+v", del)
	}
	// Trigger cleanup explicitly and wait well past tidyEvery.
	a.daemon.wakeCleanup()
	time.Sleep(300 * time.Millisecond)

	// Database MUST NOT have marked cleanup intent, AND file on disk MUST survive!
	var cleanup string
	a.must(a.daemon.db.QueryRow("SELECT cleanup FROM publications ORDER BY attempt DESC LIMIT 1").Scan(&cleanup))
	if cleanup != "" {
		t.Fatalf("del_files=0 unexpectedly scheduled publication cleanup=%q", cleanup)
	}
	if _, err := os.Stat(filepath.Join(storage, "KeepOutput.S01E01.mkv")); err != nil {
		t.Fatalf("del_files=0 deleted published file after cleanup pass: %v", err)
	}
}
