package main

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

const maxWatchRejected = 4096

// watchReject remembers a file the watch folder refused until it changes.
type watchReject struct {
	mtime        int64
	name, reason string
}

// watchRejects maps a file's device, inode and size to its refusal.
type watchRejects map[string]watchReject

// watchRejectView is a refused file as the API shows it.
type watchRejectView struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

func (r watchRejects) list() []watchRejectView {
	out := make([]watchRejectView, 0, len(r))
	for _, v := range r {
		out = append(out, watchRejectView{v.name, v.reason})
	}
	slices.SortFunc(out, func(a, b watchRejectView) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// watchedName reports whether the watch folder ingests a file by its name.
func watchedName(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, ".nzb") || strings.HasSuffix(lower, ".nzb.gz") || strings.HasSuffix(lower, ".zip")
}

// watchNZB returns the NZB a watched file holds: the file itself, its gzip
// content, or the one .nzb inside a zip, never more than maxNZBSize.
func watchNZB(name string, data []byte) (string, []byte, error) {
	lower := strings.ToLower(name)
	readAll := func(r io.Reader) ([]byte, error) {
		out, err := io.ReadAll(io.LimitReader(r, maxNZBSize+1))
		if err == nil && len(out) > maxNZBSize {
			err = errNZBSize
		}
		return out, err
	}
	switch {
	case strings.HasSuffix(lower, ".nzb.gz"):
		gz, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return "", nil, errors.New("not a valid gzip file")
		}
		out, err := readAll(gz)
		if err != nil && !errors.Is(err, errNZBSize) {
			err = errors.New("not a valid gzip file")
		}
		return name[:len(name)-len(".gz")], out, err
	case strings.HasSuffix(lower, ".zip"):
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return "", nil, errors.New("not a valid zip file")
		}
		var nzbs []*zip.File
		for _, f := range zr.File {
			if !f.FileInfo().IsDir() && strings.HasSuffix(strings.ToLower(f.Name), ".nzb") {
				nzbs = append(nzbs, f)
			}
		}
		if len(nzbs) != 1 {
			return "", nil, errors.New("a zip must hold exactly one .nzb file")
		}
		rc, err := nzbs[0].Open()
		if err != nil {
			return "", nil, errors.New("not a valid zip file")
		}
		defer rc.Close()
		out, err := readAll(rc)
		if err != nil && !errors.Is(err, errNZBSize) {
			err = errors.New("not a valid zip file")
		}
		inner := path.Base(strings.ReplaceAll(nzbs[0].Name, "\\", "/"))
		if !validName(inner) {
			inner = name[:len(name)-len(".zip")] + ".nzb"
		}
		return inner, out, err
	}
	return name, data, nil
}

func watchDirOverlapsRoots(db *sql.DB, statePath, watchPath string) error {
	watchAbs, err := filepath.Abs(strings.TrimSpace(watchPath))
	if err != nil {
		return err
	}
	used := []string{statePath}
	rows, err := db.Query("SELECT path FROM download_root UNION SELECT path FROM roots")
	if err != nil {
		return err
	}
	for rows.Next() {
		var p string
		if err = rows.Scan(&p); err != nil {
			rows.Close()
			return err
		}
		used = append(used, p)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	for _, other := range used {
		if other == "" {
			continue
		}
		if overlaps(other, watchAbs) || overlaps(watchAbs, other) {
			return errors.New("watch_dir must not overlap state, download, completion or staging roots")
		}
	}
	return nil
}

// scanWatchDir ingests valid .nzb files from cfg.WatchDir (and immediate
// subdirectories named after bound categories). An input file is removed only
// after the job and original NZB commit to SQLite and only via identity-checked
// quarantine (removeOwned). Invalid files stay untouched and warn once.
func scanWatchDir(db *sql.DB, state *os.File, cfg config, logger *log.Logger, rejected watchRejects) error {
	return scanWatchDirNotify(db, state, cfg, logger, rejected, nil)
}

func scanWatchDirNotify(db *sql.DB, state *os.File, cfg config, logger *log.Logger, rejected watchRejects, onQueued func(int64)) error {
	if strings.TrimSpace(cfg.WatchDir) == "" {
		return nil
	}
	if err := watchDirOverlapsRoots(db, state.Name(), cfg.WatchDir); err != nil {
		return err
	}
	fd, err := unix.Openat2(unix.AT_FDCWD, cfg.WatchDir, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return fmt.Errorf("watch folder %s: %w", cfg.WatchDir, err)
	}
	dir := os.NewFile(uintptr(fd), cfg.WatchDir)
	defer dir.Close()

	seen := map[string]bool{}
	defaultCat := cfg.WatchCategory
	if defaultCat == "" {
		defaultCat = "default"
	}
	if err := scanWatchFolder(db, state, cfg, dir, defaultCat, logger, rejected, seen, onQueued); err != nil {
		return err
	}
	names, err := readNames(dir)
	if err != nil {
		return err
	}
	for _, name := range names {
		if strings.HasPrefix(name, ".") || !categoryName.MatchString(name) {
			continue
		}
		cat := strings.ToLower(name)
		if cat != "default" && cfg.roots[cat] == nil && cfg.roots[name] == nil {
			continue
		}
		if cfg.roots[name] != nil {
			cat = name
		}
		sub, err := openChild(dir, name, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		if err != nil {
			continue
		}
		_ = scanWatchFolder(db, state, cfg, sub, cat, logger, rejected, seen, onQueued)
		sub.Close()
	}
	for k := range rejected {
		if !seen[k] {
			delete(rejected, k)
		}
	}
	return nil
}

func scanWatchFolder(db *sql.DB, state *os.File, cfg config, dir *os.File, cat string, logger *log.Logger, rejected watchRejects, seen map[string]bool, onQueued func(int64)) error {
	names, err := readNames(dir)
	if err != nil {
		return err
	}
	for _, name := range names {
		if strings.HasPrefix(name, ".") || !watchedName(name) {
			continue
		}
		recordRejected := func(key string, mtime int64, err error) {
			if len(rejected) >= maxWatchRejected {
				clear(rejected)
			}
			rejected[key] = watchReject{mtime, cleanJobName(name), err.Error()}
			if logger != nil {
				logger.Printf("watch folder: rejected %s: %v", cleanJobName(name), err)
			}
		}
		f, err := openChild(dir, name, unix.O_RDONLY, 0)
		if err != nil {
			continue
		}
		var st unix.Stat_t
		if err = unix.Fstat(int(f.Fd()), &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
			f.Close()
			continue
		}
		key := fmt.Sprintf("%x:%x:%x", st.Dev, st.Ino, st.Size)
		seen[key] = true
		mtime := st.Mtim.Nano()
		if prev, ok := rejected[key]; ok && prev.mtime == mtime {
			f.Close()
			continue
		}
		if st.Size > maxNZBSize {
			f.Close()
			recordRejected(key, mtime, errNZBSize)
			continue
		}
		data, err := io.ReadAll(io.LimitReader(f, maxNZBSize+1))
		var postSt unix.Stat_t
		statErr := unix.Fstat(int(f.Fd()), &postSt)
		identity, _, idErr := fileIdentity(f)
		f.Close()
		if err != nil || statErr != nil || idErr != nil {
			continue
		}
		if len(data) > maxNZBSize {
			recordRejected(key, mtime, errNZBSize)
			continue
		}
		if postSt.Size != st.Size || postSt.Mtim.Nano() != mtime {
			// File is still being written; retry on next poll.
			continue
		}
		jobName, data, err := watchNZB(filepath.Base(name), data)
		if err != nil {
			recordRejected(key, mtime, err)
			continue
		}
		prio := cfg.rules(cat).Priority
		id, err := enqueueBytes(db, state, jobName, data, cat, prio, "", false)
		if err != nil {
			if errors.Is(err, errSpace) {
				// Transient space pressure: keep file and try later.
				continue
			}
			recordRejected(key, mtime, err)
			continue
		}
		// Only remove after commit succeeds, via identity-verified quarantine
		// (openat2 RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS|RESOLVE_NO_XDEV + renameat2 NOREPLACE).
		if err = removeOwned(dir, name, identity, false); err != nil && logger != nil {
			logger.Printf("watch folder: queued job %d from %s but failed to remove input: %v", id, cleanJobName(name), err)
		}
		delete(rejected, key)
		if logger != nil {
			logger.Printf("watch folder: queued job %d (%s) in category %s", id, cleanJobName(name), cat)
		}
		if onQueued != nil {
			onQueued(id)
		}
	}
	return nil
}
