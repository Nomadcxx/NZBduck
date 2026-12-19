package main

import (
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	defaultState  = "/var/lib/nzbduck"
	defaultListen = "127.0.0.1:8080"
	stateFile     = "/etc/nzbduck-installer.state"
)

var categories = []string{"default", "tv", "movies"}
var fields = []string{"State", "Work", "Default", "Default stage", "TV", "TV stage", "Movies", "Movies stage", "Media group", "First listen", ".ini or .conf", "Enable systemd"}

const (
	groupIndex  = 8
	listenIndex = 9
	sabIndex    = 10
	systemIndex = 11
)

// Use the same literal path in systemd directives and CLI arguments.
var safePath = regexp.MustCompile(`^/[a-zA-Z0-9_./+-]+$`)
var safeGroup = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_-]{0,31}$`)

func checkPath(p string) error {
	if !safePath.MatchString(p) || p == "/" || filepath.Clean(p) != p {
		return errors.New("use a clean absolute path without spaces or special characters")
	}
	return nil
}

func openDir(p string) (*os.File, error) {
	fd, err := unix.Openat2(unix.AT_FDCWD, p, &unix.OpenHow{Flags: unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_RDONLY, Resolve: unix.RESOLVE_NO_SYMLINKS})
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", p, err)
	}
	return os.NewFile(uintptr(fd), p), nil
}

func checkEmpty(f *os.File) error {
	_, err := f.Readdirnames(1)
	if err == io.EOF {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("%s is not empty. Choose a new directory", f.Name())
}

// A missing directory inherits its nearest parent's filesystem.
func rootDevice(p string, existingState bool) (uint64, error) {
	for path := p; ; path = filepath.Dir(path) {
		dir, err := openDir(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, err
		}
		defer dir.Close()
		if path == p && !existingState {
			if err = checkEmpty(dir); err != nil {
				return 0, err
			}
		}
		info, err := dir.Stat()
		if err != nil {
			return 0, err
		}
		return info.Sys().(*syscall.Stat_t).Dev, nil
	}
}

func (p plan) validateRoots() error {
	var devices [8]uint64
	if p.paths[0] == "" {
		return errors.New("state directory required")
	}
	if p.previous && p.paths[0] != p.original {
		return errors.New("cannot move existing state")
	}
	for i, path := range p.paths {
		if path == "" {
			continue
		}
		if err := checkPath(path); err != nil {
			return fmt.Errorf("%s: %w", fields[i], err)
		}
		if p.system {
			for _, hidden := range []string{"/home/", "/root/", "/tmp/", "/var/tmp/", "/run/user/"} {
				if strings.HasPrefix(path+"/", hidden) {
					return fmt.Errorf("%s is hidden by the service sandbox", path)
				}
			}
		}
		for _, other := range p.paths[:i] {
			if other != "" && (strings.HasPrefix(path+"/", other+"/") || strings.HasPrefix(other+"/", path+"/")) {
				return fmt.Errorf("roots overlap: %s and %s", path, other)
			}
		}
		dev, err := rootDevice(path, i == 0 && p.previous)
		if err != nil {
			return err
		}
		devices[i] = dev
	}
	for n, cat := range categories {
		i := 2 + 2*n
		out, stage := p.paths[i], p.paths[i+1]
		if out == "" && stage == "" {
			continue
		}
		if p.paths[1] == "" || out == "" {
			return fmt.Errorf("%s needs both work and completion roots", cat)
		}
		if (devices[1] != devices[i]) != (stage != "") {
			return fmt.Errorf("%s needs a stage only across filesystems", cat)
		}
		if stage != "" && devices[i] != devices[i+1] {
			return fmt.Errorf("%s stage must share the completion filesystem", cat)
		}
	}
	return nil
}

func (p plan) validateService() error {
	if p.group != "" {
		if !safeGroup.MatchString(p.group) {
			return errors.New("invalid media group")
		}
		if g, err := user.LookupGroup(p.group); err != nil {
			return fmt.Errorf("media group: %w", err)
		} else if g.Gid == "0" {
			return errors.New("use an unprivileged media group")
		}
	}
	a, err := netip.ParseAddrPort(p.listen)
	if err != nil || a.Port() == 0 || !a.Addr().IsLoopback() || a.Addr().Zone() != "" {
		return errors.New("use a loopback IP and port 1-65535 until web setup")
	}
	if p.sab != "" {
		if err := checkPath(p.sab); err != nil {
			return err
		}
		if info, err := os.Lstat(p.sab); err != nil || !info.Mode().IsRegular() {
			return errors.New("choose an existing regular SABnzbd .ini or NZBGet .conf file")
		}
	}
	if p.system && !exists("/run/systemd/system") {
		return errors.New("systemd is not running. Turn off Enable systemd")
	}
	return nil
}
