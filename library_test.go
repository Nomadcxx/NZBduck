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
		return string(data) == "track two" && len(slots) == 1 && slots[0].(map[string]any)["status"] == "Completed"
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

	id := add("Author - Good Book {{secret}}.nzb", m.post("01.mp3", []byte("track one"), 9),
		m.post("cover.jpg", []byte("art"), 3), m.post("setup.exe", []byte("bad"), 3))
	e.call("process")
	book := filepath.Join(library, "Author - Good Book")
	if e.read(filepath.Join(book, "01.mp3")) != "track one" || e.read(filepath.Join(book, "cover.jpg")) != "art" || state(id) != "claimed" {
		t.Fatalf("handoff %s", state(id))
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
}
