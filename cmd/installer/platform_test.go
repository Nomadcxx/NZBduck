package main

import (
	"os"
	"slices"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0755); err != nil {
		t.Fatal(err)
	}
}

func TestPlatform(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if _, pm := platform("ID=unknown"); pm != "" {
		t.Fatal(pm)
	}
	for _, cmd := range installCommands {
		write(t, dir+"/"+cmd[0], "#!/bin/sh\nexit 0\n")
	}
	for distro, pm := range map[string]string{"arch": "pacman", "debian": "apt", "fedora": "dnf", "opensuse-leap": "zypper", "void": "xbps"} {
		id, got := platform("ID_LIKE=debian\nID=\"" + distro + "\"\n")
		if id != distro || got != pm {
			t.Fatal(id, got)
		}
		par, seven := "par2cmdline", "7zip"
		if pm == "apt" {
			par, seven = "par2", "p7zip-full"
		}
		for tool, pkg := range map[string]string{"bwrap": "bubblewrap", "par2": par, "unrar": "unrar", "7z": seven, "ionice": "util-linux", "nice": "coreutils"} {
			if v := packageName(pm, tool); v != pkg {
				t.Errorf("%s %s: %s", pm, tool, v)
			}
		}
	}
	for _, s := range []string{"par2cmdline-turbo", "7zz", "unrar"} {
		write(t, dir+"/"+s, "")
	}
	required, optional := missing("pacman", true, true)
	if !slices.Equal(required, []string{"bubblewrap", "util-linux", "coreutils", "go", "gcc", "nodejs", "npm"}) || len(optional) > 0 {
		t.Fatal(required, optional)
	}
}
