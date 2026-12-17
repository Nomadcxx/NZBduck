package main

import (
	"os"
	"strings"
	"testing"
)

func TestRoots(t *testing.T) {
	base := t.TempDir()
	p := plan{paths: [8]string{base + "/state", base + "/work", base + "/out"}}
	if err := p.validateRoots(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"/", "out", base + "/out/../escape", base + "/work", base + "/state/output", base, base + "/a\nExecStart=x", base + "/%h"} {
		q := p
		q.paths[2] = bad
		if q.validateRoots() == nil {
			t.Error(bad)
		}
	}
	p.paths[3] = base + "/stage"
	if p.validateRoots() == nil {
		t.Fatal("accepted same-device stage")
	}
	p.paths[3] = ""
	if err := os.Mkdir(p.paths[1], 0700); err != nil {
		t.Fatal(err)
	}
	write(t, p.paths[1]+"/keep", "mine")
	if err := p.validateRoots(); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatal(err)
	}
	if !exists(p.paths[1] + "/keep") {
		t.Fatal("file lost")
	}
	if err := os.Symlink(base, base+"/alias"); err != nil {
		t.Fatal(err)
	}
	p.paths[1] = base + "/alias/missing"
	if p.validateRoots() == nil {
		t.Fatal("followed symlink")
	}
}

func TestServiceInput(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:8080", "[::1]:1234"} {
		if err := (plan{listen: addr}).validateService(); err != nil {
			t.Fatal(err)
		}
	}
	for _, addr := range []string{"", ":80", "0.0.0.0:8080", "127.0.0.1:65536", "127.0.0.1:0", "[::1%zone]:88"} {
		if (plan{listen: addr}).validateService() == nil {
			t.Error(addr)
		}
	}
	for _, group := range []string{"root", "media\nExecStart=x", "media users", "-admin", "123"} {
		if (plan{listen: defaultListen, group: group}).validateService() == nil {
			t.Error(group)
		}
	}
}
