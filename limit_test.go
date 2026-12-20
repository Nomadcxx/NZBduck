package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestMediaKey(t *testing.T) {
	for name, want := range map[string]string{
		"Show.Name.S01E02.1080p.WEB-DL.DDP5.1-GRP.nzb":   "tv:show name:s01e02",
		"show name s1e2 720p {{secret}}.nzb":             "tv:show name:s01e02",
		"Show.Name.S01E02E03.Pack-GRP":                   "tv:show name:s01e02",
		"Show.Name.2024.S03E10.REPACK.1080p-GRP":         "tv:show name 2024:s03e10",
		"Show.Name.S02.COMPLETE.1080p-GRP":               "tv:show name:s02",
		"Daily.Show.2026.03.15.Guest.720p.WEB.h264-GRP":  "tv:daily show:2026-03-15",
		"Movie.Title.2019.1080p.BluRay.x264-GRP":         "movie:movie title:2019",
		"Movie Title (2019) [2160p].nzb":                 "movie:movie title:2019",
		"2001.A.Space.Odyssey.1968.1080p.BluRay-GRP.nzb": "movie:2001 a space odyssey:1968",
		"Some_Random-Release.nzb":                        "name:some random release",
	} {
		if got := mediaKey(name); got != want {
			t.Errorf("mediaKey(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestRepeatFailureCap(t *testing.T) {
	e := newEnv(t)
	e.call("discard", "1")
	// Every attempt fails as soon as its first file finishes.
	inject(t, func(name string) error {
		if name == "file-done" {
			return failure{injected}
		}
		return nil
	})
	add := func(i int) string {
		t.Helper()
		path := filepath.Join(e.base, fmt.Sprintf("Show.Name.S01E02.720p.WEB-GRP%d.nzb", i))
		e.must(os.WriteFile(path, []byte(sample), 0600))
		return strings.TrimSpace(e.call("add", path))
	}
	for i := range 18 {
		add(i)
	}
	capped := func(j entry) bool {
		return j.State == "held" && strings.HasPrefix(j.Reason, "repeat-failure cap: 3 failures for tv:show name:s01e02") &&
			strings.Contains(j.Reason, "eligible after")
	}

	// A provider outage holds job 2 without counting toward the cap.
	e.nntp.missing.Store(true)
	if err := e.try("fetch"); err == nil || !strings.Contains(err.Error(), "article unavailable") {
		t.Fatalf("outage: %v", err)
	}
	e.nntp.missing.Store(false)
	for range 3 {
		if err := e.try("fetch"); err == nil || !strings.Contains(err.Error(), injected) {
			t.Fatalf("expected failure: %v", err)
		}
	}
	bodies := e.nntp.bodies.Load()
	// Queued duplicates are held at dispatch without allocating anything.
	if err := e.try("fetch"); err == nil || !strings.Contains(err.Error(), "no eligible job") {
		t.Fatalf("capped dispatch: %v", err)
	}
	if err := e.try("fetch", "2"); err == nil || !strings.Contains(err.Error(), "repeat-failure cap") {
		t.Fatalf("capped explicit fetch: %v", err)
	}
	held := func(n int) {
		t.Helper()
		q := e.list("queue")
		if len(q) != n {
			t.Fatalf("queue holds %d jobs, want %d: %+v", len(q), n, q)
		}
		for _, j := range q {
			if !capped(j) {
				t.Fatalf("job not capped: %+v", j)
			}
		}
		if d := e.disk(); d.Reserved != 0 || d.Allocated != 0 || len(d.Items) != 0 || len(d.Unknown) != 0 {
			t.Fatalf("capped jobs hold disk: %+v", d)
		}
		if e.nntp.bodies.Load() != bodies {
			t.Fatal("capped job fetched articles")
		}
	}
	held(15)
	h := e.list("history")
	if len(h) != 3 {
		t.Fatalf("history %+v", h)
	}

	// New grabs for the same episode are held at intake.
	add(18)
	held(16)

	// Deleting history keeps the failure count at dispatch and intake.
	for _, j := range h {
		e.call("forget", strconv.FormatInt(j.ID, 10))
	}
	if h = e.list("history"); len(h) != 0 {
		t.Fatalf("forgotten history %+v", h)
	}
	if err := e.try("fetch", "2"); err == nil || !strings.Contains(err.Error(), "repeat-failure cap") {
		t.Fatalf("fetch after forgetting history: %v", err)
	}
	add(19)
	held(17)

	// The owner can force one attempt. Its failure counts like any other.
	e.call("force", "6")
	if err := e.try("fetch"); err == nil || !strings.Contains(err.Error(), injected) {
		t.Fatalf("forced attempt: %v", err)
	}
	bodies = e.nntp.bodies.Load()
	e.try("fetch")
	held(16)

	// After the window passes, the oldest held job runs again.
	db := e.db()
	_, err := db.Exec("UPDATE attempts SET ended_at=ended_at-86400 WHERE outcome='failed'")
	e.must(err)
	_, err = db.Exec("UPDATE jobs SET hold_until=hold_until-86400 WHERE hold_until IS NOT NULL")
	e.must(err)
	inject(t, func(string) error { return nil })
	if out := e.call("fetch"); out != "2\n" {
		t.Fatalf("cooldown dispatched %q", out)
	}
}

func TestDuplicateDetection(t *testing.T) {
	e := newEnv(t)
	e.call("discard", "1")
	e.bind("tv")
	add := func(name string, files ...string) (string, error) {
		t.Helper()
		e.nzb = filepath.Join(e.base, name)
		e.must(os.WriteFile(e.nzb, []byte("<nzb>"+strings.Join(files, "")+"</nzb>"), 0600))
		var out bytes.Buffer
		err := run(e.state, []string{"add", e.nzb, "tv"}, &out)
		return strings.TrimSpace(out.String()), err
	}
	ep := e.nntp.post("Show.S01E01.mkv", []byte("episode"), 7)
	// The same episode in another quality: different articles.
	ep720 := e.nntp.post("Show.S01E01.720p.mkv", []byte("episode 720p"), 12)
	other := e.nntp.post("Other.mkv", []byte("other"), 5)

	// Off by default: the same release queues twice.
	first, err := add("Show.S01E01.1080p.nzb", ep)
	e.must(err)
	second, err := add("Show.S01E01.1080p.nzb", ep)
	if err != nil {
		t.Fatalf("duplicate refused with detection off: %v", err)
	}

	e.configure("duplicate_mode = 'pause'")
	e.call("discard", second)
	// Exact matching catches the same articles under any name.
	id, err := add("renamed-upload.nzb", ep)
	e.must(err)
	if j := e.job(mustID(t, id)); j.State != "held" || !strings.Contains(j.Reason, "duplicate of job "+first+" (same NZB)") {
		t.Fatalf("exact repeat: %+v", j)
	}
	e.call("discard", id)
	// Smart matching is off, so an upgrade of the same episode queues.
	upgrade, err := add("Show.S01E01.720p.nzb", ep720)
	if err != nil || e.job(mustID(t, upgrade)).State != "waiting" {
		t.Fatalf("upgrade held with smart matching off: %v %+v", err, e.job(mustID(t, upgrade)))
	}
	e.call("discard", upgrade)
	if id, err := add("Unrelated.S02E05.nzb", other); err != nil || e.job(mustID(t, id)).State != "waiting" {
		t.Fatalf("unrelated release held: %v %+v", err, e.job(mustID(t, id)))
	}

	// Smart matching alone catches the other quality but leaves a renamed exact repeat.
	e.configure("smart_duplicate_mode = 'pause'")
	id, err = add("Show.S01E01.720p.nzb", ep720)
	e.must(err)
	if j := e.job(mustID(t, id)); j.State != "held" || !strings.Contains(j.Reason, "duplicate of job "+first+" (same episode or movie)") {
		t.Fatalf("smart match: %+v", j)
	}
	e.call("discard", id)
	if id, err := add("renamed-upload.nzb", ep); err != nil || e.job(mustID(t, id)).State != "waiting" {
		t.Fatalf("exact repeat held with exact matching off: %v %+v", err, e.job(mustID(t, id)))
	} else {
		e.call("discard", id)
	}

	// Both on: an exact match takes the exact mode.
	e.configure("duplicate_mode = 'fail'", "smart_duplicate_mode = 'pause'")
	id, err = add("Show.S01E01.1080p.nzb", ep)
	e.must(err)
	var state, reason string
	e.must(e.db().QueryRow("SELECT state, reason FROM jobs WHERE id=?", id).Scan(&state, &reason))
	if state != "failed" || !strings.Contains(reason, "(same NZB)") {
		t.Fatalf("exact over smart: %s %q", state, reason)
	}

	e.configure("duplicate_mode = 'ignore'")
	before := len(e.list("queue"))
	if _, err := add("Show.S01E01.WEB.nzb", ep); err == nil || !strings.Contains(err.Error(), "duplicate of job "+first) {
		t.Fatalf("ignore mode: %v", err)
	}
	if after := len(e.list("queue")); after != before {
		t.Fatalf("ignore mode queued a job: %d -> %d", before, after)
	}

	e.configure("duplicate_mode = 'fail'")
	id, err = add("Show.S01E01.HDTV.nzb", ep)
	e.must(err)
	var outcome string
	e.must(e.db().QueryRow("SELECT j.state, j.reason, a.outcome FROM jobs j JOIN attempts a ON a.id=j.attempt WHERE j.id=?", id).Scan(&state, &reason, &outcome))
	if state != "failed" || !strings.Contains(reason, "duplicate of job "+first) || outcome != "duplicate" {
		t.Fatalf("fail mode: %s %q %s", state, reason, outcome)
	}
	// A duplicate verdict is not a download failure, so it never feeds the repeat-failure cap.
	if until, _, err := capHoldWith(e.db(), "Show.S01E01.nzb", 1, 3600); err != nil || until != 0 {
		t.Fatalf("duplicate counted toward the failure cap: %d %v", until, err)
	}

	// Once the original is discarded, the release may come back.
	for _, q := range e.list("queue") {
		e.call("discard", fmt.Sprint(q.ID))
	}
	again, err := add("Show.S01E01.1080p.nzb", ep)
	if err != nil || e.job(mustID(t, again)).State != "waiting" {
		t.Fatalf("re-add after discard: %v", err)
	}
	// So may one whose finished job was deleted from history.
	_, err = e.db().Exec("UPDATE jobs SET state='completed', hidden=1 WHERE id=?", mustID(t, again))
	e.must(err)
	if id, err := add("Show.S01E01.1080p.nzb", ep); err != nil || e.job(mustID(t, id)).State != "waiting" {
		t.Fatalf("re-add after history delete: %v", err)
	}
}

func mustID(t *testing.T, s string) int64 {
	t.Helper()
	id, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		t.Fatalf("job id %q: %v", s, err)
	}
	return id
}
