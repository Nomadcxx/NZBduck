package main

import (
	"cmp"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const marker = ".nzbduck"

// currentBoot identifies the running kernel. Temporary workspace files written
// without fdatasync carry this ID so same-boot crashes resume from Linux page
// cache while a reboot discards unsynced rows and refetches cleanly.
var (
	bootIDOnce  sync.Once
	bootIDValue string
	currentBoot = func() string {
		bootIDOnce.Do(func() {
			if data, err := os.ReadFile("/proc/sys/kernel/random/boot_id"); err == nil {
				bootIDValue = strings.TrimSpace(string(data))
			}
		})
		return bootIDValue
	}
)

func bootStale(boot string) bool { return boot != "" && boot != currentBoot() }

var (
	ramBase       = "/dev/shm"
	ramCheckTmpfs = true
)

// openRamRoot opens this installation's private tmpfs staging directory.
// Returns nil without error when tmpfs staging is unavailable.
func openRamRoot(db queryer, create bool) (*os.File, error) {
	if currentBoot() == "" {
		return nil, nil
	}
	var token string
	if err := db.QueryRow("SELECT token FROM download_root WHERE id=1").Scan(&token); err != nil || token == "" {
		return nil, nil
	}
	if ramCheckTmpfs {
		var fs unix.Statfs_t
		if err := unix.Statfs(ramBase, &fs); err != nil || fs.Type != unix.TMPFS_MAGIC {
			return nil, nil
		}
	}
	prefix := token
	if len(prefix) > 16 {
		prefix = prefix[:16]
	}
	dirPath := filepath.Join(ramBase, "nzbduck-"+prefix)
	if create {
		if err := os.Mkdir(dirPath, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, nil
		}
	}
	dir, err := openPrivate(dirPath)
	if err != nil {
		return nil, nil
	}
	if ramCheckTmpfs {
		var fs unix.Statfs_t
		if err := unix.Fstatfs(int(dir.Fd()), &fs); err != nil || fs.Type != unix.TMPFS_MAGIC {
			dir.Close()
			return nil, nil
		}
	}
	return dir, nil
}

// ramBudget returns the maximum job size eligible for tmpfs staging.
func ramBudget(ramRoot *os.File, limit *int64) int64 {
	if ramRoot == nil || (limit != nil && *limit <= 0) {
		return 0
	}
	shmAvail, _, err := capacity(ramRoot)
	if err != nil || shmAvail <= 0 {
		return 0
	}
	info, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	_, line, ok := strings.Cut(string(info), "MemAvailable:")
	var kib int64
	if !ok {
		return 0
	}
	if _, err = fmt.Sscan(line, &kib); err != nil || kib <= 0 {
		return 0
	}
	memAvail := kib << 10
	if limit != nil {
		return min(*limit, memAvail/2, shmAvail/2)
	}
	if memAvail < 2<<30 {
		return 0
	}
	budget := min(memAvail/4, shmAvail/2, 6<<30)
	if budget < 64<<20 {
		return 0
	}
	return budget
}

func sameDevice(a, b *os.File) (bool, error) {
	var sa, sb unix.Stat_t
	if err := unix.Fstat(int(a.Fd()), &sa); err != nil {
		return false, err
	}
	if err := unix.Fstat(int(b.Fd()), &sb); err != nil {
		return false, err
	}
	return sa.Dev == sb.Dev, nil
}

// openPrivate opens a directory that belongs to the current user and that
// nobody else can read.
func openPrivate(path string) (*os.File, error) { return openDirectory(path, false) }

func openDirectory(path string, shared bool) (*os.File, error) {
	fd, err := unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{
		Flags: unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return nil, fmt.Errorf("open directory %s: %w", path, err)
	}
	var st unix.Stat_t
	if err = unix.Fstat(fd, &st); err == nil && (st.Uid != uint32(os.Geteuid()) || st.Mode&0007 != 0 || !shared && st.Mode&0070 != 0) {
		err = errors.New("directory must belong to the current user and be private (0700, group access allowed on completion roots)")
	}
	if err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("open directory %s: %w", path, err)
	}
	return os.NewFile(uintptr(fd), path), nil
}

func lockDirectory(path string) (*os.File, error) {
	dir, err := openPrivate(path)
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		dir.Close()
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return dir, nil
}

// Resolve beneath the locked directory without walking symlinks or mounts.
func openChild(parent *os.File, name string, flags int, mode uint64) (*os.File, error) {
	if flags&unix.O_PATH == 0 {
		flags |= unix.O_NONBLOCK
	}
	fd, err := unix.Openat2(int(parent.Fd()), name, &unix.OpenHow{
		Flags: uint64(flags | unix.O_CLOEXEC), Mode: mode,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	})
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", name, err)
	}
	return os.NewFile(uintptr(fd), name), nil
}

// downloadDirectory opens the root. Only the owner of the state lock takes
// the root lock. A client may read through an unlocked descriptor.
func downloadDirectory(state, path string, lock bool) (*os.File, error) {
	a, err := filepath.Rel(state, path)
	if err != nil {
		return nil, err
	}
	b, err := filepath.Rel(path, state)
	if err != nil {
		return nil, err
	}
	if filepath.IsLocal(a) || filepath.IsLocal(b) {
		return nil, errors.New("download and state directories overlap")
	}
	if !lock {
		return openPrivate(path)
	}
	return lockDirectory(path)
}

func bindRoot(db *sql.DB, state, path string) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	dir, err := downloadDirectory(state, path, true)
	if err != nil {
		return err
	}
	defer dir.Close()
	if _, err = dir.Readdirnames(1); err != io.EOF {
		if err != nil {
			return err
		}
		return errors.New("init requires an empty download directory")
	}
	f, err := openChild(dir, ".", unix.O_TMPFILE|unix.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	identity, err := dirIdentity(dir)
	if err != nil {
		return err
	}
	// An interrupted init can only resume on the original empty directory.
	var token string
	err = db.QueryRow(`INSERT INTO download_root VALUES(1,?,?,?)
	ON CONFLICT(id) DO UPDATE SET token=download_root.token
	WHERE path=excluded.path AND identity=excluded.identity RETURNING token`, path, rand.Text(), identity).Scan(&token)
	if err == sql.ErrNoRows {
		return errors.New("another download directory is already bound")
	}
	if err != nil {
		return err
	}
	if _, err = f.WriteString(token); err != nil {
		return err
	}
	return linkFile(f, dir, marker)
}

func writeMarker(dir *os.File, token string) error {
	f, err := openChild(dir, ".", unix.O_TMPFILE|unix.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err = f.WriteString(token); err != nil {
		return err
	}
	return linkFile(f, dir, marker)
}

func linkFile(file, dir *os.File, name string) error {
	if err := file.Sync(); err != nil {
		return err
	}
	if err := unix.Linkat(int(file.Fd()), "", int(dir.Fd()), name, unix.AT_EMPTY_PATH); err != nil {
		return fmt.Errorf("link %s: %w", name, err)
	}
	return dir.Sync()
}

func openRoot(db *sql.DB, state string, lock bool) (*os.File, error) {
	var path, token, identity string
	err := db.QueryRow("SELECT path,token,identity FROM download_root").Scan(&path, &token, &identity)
	if err == sql.ErrNoRows {
		return nil, errors.New("run init with an empty download directory first")
	}
	if err != nil {
		return nil, err
	}
	dir, err := downloadDirectory(state, path, lock)
	if err != nil {
		return nil, err
	}
	if err := checkBinding(dir, identity, token); err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}

// A long-lived worker pins its original directory even if the configured
// path is moved or covered by another mount. Check the live path and marker
// again before starting work or disposing of a recorded payload.
func checkRoot(db queryer, root *os.File) error {
	var identity, token string
	if err := db.QueryRow("SELECT identity,token FROM download_root WHERE path=?", root.Name()).Scan(&identity, &token); err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("check download root binding: %w", err)
		}
		if err = db.QueryRow("SELECT identity,token FROM roots WHERE staging=2 AND ready=1 AND path=?", root.Name()).Scan(&identity, &token); err != nil {
			return fmt.Errorf("check work root binding: %w", err)
		}
	}
	dir, err := openPrivate(root.Name())
	if err != nil {
		return fmt.Errorf("download root unavailable: %w", err)
	}
	defer dir.Close()
	return checkBinding(dir, identity, token)
}

func checkBinding(dir *os.File, identity, token string) error {
	actual, err := dirIdentity(dir)
	if err != nil || actual != identity {
		return errors.New("download root identity changed")
	}
	f, err := openChild(dir, marker, unix.O_RDONLY, 0)
	if err == nil {
		defer f.Close()
		var data []byte
		data, err = io.ReadAll(io.LimitReader(f, int64(len(token)+1)))
		if err == nil && string(data) != token {
			err = errors.New("wrong download root marker")
		}
	}
	if err != nil {
		return fmt.Errorf("download root unavailable: %w", err)
	}
	return nil
}

type filesystem struct {
	Available int64 `json:"available"`
	Floor     int64 `json:"floor"`
	Headroom  int64 `json:"state_headroom,omitempty"`
	Reserved  int64 `json:"reserved"`
	Allocated int64 `json:"allocated"`
}

type diskReport struct {
	Devices        map[string]*filesystem `json:"filesystems,omitempty"`
	seen           map[string]bool
	workAllocated  map[string]int64
	workUnknown    map[string][]string
	ToolErrors     []string `json:"tool_errors,omitempty"`
	Path           string   `json:"path"`
	Available      int64    `json:"available"`
	Floor          int64    `json:"floor"`
	Reserved       int64    `json:"reserved"`
	Allocated      int64    `json:"allocated"`
	Unresolved     int      `json:"unresolved,omitempty"`
	Block          int64    `json:"block_size"`
	StateAvailable int64    `json:"state_available"`
	StateHeadroom  int64    `json:"state_headroom"`
	Shared         bool     `json:"state_on_download_device"`
	// Attempts whose cleanup has not been confirmed.
	Pending int        `json:"pending_cleanup,omitempty"`
	Items   []diskItem `json:"items,omitempty"`
	// Paths under the root that no surviving record owns. They stay untouched.
	Unknown []string       `json:"unknown,omitempty"`
	Outputs []outputReport `json:"outputs,omitempty"`
}

// diskItem explains the bytes and commitments held for one attempt.
type diskItem struct {
	Age       int64  `json:"age_seconds"`
	Job       int64  `json:"job"`
	Attempt   int64  `json:"attempt"`
	State     string `json:"state"`
	StartedAt int64  `json:"started_at"`
	Allocated int64  `json:"allocated"`
	Reserved  int64  `json:"reserved,omitempty"`
	Reason    string `json:"reason,omitempty"`
	Cleanup   string `json:"cleanup,omitempty"`
}

// Keep room for checkpoints and terminal transactions even when downloads
// and SQLite share a device. This covers four default 4 MiB WAL checkpoints.
const stateHeadroom = 16 << 20

func capacity(dir *os.File) (available, block int64, err error) {
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(dir.Fd()), &fs); err != nil {
		return 0, 0, err
	}
	if fs.Frsize <= 0 || fs.Bavail > math.MaxInt64/uint64(fs.Frsize) {
		return 0, 0, errors.New("invalid filesystem capacity")
	}
	return int64(fs.Bavail) * fs.Frsize, fs.Frsize, nil
}

// Clients can check the device recorded at setup without opening a root
// that may currently be offline.
func stateSpace(db queryer, state *os.File) (diskReport, error) {
	d := diskReport{StateHeadroom: stateHeadroom}
	var identity string
	err := db.QueryRow("SELECT coalesce((SELECT identity FROM download_root),'')").Scan(&identity)
	if err != nil {
		return d, err
	}
	var st unix.Stat_t
	if err = unix.Fstat(int(state.Fd()), &st); err != nil {
		return d, err
	}
	d.Shared = strings.HasPrefix(identity, fmt.Sprintf("%x:", st.Dev))
	d.StateAvailable, _, err = capacity(state)
	return d, err
}

func diskStatus(db queryer, root, state *os.File, floor, exclude int64) (diskReport, error) {
	d, err := stateSpace(db, state)
	if err != nil {
		return d, err
	}
	d.Path, d.Floor = root.Name(), floor
	d.Available, d.Block, err = capacity(root)
	if err != nil {
		return d, err
	}
	dev, err := device(root)
	if err != nil {
		return d, err
	}
	stateDev, err := device(state)
	if err != nil {
		return d, err
	}
	d.Shared = stateDev == dev
	d.Reserved, err = deviceCommitments(db, dev, exclude)
	return d, err
}

var errSpace = errors.New("waiting for disk space")

// spaceShortage is errSpace with the numbers behind it, for the job's reason.
type spaceShortage struct{ detail string }

func (s spaceShortage) Error() string        { return errSpace.Error() + ": " + s.detail }
func (s spaceShortage) Is(target error) bool { return target == errSpace }

func (d diskReport) check(need int64) error {
	if need < 0 || d.StateAvailable < d.StateHeadroom {
		return errSpace
	}
	free := d.Available - d.Floor - d.Reserved
	if d.Shared {
		free -= d.StateHeadroom
	}
	if d.Available < d.Floor || d.Available-d.Floor < d.Reserved || free < need {
		return spaceShortage{fmt.Sprintf("it needs %s free on %s beyond the %s safety floor, and %s is free",
			formatBytesHuman(need), cmp.Or(d.Path, "the download disk"), formatBytesHuman(d.Floor), formatBytesHuman(max(0, free)))}
	}
	return nil
}

// Charge the original NZB once for its WAL frames and once for the database
// pages at checkpoint. Include page overhead and the job and attempt rows.
func checkIntake(tx *sql.Tx, state *os.File, size int64) error {
	d, err := stateSpace(tx, state)
	if err != nil {
		return err
	}
	d.Available = d.StateAvailable
	dev, err := device(state)
	if err != nil {
		return err
	}
	if d.Reserved, err = deviceCommitments(tx, dev, 0); err != nil {
		return err
	}
	if d.Shared {
		cfg, err := loadConfig(state)
		if err != nil {
			return err
		}
		d.Floor = cfg.Floor
	} else {
		d.Floor = d.StateHeadroom
		var destination bool
		if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM roots WHERE device=? AND staging IN (1,2) AND ready=1)", dev).Scan(&destination); err != nil {
			return err
		}
		if destination {
			cfg, err := loadConfig(state)
			if err != nil {
				return err
			}
			d.Floor = capped(d.Floor, cfg.Floor)
		}
	}
	return d.check(2*size + size/32 + 128<<10)
}

// measure checks the current inodes, not sizes cached at download time. It
// opens only recorded names and never follows unknown entries.
func (d *diskReport) measure(db *sql.DB, root *os.File, cfg config) error {
	rows, err := db.Query(`SELECT a.id, a.job, j.category, j.state, a.started_at, a.reserved, j.reason, a.workspace, a.directory, a.ram_directory,
		` + cleanupPending + `, a.cleanup_error
	FROM attempts a JOIN jobs j ON j.id=a.job
	WHERE a.cleaned_at IS NULL AND (a.directory!='' OR a.reserved>0 OR a.cleanup_reason IS NOT NULL) ORDER BY a.id`)
	if err != nil {
		return err
	}
	type workspace struct {
		item                               diskItem
		cat, name, directory, ramDirectory string
	}
	var spaces []workspace
	for rows.Next() {
		var w workspace
		var pending bool
		var problem string
		err = rows.Scan(&w.item.Attempt, &w.item.Job, &w.cat, &w.item.State, &w.item.StartedAt, &w.item.Reserved, &w.item.Reason,
			&w.name, &w.directory, &w.ramDirectory, &pending, &problem)
		if err != nil {
			rows.Close()
			return err
		}
		if pending {
			d.Pending++
			w.item.Cleanup = cleanupStatus(1, problem)
		}
		spaces = append(spaces, w)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	rootDev, err := device(root)
	if err != nil {
		return err
	}
	d.seen = map[string]bool{}
	d.workAllocated = map[string]int64{}
	d.workUnknown = map[string][]string{}
	known := map[string]bool{marker: true}
	knownByCat := map[string]map[string]bool{}
	workRoots := map[string]*os.File{}
	for cat, dest := range cfg.roots {
		if dest != nil && dest.work != nil {
			knownByCat[cat] = map[string]bool{marker: true}
			if wr, err := dest.work.open(); err == nil {
				workRoots[cat] = wr
			}
		}
	}
	for _, w := range spaces {
		dest := cfg.roots[w.cat]
		hasCatWork := dest != nil && dest.work != nil
		if w.directory != "" {
			if hasCatWork {
				wr := workRoots[w.cat]
				if wr == nil {
					var n int
					_ = db.QueryRow("SELECT count(*) FROM files WHERE attempt=? AND disposed_at IS NULL", w.item.Attempt).Scan(&n)
					d.Unresolved += n
				} else {
					u := d.workUnknown[w.cat]
					if err = d.measureWorkspace(db, wr, &w.item, w.name, w.directory, w.ramDirectory, knownByCat[w.cat], wr.Name(), &u); err != nil {
						return err
					}
					d.workUnknown[w.cat] = u
				}
			} else {
				if err = d.measureWorkspace(db, root, &w.item, w.name, w.directory, w.ramDirectory, known, "", &d.Unknown); err != nil {
					return err
				}
			}
		}
		w.item.Age = max(0, time.Now().Unix()-w.item.StartedAt)
		if hasCatWork {
			d.workAllocated[dest.work.device] += w.item.Allocated
			if dest.work.device == rootDev {
				d.Allocated += w.item.Allocated
			}
		} else {
			d.Allocated += w.item.Allocated
		}
		d.Items = append(d.Items, w.item)
	}
	names, err := readNames(root)
	if err != nil {
		return err
	}
	for _, name := range names {
		if !known[name] {
			d.Unknown = append(d.Unknown, name)
		}
	}
	slices.Sort(d.Unknown)
	for cat, wr := range workRoots {
		names, err := readNames(wr)
		if err != nil {
			return err
		}
		for _, name := range names {
			if !knownByCat[cat][name] {
				d.workUnknown[cat] = append(d.workUnknown[cat], filepath.Join(wr.Name(), name))
			}
		}
	}
	return nil
}

// measureWorkspace marks the workspace and its matching files as known and
// reports anything else inside it as unknown.
func (d *diskReport) measureWorkspace(db *sql.DB, root *os.File, item *diskItem, name, directory, ramDirectory string, known map[string]bool, prefix string, unknown *[]string) error {
	type owned struct {
		idx      int
		identity string
		complete bool
		boot     string
	}
	var files []owned
	rows, err := db.Query("SELECT idx,identity,complete,boot_id FROM files WHERE attempt=? AND disposed_at IS NULL ORDER BY idx", item.Attempt)
	if err != nil {
		return err
	}
	for rows.Next() {
		var f owned
		if err = rows.Scan(&f.idx, &f.identity, &f.complete, &f.boot); err != nil {
			rows.Close()
			return err
		}
		files = append(files, f)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	// Pending cleanup that finds neither name has removed the path and only
	// lacks confirmation. Anything else missing or changed is unresolved.
	removed := item.Cleanup != ""
	dir, found, present := openOwned(root, name, directory, true)
	if dir == nil {
		if present || !removed {
			d.Unresolved += len(files)
		}
		return nil
	}
	defer dir.Close()
	var ramRoot, ramDir *os.File
	if ramDirectory != "" {
		ramRoot, _ = openRamRoot(db, false)
		if ramRoot != nil {
			defer ramRoot.Close()
			ramDir, _, _ = openOwned(ramRoot, name, ramDirectory, true)
			if ramDir != nil {
				defer ramDir.Close()
			}
		}
	}
	known[found] = true
	inside := map[string]bool{}
	for _, f := range files {
		var file *os.File
		var part string
		present := false
		stale := bootStale(f.boot)
		expected := f.identity
		names := fileNames(f.idx, f.complete)
		if stale {
			expected = inode(f.identity)
			names = fileNames(f.idx, false)
		}
		inRAM := f.idx < derivedBase && ramDirectory != ""
		target := dir
		if inRAM {
			target = ramDir
		}
		if target != nil {
			for _, name := range names {
				var exists bool
				file, part, exists = openOwned(target, name, expected, false)
				present = present || exists
				if file != nil {
					break
				}
			}
		}
		if file == nil {
			if present || (!removed && !stale) {
				d.Unresolved++
			}
			continue
		}
		identity, allocated, err := fileIdentity(file)
		file.Close()
		if err != nil {
			return err
		}
		if !inRAM {
			inside[part] = true
		}
		item.Allocated += allocated
		d.seen[inode(identity)] = true
	}
	entries, err := readNames(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !inside[entry] {
			if prefix != "" {
				*unknown = append(*unknown, filepath.Join(prefix, found, entry))
			} else {
				*unknown = append(*unknown, path.Join(found, entry))
			}
		}
	}
	return nil
}

// openOwned opens name, or its quarantine name during an interrupted removal,
// when the identity still matches. It returns the name that matched and
// whether either name exists.
func openOwned(parent *os.File, name, expected string, directory bool) (*os.File, string, bool) {
	flags := unix.O_RDONLY
	if directory {
		flags |= unix.O_DIRECTORY
	}
	present := false
	for _, candidate := range []string{name, ".discard-" + name} {
		f, err := openChild(parent, candidate, flags, 0)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		present = true
		if err != nil {
			continue
		}
		var actual string
		if directory {
			actual, err = dirIdentity(f)
		} else {
			actual, _, err = fileIdentity(f)
		}
		if err == nil && sameFile(actual, expected) {
			return f, candidate, true
		}
		f.Close()
	}
	return nil, "", present
}

// readNames lists a directory through a fresh descriptor, leaving dir's own
// offset alone.
func readNames(dir *os.File) ([]string, error) {
	f, err := openChild(dir, ".", unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Readdirnames(-1)
}
