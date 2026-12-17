package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

const (
	binDir       = "/usr/bin"
	binary       = binDir + "/nzbduck"
	unit         = "nzbduck.service"
	unitPath     = "/usr/lib/systemd/system/" + unit
	overridePath = "/etc/systemd/system/" + unit + ".d/override.conf"
)

var errRestore = errors.New("binary rollback failed")
var binaries = []string{"nzbduck", "nzbduck-installer"}

func lockDir(path string) (*os.File, error) {
	dir, err := openDir(path)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		dir.Close()
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return dir, nil
}

func buildBinaries(source, stage string) error {
	for i, name := range binaries {
		args := []string{"build", "-p", "2", "-trimpath", "-o", filepath.Join(stage, name)}
		if i == 0 {
			args = append(args, "-tags", "netgo osusergo", "-ldflags", "-s -w -linkmode external -extldflags -static", ".")
		} else {
			args = append(args, "./cmd/installer")
		}
		if err := command(source, "go", args...); err != nil {
			return fmt.Errorf("build %s: %w", name, err)
		}
		if err := os.Chmod(filepath.Join(stage, name), 0755); err != nil {
			return err
		}
	}
	return nil
}

// The caller holds the destination lock until service verification finishes.
func publish(stage, dest string, finish, recoverService func() error) (err error) {
	backups := map[string]string{}
	for _, name := range binaries {
		path := filepath.Join(dest, name)
		info, e := os.Lstat(path)
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			return e
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("refusing to replace %s", path)
		}
		backup := filepath.Join(stage, name+".previous")
		if e = os.Link(path, backup); e != nil {
			return e
		}
		backups[name] = backup
	}
	var published []string
	defer func() {
		if err == nil {
			return
		}
		for _, name := range published {
			path := filepath.Join(dest, name)
			var e error
			if prev := backups[name]; prev != "" {
				e = os.Rename(prev, path)
			} else {
				e = os.Remove(path)
			}
			if e != nil {
				err = errors.Join(err, errRestore, fmt.Errorf("restore %s from %s: %w", name, stage, e))
			}
		}
		if len(published) == len(binaries) {
			err = errors.Join(err, recoverService())
		}
	}()
	// ponytail: atomic per file. Use a versioned directory switch for power-loss atomicity across both files.
	for _, name := range binaries {
		if err = os.Rename(filepath.Join(stage, name), filepath.Join(dest, name)); err != nil {
			return err
		}
		published = append(published, name)
	}
	return finish()
}
