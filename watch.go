package main

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

const maxWatchRejected = 4096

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
func scanWatchDir(db *sql.DB, state *os.File, cfg config, logger *log.Logger, rejected map[string]int64) error {
	return scanWatchDirNotify(db, state, cfg, logger, rejected, nil)
}

func scanWatchDirNotify(db *sql.DB, state *os.File, cfg config, logger *log.Logger, rejected map[string]int64, onQueued func(int64)) error {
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

func scanWatchFolder(db *sql.DB, state *os.File, cfg config, dir *os.File, cat string, logger *log.Logger, rejected map[string]int64, seen map[string]bool, onQueued func(int64)) error {
	names, err := readNames(dir)
	if err != nil {
		return err
	}
	recordRejected := func(key string, mtime int64) {
		if len(rejected) >= maxWatchRejected {
			clear(rejected)
		}
		rejected[key] = mtime
	}
	for _, name := range names {
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(strings.ToLower(name), ".nzb") {
			continue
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
		if prev, ok := rejected[key]; ok && prev == mtime {
			f.Close()
			continue
		}
		if st.Size > maxNZBSize {
			f.Close()
			recordRejected(key, mtime)
			if logger != nil {
				logger.Printf("watch folder: skipping %s: %v", cleanJobName(name), errNZBSize)
			}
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
			recordRejected(key, mtime)
			if logger != nil {
				logger.Printf("watch folder: skipping %s: %v", cleanJobName(name), errNZBSize)
			}
			continue
		}
		if postSt.Size != st.Size || postSt.Mtim.Nano() != mtime {
			// File is still being written; retry on next poll.
			continue
		}
		prio := cfg.rules(cat).Priority
		id, err := enqueueBytes(db, state, filepath.Base(name), data, cat, prio, "", false)
		if err != nil {
			if errors.Is(err, errSpace) {
				// Transient space pressure: keep file and try later.
				continue
			}
			recordRejected(key, mtime)
			if logger != nil {
				logger.Printf("watch folder: rejected %s: %v", cleanJobName(name), err)
			}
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
