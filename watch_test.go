package main

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWatchCompressed(t *testing.T) {
	a := newAPIEnv(t, false)
	watchDir := filepath.Join(a.base, "watch")
	a.must(os.MkdirAll(watchDir, 0700))
	gz := func(data []byte) []byte {
		var b bytes.Buffer
		w := gzip.NewWriter(&b)
		_, err := w.Write(data)
		a.must(err)
		a.must(w.Close())
		return b.Bytes()
	}
	zipped := func(names ...string) []byte {
		var b bytes.Buffer
		w := zip.NewWriter(&b)
		for _, name := range names {
			f, err := w.Create(name)
			a.must(err)
			_, err = f.Write([]byte(sample))
			a.must(err)
		}
		a.must(w.Close())
		return b.Bytes()
	}
	write := func(name string, data []byte) string {
		p := filepath.Join(watchDir, name)
		a.must(os.WriteFile(p, data, 0600))
		return p
	}
	gzJob := write("Show.S01E01.nzb.gz", gz([]byte(sample)))
	zipJob := write("Show.S01E02.zip", zipped("folder/Show.S01E02.Inner.nzb", "readme.txt"))
	two := write("Two.zip", zipped("a.nzb", "b.nzb"))
	bomb := write("Bomb.nzb.gz", gz(make([]byte, maxNZBSize+1)))
	junk := write("Junk.zip", []byte("not a zip"))

	a.must(a.daemon.updateConfig(func(c *config) error { c.WatchDir = watchDir; return nil }))
	_, cfg := a.daemon.snapshot()
	rejected := watchRejects{}
	a.must(scanWatchDir(a.daemon.db, a.daemon.stateDir, cfg, nil, rejected))

	for _, p := range []string{gzJob, zipJob} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s not consumed: %v", filepath.Base(p), err)
		}
	}
	rows, err := a.daemon.db.Query("SELECT name FROM jobs WHERE state!='discarded' ORDER BY id")
	a.must(err)
	var names []string
	for rows.Next() {
		var n string
		a.must(rows.Scan(&n))
		names = append(names, n)
	}
	a.must(rows.Err())
	if strings.Join(names, ",") != "Show.S01E01.nzb,Show.S01E02.Inner.nzb" && strings.Join(names, ",") != "Show.S01E02.Inner.nzb,Show.S01E01.nzb" {
		t.Fatalf("queued %v", names)
	}
	reasons := map[string]string{}
	for _, r := range rejected.list() {
		reasons[r.Name] = r.Reason
	}
	want := map[string]string{
		"Two.zip":     "a zip must hold exactly one .nzb file",
		"Bomb.nzb.gz": errNZBSize.Error(),
		"Junk.zip":    "not a valid zip file",
	}
	for name, reason := range want {
		if reasons[name] != reason {
			t.Errorf("%s: %q, want %q", name, reasons[name], reason)
		}
	}
	for _, p := range []string{two, bomb, junk} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("rejected %s was touched: %v", filepath.Base(p), err)
		}
	}
	if cfg.watchInterval().Seconds() != 10 || validateConfig(config{Floor: 1, WatchIntervalSeconds: 2}) == nil {
		t.Fatal("watch interval default or bounds")
	}
}
