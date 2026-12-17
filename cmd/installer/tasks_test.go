package main

import (
	"os"
	"strings"
	"testing"
)

func TestOverride(t *testing.T) {
	p := plan{paths: [8]string{defaultState, "/srv/work", "/srv/default", "", "/mnt/tv", "/mnt/stage", "/srv/movies"}, group: "media"}
	want := "[Service]\nSupplementaryGroups=media\nReadWritePaths=/srv/work\nReadWritePaths=/srv/default\nReadWritePaths=/mnt/tv\nReadWritePaths=/mnt/stage\nReadWritePaths=/srv/movies\n"
	if got := p.override(); got != want {
		t.Fatal(got)
	}
	p.paths[0] = "/srv/state"
	if got := p.override(); !strings.Contains(got, "ExecStart=/usr/bin/nzbduck -state /srv/state serve\n") {
		t.Fatal(got)
	}
}

func TestUninstallPreservation(t *testing.T) {
	for choice := range removalOptions {
		base := t.TempDir()
		state := base + "/state"
		if err := os.Mkdir(state, 0700); err != nil {
			t.Fatal(err)
		}
		for _, name := range stateNames {
			write(t, state+"/"+name, "state")
		}
		media := base + "/media"
		if err := os.Mkdir(media, 0700); err != nil {
			t.Fatal(err)
		}
		write(t, media+"/movie", "movie")
		if err := removeState(state, choice); err != nil {
			t.Fatal(err)
		}
		if !exists(media+"/movie") || exists(state) != (choice != 2) {
			t.Fatal(choice)
		}
		for _, name := range stateNames {
			if exists(state+"/"+name) != (choice == 0 || choice == 1 && name == "config.toml") {
				t.Fatal(choice, name)
			}
		}
	}
	state := t.TempDir()
	write(t, state+"/queue.db", "keep")
	if err := os.Symlink(t.TempDir(), state+"/unknown"); err != nil {
		t.Fatal(err)
	}
	if removeState(state, 2) == nil || !exists(state+"/queue.db") {
		t.Fatal("removed unrecognized state")
	}
	if removeState(state+"/unknown", 2) == nil {
		t.Fatal("followed state symlink")
	}
}

func TestClearGrants(t *testing.T) {
	path := t.TempDir() + "/override.conf"
	manual := "[Service]\nEnvironment=KEEP=1\n"
	block := beginOverride + "[Service]\nReadWritePaths=/srv/custom\n" + endOverride
	write(t, path, manual+block+block)
	if err := clearGrants(path); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != manual {
		t.Fatal(err, string(data))
	}
	write(t, path, block)
	if err := clearGrants(path); err != nil || exists(path) {
		t.Fatal("stale grants", err)
	}
}
