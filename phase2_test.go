package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func (e *env) bind(cat string, stage ...string) string {
	e.t.Helper()
	path := filepath.Join(e.base, cat)
	e.must(os.Mkdir(path, 0700))
	e.call(append([]string{"bind", cat, path}, stage...)...)
	return path
}

func (e *env) post(cat string, files ...string) string {
	e.t.Helper()
	e.must(os.WriteFile(e.nzb, []byte("<nzb>"+strings.Join(files, "")+"</nzb>"), 0600))
	return strings.TrimSpace(e.call("add", e.nzb, cat))
}

func TestPublishPack(t *testing.T) {
	e := newEnv(t)
	out := e.bind("tv")
	m := e.nntp
	id := e.post("tv", m.post("Show.S01E01.mkv", []byte("one"), 3), m.post("Show.S01E02.mkv", []byte("two"), 3), m.post("Show.S01E01.srt", []byte("sub"), 3))
	dir := filepath.Join(out, "example")
	e.call("fetch", id)
	side := filepath.Join(dir, "Show.S01E01.srt")
	if e.read(side) != "sub" || !strings.Contains(e.call("history"), "completed") {
		t.Fatal("missing publication")
	}
	e.call("forget", id)
	for i := 1; i <= 2; i++ {
		e.must(os.Rename(filepath.Join(dir, fmt.Sprintf("Show.S01E%02d.mkv", i)), filepath.Join(e.base, fmt.Sprint(i))))
		e.call("process")
		if i == 1 && e.read(side) != "sub" {
			t.Fatal("lost sidecar during pack import")
		}
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) || e.call("history") != "" {
		t.Fatalf("claim %v", err)
	}
}

func TestOutputName(t *testing.T) {
	for job, want := range map[string]string{
		"Show.S01E01.1080p.nzb":  "Show.S01E01.1080p",
		"Film {{secret}}.nzb":    "Film",
		"a/b\\c:d.NZB":           "a_b_c_d",
		".@- Hidden.nzb":         "Hidden",
		"Tab\there":              "Tab_here",
		"abw-book-0a1b2c3d":      "abw-book-0a1b2c3d",
		"... .nzb":               "job-7",
		strings.Repeat("x", 241): "job-7",
	} {
		if got := outputName(7, job); got != want {
			t.Errorf("%q: got %q, want %q", job, got, want)
		}
	}
}

func TestDeobfuscate(t *testing.T) {
	const random = "q8Zk3pkwenys02e29tec6"
	main := func(name string) payload { return payload{name: name, size: 1, main: true} }
	for _, tc := range []struct {
		name, job string
		files     []payload
		want      []string
	}{
		{"lone random main", "Show.S01E01.nzb", []payload{main(random + ".mkv"), {name: random + ".en.srt"}, {name: "Show.nfo"}},
			[]string{"Show.S01E01.mkv", "Show.S01E01.en.srt", "Show.nfo"}},
		{"real name", "Show.S01E01.nzb", []payload{main("Show.S01E01.1080p.mkv")}, []string{"Show.S01E01.1080p.mkv"}},
		{"two mains", "Show.S01.nzb", []payload{main(random + ".mkv"), main("other1234567890.mkv")}, []string{random + ".mkv", "other1234567890.mkv"}},
		{"unsafe job", "... .nzb", []payload{main(random + ".mkv")}, []string{random + ".mkv"}},
		{"collision", "Show.nzb", []payload{main(random + ".mkv"), {name: "Show.mkv"}}, []string{random + ".mkv", "Show.mkv"}},
	} {
		deobfuscate(tc.files, tc.job)
		for i, f := range tc.files {
			if f.name != tc.want[i] {
				t.Errorf("%s: file %d is %q, want %q", tc.name, i, f.name, tc.want[i])
			}
		}
	}
	e := newEnv(t)
	out := e.bind("tv")
	e.nzb = filepath.Join(e.base, "Show.S02E07.1080p.nzb")
	id := e.post("tv", e.nntp.post(random+".mkv", []byte("video"), 5), e.nntp.post(random+".srt", []byte("sub"), 3))
	e.call("fetch", id)
	dir := filepath.Join(out, "Show.S02E07.1080p")
	if e.read(filepath.Join(dir, "Show.S02E07.1080p.mkv")) != "video" || e.read(filepath.Join(dir, "Show.S02E07.1080p.srt")) != "sub" {
		t.Fatal("obfuscated release kept its random name")
	}
}

// TestSampleVideos keeps a scene sample from blocking the claim: importers
// skip samples, so a sample counted as main output never moves.
func TestSampleVideos(t *testing.T) {
	e := newEnv(t)
	out := e.bind("movies")
	movie := []byte(strings.Repeat("feature-", 8))
	id := e.post("movies", e.nntp.post("Film.2026.mkv", movie, len(movie)), e.nntp.post("Film.2026.sample.mkv", []byte("prev"), 4))
	e.call("fetch", id)
	dir := filepath.Join(out, "example")
	if e.read(filepath.Join(dir, "Film.2026.mkv")) != string(movie) {
		t.Fatal("feature not published")
	}
	if _, err := os.Stat(filepath.Join(dir, "Film.2026.sample.mkv")); !os.IsNotExist(err) {
		t.Fatalf("sample published: %v", err)
	}
	var mains int
	e.must(e.db().QueryRow("SELECT count(*) FROM manifest WHERE main=1").Scan(&mains))
	if mains != 1 {
		t.Fatalf("%d main files, want 1", mains)
	}

	// A lone video whose title says sample is the feature.
	e = newEnv(t)
	out = e.bind("movies")
	id = e.post("movies", e.nntp.post("The.Sample.2026.mkv", movie, len(movie)))
	e.call("fetch", id)
	if e.read(filepath.Join(out, "example", "The.Sample.2026.mkv")) != string(movie) {
		t.Fatal("lone video named sample was not published")
	}
}

func zipFile(t *testing.T, name string, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	w, err := z.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err = z.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func (e *env) tool(dir string, cmd string, args ...string) {
	e.t.Helper()
	c := exec.Command(cmd, args...)
	c.Dir = dir
	if log, err := c.CombinedOutput(); err != nil {
		e.t.Fatalf("%s: %v %s", cmd, err, log)
	}
}
func TestArchive(t *testing.T) {
	e := newEnv(t)
	out := e.bind("movies")
	inner := zipFile(t, "sub/Movie.2024.mkv", []byte("sample film"))
	data := zipFile(t, "inner.zip", inner)
	id := e.post("movies", e.nntp.post("outer.zip", data, len(data)))
	e.call("fetch", id)
	if e.read(filepath.Join(out, "example", "Movie.2024.mkv")) != "sample film" {
		t.Fatal("nested contents")
	}
}

func TestRepair(t *testing.T) {
	for _, how := range []string{"obfuscated", "volume-only", "volume-repair", "volume-mixed", "missing", "body", "damaged", "whole", "unrecoverable"} {
		t.Run(how, func(t *testing.T) {
			e := newEnv(t)
			out := e.bind("movies")
			dir := t.TempDir()
			name := "Film.2024.mkv"
			data := []byte("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdef")
			e.must(os.WriteFile(filepath.Join(dir, name), data, 0600))
			blocks := "-c4"
			if how == "whole" {
				blocks = "-c8"
			}
			volumes := "-n1"
			if how == "volume-only" {
				volumes = "-n2"
			}
			e.tool(dir, "par2", "c", "-q", "-t1", "-s4", blocks, volumes, "set.par2", name)
			posted := "obfuscated"
			upload := bytes.Clone(data)
			if how != "obfuscated" && how != "volume-only" {
				posted = name
			}
			switch how {
			case "body":
				e.configure("precheck=false")
				fallthrough
			case "missing":
				e.nntp.lose(name, 2)
			case "whole":
				for part := 1; part <= 4; part++ {
					e.nntp.lose(name, part)
				}
			case "damaged", "volume-repair":
				upload[0] ^= 1
			case "unrecoverable":
				clear(upload)
			}
			files := []string{e.nntp.post(posted, upload, 8, 8, 8, 8)}
			paths, err := filepath.Glob(filepath.Join(dir, "*.par2"))
			e.must(err)
			for _, v := range paths {
				if strings.HasPrefix(how, "volume-") && !volumeName.MatchString(v) {
					continue
				}
				b := []byte(e.read(v))
				label := filepath.Base(v)
				if how == "volume-only" {
					label = fmt.Sprintf("random%d%s", len(files), volumeName.FindString(label))
				}
				files = append(files, e.nntp.post(label, b, len(b)))
			}
			if how == "volume-mixed" {
				other := par2Index(4, "other.mkv", 32)
				files = append(files, e.nntp.post("set.vol99+1.par2", other, len(other)))
			}
			id := e.post("movies", files...)
			if how == "volume-mixed" {
				if err := e.try("fetch", id); err == nil || !strings.Contains(err.Error(), "multiple PAR2 sets") {
					t.Fatalf("accepted mixed sets: %v", err)
				}
				return
			}
			if how == "unrecoverable" {
				if err := e.try("fetch", id); err == nil || !strings.Contains(e.call("history"), "repair impossible") || e.disk().Allocated != 0 {
					t.Fatalf("failed repair: %v", err)
				}
				return
			}
			e.call("fetch", id)
			if e.read(filepath.Join(out, "example", name)) != string(data) {
				t.Fatal("repair content mismatch")
			}
		})
	}
}

func TestPostWorker(t *testing.T) {
	e := newEnv(t)
	out := e.bind("tv")
	e.call("discard", "1")
	data := zipFile(t, "Show.S01E01.mkv", []byte("movie"))
	e.post("tv", e.nntp.post("show.zip", data, len(data)))
	stop := e.startWorker()
	dir := filepath.Join(out, "example")
	e.within(3*time.Second, "publication", func() bool { return strings.Contains(e.call("history"), "completed") })
	e.must(os.Rename(filepath.Join(dir, "Show.S01E01.mkv"), filepath.Join(e.base, "library")))
	e.within(promptly, "move cleanup", func() bool { return strings.Contains(e.call("history"), "claimed") })
	stop()
}

func TestArchivePolicy(t *testing.T) {
	for _, test := range []struct{ name, member, reason string }{
		{"escape", "../../bad.txt", "unsafe archive path"}, {"absolute", "/etc/file", "unsafe archive path"}, {"disc", "Film.iso", "disc image"}, {"executable", "unexpected.EXE", "executable"}, {"empty", "readme.txt", "No video file was left after unpacking, and this category only accepts video. The largest file left is a .txt file of 8 B."}, {"obfuscated", "a1b2c3d4e5f6", "The largest file left is a file with no extension, 8 B."}, {"deep", "nested", "nested archive limit"}, {"broken", "broken", "archive listing failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			e := newEnv(t)
			out := e.bind("tv")
			data := zipFile(t, test.member, []byte("unwanted"))
			if test.name == "deep" {
				for range maxDepth {
					data = zipFile(t, "nested.zip", data)
				}
			}
			if test.name == "broken" {
				data = []byte("this isn't a zip")
			}
			id := e.post("tv", e.nntp.post("release.zip", data, len(data)))
			if err := e.try("fetch", id); err == nil || !strings.Contains(err.Error(), test.reason) {
				t.Fatalf("expected %s, got %v", test.reason, err)
			}
			if !strings.Contains(e.call("history"), "failed") || e.disk().Allocated != 0 || len(e.disk().Unknown) != 0 {
				t.Fatal(e.call("disk"))
			}
			if names, err := os.ReadDir(out); err != nil || len(names) != 1 {
				t.Fatal("failed job published", names, err)
			}
		})
	}
}

func TestEncrypted(t *testing.T) {
	for _, how := range []string{"metadata", "filename", "hold", "expire", "wrong", "missing"} {
		t.Run(how, func(t *testing.T) {
			e := newEnv(t)
			out := e.bind("movies")
			dir := t.TempDir()
			e.must(os.WriteFile(filepath.Join(dir, "Film.mkv"), []byte("protected"), 0600))
			e.tool(dir, "7z", "a", "-pmypw", "-mhe=on", "data.7z", "Film.mkv")
			data := []byte(e.read(filepath.Join(dir, "data.7z")))
			meta := ""
			switch how {
			case "hold", "expire":
				e.configure("[category.movies]", "password_hold_hours=1")
			case "filename":
				e.nzb = filepath.Join(e.base, "Film {{mypw}}.nzb")
			case "metadata":
				meta = `<head><meta type="password">mypw</meta></head>`
			case "wrong":
				meta = `<head><meta type="password">wrong</meta></head>`
			}
			id := e.post("movies", meta, e.nntp.post("data.7z", data, len(data)))
			err := e.try("fetch", id)
			if strings.Contains(e.call("queue")+e.call("history")+fmt.Sprint(err), "mypw") {
				t.Fatal("password leaked")
			}
			switch how {
			case "hold", "expire":
				if e.job(2).State != "held" || e.disk().Allocated == 0 {
					t.Fatalf("no hold: %v %s", err, e.call("queue"))
				}
				db := e.db()
				if how == "expire" {
					_, err = db.Exec("UPDATE jobs SET password_until=unixepoch()-1 WHERE id=2")
					e.must(err)
					e.call("process")
					if e.disk().Allocated != 0 || !strings.Contains(e.call("history"), "expired") {
						t.Fatal("expiry failed")
					}
					return
				}
				e.must(supplyPassword(db, id, strings.NewReader("mypw\n")))
				e.call("process")
			case "missing", "wrong":
				if err == nil || !strings.Contains(e.call("history"), "password") || e.disk().Allocated != 0 {
					t.Fatalf("password failure: %v %s", err, e.call("history"))
				}
				return
			default:
				e.must(err)
			}
			folder := strings.TrimSuffix(filepath.Base(e.nzb), ".nzb")
			if how == "filename" {
				folder = "Film"
			}
			if e.read(filepath.Join(out, folder, "Film.mkv")) != "protected" {
				t.Fatal("wrong output")
			}
		})
	}
}

func TestPublishRecovery(t *testing.T) {
	for _, point := range []string{"tool-started", "extracting-member", "derived-linked", "staged-file", "before-publish", "after-publish", "published"} {
		t.Run(point, func(t *testing.T) {
			e := newEnv(t)
			out := e.bind("tv")
			data := zipFile(t, "Release.mkv", []byte("payload"))
			id := e.post("tv", e.nntp.post("release.zip", data, len(data)))
			target := filepath.Join(out, "example")
			e.must(os.Mkdir(target, 0700))
			stranger := filepath.Join(target, "other")
			e.must(os.WriteFile(stranger, []byte("stranger"), 0600))
			if !e.crash(point, "", "fetch", id) {
				t.Fatalf("missed %s", point)
			}
			if point == "before-publish" || point == "after-publish" || point == "published" {
				d := e.disk()
				if d.Devices[d.Outputs[0].Device].Allocated != d.Allocated {
					t.Fatal("counted the same source and staged inode twice")
				}
			}
			published := target + ".2"
			if point != "after-publish" && point != "published" {
				if _, err := os.Stat(published); !os.IsNotExist(err) {
					t.Fatal("published incomplete output")
				}
			}
			e.call("process")
			e.call("process")
			if e.read(stranger) != "stranger" || e.read(filepath.Join(published, "Release.mkv")) != "payload" {
				t.Fatal("publication mismatch")
			}
			d := e.disk()
			if d.Allocated != 0 || len(d.Unknown) != 0 || d.Pending != 0 || len(d.Outputs) != 1 || len(d.Outputs[0].Unknown) != 1 || len(d.Outputs[0].Items) != 1 {
				t.Fatalf("unreconciled %+v", d)
			}
		})
	}
}

func TestClaims(t *testing.T) {
	for _, how := range []string{"copy", "hardlink", "replace", "unmounted", "absent", "expire", "receipt-only", "unknown"} {
		t.Run(how, func(t *testing.T) {
			e := newEnv(t)
			out := e.bind("tv")
			settings := []string{"[category.tv]", "warn_bytes=2"}
			if how == "expire" {
				settings = append(settings, "expire_days=1")
			}
			if how == "receipt-only" {
				settings = append(settings, "detect_moves=false")
			}
			e.configure(settings...)
			id := e.post("tv", e.nntp.post("Show.mkv", []byte("main"), 4), e.nntp.post("Show.srt", []byte("sub"), 3))
			e.call("fetch", id)
			dir := filepath.Join(out, "example")
			file, side := filepath.Join(dir, "Show.mkv"), filepath.Join(dir, "Show.srt")
			library := filepath.Join(e.base, "library")
			switch how {
			case "copy":
				e.must(os.WriteFile(library, []byte(e.read(file)), 0600))
			case "hardlink":
				e.must(os.Link(file, library))
			case "replace":
				e.must(os.Rename(file, library))
				e.must(os.WriteFile(file, []byte("other"), 0600))
			case "unmounted":
				e.must(os.Rename(out, out+".saved"))
				e.must(os.Mkdir(out, 0700))
				e.call("process")
				if e.disk().Outputs[0].Warning == "" || e.read(filepath.Join(out+".saved", "example", "Show.srt")) != "sub" {
					t.Fatal("missing mount")
				}
				e.must(os.Remove(out))
				e.must(os.Rename(out+".saved", out))
			case "receipt-only":
				e.must(os.Rename(file, library))
			case "unknown":
				e.must(os.WriteFile(filepath.Join(dir, "other"), []byte("stranger"), 0600))
			}
			_, err := e.db().Exec("UPDATE publications SET published=unixepoch()-10*86400")
			e.must(err)
			e.call("process")
			if how != "expire" {
				d := e.disk().Outputs[0]
				if len(d.Items) != 1 || !strings.Contains(d.Items[0].Reason, "warning") || e.read(side) != "sub" {
					t.Fatalf("unclaimed %+v", d)
				}
				if how == "replace" {
					if d.Items[0].Cleanup == "" || e.read(file) != "other" {
						t.Fatal("lost replacement")
					}
					return
				}
				if err := e.try("claim", id); (err != nil) != (how == "unknown") {
					t.Fatalf("claim: %v", err)
				}
			}
			if how == "unknown" {
				if e.read(filepath.Join(dir, "other")) != "stranger" || e.disk().Outputs[0].Items[0].Cleanup == "" {
					t.Fatal("lost stranger")
				}
				return
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) || !strings.Contains(e.call("history"), "claimed") {
				t.Fatalf("claim: %v %s", err, e.call("history"))
			}
			if (how == "copy" || how == "hardlink") && e.read(library) != "main" {
				t.Fatal("removed import")
			}
		})
	}
}

func TestCrossDevice(t *testing.T) {
	if !inMountNamespace(t) {
		return
	}
	for _, point := range []string{"copy-verified", "staged-file", "before-publish", "after-publish", "full"} {
		t.Run(point, func(t *testing.T) {
			e := newEnv(t)
			dest := mount(t, 4)
			out, stage := filepath.Join(dest, "tv"), filepath.Join(dest, "stage")
			e.must(os.Mkdir(out, 0700))
			e.must(os.Mkdir(stage, 0700))
			if err := e.try("bind", "tv", out); err == nil {
				t.Fatal("bound without staging")
			}
			if err := e.try("bind", "tv", out, filepath.Join(out, "stage")); err == nil {
				t.Fatal("stage in watched root")
			}
			e.call("bind", "tv", out, stage)
			data := bytes.Repeat([]byte("video"), 1000)
			id := e.post("tv", e.nntp.post("Show.mkv", data, len(data)), e.nntp.post("Show.srt", []byte("sub"), 3))
			if point == "full" {
				fill := competingWriter(t, dest)
				e.must(fill(1 << 20))
				if err := e.try("fetch", id); !errors.Is(err, errSpace) || e.nntp.bodies.Load() != 0 {
					t.Fatalf("admission %v", err)
				}
				e.must(fill(4 << 20))
				inject(t, func(name string) error {
					if name == "file-done" {
						return fill(1 << 20)
					}
					return nil
				})
				if err := e.try("fetch", id); !errors.Is(err, errSpace) {
					t.Fatalf("failed to stop %v", err)
				}
				e.must(fill(4 << 20))
				inject(t, func(string) error { return nil })
				e.call("fetch", id)
			} else {
				if !e.crash(point, "", "fetch", id) {
					t.Fatal("missed crash")
				}
				if point != "after-publish" {
					if list, err := os.ReadDir(out); err != nil || len(list) != 1 {
						t.Fatal("partial publication", list)
					}
				}
				e.call("process")
			}
			d := e.disk()
			if d.Devices[d.Outputs[0].Device].Allocated != d.Outputs[0].Allocated {
				t.Fatal("destination not accounted for")
			}
			if e.read(filepath.Join(out, "example", "Show.mkv")) != string(data) || len(d.Outputs) != 1 || d.Outputs[0].Reserved != 0 || len(d.Outputs[0].Unknown) != 0 || d.Allocated != 0 || d.Reserved != 0 {
				t.Fatalf("cross-device %+v", d)
			}
			if list, err := os.ReadDir(stage); err != nil || len(list) != 1 {
				t.Fatal("staging leaked", list)
			}
		})
	}
}

func TestStandalone(t *testing.T) {
	e := newEnv(t)
	out := e.bind("default")
	for _, name := range []string{"only.txt", "only.srt", "only.iso"} {
		id := e.post("default", e.nntp.post(name, []byte("value"), 5))
		e.call("fetch", id)
		if e.read(filepath.Join(out, "example", name)) != "value" {
			t.Fatal("lost standalone payload")
		}
		e.call("claim", id)
	}
	if err := e.try("bind", "movies", out); err == nil {
		t.Fatal("reused root")
	}
	if err := e.try("bind", "movies", e.root); err == nil {
		t.Fatal("used download root")
	}
}

func TestSandbox(t *testing.T) {
	e := newEnv(t)
	secret := filepath.Join(e.state, "config.toml")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := processing{ctx: ctx}
	for _, args := range [][]string{{"cat", secret}, {"touch", "/work/writable"}, {"touch", "/escape"}} {
		_, code, err := p.tool(findTool(args[0]), args[1:], nil, "", io.Discard, 0)
		if err != nil || code == 0 {
			t.Fatalf("sandbox allowed %v: code=%d err=%v", args, code, err)
		}
	}
	inject(t, func(point string) error {
		if point == "tool-started" {
			cancel()
		}
		return nil
	})
	start := time.Now()
	if _, _, err := p.tool(findTool("sleep"), []string{"60"}, nil, "", io.Discard, 0); !errors.Is(err, context.Canceled) || time.Since(start) > promptly {
		t.Fatalf("cancellation %v", err)
	}
}

func TestArchiveLimits(t *testing.T) {
	for _, listing := range []string{"Path = ../bad\nSize = 3", "Path = file\nSize = 3\nAttributes = A lrwxrwxrwx", "Path = file\nSize = 3\nHard Link = elsewhere", "Path = file\nSize = 3\nAttributes = A prwxrwxrwx", "Path = file\nSize = 999999999999999999", strings.Repeat("Path = a\nSize = 4\n\n", maxEntries+1)} {
		if _, err := members(listing, false); err == nil {
			t.Fatal("accepted invalid archive metadata")
		}
	}
	var buf bytes.Buffer
	stream := limitedOutput{w: &buf, left: 3}
	if _, err := stream.Write([]byte("larger")); err == nil || buf.Len() != 0 {
		t.Fatal("wrote beyond limit")
	}
}

func TestRootLocks(t *testing.T) {
	e := newEnv(t)
	out := e.bind("movies")
	f, err := os.Open(out)
	e.must(err)
	defer f.Close()
	e.must(unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB))
	if err = e.try("process"); !errors.Is(err, unix.EWOULDBLOCK) {
		t.Fatalf("ignored locked root: %v", err)
	}
}

func TestP2J(t *testing.T) {
	repo := os.Getenv("NZBDUCK_P2J")
	if repo == "" {
		t.Skip("set NZBDUCK_P2J to a local P2J checkout")
	}
	e := newEnv(t)
	for cat, name := range map[string]string{"tv": "Supergirl.S03E01.1080p.BluRay.x264-GROUP.mkv", "movies": "Arrival.2016.1080p.BluRay.x264-GROUP.mkv"} {
		e.bind(cat)
		data := bytes.Repeat([]byte(cat), 1024)
		id := e.post(cat, e.nntp.post(name, data, len(data)), e.nntp.post("side.srt", []byte("side"), 4))
		e.call("fetch", id)
	}
	file, err := filepath.Abs("testdata/p2j_test.go")
	e.must(err)
	overlay, err := json.Marshal(map[string]any{"Replace": map[string]string{filepath.Join(repo, "internal/scanner/nzbduck_test.go"): file}})
	e.must(err)
	spec := filepath.Join(e.base, "overlay.json")
	e.must(os.WriteFile(spec, overlay, 0600))
	t.Setenv("DUCK_IMPORT_TEST", e.base)
	e.tool(repo, "go", "test", "-p", "2", "-count=1", "-overlay", spec, "-run", "^TestDuckImport$", "./internal/scanner")
	e.call("process")
	if strings.Count(e.call("history"), "claimed") != 2 {
		t.Fatal(e.call("history"))
	}
	n := 0
	e.must(filepath.Walk(filepath.Join(e.base, "library"), func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if filepath.Ext(path) == ".mkv" {
			n++
		}
		return nil
	}))
	if n != 2 {
		t.Fatal("expected two imported videos")
	}
	for _, r := range e.disk().Outputs {
		if len(r.Unknown)+len(r.Items) != 0 {
			t.Fatalf("P2J leftovers %+v", r)
		}
	}
}

func TestUnrar(t *testing.T) {
	// RAR4 store block containing the five bytes "hello".
	e := newEnv(t)
	out := e.bind("movies")
	data, err := base64.StdEncoding.DecodeString("UmFyIRoHAM+QcwAADQAAAAAAAADeanQAgC4ABQAAAAUAAAADhqYQNgAAAAAUMA4ApIEAAE1vdmllLjIwMjAubWt2aGVsbG8EsHsAAAcA")
	e.must(err)
	id := e.post("movies", e.nntp.post("Movie.rar", data, len(data)))
	e.call("fetch", id)
	if e.read(filepath.Join(out, "example", "Movie.2020.mkv")) != "hello" {
		t.Fatal("RAR payload")
	}
}

func TestUnsafeArchiveLink(t *testing.T) {
	e := newEnv(t)
	e.bind("movies")
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	h := &zip.FileHeader{Name: "link.mkv"}
	h.SetMode(os.ModeSymlink | 0777)
	w, err := z.CreateHeader(h)
	e.must(err)
	_, err = w.Write([]byte("/etc/passwd"))
	e.must(err)
	e.must(z.Close())
	id := e.post("movies", e.nntp.post("link.zip", b.Bytes(), b.Len()))
	if err = e.try("fetch", id); err == nil || !strings.Contains(err.Error(), "links") {
		t.Fatalf("symlink accepted %v", err)
	}
}

func TestMoveRollback(t *testing.T) {
	e := newEnv(t)
	out := e.bind("tv")
	id := e.post("tv", e.nntp.post("Show.mkv", []byte("main"), 4), e.nntp.post("Show.srt", []byte("sub"), 3))
	e.call("fetch", id)
	dir := filepath.Join(out, "example")
	open, err := os.Open(dir)
	e.must(err)
	defer open.Close()
	video, library := filepath.Join(dir, "Show.mkv"), filepath.Join(e.base, "library")
	e.must(os.Rename(video, library))
	// An importer can undo a move through an open descriptor even after
	// NZBduck has renamed the directory into quarantine.
	inject(t, func(point string) error {
		if point == "claim-quarantined" {
			e.must(unix.Renameat(unix.AT_FDCWD, library, int(open.Fd()), "Show.mkv"))
			return errors.New("interrupted cleanup")
		}
		return nil
	})
	e.call("process")
	inject(t, func(string) error { return nil })
	e.call("process")
	if e.read(video) != "main" || e.read(filepath.Join(dir, "Show.srt")) != "sub" || e.disk().Pending != 0 {
		t.Fatal("automatic claim consumed a rolled-back import")
	}
	e.must(os.Rename(video, library))
	e.call("process")
	if !strings.Contains(e.call("history"), "claimed") || e.read(library) != "main" {
		t.Fatal("successful import did not finish")
	}
}

func TestClaimCrash(t *testing.T) {
	for _, point := range []string{"claim-quarantined", "quarantined", "unlinked"} {
		t.Run(point, func(t *testing.T) {
			e := newEnv(t)
			out := e.bind("movies")
			id := e.post("movies", e.nntp.post("Arrival.2016.mkv", []byte("payload"), 7))
			e.call("fetch", id)
			if !e.crash(point, "", "claim", id) {
				t.Fatalf("missed %s", point)
			}
			if _, err := os.Stat(filepath.Join(out, "example")); !os.IsNotExist(err) {
				t.Fatal("disposal still in watch tree")
			}
			d := e.disk()
			if len(d.Unknown) != 0 || len(d.Outputs[0].Unknown) != 0 || d.Outputs[0].Items[0].Cleanup == "" {
				t.Fatalf("lost disposal %+v", d)
			}
			e.call("process")
			if !strings.Contains(e.call("history"), "claimed") || len(e.disk().Unknown) != 0 {
				t.Fatal("failed claim replay")
			}
		})
	}
}

func TestInterruptedBinding(t *testing.T) {
	e := newEnv(t)
	path := filepath.Join(e.base, "tv")
	e.must(os.Mkdir(path, 0700))
	if !e.crash("root-intent", "", "bind", "tv", path) {
		t.Fatal("binding not journaled")
	}
	e.call("bind", "tv", path)
	e.must(os.Rename(filepath.Join(path, marker), filepath.Join(e.base, "saved")))
	if err := e.try("bind", "tv", path); err == nil {
		t.Fatal("recreated missing marker of live root")
	}
}

func TestExpansionWait(t *testing.T) {
	if !inMountNamespace(t) {
		return
	}
	base := mount(t, 4)
	e := newEnvAt(t, t.TempDir(), filepath.Join(base, "work"))
	out := filepath.Join(base, "tv")
	e.must(os.Mkdir(out, 0700))
	e.call("bind", "tv", out)
	data := zipFile(t, "Show.mkv", bytes.Repeat([]byte("a"), 2<<20))
	id := e.post("tv", e.nntp.post("show.zip", data, len(data)))
	fill := competingWriter(t, base)
	e.must(fill(2 << 20))
	if err := e.try("fetch", id); !errors.Is(err, errSpace) {
		t.Fatalf("expansion %v", err)
	}
	d := e.disk()
	if d.Available < d.Floor || d.Reserved != 0 || d.Allocated != d.Block || e.job(2).State != "verifying" {
		t.Fatalf("expansion exceeded budget %+v", d)
	}
	e.must(fill(4 << 20))
	e.call("process")
	if len(e.read(filepath.Join(out, "example", "Show.mkv"))) != 2<<20 || e.nntp.bodies.Load() != 1 {
		t.Fatal("did not resume post-processing")
	}
}

func TestPublishReplacement(t *testing.T) {
	e := newEnv(t)
	out := e.bind("movies")
	id := e.post("movies", e.nntp.post("Release.mkv", []byte("video"), 5))
	if !e.crash("after-publish", "", "fetch", id) {
		t.Fatal("missed rename")
	}
	file := filepath.Join(out, "example", "Release.mkv")
	e.must(os.Rename(file, filepath.Join(e.base, "real")))
	e.must(os.WriteFile(file, []byte("replacement"), 0600))
	e.call("process")
	if e.job(2).State != "publishing" || e.read(file) != "replacement" || e.disk().Allocated == 0 || e.disk().Outputs[0].Items[0].Cleanup == "" {
		t.Fatal(e.call("disk"))
	}
}

func TestMissingTool(t *testing.T) {
	e := newEnv(t)
	e.bind("default")
	data := zipFile(t, "doc.txt", []byte("text"))
	id := e.post("default", e.nntp.post("data.zip", data, len(data)))
	old := os.Getenv("PATH")
	t.Setenv("PATH", t.TempDir())
	if err := e.try("fetch", id); err == nil || e.job(2).State != "verifying" || len(e.disk().ToolErrors) == 0 {
		t.Fatalf("missing tools: %v", err)
	}
	t.Setenv("PATH", old)
	e.call("process")
	if !strings.Contains(e.call("history"), "completed") {
		t.Fatal("missing tool recovery")
	}
}

func TestPostCleanupOwner(t *testing.T) {
	e := newEnv(t)
	e.call("fetch")
	if !e.crash("terminal-committed", "", "discard", "1") {
		t.Fatal("no cleanup intent")
	}
	root, err := os.Open(e.root)
	e.must(err)
	defer root.Close()
	w := worker{db: e.db(), root: root, post: 1}
	e.must(w.tidy(0))
	if d := e.disk(); d.Pending != 1 || d.Allocated == 0 {
		t.Fatal("cleanup timer raced active post-processor")
	}
	w.post = 0
	w.tidied = time.Time{}
	e.must(w.tidy(0))
	if d := e.disk(); d.Pending != 0 || d.Allocated != 0 {
		t.Fatal("cleanup not resumed")
	}
}

func TestRARVolumeListing(t *testing.T) {
	const service = "Name: QO\nType: Service\nSize: 74\nAttributes: .B\n\n"
	const file = "Name: Video.mkv\nType: File\nSize: 100000000\nRatio: "
	const last = "Name: sub.srt\nType: File\nSize: 19"
	listing := file + "-->\n\n" + service + file + "<->\n\n" + service + file + "<--\n\n" + last
	got, err := members(listing, true)
	if err != nil || len(got) != 2 || got[0].size != 100000000 || got[1].name != "sub.srt" {
		t.Fatalf("%+v: %v", got, err)
	}
	for _, bad := range []string{file + "<--", file + "-->", file + "-->\n\n" + last, "Name: QO\nType: Unix symbolic link", file + "-->\n\n" + file + "<--\nAttributes: lrwxrwxrwx"} {
		if _, err := members(bad, true); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestSeqVolumeAndObfuscatedRepair(t *testing.T) {
	t.Run("lazy_seq_vol_obfuscated_index_skips_damaged_volume", func(t *testing.T) {
		e := newEnv(t)
		out := e.bind("movies")
		e.configure("precheck=false")
		dir := t.TempDir()
		name := "Film.2026.mkv"
		data := []byte("0123456789abcdefghijklmnopqrstuv")
		e.must(os.WriteFile(filepath.Join(dir, name), data, 0600))
		e.tool(dir, "par2", "c", "-q", "-t1", "-s4", "-c4", "-n2", "set.par2", name)

		// Indexer rewrites all PAR2 subjects to .vol-01..03.par2 with the 1-seg
		// index in the middle (vol-02), and yEnc names are fully obfuscated.
		paths, err := filepath.Glob(filepath.Join(dir, "*.par2"))
		e.must(err)
		var indexData []byte
		var vols [][]byte
		for _, p := range paths {
			b := []byte(e.read(p))
			if volumeName.MatchString(p) {
				vols = append(vols, b)
			} else {
				indexData = b
			}
		}
		if len(vols) < 2 || len(indexData) == 0 {
			t.Fatalf("unexpected par2 layout: index=%d vols=%d", len(indexData), len(vols))
		}
		// Ensure recovery volumes are strictly larger than the index in the NZB.
		files := []string{
			e.nntp.postAs("v1", "Film.2026.vol-01.par2", "obfpar2volume0001", vols[0], len(vols[0])/2, len(vols[0])-len(vols[0])/2),
			e.nntp.postAs("idx", "Film.2026.vol-02.par2", "obfpar2index00001", indexData, len(indexData)),
			e.nntp.postAs("v2", "Film.2026.vol-03.par2", "obfpar2volume0002", vols[1], len(vols[1])/2, len(vols[1])-len(vols[1])/2),
			e.nntp.postAs("pay", name, "obfpayload0000001", data, 8, 8, 8, 8),
		}
		// Even with a missing segment in a recovery volume, intact payload skips it.
		e.nntp.lose("v1", 1)
		id := e.post("movies", files...)
		e.call("fetch", id)
		if e.read(filepath.Join(out, "example", name)) != string(data) {
			t.Fatal("published content mismatch")
		}
		if got := e.nntp.fetched("<v1.1@test>") + e.nntp.fetched("<v2.1@test>"); got != 0 {
			t.Fatalf("fetched %d deferred .vol-NN.par2 recovery segments, want 0", got)
		}
	})

	t.Run("renamed_payload_and_damaged_seq_vol_repairs_instead_of_holding", func(t *testing.T) {
		for _, pre := range []string{"false", "true"} {
			t.Run("precheck_"+pre, func(t *testing.T) {
				e := newEnv(t)
				out := e.bind("movies")
				e.configure("precheck=" + pre)
				dir := t.TempDir()
				name := "Movie.2026.mkv"
				data := []byte("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdef")
				e.must(os.WriteFile(filepath.Join(dir, name), data, 0600))
				e.tool(dir, "par2", "c", "-q", "-t1", "-s4", "-c6", "-n2", "set.par2", name)

				paths, err := filepath.Glob(filepath.Join(dir, "*.par2"))
				e.must(err)
				var indexData []byte
				var vols [][]byte
				for _, p := range paths {
					b := []byte(e.read(p))
					if volumeName.MatchString(p) {
						vols = append(vols, b)
					} else {
						indexData = b
					}
				}
				// Subject filename differs from PAR2 FileDesc ("Movie.2026.mkv") and
				// yEnc name is obfuscated; both payload and one volume lose a segment.
				files := []string{
					e.nntp.postAs("idx", "Movie.2026.vol-01.par2", "obfindexname00001", indexData, len(indexData)),
					e.nntp.postAs("pay", "Renamed.Subject.mkv", "obfpayloadname001", data, 8, 8, 8, 8),
					e.nntp.postAs("v1", "Movie.2026.vol-02.par2", "obfvolumename0001", vols[0], len(vols[0])/2, len(vols[0])-len(vols[0])/2),
					e.nntp.postAs("v2", "Movie.2026.vol-03.par2", "obfvolumename0002", vols[1], len(vols[1])/2, len(vols[1])-len(vols[1])/2),
				}
				e.nntp.lose("pay", 2)
				e.nntp.lose("v1", 1)
				id := e.post("movies", files...)
				e.call("fetch", id)
				if e.read(filepath.Join(out, "example", name)) != string(data) {
					t.Fatal("repaired content mismatch")
				}
			})
		}
	})

	t.Run("unrepairable_obfuscated_fails_permanently_instead_of_holding", func(t *testing.T) {
		e := newEnv(t)
		e.bind("movies")
		e.configure("precheck=false")
		dir := t.TempDir()
		name := "Dead.2026.mkv"
		data := []byte("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdef")
		e.must(os.WriteFile(filepath.Join(dir, name), data, 0600))
		e.tool(dir, "par2", "c", "-q", "-t1", "-s4", "-c1", "-n1", "set.par2", name)

		paths, err := filepath.Glob(filepath.Join(dir, "*.par2"))
		e.must(err)
		files := []string{
			e.nntp.postAs("pay", "Renamed.Dead.mkv", "obfdeadpayload001", data, 8, 8, 8, 8),
		}
		for i, p := range paths {
			b := []byte(e.read(p))
			files = append(files, e.nntp.postAs(fmt.Sprintf("p%d", i), fmt.Sprintf("Dead.2026.vol-%02d.par2", i+1), fmt.Sprintf("obfdeadpar00000%d", i), b, len(b)))
		}
		// Lose 3 of 4 payload segments with only 1 recovery block.
		e.nntp.lose("pay", 1)
		e.nntp.lose("pay", 2)
		e.nntp.lose("pay", 3)
		id := e.post("movies", files...)
		if err := e.try("fetch", id); err == nil {
			t.Fatal("expected unrepairable obfuscated release to fail")
		}
		h := e.list("history")
		if len(h) != 1 || h[0].State != "failed" || !strings.Contains(h[0].Reason, "PAR2 repair impossible") {
			t.Fatalf("expected permanent failure in history, got queue=%+v history=%+v", e.list("queue"), h)
		}
		if d := e.disk(); d.Allocated != 0 || d.Reserved != 0 {
			t.Fatalf("disk not cleaned: %+v", d)
		}
	})

	t.Run("identical_obfuscated_yenc_names_across_parity_and_archive", func(t *testing.T) {
		for _, keepParity := range []bool{false, true} {
			t.Run(fmt.Sprintf("keep_parity_%v", keepParity), func(t *testing.T) {
				e := newEnv(t)
				out := e.bind("movies")
				if keepParity {
					e.configure("[category.movies]", "keep_parity=true")
				}
				dir := t.TempDir()
				videoData := []byte("real-video-payload-bytes")
				archiveData := zipFile(t, "ObfFilm.2026.mkv", videoData)
				e.must(os.WriteFile(filepath.Join(dir, "release.zip"), archiveData, 0600))
				e.tool(dir, "par2", "c", "-q", "-t1", "-s16", "-c4", "-n2", "set.par2", "release.zip")

				const sharedYEnc = "a1b2c3d4e5f6789"
				files := []string{
					e.nntp.postAs("arc", "ObfFilm.part01.zip", sharedYEnc, archiveData, len(archiveData)),
					e.nntp.postAs("sfv", "ObfFilm.sfv", sharedYEnc, []byte("release.zip 12345678\n"), 21),
				}
				paths, err := filepath.Glob(filepath.Join(dir, "*.par2"))
				e.must(err)
				for i, p := range paths {
					b := []byte(e.read(p))
					files = append(files, e.nntp.postAs(fmt.Sprintf("par%d", i), fmt.Sprintf("ObfFilm.vol-%02d.par2", i+1), sharedYEnc, b, len(b)))
				}
				id := e.post("movies", files...)
				e.call("fetch", id)
				if e.read(filepath.Join(out, "example", "ObfFilm.2026.mkv")) != string(videoData) {
					t.Fatal("extracted content mismatch")
				}
				// Extraction logs where its time went, member by member.
				var stages string
				e.must(e.db().QueryRow("SELECT stage_log FROM attempts WHERE job=?", id).Scan(&stages))
				if !strings.Contains(stages, fmt.Sprintf("members=1 bytes=%d", len(videoData))) || !strings.Contains(stages, "sync_range_ms=") {
					t.Fatalf("no extraction timing in %s", stages)
				}
			})
		}
	})

	t.Run("partial_nfo_ignored_and_unprotected_partial_video_fails", func(t *testing.T) {
		e := newEnv(t)
		out := e.bind("movies")
		e.configure("precheck=false")
		files := []string{
			e.nntp.post("Good.2026.mkv", []byte("intact-movie-data"), 17),
			e.nntp.post("Good.2026.nfo", []byte("header-notes"), 6, 6),
		}
		e.nntp.lose("Good.2026.nfo", 2)
		id := e.post("movies", files...)
		e.call("fetch", id)
		if e.read(filepath.Join(out, "example", "Good.2026.mkv")) != "intact-movie-data" {
			t.Fatal("intact movie should publish even when optional .nfo is partial")
		}

		// Without PAR2, a partial video must fail permanently rather than hold.
		badID := e.post("movies", e.nntp.post("Broken.2026.mkv", []byte("partial-video-data"), 9, 9))
		e.nntp.lose("Broken.2026.mkv", 2)
		if err := e.try("fetch", badID); err == nil {
			t.Fatal("expected partial unprotected video to fail")
		}
		var failed bool
		for _, h := range e.list("history") {
			if fmt.Sprint(h.ID) == badID && h.State == "failed" {
				failed = true
			}
		}
		if !failed {
			t.Fatalf("expected job %s permanently failed, queue=%+v history=%+v", badID, e.list("queue"), e.list("history"))
		}
	})
}

func TestStat223Body430Repair(t *testing.T) {
	// Providers that answer 223 to STAT while returning 430 to BODY must not
	// trigger repeated pipeline restarts on every subsequent missing article.
	e := newEnv(t)
	out := e.bind("movies")
	e.configure("precheck=false")
	e.nntp.statLies.Store(true)
	dir := t.TempDir()
	name := "StatLie.2026.mkv"
	data := []byte("0123456789abcdefghijklmnopqrstuv")
	e.must(os.WriteFile(filepath.Join(dir, name), data, 0600))
	e.tool(dir, "par2", "c", "-q", "-t1", "-s4", "-c6", "-n2", "set.par2", name)

	paths, err := filepath.Glob(filepath.Join(dir, "*.par2"))
	e.must(err)
	var indexData []byte
	var vols [][]byte
	for _, p := range paths {
		b := []byte(e.read(p))
		if volumeName.MatchString(p) {
			vols = append(vols, b)
		} else {
			indexData = b
		}
	}
	files := []string{
		e.nntp.postAs("idx", "StatLie.2026.vol-01.par2", "statlieidx0000001", indexData, len(indexData)),
		e.nntp.postAs("pay", "StatLie.2026.mkv", "statliepay0000001", data, 8, 8, 8, 8),
		e.nntp.postAs("v1", "StatLie.2026.vol-02.par2", "statlievol0000001", vols[0], len(vols[0])/3, len(vols[0])/3, len(vols[0])-2*(len(vols[0])/3)),
		e.nntp.postAs("v2", "StatLie.2026.vol-03.par2", "statlievol0000002", vols[1], len(vols[1])/2, len(vols[1])-len(vols[1])/2),
	}
	// Lose 1 payload segment and 2 segments inside vol-02 (all lied about by STAT).
	e.nntp.lose("pay", 2)
	e.nntp.lose("v1", 1)
	e.nntp.lose("v1", 2)
	id := e.post("movies", files...)
	e.call("fetch", id)
	if e.read(filepath.Join(out, "example", name)) != string(data) {
		t.Fatal("repaired content mismatch")
	}
	// With inline missing handling after the first missing article, v2
	// segments must be fetched at most once (not re-downloaded per missing
	// article), and nothing probes the outstanding articles with STAT.
	if n := e.nntp.fetched("<v2.1@test>"); n != 1 {
		t.Fatalf("v2.1 fetched %d times, want 1", n)
	}
	if n := e.nntp.stats.Load(); n != 0 {
		t.Fatalf("sent %d STAT commands with pre-check off", n)
	}
}
