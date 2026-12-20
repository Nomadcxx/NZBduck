package main

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

type policy struct {
	VideoOnly     *bool `toml:"video_only" json:"video_only"`
	DetectMoves   *bool `toml:"detect_moves" json:"detect_moves"`
	KeepExtras    *bool `toml:"keep_extras" json:"keep_extras"`
	KeepArchives  bool  `toml:"keep_archives" json:"keep_archives"`
	KeepParity    bool  `toml:"keep_parity" json:"keep_parity"`
	WarnDays      int64 `toml:"warn_days" json:"warn_days"`
	WarnBytes     int64 `toml:"warn_bytes" json:"warn_bytes"`
	ExpireDays    int64 `toml:"expire_days" json:"expire_days"`
	PasswordHours int64 `toml:"password_hold_hours" json:"password_hold_hours"`
	Priority      int   `toml:"priority,omitempty" json:"priority"`
	// PPMode is SABnzbd's post-processing level: 0 download only, 1 also
	// repair, 2 also unpack keeping archives, 3 (default) unpack and delete.
	PPMode *int `toml:"pp_mode,omitempty" json:"pp_mode"`
	// Library is a populated folder, such as an Audiobookshelf library, that
	// receives each verified job folder by rename. NZBduck never cleans it.
	Library string `toml:"library,omitempty" json:"library"`
	// Content sets the payload filter: "any", "video", or "audio". When empty,
	// it derives from VideoOnly (or "audio" when Library is set on legacy configs).
	Content string `toml:"content,omitempty" json:"content,omitempty"`
	// PostWebhookURL receives a JSON POST, signed with PostWebhookSecret,
	// after each job publishes: the safe stand-in for SABnzbd's scripts.
	// Either may carry credentials, so the API never returns them.
	PostWebhookURL    string `toml:"post_webhook_url,omitempty" json:"-"`
	PostWebhookSecret string `toml:"post_webhook_secret,omitempty" json:"-"`
}

var categoryName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func (cfg config) rules(cat string) policy {
	p := cfg.Categories[cat]
	media := cat == "tv" || cat == "movies"
	if p.Content == "" {
		switch {
		case p.VideoOnly != nil:
			if *p.VideoOnly {
				p.Content = "video"
			} else if p.Library != "" {
				p.Content = "audio"
			} else {
				p.Content = "any"
			}
		case media:
			p.Content = "video"
		case p.Library != "":
			p.Content = "audio"
		default:
			p.Content = "any"
		}
	}
	v := p.Content == "video"
	p.VideoOnly = &v
	if p.DetectMoves == nil {
		p.DetectMoves = new(media)
	}
	if p.KeepExtras == nil {
		p.KeepExtras = new(!media)
	}
	if p.PPMode == nil {
		p.PPMode = new(3)
	}
	return p
}

// warnAfter is how many seconds output may sit unclaimed before a warning.
// An importer claims a move-detecting category within minutes, so that waits
// an hour. Call it on rules output.
func (p policy) warnAfter() int64 {
	switch {
	case p.WarnDays > 0:
		return p.WarnDays * 86400
	case *p.DetectMoves:
		return 3600
	}
	return 7 * 86400
}

type boundRoot struct {
	path, identity, token, device string
	shared, lock                  bool
	mu                            sync.Mutex
	dir                           *os.File
}

const (
	rootOutput = 0
	rootStage  = 1
	rootWork   = 2
)

type destination struct {
	out, stage, work *boundRoot
}

func (cfg config) workRoot(cat string, fallback *os.File) (*os.File, error) {
	if d := cfg.roots[cat]; d != nil && d.work != nil {
		return d.work.open()
	}
	return fallback, nil
}

func (r *boundRoot) open() (*os.File, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f, err := openDirectory(r.path, r.shared)
	if err != nil {
		return nil, err
	}
	if err = checkBinding(f, r.identity, r.token); err == nil && r.dir == nil && r.lock {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	}
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("root %s: %w", r.path, err)
	}
	if r.dir == nil {
		r.dir = f
	} else {
		f.Close()
	}
	return r.dir, nil
}

func (cfg *config) openDestinations(db *sql.DB, lock bool) error {
	cfg.roots = map[string]*destination{}
	rows, err := db.Query("SELECT category,staging,path,identity,token,device FROM roots WHERE ready=1")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		r := &boundRoot{lock: lock}
		var cat string
		var kind int
		if err = rows.Scan(&cat, &kind, &r.path, &r.identity, &r.token, &r.device); err != nil {
			return err
		}
		d := cfg.roots[cat]
		if d == nil {
			d = &destination{}
			cfg.roots[cat] = d
		}
		r.shared = kind == rootOutput
		switch kind {
		case rootOutput:
			d.out = r
		case rootStage:
			d.stage = r
		case rootWork:
			d.work = r
		}
		// Missing mounts block only the categories using them. Retry on access.
		if _, err = r.open(); errors.Is(err, unix.EWOULDBLOCK) {
			return err
		}
	}
	return rows.Err()
}
func (cfg *config) closeRoots() {
	for _, d := range cfg.roots {
		for _, r := range []*boundRoot{d.out, d.stage, d.work} {
			if r == nil {
				continue
			}
			r.mu.Lock()
			if r.dir != nil {
				r.dir.Close()
				r.dir = nil
			}
			r.mu.Unlock()
		}
	}
}

func device(f *os.File) (string, error) {
	id, err := dirIdentity(f)
	dev, _, _ := strings.Cut(id, ":")
	return dev, err
}

func overlaps(a, b string) bool {
	rel, err := filepath.Rel(a, b)
	return err != nil || filepath.IsLocal(rel)
}

// Bind all roots together. Only an explicit repeat of the same setup may
// finish writing markers after a crash between the commit and the links.
func bindCategory(db *sql.DB, state string, work *os.File, cat string, paths []string) error {
	if len(paths) == 1 {
		return bindCategoryWithWork(db, state, work, cat, paths[0], "", "")
	}
	if len(paths) == 2 {
		return bindCategoryWithWork(db, state, work, cat, paths[0], paths[1], "")
	}
	return errors.New("supply completion path and optional staging path")
}

func bindCategoryWithWork(db *sql.DB, state string, work *os.File, cat, outPath, stagePath, workPath string) error {
	if !categoryName.MatchString(cat) {
		return errors.New("invalid category")
	}
	if strings.TrimSpace(outPath) == "" {
		return errors.New("completion directory required")
	}
	if strings.TrimSpace(stagePath) != "" && strings.TrimSpace(workPath) != "" {
		return errors.New("supply either a staging directory or a work directory, not both")
	}
	type bindEntry struct {
		kind int
		path string
	}
	entries := []bindEntry{{kind: rootOutput, path: outPath}}
	if strings.TrimSpace(stagePath) != "" {
		entries = append(entries, bindEntry{kind: rootStage, path: stagePath})
	}
	if strings.TrimSpace(workPath) != "" {
		entries = append(entries, bindEntry{kind: rootWork, path: workPath})
	}
	dev, err := device(work)
	if err != nil {
		return err
	}
	used := []string{state, work.Name()}
	rows, err := db.Query("SELECT path FROM roots WHERE category!=?", cat)
	if err != nil {
		return err
	}
	for rows.Next() {
		var path string
		if err = rows.Scan(&path); err != nil {
			rows.Close()
			return err
		}
		used = append(used, path)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var existing int
	if err = tx.QueryRow("SELECT count(*) FROM roots WHERE category=?", cat).Scan(&existing); err != nil {
		return err
	}
	if existing != 0 && existing != len(entries) {
		return errors.New("category already bound")
	}
	var pending []boundRoot
	var target string
	for _, entry := range entries {
		path, err := filepath.Abs(entry.path)
		if err != nil {
			return err
		}
		for _, other := range used {
			if overlaps(other, path) || overlaps(path, other) {
				return errors.New("roots overlap")
			}
		}
		used = append(used, path)
		f, err := openDirectory(path, entry.kind == rootOutput)
		if err != nil {
			return err
		}
		defer f.Close()
		if err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			return err
		}
		identity, err := dirIdentity(f)
		if err != nil {
			return err
		}
		disk, _, _ := strings.Cut(identity, ":")
		switch entry.kind {
		case rootOutput:
			target = disk
			if strings.TrimSpace(workPath) == "" && (dev == target) != (strings.TrimSpace(stagePath) == "") {
				return errors.New("supply a private staging directory only for cross-device publication")
			}
		case rootStage:
			if disk != target {
				return errors.New("staging and completion must share a filesystem")
			}
		case rootWork:
			if disk != target {
				return errors.New("work and completion must share a filesystem")
			}
		}
		var token string
		if existing > 0 {
			var ready bool
			if err = tx.QueryRow("SELECT token,ready FROM roots WHERE category=? AND staging=? AND path=? AND identity=?", cat, entry.kind, path, identity).Scan(&token, &ready); err != nil {
				return errors.New("category already bound elsewhere")
			}
			if checkBinding(f, identity, token) == nil {
				continue
			}
			if ready {
				return errors.New("bound root marker unavailable, restore the original marker")
			}
		} else {
			token = rand.Text()
			if _, err = tx.Exec("INSERT INTO roots(category,staging,path,identity,token,device) VALUES(?,?,?,?,?,?)", cat, entry.kind, path, identity, token, disk); err != nil {
				return err
			}
		}
		if _, err = f.Readdirnames(1); err != io.EOF {
			return errors.New("bind requires empty directories")
		}
		pending = append(pending, boundRoot{dir: f, token: token})
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if err = failpoint("root-intent"); err != nil {
		return err
	}
	for i := range pending {
		r := &pending[i]
		if err = writeMarker(r.dir, r.token); err != nil {
			return err
		}
	}
	_, err = db.Exec("UPDATE roots SET ready=1 WHERE category=?", cat)
	return err
}

func (d *destination) dirs(work *os.File) (stage, out *os.File, err error) {
	out, err = d.out.open()
	if err != nil {
		return
	}
	stage = work
	if d.stage != nil {
		stage, err = d.stage.open()
	}
	return
}

func commitments(db queryer, dev string, exclude int64) (int64, error) {
	var n int64
	err := db.QueryRow(`SELECT coalesce(sum(a.destination_reserved),0) FROM attempts a JOIN jobs j ON a.job=j.id
 JOIN roots r ON j.category=r.category AND r.staging=1 WHERE r.device=? AND a.id!=?`, dev, exclude).Scan(&n)
	return n, err
}

func workCommitments(db queryer, dev string, exclude int64) (int64, error) {
	var n int64
	err := db.QueryRow(`SELECT coalesce(sum(a.reserved),0) FROM attempts a JOIN jobs j ON a.job=j.id
 LEFT JOIN roots r ON r.category=j.category AND r.staging=2 AND r.ready=1
 WHERE a.id!=? AND coalesce(r.device, (SELECT substr(identity, 1, instr(identity, ':')-1) FROM download_root WHERE id=1), ?)=?`, exclude, dev, dev).Scan(&n)
	return n, err
}

func deviceCommitments(db queryer, dev string, exclude int64) (int64, error) {
	workRes, err := workCommitments(db, dev, exclude)
	if err != nil {
		return 0, err
	}
	destRes, err := commitments(db, dev, exclude)
	if err != nil {
		return 0, err
	}
	return capped(workRes, destRes), nil
}

func (j download) destinationSpace(tx *sql.Tx, need int64) error {
	if j.dest == nil {
		return nil
	}
	_, out, err := j.dest.dirs(j.root)
	if err != nil {
		return err
	}
	if j.dest.stage == nil {
		return nil
	}
	d, err := stateSpace(tx, j.state)
	if err != nil {
		return err
	}
	dev, err := device(j.state)
	if err != nil {
		return err
	}
	d.Shared = dev == j.dest.out.device
	d.Floor = j.floor
	if d.Available, d.Block, err = capacity(out); err != nil {
		return err
	}
	if d.Reserved, err = deviceCommitments(tx, j.dest.out.device, j.attempt); err != nil {
		return err
	}
	if j.resuming {
		d.Floor = capped(d.Floor, min(d.Floor/10, 64<<20))
	}
	return d.check(need)
}

// rebind moves an idle installation as a unit. Leave every old descriptor
// pinned until restart. checkRoot stops the worker on the stale binding.
func (d *daemon) rebind(work string, outputs map[string]string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.root == nil || len(outputs) != len(d.boundRoots) {
		return errors.New("supply a replacement for the work root and every completion root")
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = checkRoot(tx, d.root); err != nil {
		return err
	}
	if getRuntimeState(tx, "paused") != "1" || getRuntimeState(tx, "pause_until") != "0" {
		return errors.New("pause the queue without a timer before rebinding")
	}
	var busy bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs WHERE state NOT IN ('failed','discarded','claimed'))
		OR EXISTS(SELECT 1 FROM attempts WHERE reserved!=0 OR destination_reserved!=0
			OR (cleaned_at IS NULL AND (workspace!='' OR directory!='' OR cleanup_reason IS NOT NULL)))
		OR EXISTS(SELECT 1 FROM files WHERE disposed_at IS NULL)
		OR EXISTS(SELECT 1 FROM publications WHERE claimed IS NULL)
		OR EXISTS(SELECT 1 FROM roots WHERE staging OR NOT ready)`).Scan(&busy)
	if err != nil {
		return err
	}
	snap := d.tracker.snapshot()
	if busy || snap.ActiveJob != 0 || snap.PostJob != 0 {
		return errors.New("finish all jobs, claims and cleanup before rebinding unstaged roots")
	}

	var seed string
	if err = tx.QueryRow("SELECT token FROM download_root").Scan(&seed); err != nil {
		return err
	}
	old := []*os.File{d.root}
	used := []string{d.statePath, d.root.Name(), d.cfg.WatchDir}
	for _, p := range d.cfg.Categories {
		used = append(used, p.Library)
	}
	for cat, dest := range d.boundRoots {
		if outputs[cat] == "" || dest.stage != nil || dest.out == nil {
			return errors.New("replace every completion root without staging")
		}
		dir, err := dest.out.open()
		if err != nil {
			return err
		}
		old = append(old, dir)
		used = append(used, dir.Name())
	}
	for _, dir := range old {
		names, err := readNames(dir)
		if err != nil || len(names) != 1 || names[0] != marker {
			return errors.New("old roots must contain only their original marker")
		}
	}

	// Preserve historical storage paths without changing the schema or the
	// manifest's relative target names. A second move keeps the first path.
	if _, err = tx.Exec(`INSERT OR IGNORE INTO runtime_state(key,value)
		SELECT 'published_root/'||p.attempt,r.path FROM publications p
		JOIN attempts a ON a.id=p.attempt JOIN jobs j ON j.id=a.job
		JOIN roots r ON r.category=j.category AND r.staging=0 WHERE p.claimed IS NOT NULL`); err != nil {
		return err
	}
	var pending []*boundRoot
	var dev string
	for _, cat := range append([]string{""}, slices.Sorted(maps.Keys(outputs))...) {
		path := work
		if cat != "" {
			path = outputs[cat]
		}
		if !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return errors.New("supply clean absolute root paths")
		}
		for _, other := range used {
			if other != "" && (overlaps(other, path) || overlaps(path, other)) {
				return errors.New("roots overlap")
			}
		}
		used = append(used, path)
		dir, err := openDirectory(path, cat != "")
		if err != nil {
			return err
		}
		defer dir.Close()
		if err = unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			return err
		}
		id, err := dirIdentity(dir)
		if err != nil {
			return err
		}
		disk, _, _ := strings.Cut(id, ":")
		if cat == "" {
			dev = disk
		} else if dev != disk {
			return errors.New("all replacement roots must share a filesystem")
		}
		// A crash rolls back SQLite. Only a marker written for this exact
		// source, role, path and inode can finish the interrupted move.
		token := fmt.Sprintf("%x", sha256.Sum256([]byte(seed+"\x00"+cat+"\x00"+id+"\x00"+path)))
		names, err := dir.Readdirnames(2)
		if err != nil && err != io.EOF {
			return err
		}
		if len(names) > 0 && (len(names) != 1 || names[0] != marker || checkBinding(dir, id, token) != nil) {
			return errors.New("replacement roots must be empty")
		}
		pending = append(pending, &boundRoot{dir: dir, path: path, shared: cat != "", identity: id, token: token})
		if cat == "" {
			_, err = tx.Exec("UPDATE download_root SET path=?,identity=?,token=?", path, id, token)
		} else {
			_, err = tx.Exec("UPDATE roots SET path=?,identity=?,token=?,device=? WHERE category=? AND staging=0", path, id, token, dev, cat)
		}
		if err != nil {
			return err
		}
	}
	if err = failpoint("rebind-intent"); err != nil {
		return err
	}
	for _, r := range pending {
		if checkBinding(r.dir, r.identity, r.token) != nil {
			if err = writeMarker(r.dir, r.token); err != nil {
				return err
			}
			if err = failpoint("rebind-marker"); err != nil {
				return err
			}
		}
		if _, err = r.open(); err != nil {
			return err
		}
		names, err := readNames(r.dir)
		if err != nil || len(names) != 1 || names[0] != marker {
			return errors.New("replacement root changed during rebind")
		}
	}
	return tx.Commit()
}
