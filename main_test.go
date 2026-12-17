package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

const sample = `<?xml version="1.0"?>
<!DOCTYPE nzb PUBLIC "-//newzBin//DTD NZB 1.1//EN" "http://www.newzbin.com/DTD/nzb/nzb-1.1.dtd">
<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">
<head><meta type="password">secret&amp;key</meta></head>
<file subject="ab992f"><segments>
<segment number="2" bytes="20">b@example</segment>
<segment number="1" bytes="10"> a@example </segment>
</segments></file>
<file subject="../../other"><segments><segment number="1" bytes="12">c@example</segment></segments></file>
</nzb>`

func TestParseNZB(t *testing.T) {
	n, err := parseNZB([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	if n.Meta[0].Value != "secret&key" || n.Files[0].Subject != "ab992f" || n.Files[0].Segments[0].ID != "a@example" {
		t.Fatal("lost metadata, subject or article order")
	}
	for i, bad := range []string{
		"<nzb/>", "<nzb><file/></nzb>", sample + sample, sample + "text", "text" + sample, sample[:len(sample)-1],
		strings.Replace(sample, `number="2"`, `number="1"`, 1),
		strings.Replace(sample, `number="2"`, `number="3"`, 1),
		strings.Replace(sample, `bytes="20"`, `bytes="-1"`, 1),
		strings.Replace(sample, `bytes="20"`, `bytes="9223372036854775807"`, 1),
		strings.Replace(sample, "a@example", "", 1),
		strings.Replace(sample, "a@example", "a@example&#13;&#10;QUIT", 1),
		strings.Replace(sample, "a@example", strings.Repeat("x", 249), 1),
	} {
		if _, err := parseNZB([]byte(bad)); err == nil {
			t.Errorf("accepted invalid document %d", i)
		}
	}
}

func TestIntake(t *testing.T) {
	base := t.TempDir()
	state := filepath.Join(base, "state")
	path := filepath.Join(base, "release {{secret}}.nzb")
	var out bytes.Buffer
	add := []string{"add", path}
	if err := run(state, add, &out); err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("missing input: %v", err)
	}
	for _, input := range []string{sample + "<", sample} {
		if err := os.WriteFile(path, []byte(input), 0600); err != nil {
			t.Fatal(err)
		}
		err := run(state, add, &out)
		if (err == nil) != (input == sample) {
			t.Fatalf("unexpected intake result: %v", err)
		}
	}
	if out.String() != "1\n" {
		t.Fatalf("unexpected receipt %q", out.String())
	}
	if err := os.Truncate(path, maxNZBSize+1); err != nil {
		t.Fatal(err)
	}
	if err := run(state, add, &out); !errors.Is(err, errNZBSize) {
		t.Fatalf("oversized input: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := run(state, []string{"queue"}, &out); err != nil {
		t.Fatal(err)
	}
	var job struct {
		ID, Files, Articles, Bytes int
		Name, State                string
	}
	if err := json.Unmarshal(out.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	if job.ID != 1 || job.Name != "release" || job.State != "waiting" || job.Files != 2 || job.Articles != 3 || job.Bytes != 42 || strings.Contains(out.String(), "secret") {
		t.Fatalf("unexpected queue %s", &out)
	}
	db, err := sql.Open("sqlite", filepath.Join(state, "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var original string
	if err := db.QueryRow("SELECT nzb FROM jobs WHERE id = 1").Scan(&original); err != nil || original != sample {
		t.Fatalf("NZB not preserved: %v", err)
	}
}

func TestStateDirectory(t *testing.T) {
	state := t.TempDir()
	queue := []string{"queue"}
	if err := os.Chmod(state, 0755); err != nil {
		t.Fatal(err)
	}
	if err := run(state, queue, io.Discard); err == nil {
		t.Fatal("accepted public state directory")
	}
	if err := os.Chmod(state, 0700); err != nil {
		t.Fatal(err)
	}
	if err := run(state, queue, io.Discard); err != nil {
		t.Fatal(err)
	}
	dir, err := os.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if err := unix.Flock(int(dir.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	// Another process owns the state. Clients read, but never touch roots.
	if err := run(state, queue, io.Discard); err != nil {
		t.Fatalf("queue beside the owner: %v", err)
	}
	if err := run(state, []string{"fetch"}, io.Discard); !errors.Is(err, unix.EWOULDBLOCK) {
		t.Fatalf("expected lock contention, got %v", err)
	}
	// Only the owner upgrades the schema.
	db, err := sql.Open("sqlite", filepath.Join(state, "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("PRAGMA user_version=1"); err != nil {
		t.Fatal(err)
	}
	if err := run(state, queue, io.Discard); !errors.Is(err, unix.EWOULDBLOCK) || !strings.Contains(err.Error(), "upgrade") {
		t.Fatalf("client upgraded the schema: %v", err)
	}
}
