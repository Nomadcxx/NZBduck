package main

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func provision() (int, int, error) {
	if _, err := user.Lookup("nzbduck"); err != nil {
		if _, ok := errors.AsType[user.UnknownUserError](err); !ok {
			return 0, 0, err
		}
		args := []string{"--system", "--home-dir", defaultState, "--shell", "/usr/sbin/nologin", "--no-create-home"}
		if _, err = user.LookupGroup("nzbduck"); err == nil {
			args = append(args, "-g", "nzbduck")
		} else {
			args = append(args, "--user-group")
		}
		if err = command("", "useradd", append(args, "nzbduck")...); err != nil {
			return 0, 0, err
		}
	}
	u, err := user.Lookup("nzbduck")
	if err != nil {
		return 0, 0, err
	}
	g, err := user.LookupGroup("nzbduck")
	if err != nil {
		return 0, 0, err
	}
	uid, e1 := strconv.Atoi(u.Uid)
	gid, e2 := strconv.Atoi(g.Gid)
	if e1 != nil || e2 != nil || uid <= 0 || gid <= 0 || g.Gid != u.Gid {
		return 0, 0, errors.New("expected a dedicated nzbduck:nzbduck account")
	}
	return uid, gid, nil
}

// Descend through trusted parents only. Never follow a link or chown by path.
func prepareRoot(path string, uid, gid int, shared, previous bool) error {
	if err := checkPath(path); err != nil {
		return err
	}
	parent := "/"
	for _, part := range strings.Split(path[1:], "/") {
		f, err := openDir(parent)
		if err != nil {
			return err
		}
		info, err := f.Stat()
		if err != nil {
			f.Close()
			return err
		}
		if info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode().Perm()&0022 != 0 {
			f.Close()
			return fmt.Errorf("%s must be root-owned and not writable by others", parent)
		}
		parent = filepath.Join(parent, part)
		perm := uint32(0755)
		if parent == path {
			perm = 0700
		}
		err = unix.Mkdirat(int(f.Fd()), part, perm)
		f.Close()
		if err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	dir, err := openDir(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	info, err := dir.Stat()
	if err != nil {
		return err
	}
	owner := int(info.Sys().(*syscall.Stat_t).Uid)
	if previous {
		if owner != uid || info.Mode().Perm() != 0700 {
			return fmt.Errorf("existing state must be owned by nzbduck and mode 0700: %s", path)
		}
		return nil
	}
	if err = checkEmpty(dir); err != nil {
		return err
	}
	if owner != 0 && owner != uid {
		return fmt.Errorf("expected root or nzbduck to own %s", path)
	}
	mode := os.FileMode(0700)
	if shared {
		mode = 0770 | os.ModeSetgid
	}
	if err = dir.Chown(uid, gid); err != nil {
		return err
	}
	return dir.Chmod(mode)
}

func (p plan) configureStorage() error {
	if err := p.validateRoots(); err != nil {
		return err
	}
	uid, gid, err := provision()
	if err != nil {
		return err
	}
	sharedGID := gid
	if p.group != "" {
		g, err := user.LookupGroup(p.group)
		if err != nil {
			return err
		}
		sharedGID, err = strconv.Atoi(g.Gid)
		if err != nil || sharedGID <= 0 {
			return errors.New("invalid shared group")
		}
	}
	state := p.paths[0]
	for i, path := range p.paths {
		if path == "" {
			continue
		}
		shared := i >= 2 && i%2 == 0 && p.group != ""
		group := gid
		if shared {
			group = sharedGID
		}
		if err = prepareRoot(path, uid, group, shared, i == 0 && p.previous); err != nil {
			return err
		}
	}
	if state != defaultState && !p.previous {
		if err = writeAtomic(stateFile, []byte(state+"\n")); err != nil {
			return err
		}
	}
	if !p.configured && p.listen != defaultListen {
		f, err := os.OpenFile(filepath.Join(state, "config.toml"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(f, "listen = %q\nfloor_bytes = 1073741824\nprecheck = true\n", p.listen)
		if err = errors.Join(err, f.Chown(uid, gid), f.Close()); err != nil {
			return err
		}
	}
	run := func(args ...string) error {
		cmd := []string{"-u", "nzbduck", "-g", "nzbduck"}
		if p.group != "" {
			cmd = append(cmd, "-G", p.group)
		}
		cmd = append(cmd, "--", binary, "-state", state)
		return command("", "runuser", append(cmd, args...)...)
	}
	if p.sab != "" {
		cmd := "import-sab"
		if strings.EqualFold(filepath.Ext(p.sab), ".conf") {
			cmd = "import-nzbget"
		}
		if err = run(cmd, p.sab); err != nil {
			return fmt.Errorf("import settings as nzbduck (check read access): %w", err)
		}
	}
	if p.paths[1] != "" {
		if err = run("init", p.paths[1]); err != nil {
			return fmt.Errorf("init work directory: %w", err)
		}
	}
	for n, cat := range categories {
		i := 2 + 2*n
		if p.paths[i] == "" {
			continue
		}
		args := []string{"bind", cat, p.paths[i]}
		if p.paths[i+1] != "" {
			args = append(args, p.paths[i+1])
		}
		if err = run(args...); err != nil {
			return fmt.Errorf("bind %s: %w", cat, err)
		}
	}
	return nil
}

var stateNames = []string{"queue.db", "queue.db-wal", "queue.db-shm", "queue.db-journal", "config.toml"}

// No recursive delete, even on a full uninstall. Refuse unknown entries.
func removeState(path string, choice int) error {
	if choice == 0 {
		return nil
	}
	if choice != 1 && choice != 2 {
		return errors.New("invalid removal choice")
	}
	if err := checkPath(path); err != nil {
		return err
	}
	dir, err := lockDir(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !slices.Contains(stateNames, entry.Name()) || !entry.Type().IsRegular() {
			return fmt.Errorf("unexpected state entry %q, refusing removal", entry.Name())
		}
	}
	for _, name := range stateNames {
		if choice == 1 && name == "config.toml" {
			continue
		}
		if err = unix.Unlinkat(int(dir.Fd()), name, 0); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if choice == 2 {
		return unix.Rmdir(path)
	}
	return nil
}
