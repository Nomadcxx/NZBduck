package main

import (
	"errors"
	"fmt"
	"go/version"
	"os"
	"os/exec"
	"slices"
	"strings"
)

var installCommands = map[string][]string{
	"pacman": {"pacman", "-S", "--needed", "--noconfirm"},
	"apt":    {"apt-get", "install", "-y"},
	"dnf":    {"dnf", "install", "-y"},
	"zypper": {"zypper", "--non-interactive", "install"},
	"xbps":   {"xbps-install", "-Sy"},
}

func available(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

func platform(release string) (string, string) {
	id := "linux"
	for line := range strings.Lines(release) {
		if s, ok := strings.CutPrefix(strings.TrimSpace(line), "ID="); ok {
			id = strings.Trim(s, "\"'")
		}
	}
	pm := map[string]string{"arch": "pacman", "manjaro": "pacman", "debian": "apt", "ubuntu": "apt", "fedora": "dnf", "rhel": "dnf", "opensuse-leap": "zypper", "opensuse-tumbleweed": "zypper", "void": "xbps"}[id]
	for _, name := range []string{pm, "pacman", "apt", "dnf", "zypper", "xbps"} {
		if name != "" && available(installCommands[name][0]) {
			return id, name
		}
	}
	return id, ""
}

func packageManagedInstall() (bool, error) {
	for _, query := range [][]string{{"pacman", "-Qo"}, {"dpkg", "-S"}, {"rpm", "-qf"}, {"xbps-query", "-o"}} {
		if !available(query[0]) {
			continue
		}
		for _, path := range []string{binary, binary + "-installer", unitPath} {
			if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				return false, err
			}
			err := exec.Command(query[0], query[1], path).Run()
			if err == nil {
				return true, nil
			}
			if e, ok := errors.AsType[*exec.ExitError](err); !ok || e.ExitCode() != 1 {
				return false, fmt.Errorf("cannot check package ownership of %s: %w", path, err)
			}
		}
	}
	return false, nil
}

func packageName(pm, tool string) string {
	switch tool {
	case "bwrap":
		return "bubblewrap"
	case "ionice", "runuser":
		return "util-linux"
	case "nice":
		return "coreutils"
	case "par2":
		if pm != "apt" {
			return "par2cmdline"
		}
	case "7z":
		if pm == "apt" && exec.Command("apt-cache", "show", "7zip").Run() != nil {
			return "p7zip-full"
		}
		return "7zip"
	case "g++":
		switch pm {
		case "pacman", "xbps":
			return "gcc"
		case "dnf", "zypper":
			return "gcc-c++"
		}
	case "go":
		if pm == "apt" {
			return "golang-go"
		}
		if pm == "dnf" {
			return "golang"
		}
	case "node":
		return "nodejs"
	}
	return tool
}

func missing(pm string, build, web bool) (required, optional []string) {
	tools := []string{"bwrap", "ionice", "nice", "runuser"}
	if build {
		tools = append(tools, "go", "gcc", "g++")
		if pm == "dnf" {
			for _, pkg := range []string{"glibc-static", "libstdc++-static"} {
				if exec.Command("rpm", "-q", pkg).Run() != nil {
					required = append(required, pkg)
				}
			}
		}
		if web {
			tools = append(tools, "node", "npm")
		}
	}
	for _, tool := range tools {
		ok := available(tool)
		if tool == "go" && ok {
			v, err := exec.Command("go", "env", "GOVERSION").Output()
			ok = err == nil && version.Compare(strings.TrimSpace(string(v)), "go1.26") >= 0
		}
		if pkg := packageName(pm, tool); !ok && !slices.Contains(required, pkg) {
			required = append(required, pkg)
		}
	}
	for _, names := range [][]string{{"par2", "par2cmdline-turbo", "par2cmdline"}, {"unrar"}, {"7z", "7za", "7zz"}} {
		if !slices.ContainsFunc(names, available) {
			optional = append(optional, packageName(pm, names[0]))
		}
	}
	return
}
