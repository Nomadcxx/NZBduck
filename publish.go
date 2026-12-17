package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

type payload struct {
	partial        bool
	name, identity string
	file           *os.File
	size           int64
	main           bool
}

type publication struct {
	attempt, job, at                          int64
	cat, stage, dir, target, cleanup, problem string
	files                                     []payload
}

func publications(db *sql.DB) ([]publication, error) {
	rows, err := db.Query(`SELECT p.attempt,j.id,j.category,p.stage,p.directory,p.target,coalesce(p.published,0),p.cleanup,p.problem
 FROM publications p JOIN attempts a ON a.id=p.attempt JOIN jobs j ON j.id=a.job WHERE p.claimed IS NULL ORDER BY p.attempt`)
	if err != nil {
		return nil, err
	}
	var all []publication
	for rows.Next() {
		var p publication
		if err = rows.Scan(&p.attempt, &p.job, &p.cat, &p.stage, &p.dir, &p.target, &p.at, &p.cleanup, &p.problem); err != nil {
			rows.Close()
			return nil, err
		}
		all = append(all, p)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	for i := range all {
		p := &all[i]
		rows, err := db.Query("SELECT name,identity,size,main FROM manifest WHERE attempt=? AND disposed IS NULL ORDER BY name", p.attempt)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var f payload
			if err = rows.Scan(&f.name, &f.identity, &f.size, &f.main); err != nil {
				rows.Close()
				return nil, err
			}
			p.files = append(p.files, f)
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return nil, err
		}
	}
	return all, nil
}

// Stage only verified, recorded files. A cross-device copy has its own
// identity and must pass a second SHA-256 pass through the destination.
func (j download) publish(ctx context.Context, files []payload) error {
	stage, out, err := j.dest.dirs(j.root)
	if err != nil {
		return err
	}
	p := publication{job: j.id, attempt: j.attempt, stage: ".publish-" + rand.Text(), target: fmt.Sprintf("job-%d", j.id)}
	if _, err = j.db.Exec("INSERT INTO publications(attempt,stage,target) VALUES(?,?,?)", j.attempt, p.stage, p.target); err != nil {
		return err
	}
	if err = unix.Mkdirat(int(stage.Fd()), p.stage, 0700); err != nil {
		return err
	}
	dir, err := openChild(stage, p.stage, unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer dir.Close()
	if p.dir, err = dirIdentity(dir); err != nil {
		return err
	}
	if err = stage.Sync(); err != nil {
		return err
	}
	if _, err = j.db.Exec("UPDATE publications SET directory=? WHERE attempt=?", p.dir, j.attempt); err != nil {
		return err
	}
	_, block, err := capacity(out)
	if err != nil {
		return err
	}
	j.block = block
	var st unix.Stat_t
	if err = unix.Fstat(int(out.Fd()), &st); err != nil {
		return err
	}
	if err = dir.Chown(-1, int(st.Gid)); err != nil {
		return err
	}
	var left int64
	for _, f := range files {
		left = capped(left, j.round(f.size))
	}
	for i := range files {
		f := &files[i]
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = j.budget("verifying", 0, left); err != nil {
			return err
		}
		if err = j.stageFile(ctx, dir, f, int(st.Gid)); err != nil {
			return err
		}
		left -= j.round(f.size)
		if err = failpoint("staged-file"); err != nil {
			return err
		}
	}
	if err = dir.Chmod(0770); err != nil {
		return err
	}
	if err = dir.Sync(); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = j.budget("publishing", 0, 0); err != nil {
		return err
	}
	p.files = files
	return j.commitOutput(p)
}

type checkedReader struct {
	ctx context.Context
	r   io.Reader
}

func (r checkedReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(b)
}

func (j download) stageFile(ctx context.Context, dir *os.File, f *payload, gid int) error {
	src := f.file
	original, _, err := fileIdentity(src)
	if err != nil {
		return err
	}
	if original != f.identity {
		return errors.New("source changed before publication")
	}
	dest := src
	if j.dest.stage != nil {
		dest, err = openChild(dir, ".", unix.O_TMPFILE|unix.O_RDWR, 0600)
		if err != nil {
			return err
		}
		defer dest.Close()
		if f.size > 0 {
			if err = unix.Fallocate(int(dest.Fd()), 0, 0, f.size); err != nil {
				return err
			}
		}
		a, b := sha256.New(), sha256.New()
		if _, err = io.CopyN(io.MultiWriter(dest, a), checkedReader{ctx, io.NewSectionReader(src, 0, f.size)}, f.size); err != nil {
			return err
		}
		if err = dest.Sync(); err != nil {
			return err
		}
		if _, err = io.CopyN(b, checkedReader{ctx, io.NewSectionReader(dest, 0, f.size)}, f.size); err != nil {
			return err
		}
		if !slices.Equal(a.Sum(nil), b.Sum(nil)) {
			return errors.New("publication checksum mismatch")
		}
		if err = failpoint("copy-verified"); err != nil {
			return err
		}
	}
	current, _, err := fileIdentity(src)
	if err != nil || current != original {
		return errors.New("source changed during publication")
	}
	if err = dest.Chown(-1, gid); err != nil {
		return err
	}
	if err = dest.Chmod(0660); err != nil {
		return err
	}
	f.identity, _, err = fileIdentity(dest)
	if err != nil {
		return err
	}
	if _, err = j.db.Exec("INSERT INTO manifest(attempt,name,identity,size,main) VALUES(?,?,?,?,?)", j.attempt, f.name, f.identity, f.size, f.main); err != nil {
		return err
	}
	return linkFile(dest, dir, f.name)
}

// locate distinguishes confirmed absence from an inaccessible or replaced
// directory. A destination collision never authorizes deleting either path.
func locate(root *os.File, name, identity string) (*os.File, error) {
	f, err := openChild(root, name, unix.O_DIRECTORY, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	actual, err := dirIdentity(f)
	if err != nil || actual != identity {
		f.Close()
		return nil, errors.New("output directory replaced, needs review")
	}
	return f, nil
}

func (p publication) inspect(dir *os.File, staged bool) (bool, error) {
	if dir == nil {
		return true, nil
	}
	entries, err := readNames(dir)
	if err != nil {
		return false, err
	}
	if staged && len(entries) != len(p.files) {
		return false, errors.New("unexpected staging contents")
	}
	gone := true
	for _, f := range p.files {
		child, err := openChild(dir, f.name, unix.O_PATH, 0)
		if errors.Is(err, os.ErrNotExist) && !staged {
			if present(dir, f.name) {
				return false, errors.New("unexpected quarantine entry")
			}
			continue
		}
		if err != nil {
			return false, err
		}
		actual, _, err := fileIdentity(child)
		child.Close()
		if err != nil || actual != f.identity {
			return false, fmt.Errorf("%s changed, needs review", f.name)
		}
		if f.main {
			gone = false
		}
	}
	return gone, nil
}

func (j download) commitOutput(p publication) error {
	stage, out, err := j.dest.dirs(j.root)
	if err != nil {
		return err
	}
	dir, err := locate(stage, p.stage, p.dir)
	if err != nil {
		return err
	}
	if dir != nil {
		_, err = p.inspect(dir, true)
		dir.Close()
		if err != nil {
			return err
		}
		for suffix := 2; ; suffix++ {
			if err = failpoint("before-publish"); err != nil {
				return err
			}
			if err = checkRoot(j.db, j.root); err != nil {
				return err
			}
			if _, _, err = j.dest.dirs(j.root); err != nil {
				return err
			}
			err = unix.Renameat2(int(stage.Fd()), p.stage, int(out.Fd()), p.target, unix.RENAME_NOREPLACE)
			if err == nil {
				break
			}
			if !errors.Is(err, unix.EEXIST) && !errors.Is(err, unix.ENOTEMPTY) {
				return err
			}
			if suffix > 10000 {
				return errors.New("too many publication collisions")
			}
			p.target = fmt.Sprintf("job-%d.%d", j.id, suffix)
			if _, err = j.db.Exec("UPDATE publications SET target=? WHERE attempt=?", p.target, j.attempt); err != nil {
				return err
			}
		}
		if err = failpoint("after-publish"); err != nil {
			return err
		}
	}
	dir, err = locate(out, p.target, p.dir)
	if err != nil {
		return err
	}
	if dir == nil {
		return errors.New("publication missing at both paths, needs review")
	}
	_, err = p.inspect(dir, false)
	dir.Close()
	if err != nil {
		return err
	}
	if err = out.Sync(); err != nil {
		return err
	}
	if err = stage.Sync(); err != nil {
		return err
	}
	err = inTx(j.db, func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE publications SET published=unixepoch(),problem='' WHERE attempt=?", j.attempt); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE jobs SET state='completed',reason='',password='',password_until=NULL,hold_until=NULL WHERE id=?", j.id); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE attempts SET outcome='completed',ended_at=unixepoch(),cleanup_reason='published',reserved=0,destination_reserved=0 WHERE id=?`, j.attempt)
		return err
	})
	if err != nil {
		return err
	}
	if err = failpoint("published"); err != nil {
		return err
	}
	problem, err := dispose(j.db, j.root, j.attempt)
	return errors.Join(problem, err)
}

const movedPrimaries = "all primary files moved"

// Return the published directory to its original private staging root
// before unlinking anything. Never move an unrecognised entry out of view.
func (p publication) reclaim(db *sql.DB, work *os.File, d *destination, reason string) error {
	stage, out, err := d.dirs(work)
	if err != nil {
		return err
	}
	if d.stage == nil {
		if err = checkRoot(db, work); err != nil {
			return err
		}
	}
	dir, err := locate(out, p.target, p.dir)
	if err != nil {
		return err
	}
	cancelMove := func() error {
		_, err := db.Exec("UPDATE publications SET cleanup='' WHERE attempt=? AND cleanup=?", p.attempt, movedPrimaries)
		return err
	}
	if dir != nil {
		defer dir.Close()
		gone, err := p.inspect(dir, false)
		if err != nil {
			return err
		}
		if reason == movedPrimaries && !gone {
			return cancelMove()
		}
		names, err := readNames(dir)
		if err != nil {
			return err
		}
		known := make(map[string]bool, len(p.files))
		for _, f := range p.files {
			known[f.name] = true
		}
		for _, name := range names {
			if !known[name] {
				return errors.New("output contains unknown files, needs review")
			}
		}
		if _, err = db.Exec("UPDATE publications SET cleanup=? WHERE attempt=?", reason, p.attempt); err != nil {
			return err
		}
		from, to := int(out.Fd()), int(stage.Fd())
		if err = unix.Renameat2(from, p.target, to, p.stage, unix.RENAME_NOREPLACE); err != nil {
			return err
		}
		moved, err := locate(stage, p.stage, p.dir)
		if err != nil || moved == nil {
			return errors.Join(errors.New("quarantine identity mismatch, needs review"), err, unix.Renameat2(to, p.stage, from, p.target, unix.RENAME_NOREPLACE))
		}
		moved.Close()
		if err = failpoint("claim-quarantined"); err != nil {
			return err
		}
	}
	// A move can be rolled back through an open directory descriptor.
	// Check again in quarantine, including on restart, before touching sidecars.
	if reason == movedPrimaries {
		moved, err := locate(stage, p.stage, p.dir)
		if err != nil {
			return err
		}
		if moved != nil {
			defer moved.Close()
			for _, f := range p.files {
				if !f.main {
					continue
				}
				var st unix.Stat_t
				err = unix.Fstatat(int(moved.Fd()), f.name, &st, unix.AT_SYMLINK_NOFOLLOW)
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err != nil {
					return err
				}
				if err = unix.Renameat2(int(stage.Fd()), p.stage, int(out.Fd()), p.target, unix.RENAME_NOREPLACE); err != nil {
					return err
				}
				if err = errors.Join(out.Sync(), stage.Sync()); err != nil {
					return err
				}
				return cancelMove()
			}
		}
	}
	if err = out.Sync(); err != nil {
		return err
	}
	if err = stage.Sync(); err != nil {
		return err
	}
	return p.remove(db, stage, reason)
}

// One durable intent covers all remaining manifest entries. Each unlink
// uses the same identity-checked quarantine as download disposal.
func (p publication) remove(db *sql.DB, root *os.File, reason string) error {
	name := p.stage
	if _, err := db.Exec("UPDATE publications SET cleanup=? WHERE attempt=?", reason, p.attempt); err != nil {
		return err
	}
	if p.dir != "" {
		dir, err := locate(root, name, p.dir)
		if err != nil {
			return err
		}
		if dir != nil {
			defer dir.Close()
			for _, f := range p.files {
				// An inferred move only authorizes leftover cleanup.
				if reason == movedPrimaries && f.main {
					continue
				}
				if err = removeOwned(dir, f.name, f.identity, false); err != nil {
					return err
				}
				if err = inTx(db, func(tx *sql.Tx) error {
					if _, err := tx.Exec("UPDATE manifest SET disposed=unixepoch() WHERE attempt=? AND name=?", p.attempt, f.name); err != nil {
						return err
					}
					_, err := tx.Exec("INSERT INTO disposals(attempt,path,bytes,reason) VALUES(?,?,?,?)", p.attempt, filepath.Join(root.Name(), name, f.name), f.size, reason)
					return err
				}); err != nil {
					return err
				}
			}
			names, err := readNames(dir)
			if err != nil {
				return err
			}
			if len(names) > 0 {
				return errors.New("output contains unknown files, needs review")
			}
		}
		if err = removeOwned(root, name, p.dir, true); err != nil {
			return err
		}
	}
	return inTx(db, func(tx *sql.Tx) error {
		if p.dir != "" {
			if _, err := tx.Exec("INSERT INTO disposals(attempt,path,bytes,reason) VALUES(?,?,0,?)", p.attempt, filepath.Join(root.Name(), name), reason); err != nil {
				return err
			}
		}
		if p.at == 0 {
			if _, err := tx.Exec("DELETE FROM manifest WHERE attempt=?", p.attempt); err != nil {
				return err
			}
			_, err := tx.Exec("DELETE FROM publications WHERE attempt=?", p.attempt)
			return err
		}
		if _, err := tx.Exec("UPDATE publications SET claimed=unixepoch(),problem='' WHERE attempt=?", p.attempt); err != nil {
			return err
		}
		_, err := tx.Exec("UPDATE jobs SET state='claimed',reason=? WHERE id=?", reason, p.job)
		return err
	})
}

func (p publication) reconcile(db *sql.DB, work *os.File, cfg config) error {
	d := cfg.roots[p.cat]
	if d == nil {
		return fmt.Errorf("category %s root unavailable", p.cat)
	}
	if p.at == 0 {
		var state string
		if err := db.QueryRow("SELECT state FROM jobs WHERE id=?", p.job).Scan(&state); err != nil {
			return err
		}
		if state == "publishing" {
			return (download{db: db, root: work, dest: d, id: p.job, attempt: p.attempt}).commitOutput(p)
		}
		stage, _, err := d.dirs(work)
		if err != nil {
			return err
		}
		if d.stage == nil {
			if err = checkRoot(db, work); err != nil {
				return err
			}
		}
		return p.remove(db, stage, "interrupted staging")
	}
	out, err := d.out.open()
	if err != nil {
		return err
	}
	if p.cleanup != "" {
		return p.reclaim(db, work, d, p.cleanup)
	}
	dir, err := locate(out, p.target, p.dir)
	if err != nil {
		return err
	}
	if dir != nil {
		defer dir.Close()
	}
	gone, err := p.inspect(dir, false)
	if err != nil {
		return err
	}
	rules := cfg.rules(p.cat)
	if gone && *rules.DetectMoves {
		return p.reclaim(db, work, d, movedPrimaries)
	}
	if rules.ExpireDays > 0 && time.Now().Unix()-p.at >= rules.ExpireDays*86400 {
		return p.reclaim(db, work, d, "unclaimed output expired")
	}
	return nil
}

func reconcileOutputs(db *sql.DB, work *os.File, cfg config, active int64) error {
	if err := checkRoot(db, work); err != nil {
		return nil
	}
	for {
		j := download{db: db, root: work}
		err := db.QueryRow("SELECT id,attempt FROM jobs WHERE state='held' AND password_until<=unixepoch() AND id!=? LIMIT 1", active).Scan(&j.id, &j.attempt)
		if err == sql.ErrNoRows {
			break
		}
		if err != nil {
			return err
		}
		if _, err = j.terminate("failed", "failed", "archive password hold expired"); err != nil {
			return err
		}
	}
	all, err := publications(db)
	if err != nil {
		return err
	}
	for _, p := range all {
		if p.job == active {
			continue
		}
		problem := ""
		if err = p.reconcile(db, work, cfg); err != nil {
			problem = err.Error()
		}
		if problem != p.problem {
			if _, err = db.Exec("UPDATE publications SET problem=? WHERE attempt=?", problem, p.attempt); err != nil {
				return err
			}
		}
	}
	return nil
}

type outputReport struct {
	Category  string     `json:"category"`
	Path      string     `json:"path"`
	Device    string     `json:"device"`
	Available int64      `json:"available"`
	Floor     int64      `json:"floor"`
	Reserved  int64      `json:"reserved"`
	Allocated int64      `json:"allocated"`
	Warning   string     `json:"warning,omitempty"`
	Items     []diskItem `json:"items,omitempty"`
	Unknown   []string   `json:"unknown,omitempty"`
}

func (d *diskReport) outputs(db *sql.DB, work, state *os.File, cfg config) error {
	all, err := publications(db)
	if err != nil {
		return err
	}
	workDev, err := device(work)
	if err != nil {
		return err
	}
	stateDev, err := device(state)
	if err != nil {
		return err
	}
	d.Devices = map[string]*filesystem{workDev: {Available: d.Available, Floor: d.Floor, Reserved: d.Reserved, Allocated: d.Allocated}}
	for cat, dest := range cfg.roots {
		r := outputReport{Category: cat, Path: dest.out.path, Device: dest.out.device, Floor: cfg.Floor}
		out, err := dest.out.open()
		if err != nil {
			r.Warning = err.Error()
		} else {
			if r.Available, _, err = capacity(out); err != nil {
				return err
			}
		}
		if dest.stage == nil {
			r.Reserved = d.Reserved
		} else if r.Reserved, err = commitments(db, r.Device, 0); err != nil {
			return err
		}
		fs := d.Devices[r.Device]
		if fs == nil {
			fs = &filesystem{Available: r.Available, Floor: r.Floor, Reserved: r.Reserved}
			d.Devices[r.Device] = fs
		} else if out != nil {
			fs.Available = r.Available
		}
		rules := cfg.rules(cat)
		private := work
		if dest.stage != nil {
			private, err = dest.stage.open()
			if err != nil {
				r.Warning = err.Error()
			}
		}
		for _, staging := range []bool{false, true} {
			root := out
			if staging {
				root = private
			}
			known := map[string]bool{marker: true}
			for _, p := range all {
				if p.cat != cat {
					continue
				}
				inStage := p.at == 0
				if (inStage || p.cleanup != "") && private != nil && p.dir != "" {
					f, _, _ := openOwned(private, p.stage, p.dir, true)
					inStage = f != nil
					if f != nil {
						f.Close()
					}
				}
				if inStage != staging {
					continue
				}
				name := p.target
				item := diskItem{Job: p.job, Attempt: p.attempt, State: "completed", StartedAt: p.at, Reason: "unclaimed", Cleanup: p.problem}
				if staging {
					name = p.stage
				}
				if p.at == 0 {
					item.State = "publishing"
					item.Reason = "publication in progress"
				} else {
					item.Age = max(0, time.Now().Unix()-p.at)
				}
				if p.cleanup != "" {
					d.Pending++
					item.Cleanup = cleanupStatus(1, p.problem)
				}
				if root != nil && p.dir != "" {
					dir, found, present := openOwned(root, name, p.dir, true)
					if dir != nil {
						known[found] = true
						if staging && dest.stage == nil {
							d.Unknown = slices.DeleteFunc(d.Unknown, func(n string) bool { return n == found })
						}
						inside := map[string]bool{}
						for _, f := range p.files {
							file, part, present := openOwned(dir, f.name, f.identity, false)
							if file != nil {
								_, size, err := fileIdentity(file)
								file.Close()
								if err != nil {
									dir.Close()
									return err
								}
								item.Allocated += size
								// Same-device staging shares the source inode until disposal.
								if !d.seen[inode(f.identity)] {
									fs.Allocated += size
									d.seen[inode(f.identity)] = true
								}
								inside[part] = true
							} else if present {
								item.Cleanup = "file changed, needs review"
							}
						}
						names, err := readNames(dir)
						dir.Close()
						if err != nil {
							return err
						}
						for _, n := range names {
							if !inside[n] {
								r.Unknown = append(r.Unknown, filepath.Join(root.Name(), found, n))
							}
						}
					} else if present {
						item.Cleanup = "directory changed, needs review"
					}
				}
				if p.at != 0 && (item.Age >= rules.WarnDays*86400 || rules.WarnBytes > 0 && item.Allocated >= rules.WarnBytes) {
					item.Reason = "warning: unclaimed output exceeds threshold"
				}
				r.Items = append(r.Items, item)
				r.Allocated += item.Allocated
			}
			if root != nil && root != work {
				names, err := readNames(root)
				if err != nil {
					return err
				}
				for _, n := range names {
					if !known[n] {
						r.Unknown = append(r.Unknown, filepath.Join(root.Name(), n))
					}
				}
			}
		}
		slices.Sort(r.Unknown)
		d.Outputs = append(d.Outputs, r)
	}
	if d.Devices[stateDev] == nil {
		d.Devices[stateDev] = &filesystem{Available: d.StateAvailable}
	}
	d.Devices[stateDev].Headroom = d.StateHeadroom
	slices.SortFunc(d.Outputs, func(a, b outputReport) int { return strings.Compare(a.Category, b.Category) })
	return nil
}
