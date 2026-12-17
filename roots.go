package main

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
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
}

var categoryName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func (cfg config) rules(cat string) policy {
	p := cfg.Categories[cat]
	media := cat == "tv" || cat == "movies"
	if p.VideoOnly == nil {
		p.VideoOnly = new(media)
	}
	if p.DetectMoves == nil {
		p.DetectMoves = new(media)
	}
	if p.KeepExtras == nil {
		p.KeepExtras = new(!media)
	}
	if p.WarnDays == 0 {
		p.WarnDays = 7
	}
	return p
}

type boundRoot struct {
	path, identity, token, device string
	shared, lock                  bool
	mu                            sync.Mutex
	dir                           *os.File
}

type destination struct {
	out, stage *boundRoot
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
		var stage bool
		if err = rows.Scan(&cat, &stage, &r.path, &r.identity, &r.token, &r.device); err != nil {
			return err
		}
		d := cfg.roots[cat]
		if d == nil {
			d = &destination{}
			cfg.roots[cat] = d
		}
		r.shared = !stage
		if stage {
			d.stage = r
		} else {
			d.out = r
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
		for _, r := range []*boundRoot{d.out, d.stage} {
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
	if !categoryName.MatchString(cat) {
		return errors.New("invalid category")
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
	if existing != 0 && existing != len(paths) {
		return errors.New("category already bound")
	}
	var pending []boundRoot
	var target string
	for i, path := range paths {
		path, err = filepath.Abs(path)
		if err != nil {
			return err
		}
		for _, other := range used {
			if overlaps(other, path) || overlaps(path, other) {
				return errors.New("roots overlap")
			}
		}
		used = append(used, path)
		f, err := openDirectory(path, i == 0)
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
		if i == 0 {
			target = disk
			if (dev == target) != (len(paths) == 1) {
				return errors.New("supply a private staging directory only for cross-device publication")
			}
		} else if disk != target {
			return errors.New("staging and completion must share a filesystem")
		}
		var token string
		if existing > 0 {
			var ready bool
			if err = tx.QueryRow("SELECT token,ready FROM roots WHERE category=? AND staging=? AND path=? AND identity=?", cat, i, path, identity).Scan(&token, &ready); err != nil {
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
			if _, err = tx.Exec("INSERT INTO roots(category,staging,path,identity,token,device) VALUES(?,?,?,?,?,?)", cat, i, path, identity, token, disk); err != nil {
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
		f, err := openChild(r.dir, ".", unix.O_TMPFILE|unix.O_RDWR, 0600)
		if err != nil {
			return err
		}
		defer f.Close()
		if _, err = f.WriteString(r.token); err != nil {
			return err
		}
		if err = linkFile(f, r.dir, marker); err != nil {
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
	if d.Reserved, err = commitments(tx, j.dest.out.device, j.attempt); err != nil {
		return err
	}
	if j.resuming {
		d.Floor = capped(d.Floor, min(d.Floor/10, 64<<20))
	}
	return d.check(need)
}
