package main

import (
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
