package main

import (
	"database/sql"
	"errors"
	"fmt"
)

// migrations[v] upgrades a database at user_version v. Version 0 databases
// predate versioning, so the first step creates the original tables only if
// they are missing.
var migrations = []string{
	`CREATE TABLE IF NOT EXISTS jobs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL,
		state TEXT NOT NULL DEFAULT 'waiting',
		added_at INTEGER NOT NULL DEFAULT (unixepoch()),
		files INTEGER NOT NULL,
		articles INTEGER NOT NULL,
		bytes INTEGER NOT NULL,
		nzb BLOB NOT NULL
	);
	CREATE TABLE IF NOT EXISTS download_root (
		id INTEGER PRIMARY KEY CHECK(id=1), path TEXT NOT NULL, token TEXT NOT NULL, identity TEXT NOT NULL
	);
	CREATE TABLE IF NOT EXISTS work (
		job INTEGER PRIMARY KEY, directory TEXT NOT NULL DEFAULT '',
		reserved INTEGER NOT NULL DEFAULT 0 CHECK(reserved>=0), reason TEXT NOT NULL DEFAULT ''
	);
	CREATE TABLE IF NOT EXISTS files (
		job INTEGER NOT NULL, idx INTEGER NOT NULL, name TEXT NOT NULL,
		identity TEXT NOT NULL, size INTEGER NOT NULL, disposed_at INTEGER,
		PRIMARY KEY(job,idx)
	)`,

	// Attempts own workspaces, payload and cleanup. Jobs keep identity, the
	// visible reason and history visibility. Existing work becomes attempt N
	// of job N and keeps its job-N workspace.
	`ALTER TABLE jobs ADD COLUMN attempt INTEGER;
	ALTER TABLE jobs ADD COLUMN reason TEXT NOT NULL DEFAULT '';
	ALTER TABLE jobs ADD COLUMN hidden INTEGER NOT NULL DEFAULT 0;
	CREATE TABLE attempts (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		job INTEGER NOT NULL,
		workspace TEXT NOT NULL DEFAULT '',
		directory TEXT NOT NULL DEFAULT '',
		reserved INTEGER NOT NULL DEFAULT 0 CHECK(reserved>=0),
		started_at INTEGER NOT NULL DEFAULT (unixepoch()),
		ended_at INTEGER,
		outcome TEXT NOT NULL DEFAULT '',
		cleanup_reason TEXT,
		cleanup_error TEXT NOT NULL DEFAULT '',
		cleaned_at INTEGER
	);
	INSERT INTO attempts(id,job,workspace,directory,reserved,started_at,ended_at,outcome,cleanup_reason,cleaned_at)
	SELECT j.id, j.id,
		CASE WHEN coalesce(w.directory,'')='' THEN '' ELSE 'job-'||j.id END,
		coalesce(w.directory,''), coalesce(w.reserved,0), j.added_at,
		CASE WHEN j.state IN ('discarding','discarded') THEN unixepoch() END,
		CASE WHEN j.state IN ('discarding','discarded') THEN 'discarded' ELSE '' END,
		CASE WHEN j.state IN ('discarding','discarded') THEN 'user requested discard' END,
		CASE WHEN j.state='discarded' THEN unixepoch() END
	FROM jobs j LEFT JOIN work w ON w.job=j.id;
	UPDATE jobs SET attempt=id, reason=CASE WHEN state IN ('discarding','discarded') THEN 'user requested discard'
		ELSE coalesce((SELECT reason FROM work WHERE job=jobs.id),'') END;
	CREATE TABLE attempt_files (
		attempt INTEGER NOT NULL, idx INTEGER NOT NULL, name TEXT NOT NULL,
		identity TEXT NOT NULL, size INTEGER NOT NULL, disposed_at INTEGER,
		PRIMARY KEY(attempt,idx)
	);
	INSERT INTO attempt_files SELECT job, idx, name, identity, size, disposed_at FROM files;
	DROP TABLE files;
	ALTER TABLE attempt_files RENAME TO files;
	DROP TABLE work;
	CREATE TABLE disposals (
		id INTEGER PRIMARY KEY, attempt INTEGER NOT NULL, path TEXT NOT NULL,
		bytes INTEGER NOT NULL, reason TEXT NOT NULL, at INTEGER NOT NULL DEFAULT (unixepoch())
	)`,

	// A held job with hold_until becomes dispatchable at that time. A forced
	// attempt skips the repeat-failure cap once.
	`ALTER TABLE jobs ADD COLUMN hold_until INTEGER;
	ALTER TABLE attempts ADD COLUMN forced INTEGER NOT NULL DEFAULT 0`,

	// Clients record discard and pause requests for the worker. Priority
	// orders dispatch. Retries count provider errors for backoff.
	`ALTER TABLE jobs ADD COLUMN request TEXT NOT NULL DEFAULT '';
	ALTER TABLE jobs ADD COLUMN priority INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE attempts ADD COLUMN retries INTEGER NOT NULL DEFAULT 0`,

	// A partial file records device and inode until its last segment is
	// verified. Segments place each verified article in a partial file.
	`ALTER TABLE files ADD COLUMN complete INTEGER NOT NULL DEFAULT 1;
	CREATE TABLE segments (
		attempt INTEGER NOT NULL, idx INTEGER NOT NULL, number INTEGER NOT NULL,
		begin INTEGER NOT NULL, size INTEGER NOT NULL,
		PRIMARY KEY(attempt,idx,number)
	) WITHOUT ROWID`,

	// A publication owns its manifest even after the source attempt is cleaned.
	`ALTER TABLE jobs ADD COLUMN category TEXT NOT NULL DEFAULT 'default';
	ALTER TABLE jobs ADD COLUMN password TEXT NOT NULL DEFAULT '';
	ALTER TABLE jobs ADD COLUMN password_until INTEGER;
	ALTER TABLE attempts ADD COLUMN destination_reserved INTEGER NOT NULL DEFAULT 0 CHECK(destination_reserved>=0);
	CREATE TABLE roots(category TEXT NOT NULL, staging INTEGER NOT NULL, path TEXT UNIQUE NOT NULL,
		identity TEXT UNIQUE NOT NULL, token TEXT NOT NULL, device TEXT NOT NULL, ready INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(category,staging));
	CREATE TABLE publications(attempt INTEGER PRIMARY KEY, stage TEXT NOT NULL, directory TEXT NOT NULL DEFAULT '',
		target TEXT NOT NULL, published INTEGER, cleanup TEXT NOT NULL DEFAULT '', problem TEXT NOT NULL DEFAULT '', claimed INTEGER);
	CREATE TABLE manifest(attempt INTEGER NOT NULL, name TEXT NOT NULL, identity TEXT NOT NULL,
		size INTEGER NOT NULL, main INTEGER NOT NULL, disposed INTEGER, PRIMARY KEY(attempt,name))`,

	// Queue ordering, global runtime state, UI sessions, provider statistics,
	// attempt timings and stage outcomes for the SAB/native APIs and web UI.
	`ALTER TABLE jobs ADD COLUMN position INTEGER NOT NULL DEFAULT 0;
	UPDATE jobs SET position=id;
	ALTER TABLE attempts ADD COLUMN download_seconds INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE attempts ADD COLUMN postproc_seconds INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE attempts ADD COLUMN stage_log TEXT NOT NULL DEFAULT '[]';
	CREATE TABLE runtime_state(key TEXT PRIMARY KEY, value TEXT NOT NULL);
	CREATE TABLE sessions(token_hash TEXT PRIMARY KEY, username TEXT NOT NULL, csrf_token TEXT NOT NULL,
		created_at INTEGER NOT NULL DEFAULT (unixepoch()), expires_at INTEGER NOT NULL);
	CREATE TABLE provider_stats(day TEXT NOT NULL, server TEXT NOT NULL, bytes INTEGER NOT NULL DEFAULT 0,
		missing INTEGER NOT NULL DEFAULT 0, errors INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(day,server))`,

	// Boot-scoped temporary workspace files skip per-file fdatasync while
	// keeping power-loss safety: a reboot discards unsynced rows and refetches.
	`ALTER TABLE files ADD COLUMN boot_id TEXT NOT NULL DEFAULT '';
	ALTER TABLE attempts ADD COLUMN ram_directory TEXT NOT NULL DEFAULT ''`,

	// A job's post-processing mode (NULL follows its category) and the hash
	// of its article IDs, which duplicate detection compares.
	`ALTER TABLE jobs ADD COLUMN pp INTEGER;
	ALTER TABLE jobs ADD COLUMN nzb_hash TEXT NOT NULL DEFAULT ''`,

	// RSS items each feed has offered, keyed by a hash of the item's GUID,
	// and the job a matched item became.
	`CREATE TABLE rss_seen(feed_id TEXT NOT NULL, guid TEXT NOT NULL, title TEXT NOT NULL,
		matched INTEGER NOT NULL, job_id INTEGER, seen_at INTEGER NOT NULL, PRIMARY KEY(feed_id, guid))`,
}

// Each step and its version number commit together. A client of the state
// lock's owner (busy) may only use a current schema.
func migrate(db *sql.DB, busy error) error {
	if busy != nil {
		var version int
		if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		if version > len(migrations) {
			return errors.New("state database belongs to a newer NZBduck")
		}
		if version < len(migrations) {
			return fmt.Errorf("state database needs an upgrade, which only its owner may run: %w", busy)
		}
		return nil
	}
	for {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		var version int
		if err = tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
			tx.Rollback()
			return err
		}
		if version == len(migrations) {
			return tx.Rollback()
		}
		if version > len(migrations) {
			tx.Rollback()
			return errors.New("state database belongs to a newer NZBduck")
		}
		if _, err = tx.Exec(migrations[version]); err == nil {
			_, err = tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", version+1))
		}
		if err == nil {
			err = tx.Commit()
		}
		if err != nil {
			tx.Rollback()
			return fmt.Errorf("upgrade state database to version %d: %w", version+1, err)
		}
	}
}
