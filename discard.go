package main

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path"

	"golang.org/x/sys/unix"
)

// An attempt with this condition owes a confirmed cleanup.
const cleanupPending = "cleanup_reason IS NOT NULL AND cleaned_at IS NULL"

func cleanupStatus(pending int, problem string) string {
	switch {
	case pending == 0:
		return ""
	case problem == "":
		return "cleanup pending"
	default:
		return "cleanup pending: " + problem
	}
}

// discard removes a queued job. A second discard resumes interrupted cleanup.
func discard(db *sql.DB, root *os.File, cfg config, arg string) error {
	id, err := jobID(arg)
	if err != nil {
		return err
	}
	j := download{db: db, root: root, id: id}
	var state, cat string
	err = db.QueryRow("SELECT state,attempt,category FROM jobs WHERE id=?", id).Scan(&state, &j.attempt, &cat)
	if err == sql.ErrNoRows || state == "failed" || state == "discarded" || state == "completed" || state == "claimed" || state == "publishing" {
		return errors.New("no such queued job")
	}
	if err != nil {
		return err
	}
	if workRoot, werr := cfg.workRoot(cat, root); werr == nil {
		j.root = workRoot
	} else {
		return werr
	}
	var problem error
	if state != "discarding" {
		problem, err = j.terminate("discarding", "discarded", "user requested discard")
	} else {
		problem, err = disposeAt(db, j.root, j.attempt)
	}
	return errors.Join(problem, err)
}

// terminate ends the current attempt after its writers have stopped. One
// transaction records the job state, the attempt outcome, the reason, the
// cleanup intent and the released reservation. Cleanup then runs at once and
// resumes after a restart from the recorded intent. A cleanup problem stays
// visible on the attempt and returns separately from a database error.
func (j download) terminate(state, outcome, reason string) (problem, err error) {
	err = inTx(j.db, func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE jobs SET state=?,reason=?,request='',password='',password_until=NULL WHERE id=?", state, reason, j.id); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE attempts SET outcome=?,ended_at=unixepoch(),reserved=0,destination_reserved=0,cleanup_reason=?
			WHERE id=? AND outcome=''`, outcome, reason, j.attempt)
		return err
	})
	if err == nil {
		err = failpoint("terminal-committed")
	}
	if err != nil {
		return nil, err
	}
	return disposeAt(j.db, j.root, j.attempt)
}

// The active post-processor owns its cleanup until the worker joins it.
func reconcile(db *sql.DB, root *os.File, cfg config, post int64) error {
	rows, err := db.Query("SELECT id FROM attempts WHERE "+cleanupPending+" AND job!=? ORDER BY id", post)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if _, err = dispose(db, root, cfg, id); err != nil {
			return err
		}
	}
	return nil
}

// dispose runs an ended attempt's recorded cleanup. It returns a cleanup
// problem, which stays visible on the attempt until a later run confirms
// disposal, separately from a database error.
func dispose(db *sql.DB, root *os.File, cfg config, attempt int64) (problem, err error) {
	var cat string
	if err = db.QueryRow("SELECT j.category FROM attempts a JOIN jobs j ON j.id=a.job WHERE a.id=? AND "+cleanupPending, attempt).Scan(&cat); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	workRoot, werr := cfg.workRoot(cat, root)
	if werr != nil {
		_, err = db.Exec("UPDATE attempts SET cleanup_error=? WHERE id=?", werr.Error(), attempt)
		return werr, err
	}
	return disposeAt(db, workRoot, attempt)
}

func disposeAt(db *sql.DB, root *os.File, attempt int64) (problem, err error) {
	var workspace, directory, ramDirectory, reason string
	err = db.QueryRow("SELECT workspace,directory,ram_directory,cleanup_reason FROM attempts WHERE id=? AND "+cleanupPending,
		attempt).Scan(&workspace, &directory, &ramDirectory, &reason)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if problem = cleanup(db, root, attempt, workspace, directory, ramDirectory, reason); problem != nil {
		_, err = db.Exec("UPDATE attempts SET cleanup_error=? WHERE id=?", problem.Error(), attempt)
		return problem, err
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("UPDATE attempts SET cleaned_at=unixepoch(),cleanup_error='' WHERE id=?", attempt); err != nil {
		return nil, err
	}
	if directory != "" {
		_, err = tx.Exec("INSERT INTO disposals(attempt,path,bytes,reason) VALUES(?,?,0,?)", attempt, workspace, reason)
		if err != nil {
			return nil, err
		}
	}
	if _, err = tx.Exec("UPDATE jobs SET state='discarded' WHERE attempt=? AND state='discarding'", attempt); err != nil {
		return nil, err
	}
	return nil, tx.Commit()
}

// cleanup removes an attempt's recorded workspace. Each file removal is
// journaled before the next, so a restart resumes at the first unconfirmed
// one, including a file left in quarantine. An attempt that never recorded
// its directory owns nothing on disk.
func cleanup(db *sql.DB, root *os.File, attempt int64, workspace, directory, ramDirectory, reason string) error {
	if directory == "" {
		return nil
	}
	if err := checkRoot(db, root); err != nil {
		return err
	}
	var ramRoot, ramDir *os.File
	if ramDirectory != "" {
		ramRoot, _ = openRamRoot(db, false)
		if ramRoot != nil {
			defer ramRoot.Close()
			rd, err := openChild(ramRoot, workspace, unix.O_DIRECTORY, 0)
			if err == nil {
				actual, idErr := dirIdentity(rd)
				if idErr != nil || actual != ramDirectory {
					rd.Close()
					return errors.New("RAM workspace replaced")
				}
				ramDir = rd
				defer func() {
					if ramDir != nil {
						ramDir.Close()
					}
				}()
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	dir, err := openChild(root, workspace, unix.O_DIRECTORY, 0)
	if errors.Is(err, os.ErrNotExist) {
		// The workspace itself may already have been quarantined.
		var pending int
		if err = db.QueryRow("SELECT count(*) FROM files WHERE attempt=? AND disposed_at IS NULL", attempt).Scan(&pending); err != nil {
			return err
		}
		if pending > 0 {
			return errors.New("workspace missing with pending files")
		}
	} else {
		if err != nil {
			return err
		}
		defer dir.Close()
		actual, err := dirIdentity(dir)
		if err != nil {
			return err
		}
		if actual != directory {
			return errors.New("workspace replaced")
		}
		i := -1
		for {
			var identity string
			var size int64
			var complete bool
			var boot string
			err = db.QueryRow(`SELECT idx,identity,size,complete,boot_id FROM files WHERE attempt=? AND idx>? AND disposed_at IS NULL
				ORDER BY idx LIMIT 1`, attempt, i).Scan(&i, &identity, &size, &complete, &boot)
			if err == sql.ErrNoRows {
				break
			}
			if err != nil {
				return err
			}
			// Journal the name that held the file, or the first if neither does.
			names := fileNames(i, complete)
			expected := identity
			stale := bootStale(boot)
			if stale {
				names = fileNames(i, false)
				expected = inode(identity)
			}
			target := dir
			if i < derivedBase && ramDirectory != "" {
				target = ramDir
			}
			held := names[0]
			if target != nil {
				for _, name := range names {
					if present(target, name) {
						held = name
					}
					if err = removeOwned(target, name, expected, false); err != nil {
						return err
					}
				}
			} else if !stale && (ramRoot == nil || !present(ramRoot, workspace)) {
				// Missing tmpfs workspace on the same boot with unconfirmed files.
				// If the files were already removed we still fail safely unless stale.
				return errors.New("RAM workspace missing with pending files")
			}
			if err = recordDisposal(db, attempt, i, path.Join(workspace, held), size, reason); err != nil {
				return err
			}
		}
		if _, err = dir.Readdirnames(1); err != io.EOF {
			if err != nil {
				return err
			}
			return errors.New("workspace contains unknown files")
		}
	}
	if ramDir != nil {
		if _, err = ramDir.Readdirnames(1); err != io.EOF {
			if err != nil {
				return err
			}
			return errors.New("RAM workspace contains unknown files")
		}
		ramDir.Close()
		ramDir = nil
		if err = removeOwned(ramRoot, workspace, ramDirectory, true); err != nil {
			return err
		}
		_ = os.Remove(ramRoot.Name())
	} else if ramRoot != nil && ramDirectory != "" {
		if err = removeOwned(ramRoot, workspace, ramDirectory, true); err != nil {
			return err
		}
		_ = os.Remove(ramRoot.Name())
	}
	return removeOwned(root, workspace, directory, true)
}

func recordDisposal(db *sql.DB, attempt int64, i int, path string, size int64, reason string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("UPDATE files SET disposed_at=unixepoch() WHERE attempt=? AND idx=?", attempt, i); err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT INTO disposals(attempt,path,bytes,reason) VALUES(?,?,?,?)", attempt, path, size, reason); err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM segments WHERE attempt=? AND idx=?", attempt, i); err != nil {
		return err
	}
	return tx.Commit()
}

// present reports whether name or its quarantine name exists in dir.
func present(dir *os.File, name string) bool {
	var st unix.Stat_t
	for _, candidate := range []string{name, ".discard-" + name} {
		if unix.Fstatat(int(dir.Fd()), candidate, &st, unix.AT_SYMLINK_NOFOLLOW) == nil {
			return true
		}
	}
	return false
}

// Apply P2J's quarantine check relative to a pinned private directory.
// Neither a collision nor a replacement authorizes an overwrite.
func removeOwned(parent *os.File, name, expected string, directory bool) error {
	fd := int(parent.Fd())
	q := ".discard-" + name
	flags, unlink := unix.O_PATH, 0
	if directory {
		flags |= unix.O_DIRECTORY
		unlink = unix.AT_REMOVEDIR
	}
	check := func(path string) error {
		f, err := openChild(parent, path, flags, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		var actual string
		if directory {
			actual, err = dirIdentity(f)
		} else {
			actual, _, err = fileIdentity(f)
		}
		if err != nil {
			return err
		}
		if !sameFile(actual, expected) {
			return fmt.Errorf("%s changed, refusing to remove it", path)
		}
		return nil
	}
	err := check(name)
	moved := err == nil
	if moved {
		if err = unix.Renameat2(fd, name, fd, q, unix.RENAME_NOREPLACE); err != nil {
			return err
		}
		if err = failpoint("quarantined"); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err = check(q); err != nil {
		if !moved && errors.Is(err, os.ErrNotExist) {
			return parent.Sync()
		}
		if !moved {
			return err
		}
		return errors.Join(err, unix.Renameat2(fd, q, fd, name, unix.RENAME_NOREPLACE))
	}
	if err = unix.Unlinkat(fd, q, unlink); err != nil {
		return errors.Join(err, unix.Renameat2(fd, q, fd, name, unix.RENAME_NOREPLACE))
	}
	if err = failpoint("unlinked"); err != nil {
		return err
	}
	return parent.Sync()
}
