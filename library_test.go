package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLibraryHandoff moves verified audio jobs into a populated library and
// leaves collisions, books without audio and the library's own files alone.
// The cross-device case matches production: work on one filesystem, the
// completion root, its staging sibling and the library on another.
func TestLibraryHandoff(t *testing.T) {
	t.Run("same-device", func(t *testing.T) {
		e := newEnv(t)
		libraryHandoff(t, e, e.bind("audio"), e.base)
	})
	t.Run("cross-device", func(t *testing.T) {
		if !inMountNamespace(t) {
			return
		}
		e := newEnv(t)
		dest := mount(t, 16)
		out, stage := filepath.Join(dest, "audio"), filepath.Join(dest, "stage")
		e.must(os.Mkdir(out, 0700))
		e.must(os.Mkdir(stage, 0700))
		e.call("bind", "audio", out, stage)
		libraryHandoff(t, e, out, dest)
	})
}

// TestSABLibraryHandoff queues an audio NZB through SAB addfile and lets the
// running worker publish and hand it off without any explicit command.
func TestSABLibraryHandoff(t *testing.T) {
	a := newAPIEnv(t, true)
	out := filepath.Join(a.base, "audio")
	library := filepath.Join(a.base, "library")
	a.must(os.Mkdir(out, 0700))
	a.must(os.Mkdir(library, 0755))
	a.must(a.daemon.bindCategoryRoot("audio", []string{out}))
	a.must(a.daemon.updateConfig(func(c *config) error {
		c.Categories = map[string]policy{"audio": {Library: library}}
		return nil
	}))
	nzb := "<nzb>" + a.nntp.post("01.mp3", []byte("track"), 5) + a.nntp.post("02.mp3", []byte("track two"), 9) + "</nzb>"
	if add := a.sabAddFile(a.nzbKey, "Narrated Book {{pw}}.nzb", "audio", "", nzb); add["status"] != true {
		t.Fatalf("addfile %+v", add)
	}
	book := filepath.Join(library, "Narrated Book")
	a.eventually("audio handed off", func() bool {
		data, _ := os.ReadFile(filepath.Join(book, "02.mp3"))
		h := a.sabGet("mode=history&output=json&category=audio&apikey=" + a.apiKey)
		slots := h["history"].(map[string]any)["slots"].([]any)
		return string(data) == "track two" && len(slots) == 1 && slots[0].(map[string]any)["status"] == "Completed" && slots[0].(map[string]any)["storage"] == book
	})
	var state string
	a.must(a.daemon.db.QueryRow("SELECT state FROM jobs WHERE category='audio'").Scan(&state))
	if names, _ := os.ReadDir(out); state != "claimed" || len(names) != 1 {
		t.Fatalf("completion root %s %v", state, names)
	}
}

func libraryHandoff(t *testing.T, e *env, out, parent string) {
	library := filepath.Join(parent, "library")
	e.must(os.Mkdir(library, 0700))
	e.must(os.Chmod(library, 0755))
	taken := filepath.Join(library, "Taken Book")
	e.must(os.Mkdir(taken, 0700))
	e.must(os.WriteFile(filepath.Join(taken, "mine.mp3"), []byte("owner"), 0600))
	e.configure("[category.audio]", fmt.Sprintf("library=%q", library))
	m := e.nntp
	add := func(name string, files ...string) string {
		e.nzb = filepath.Join(e.base, name)
		id := e.post("audio", files...)
		e.call("fetch", id)
		return id
	}
	state := func(id string) string {
		for _, j := range e.list("history") {
			if fmt.Sprint(j.ID) == id {
				return j.State
			}
		}
		return ""
	}

	storage := func(id string) (path string) {
		e.must(e.db().QueryRow("SELECT "+publishedPath+` FROM jobs j JOIN publications pub ON pub.attempt=j.attempt
			LEFT JOIN roots r ON r.category=j.category AND r.staging=0 WHERE j.id=?`, id).Scan(&path))
		return path
	}

	id := add("Author - Good Book {{secret}}.nzb", m.post("01.mp3", []byte("track one"), 9),
		m.post("cover.jpg", []byte("art"), 3), m.post("setup.exe", []byte("bad"), 3))
	e.call("process")
	book := filepath.Join(library, "Author - Good Book")
	if e.read(filepath.Join(book, "01.mp3")) != "track one" || e.read(filepath.Join(book, "cover.jpg")) != "art" || state(id) != "claimed" {
		t.Fatalf("handoff %s", state(id))
	}
	if got := storage(id); got != book {
		t.Fatalf("storage after handoff %q", got)
	}
	if _, err := os.Stat(filepath.Join(book, "setup.exe")); !os.IsNotExist(err) {
		t.Fatal("unsafe file reached the library")
	}
	dir, err := os.Stat(book)
	e.must(err)
	file, err := os.Stat(filepath.Join(book, "01.mp3"))
	e.must(err)
	if dir.Mode().Perm() != 0775 || file.Mode().Perm() != 0664 {
		t.Fatalf("modes %v %v", dir.Mode(), file.Mode())
	}

	for name, entry := range map[string]string{
		"Taken Book.nzb": m.post("taken.mp3", []byte("other"), 5),
		"Notes.nzb":      m.post("notes.txt", []byte("text"), 4),
	} {
		id := add(name, entry)
		e.call("process")
		var problem string
		e.must(e.db().QueryRow("SELECT problem FROM publications WHERE attempt=(SELECT attempt FROM jobs WHERE id=?)", id).Scan(&problem))
		if !strings.Contains(problem, "needs review") || state(id) != "completed" {
			t.Fatalf("%s handed off: %q %s", name, problem, state(id))
		}
		if _, err := os.Stat(filepath.Join(out, strings.TrimSuffix(name, ".nzb"))); err != nil {
			t.Fatalf("%s left the completion root: %v", name, err)
		}
		if got := storage(id); got != filepath.Join(out, strings.TrimSuffix(name, ".nzb")) {
			t.Fatalf("%s storage without a handoff %q", name, got)
		}
	}
	if names, _ := os.ReadDir(taken); len(names) != 1 || e.read(filepath.Join(taken, "mine.mp3")) != "owner" {
		t.Fatal("collision touched the library")
	}

	archive := zipFile(t, "disc/02.m4b", []byte("chapter"))
	id = add("Second Book.nzb", m.post("book.zip", archive, len(archive)))
	if !e.crash("handed-off", "", "process") {
		t.Fatal("missed crash")
	}
	e.call("process")
	if e.read(filepath.Join(library, "Second Book", "02.m4b")) != "chapter" || state(id) != "claimed" {
		t.Fatal("interrupted handoff")
	}
	if got := storage(id); got != filepath.Join(library, "Second Book") {
		t.Fatalf("storage after an interrupted handoff %q", got)
	}
}

func TestCategoryWorkRootAndLibraryAny(t *testing.T) {
	t.Run("separate_device_work_and_library_any_games", func(t *testing.T) {
		if !inMountNamespace(t) {
			return
		}
		e := newEnv(t)
		dest := mount(t, 16)
		out := filepath.Join(dest, "complete")
		work := filepath.Join(dest, "work")
		games := filepath.Join(dest, "GAMES")
		e.must(os.Mkdir(out, 0770))
		e.must(os.Mkdir(work, 0700))
		e.must(os.Mkdir(games, 0775))
		e.must(os.Chmod(games, 0775))
		taken := filepath.Join(games, "Existing Game")
		e.must(os.Mkdir(taken, 0700))
		e.must(os.WriteFile(filepath.Join(taken, "orig.iso"), []byte("keep-me"), 0600))

		// Reject work root on a different device than completion.
		wrongWork := filepath.Join(e.base, "wrong-work")
		e.must(os.Mkdir(wrongWork, 0700))
		if err := e.try("bind", "software", out, "--work", wrongWork); err == nil || !strings.Contains(err.Error(), "share a filesystem") {
			t.Fatalf("expected same-filesystem error, got %v", err)
		}

		e.call("bind", "software", out, "--work", work)
		e.configure("[category.software]", fmt.Sprintf("library=%q", games), "content=\"any\"")

		// Direct release with ISO + EXE + BIN + NFO.
		e.nzb = filepath.Join(e.base, "Big RPG v1.0.nzb")
		id := e.post("software",
			e.nntp.post("disc1.iso", []byte("iso-bytes"), 9),
			e.nntp.post("setup.exe", []byte("exe-bytes"), 9),
			e.nntp.post("data.bin", []byte("bin-bytes"), 9),
			e.nntp.post("info.nfo", []byte("nfo-bytes"), 9),
		)
		e.call("fetch", id)
		e.call("process")

		// Global download root must have remained completely untouched.
		globalEntries, err := os.ReadDir(e.root)
		e.must(err)
		if len(globalEntries) != 1 || globalEntries[0].Name() != marker {
			t.Fatalf("global download root touched by per-category work job: %v", globalEntries)
		}
		// Per-category work dir must be clean after disposal.
		workEntries, err := os.ReadDir(work)
		e.must(err)
		if len(workEntries) != 1 || workEntries[0].Name() != marker {
			t.Fatalf("leftover entries in category work root: %v", workEntries)
		}
		gameDir := filepath.Join(games, "Big RPG v1.0")
		for fname, want := range map[string]string{
			"disc1.iso": "iso-bytes",
			"setup.exe": "exe-bytes",
			"data.bin":  "bin-bytes",
			"info.nfo":  "nfo-bytes",
		} {
			if got := e.read(filepath.Join(gameDir, fname)); got != want {
				t.Fatalf("%s = %q, want %q", fname, got, want)
			}
		}
		// Archived game release also hands off cleanly.
		arc := zipFile(t, "Installer/game.iso", []byte("zipped-iso"))
		e.nzb = filepath.Join(e.base, "Archived Game.nzb")
		id2 := e.post("software", e.nntp.post("pack.zip", arc, len(arc)))
		e.call("fetch", id2)
		e.call("process")
		if got := e.read(filepath.Join(games, "Archived Game", "game.iso")); got != "zipped-iso" {
			t.Fatalf("archived game handoff = %q", got)
		}

		// Collision with an existing game leaves existing library folder untouched.
		e.nzb = filepath.Join(e.base, "Existing Game.nzb")
		id3 := e.post("software", e.nntp.post("new.iso", []byte("new-data"), 8))
		e.call("fetch", id3)
		e.call("process")
		if got := e.read(filepath.Join(taken, "orig.iso")); got != "keep-me" {
			t.Fatalf("existing game overwritten: %q", got)
		}
		var problem string
		e.must(e.db().QueryRow("SELECT problem FROM publications WHERE attempt=(SELECT attempt FROM jobs WHERE id=?)", id3).Scan(&problem))
		if !strings.Contains(problem, "library already has") {
			t.Fatalf("expected collision review problem, got %q", problem)
		}
		e.call("claim", id3)

		rep := e.disk()
		if rep.Unresolved != 0 || len(rep.Unknown) != 0 || rep.Allocated != 0 {
			t.Fatalf("dirty disk report: %+v", rep)
		}
		foundWorkPath := false
		for _, o := range rep.Outputs {
			if o.Category == "software" {
				foundWorkPath = o.WorkPath == work
				if len(o.Unknown) != 0 {
					t.Fatalf("unexpected software unknowns: %v", o.Unknown)
				}
			}
		}
		if !foundWorkPath {
			t.Fatalf("software output report missing work_path: %+v", rep.Outputs)
		}
	})

	t.Run("per_device_reservation_isolation_and_discard", func(t *testing.T) {
		if !inMountNamespace(t) {
			return
		}
		e := newEnv(t)
		small := mount(t, 4)
		big := mount(t, 16)
		// Put global download root on the 4 MiB filesystem and software on the 16 MiB filesystem.
		e.state = filepath.Join(e.base, "state2")
		e.root = filepath.Join(small, "global-work")
		e.must(os.Mkdir(e.root, 0700))
		e.call("init", e.root)
		e.configure("precheck=false")

		smallOut := filepath.Join(small, "default-out")
		e.must(os.Mkdir(smallOut, 0770))
		e.call("bind", "default", smallOut)

		bigOut := filepath.Join(big, "software-out")
		bigWork := filepath.Join(big, "software-work")
		e.must(os.Mkdir(bigOut, 0770))
		e.must(os.Mkdir(bigWork, 0700))
		e.call("bind", "software", bigOut, "--work", bigWork)

		// A 1.5 MiB payload requires ~4.5 MiB (3x) which cannot fit on the 4 MiB global root,
		// but fits easily on the 16 MiB per-category work root.
		blob := make([]byte, 1500<<10)
		for i := range blob {
			blob[i] = byte(i)
		}
		e.nzb = filepath.Join(e.base, "SmallDriveBlocked.nzb")
		idBlocked := e.post("default", e.nntp.post("too-big.bin", blob, 500<<10, 500<<10, 500<<10))
		if err := e.try("fetch", idBlocked); err == nil || !strings.Contains(err.Error(), "disk space") {
			t.Fatalf("expected global root space limit on small fs, got %v", err)
		}
		e.call("discard", idBlocked)

		e.nzb = filepath.Join(e.base, "BigDriveFits.nzb")
		idFits := e.post("software", e.nntp.post("game.iso", blob, 500<<10, 500<<10, 500<<10))
		e.call("fetch", idFits)
		e.call("process")
		if got := e.read(filepath.Join(bigOut, "BigDriveFits", "game.iso")); len(got) != len(blob) {
			t.Fatalf("software output length = %d, want %d", len(got), len(blob))
		}
		e.call("claim", idFits)

		// Mid-download discard cleans up per-category work root cleanly.
		e.nzb = filepath.Join(e.base, "MidDiscard.nzb")
		idMid := e.post("software",
			e.nntp.post("part1.iso", []byte("abcd"), 4),
			e.nntp.post("part2.iso", []byte("efgh"), 4),
		)
		doneFiles := 0
		inject(t, func(point string) error {
			if point == "file-done" {
				doneFiles++
				if doneFiles == 1 {
					return fmt.Errorf("stop mid-download")
				}
			}
			return nil
		})
		if err := e.try("fetch", idMid); err == nil {
			t.Fatal("expected injected stop")
		}
		inject(t, func(string) error { return nil })
		e.call("discard", idMid)
		entries, err := os.ReadDir(bigWork)
		e.must(err)
		if len(entries) != 1 || entries[0].Name() != marker {
			t.Fatalf("leftover files in per-category work root after discard: %v", entries)
		}
		rep := e.disk()
		if rep.Unresolved != 0 || len(rep.Unknown) != 0 || rep.Pending != 0 {
			t.Fatalf("dirty disk report after discard: %+v", rep)
		}
	})

	t.Run("api_bind_work_path_and_library_any", func(t *testing.T) {
		a := newAPIEnv(t, true)
		out := filepath.Join(a.base, "software-out")
		work := filepath.Join(a.base, "software-work")
		games := filepath.Join(a.base, "GAMES")
		a.must(os.Mkdir(out, 0770))
		a.must(os.Mkdir(work, 0700))
		a.must(os.Mkdir(games, 0775))

		// Reject stage_path + work_path together.
		stage := filepath.Join(a.base, "software-stage")
		a.must(os.Mkdir(stage, 0700))
		if err := a.daemon.bindCategoryRootWithWork("software", out, stage, work); err == nil {
			t.Fatal("expected rejection when both stage_path and work_path are supplied")
		}

		a.must(a.daemon.bindCategoryRootWithWork("software", out, "", work))
		a.must(a.daemon.updateConfig(func(c *config) error {
			c.Categories = map[string]policy{"software": {Library: games, Content: "any"}}
			return nil
		}))
		nzb := "<nzb>" + a.nntp.post("game.iso", []byte("game-iso"), 8) + a.nntp.post("setup.exe", []byte("setup"), 5) + "</nzb>"
		if add := a.sabAddFile(a.nzbKey, "Cool Game.nzb", "software", "", nzb); add["status"] != true {
			t.Fatalf("addfile %+v", add)
		}
		gameDir := filepath.Join(games, "Cool Game")
		a.eventually("software handed off", func() bool {
			iso, _ := os.ReadFile(filepath.Join(gameDir, "game.iso"))
			exe, _ := os.ReadFile(filepath.Join(gameDir, "setup.exe"))
			var st string
			_ = a.daemon.db.QueryRow("SELECT state FROM jobs WHERE category='software'").Scan(&st)
			return string(iso) == "game-iso" && string(exe) == "setup" && st == "claimed"
		})
	})
}
