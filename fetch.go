package main

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/javi11/nntppool/v5"
	"golang.org/x/sys/unix"
)

// inflight bounds the articles a download keeps in flight: two per main
// connection, so connections stay busy while the writer catches up. Each
// buffers at most maxArticle.
func (cfg config) inflight() int {
	n := 0
	for _, s := range cfg.Servers {
		if s.isEnabled() && !s.Backup {
			n += max(1, s.Connections)
		}
	}
	return max(2, 2*n)
}

func (cfg config) connect(ctx context.Context) (*nntppool.Client, error) {
	var providers []nntppool.Provider
	for i, s := range cfg.Servers {
		if !s.isEnabled() {
			continue
		}
		if err := validateServer(i, s); err != nil {
			return nil, err
		}
		host, _, _ := net.SplitHostPort(s.Address)
		server := nntppool.Provider{
			Name: s.label(i), Host: s.Address, Backup: s.Backup,
			Connections: max(1, s.Connections), StatInflight: 32, SkipPing: true,
			Auth: nntppool.Auth{Username: s.Username, Password: s.Password},
		}
		if !s.Plaintext {
			server.TLSConfig = &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
		}
		providers = append(providers, server)
	}
	if len(providers) == 0 {
		return nil, errors.New("configure at least one [[server]] in config.toml")
	}
	return nntppool.NewClient(ctx, providers)
}

type download struct {
	missing                   map[string]bool
	dest                      *destination
	cat                       string
	db                        *sql.DB
	root, state               *os.File
	resuming                  bool
	id, attempt, floor, block int64
	// stats receives the providers' statistics when run returns, if set.
	stats   *nntppool.ClientStats
	tracker *runtimeTracker
}

func (j download) transition(state string, reserved int64, reason string) error {
	tx, err := j.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = j.update(tx, state, reserved, reason); err != nil {
		return err
	}
	return tx.Commit()
}

func (j download) update(tx *sql.Tx, state string, reserved int64, reason string) error {
	if _, err := tx.Exec("UPDATE jobs SET state=?,reason=?,hold_until=NULL WHERE id=?", state, reason, j.id); err != nil {
		return err
	}
	_, err := tx.Exec("UPDATE attempts SET reserved=?,destination_reserved=0 WHERE id=?", reserved, j.attempt)
	return err
}

func jobID(raw string) (int64, error) {
	raw = strings.TrimPrefix(raw, "SABnzbd_nzo_")
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("expected a positive job ID")
	}
	return id, nil
}

func fetch(ctx context.Context, db *sql.DB, root, state *os.File, cfg config, args []string, out io.Writer) error {
	var id int64
	if len(args) > 0 {
		var err error
		if id, err = jobID(args[0]); err != nil {
			return err
		}
	}
	j, n, err := next(db, root, state, cfg, id)
	if err != nil {
		return err
	}
	// run has closed every file and connection it opened when it returns.
	if err = j.settle(j.run(ctx, cfg, n), ""); err != nil {
		return err
	}
	if j.dest != nil {
		if err = j.process(ctx, cfg); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintln(out, j.id)
	return err
}

var errNoJob = errors.New("no eligible job")

// next claims the next dispatchable job, or job id when nonzero. Interrupted
// attempts go first, then priority, then position/age. Jobs that the repeat-failure
// cap blocks are held on the way. The claim fails if a client changed the
// job or asked to stop it after the read.
func next(db *sql.DB, root, stateDir *os.File, cfg config, id int64) (download, *nzb, error) {
	j := download{db: db, root: root, state: stateDir, floor: cfg.Floor}
	if id == 0 {
		if paused, _ := getGlobalPause(db); paused {
			return j, nil, errNoJob
		}
	}
	const pick = `SELECT j.id,j.attempt,j.nzb,j.state,j.name,a.forced,j.reason,j.category FROM jobs j JOIN attempts a ON a.id=j.attempt
		WHERE j.request='' AND `
	query := pick + `(j.state IN ('waiting','checking','downloading') OR (j.state='held' AND j.hold_until<=unixepoch()))
		ORDER BY j.state IN ('waiting','held'),j.priority DESC,j.position ASC,j.id ASC LIMIT 1`
	var args []any
	if id != 0 {
		query = pick + "j.id=? AND j.password_until IS NULL AND j.state IN ('waiting','held','checking','downloading')"
		args = append(args, id)
	}
	for {
		var data []byte
		var state, name, reason string
		var forced bool
		err := db.QueryRow(query, args...).Scan(&j.id, &j.attempt, &data, &state, &name, &forced, &reason, &j.cat)
		if err == sql.ErrNoRows {
			return j, nil, errNoJob
		}
		if err != nil {
			return j, nil, err
		}
		j.dest = cfg.roots[j.cat]
		j.resuming = reason == errSpace.Error()
		if !forced && (state == "waiting" || state == "held") {
			until, reason, err := capHoldWith(db, name, cfg.failureCap(), cfg.failureWindowSeconds())
			if err != nil {
				return j, nil, err
			}
			if until > 0 {
				// The hold ends in the future, so the loop moves on.
				_, err = db.Exec("UPDATE jobs SET state='held',reason=?,hold_until=? WHERE id=? AND state=?", reason, until, j.id, state)
				if err == nil && id != 0 {
					err = errors.New(reason)
				}
				if err != nil {
					return j, nil, err
				}
				continue
			}
		}
		if err = failpoint("job-picked"); err != nil {
			return j, nil, err
		}
		claimed, err := affected(db.Exec("UPDATE jobs SET state='checking',reason='',hold_until=NULL WHERE id=? AND state=? AND request=''", j.id, state))
		if err != nil {
			return j, nil, err
		}
		if claimed != 1 {
			continue
		}
		// Asking for this job by ID restarts its backoff.
		if id != 0 {
			if _, err = db.Exec("UPDATE attempts SET retries=0 WHERE id=?", j.attempt); err != nil {
				return j, nil, err
			}
		}
		n, err := parseNZB(data)
		if err != nil {
			// Intake validated this NZB, so the stored copy is damaged.
			problem, e := j.terminate("failed", "failed", "stored NZB is invalid: "+err.Error())
			return j, nil, errors.Join(err, problem, e)
		}
		return j, n, nil
	}
}

// retryBase doubles for each provider error until maxRetries.
const (
	retryBase  = time.Minute
	maxRetries = 5
)

// settle records how a run ended after its writers stopped. request is the
// client discard or pause that cancelled it, if any.
func (j download) settle(err error, request string) error {
	switch {
	case request == "discard":
		appendStageLog(j.db, j.attempt, "Discard", "user requested discard")
		problem, err := j.terminate("discarding", "discarded", "user requested discard")
		return errors.Join(problem, err)
	case err == nil:
		// A pause that arrives as the download finishes has nothing to stop,
		// but never wipe a discard request that arrived concurrently.
		_, err = j.db.Exec("UPDATE jobs SET request='' WHERE id=? AND request='pause'", j.id)
		return err
	case request == "pause":
		paused := false
		if txErr := inTx(j.db, func(tx *sql.Tx) error {
			var cur string
			if e := tx.QueryRow("SELECT request FROM jobs WHERE id=?", j.id).Scan(&cur); e != nil {
				return e
			}
			switch cur {
			case "discard":
				return nil
			case "pause":
				paused = true
				return holdPaused(tx, j.id)
			default:
				// Pause was withdrawn by resume() before settlement.
				return j.update(tx, "waiting", 0, "")
			}
		}); txErr != nil {
			return txErr
		}
		if paused {
			appendStageLog(j.db, j.attempt, "Download", "paused by user")
			return nil
		}
		var cur string
		if qerr := j.db.QueryRow("SELECT request FROM jobs WHERE id=?", j.id).Scan(&cur); qerr == nil && cur == "discard" {
			appendStageLog(j.db, j.attempt, "Discard", "user requested discard")
			problem, terr := j.terminate("discarding", "discarded", "user requested discard")
			return errors.Join(problem, terr)
		}
		return nil
	}
	if _, ok := errors.AsType[failure](err); ok {
		appendStageLog(j.db, j.attempt, "Failed", err.Error())
		problem, e := j.terminate("failed", "failed", err.Error())
		return errors.Join(err, problem, e)
	}
	if errors.Is(err, errSpace) || errors.Is(err, unix.ENOSPC) || errors.Is(err, unix.EDQUOT) {
		if !errors.Is(err, errSpace) {
			err = errors.Join(errSpace, err)
		}
		appendStageLog(j.db, j.attempt, "Space", errSpace.Error())
		return errors.Join(err, j.transition("waiting", 0, errSpace.Error()))
	}
	appendStageLog(j.db, j.attempt, "Hold", err.Error())
	return errors.Join(err, j.backoff(err.Error()))
}

// backoff holds the job after a provider or local error and retries it after
// a doubling delay. After maxRetries it waits for the owner. These errors
// never end the attempt, so they never count toward the repeat-failure cap.
func (j download) backoff(reason string) error {
	return inTx(j.db, func(tx *sql.Tx) error {
		var retries int
		if err := tx.QueryRow("UPDATE attempts SET retries=retries+1,reserved=0,destination_reserved=0 WHERE id=? RETURNING retries", j.attempt).Scan(&retries); err != nil {
			return err
		}
		var until *int64
		if retries <= maxRetries {
			at := time.Now().Add(retryBase << (retries - 1))
			until = new(at.Unix())
			reason += "; retrying after " + at.UTC().Format(time.RFC3339)
		} else {
			reason += fmt.Sprintf("; retries exhausted, run fetch %d", j.id)
		}
		_, err := tx.Exec("UPDATE jobs SET state='held',reason=?,hold_until=? WHERE id=?", reason, until, j.id)
		return err
	})
}

// Reserve the remaining download and one copy apiece for repair and extraction.
// Already allocated files have reduced Bavail. Only their future copies count.
// The budget read and the update share a transaction. If another admission
// commits in between, SQLite refuses this stale write instead of letting both
// spend the same bytes.
func (j download) reserve(state string, remaining, done int64) error {
	if remaining < 0 || done < 0 || remaining > math.MaxInt64/3 || done > (math.MaxInt64-3*remaining)/2 {
		return errors.New("reservation size overflow")
	}
	need := remaining*3 + done*2
	return j.budget(state, need, remaining+done)
}

func (j download) budget(state string, need, copyBytes int64) error {
	tx, err := j.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	d, err := diskStatus(tx, j.root, j.state, j.floor, j.attempt)
	if err != nil {
		return err
	}
	// After running out, require a margin on readmission. Once admitted the
	// normal floor applies again, including when the header revises the size.
	if j.resuming {
		d.Floor = capped(d.Floor, min(d.Floor/10, 64<<20))
		if !d.Shared {
			d.StateHeadroom += 1 << 20
		}
	}
	if err = d.check(need); err != nil {
		return err
	}
	if err = j.destinationSpace(tx, copyBytes); err != nil {
		return err
	}
	if err = failpoint("admission-checked"); err != nil {
		return err
	}
	if err = j.update(tx, state, need, ""); err != nil {
		return err
	}
	if j.dest != nil && j.dest.stage != nil {
		if _, err = tx.Exec("UPDATE attempts SET destination_reserved=? WHERE id=?", copyBytes, j.attempt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (j download) run(ctx context.Context, cfg config, n *nzb) error {
	started := time.Now()
	defer func() {
		if secs := int64(time.Since(started).Seconds()); secs > 0 {
			_, _ = j.db.Exec("UPDATE attempts SET download_seconds=download_seconds+? WHERE id=?", secs, j.attempt)
		}
		j.tracker.endJob()
	}()
	_, block, err := capacity(j.root)
	if err != nil {
		return err
	}
	j.block = block
	var name, directory string
	if err = j.db.QueryRow("SELECT workspace,directory FROM attempts WHERE id=?", j.attempt).Scan(&name, &directory); err != nil {
		return err
	}
	var dir *os.File
	var done, remaining, verifiedBytes int64
	sizes := make([]int64, len(n.Files))
	if directory != "" {
		dir, err = openChild(j.root, name, unix.O_DIRECTORY, 0)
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
	}
	parts := make([]*part, len(n.Files))
	defer func() {
		for _, p := range parts {
			if p != nil && p.file != nil {
				p.file.Close()
			}
		}
	}()
	var ids []string
	partial := false
	for i, f := range n.Files {
		p := newPart(i, len(f.Segments))
		if dir != nil {
			if p, err = j.load(dir, i, len(f.Segments)); err != nil {
				return err
			}
		}
		parts[i] = p
		if p.complete || p.file != nil {
			// A partial may have lost allocation after a failed write.
			// Charge only its missing blocks as future download bytes.
			size := j.round(p.size)
			if !p.complete {
				partial = true
				sizes[i] = max(0, size-p.allocated)
				size -= sizes[i]
				for _, seg := range p.done {
					verifiedBytes += seg.size
				}
			} else {
				verifiedBytes += p.size
			}
			if size > math.MaxInt64-done {
				return errors.New("file size overflow")
			}
			done += size
			if p.complete {
				continue
			}
		} else {
			for _, s := range f.Segments {
				sizes[i] += s.Bytes
			}
			sizes[i] = j.round(sizes[i])
		}
		if sizes[i] > math.MaxInt64-remaining {
			return errors.New("file size overflow")
		}
		remaining += sizes[i]
		for _, s := range f.Segments {
			if p.done[s.Number-1].size == 0 {
				ids = append(ids, s.ID)
			}
		}
	}
	if len(ids) == 0 && !partial {
		return j.reserve("verifying", 0, done)
	}
	if err = j.reserve("checking", remaining, done); err != nil {
		return err
	}
	j.tracker.startJob(j.id, j.attempt, n.Bytes, verifiedBytes)
	j.resuming = false
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	client, err := cfg.connect(ctx)
	if err != nil {
		return err
	}
	defer client.Close()
	if j.stats != nil {
		defer func() { *j.stats = client.Stats() }()
	}
	if cfg.Precheck {
		missing, err := precheck(ctx, client, ids)
		if err != nil {
			return err
		}
		if len(missing) > 0 {
			result := health(ctx, client, n, missing)
			if _, ok := errors.AsType[repairCandidate](result); j.dest == nil || !ok {
				return result
			}
			j.missing = missing
		}
		appendStageLog(j.db, j.attempt, "Precheck", fmt.Sprintf("checked %d articles, %d missing", len(ids), len(missing)))
	}
	if err = checkRoot(j.db, j.root); err != nil {
		return err
	}
	if err = j.reserve("downloading", remaining, done); err != nil {
		return err
	}
	if dir == nil {
		// Only a successful Mkdirat proves that this attempt created the
		// directory. A name left by a crash or a stranger stays unknown.
		for n := 1; ; n++ {
			name = workspaceName(j.attempt, n)
			err = unix.Mkdirat(int(j.root.Fd()), name, 0700)
			if err == nil || !errors.Is(err, unix.EEXIST) || n == 100 {
				break
			}
		}
		if err != nil {
			return fmt.Errorf("create workspace: %w", err)
		}
		if err = failpoint("workspace-created"); err != nil {
			return err
		}
		dir, err = openChild(j.root, name, unix.O_DIRECTORY, 0)
		if err != nil {
			return err
		}
		defer dir.Close()
		if err = j.root.Sync(); err != nil {
			return err
		}
		directory, err = dirIdentity(dir)
		if err != nil {
			return err
		}
		if _, err = j.db.Exec("UPDATE attempts SET workspace=?,directory=? WHERE id=?", name, directory, j.attempt); err != nil {
			return err
		}
	}
	limit := newLimiter(cfg.RateLimit)
	for i, f := range n.Files {
		if parts[i].complete {
			continue
		}
		remaining -= sizes[i]
		if p := parts[i]; p.file != nil && sizes[i] > 0 {
			if err = j.allocate(p.file, p.size, sizes[i], remaining, done); err != nil {
				return err
			}
			done += sizes[i]
		}
		size, err := j.writeFile(ctx, fetcher{client, cfg.inflight(), limit}, dir, parts[i], f.Segments, remaining, done)
		if lost, ok := errors.AsType[missingArticle](err); ok {
			// BODY can fail after a successful STAT or with pre-check off.
			// Probe only outstanding articles. A provider outage proves nothing.
			var pending []string
			for k := i; k < len(n.Files); k++ {
				if parts[k].complete {
					continue
				}
				for _, s := range n.Files[k].Segments {
					if s.ID != lost.ID && parts[k].done[s.Number-1].size == 0 {
						pending = append(pending, s.ID)
					}
				}
			}
			missing, checkErr := precheck(ctx, client, pending)
			if checkErr != nil {
				return checkErr
			}
			missing[lost.ID] = true
			for id := range j.missing {
				missing[id] = true
			}
			result := health(ctx, client, n, missing)
			if _, ok := errors.AsType[repairCandidate](result); ok && j.dest != nil {
				j.missing = missing
				if sizes[i] > 0 && parts[i].file != nil && parts[i].allocated == 0 {
					done += j.round(parts[i].size)
				}
				size, err = j.writeFile(ctx, fetcher{client, cfg.inflight(), limit}, dir, parts[i], f.Segments, remaining, done)
			} else if !errors.Is(result, errCoverage) {
				return result
			}
		}
		if err != nil {
			return fmt.Errorf("file %d: %w", i+1, err)
		}
		done += size
		if err = failpoint("file-done"); err != nil {
			return err
		}
	}
	appendStageLog(j.db, j.attempt, "Download", fmt.Sprintf("fetched %d files (%d bytes)", len(n.Files), n.Bytes))
	return j.reserve("verifying", 0, done)
}

// precheck returns the articles that every provider reports missing.
func precheck(ctx context.Context, c *nntppool.Client, ids []string) (map[string]bool, error) {
	missing := map[string]bool{}
	// Bound each pipeline batch so a provider outage cannot stall the queue.
	for len(ids) > 0 {
		batch := ids[:min(len(ids), 256)]
		check, cancel := context.WithTimeout(ctx, 60*time.Second)
		count := 0
		for r := range c.ExistsMany(check, batch, nntppool.ManyOptions{}) {
			if errors.Is(r.Err, nntppool.ErrArticleNotFound) {
				missing[r.MessageID] = true
			} else if r.Err != nil {
				cancel()
				return nil, providerError("NNTP pre-check failed, check connectivity", r.Err)
			}
			count++
		}
		cancel()
		if count != len(batch) {
			return nil, errors.New("NNTP pre-check incomplete")
		}
		ids = ids[len(batch):]
	}
	return missing, nil
}

// providerError names what the owner must fix when a provider refuses
// service, or summary otherwise. The job holds for a retry either way and
// the error never counts as a failure.
// ponytail: nntppool v5.0.2 keeps its AUTHINFO error type unexported, so its
// message identifies it. Match a typed error once upstream exports one.
func providerError(summary string, err error) error {
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return errors.New("NNTP TLS certificate rejected, check the server name or trust its CA with SSL_CERT_FILE")
	}
	if strings.Contains(err.Error(), "nntp auth: ") {
		return errors.New("NNTP authentication rejected, check username and password")
	}
	return errors.New(summary)
}

func dirIdentity(f *os.File) (string, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x:%x", st.Dev, st.Ino), nil
}

func fileIdentity(f *os.File) (string, int64, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return "", 0, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return "", 0, errors.New("unexpected file type")
	}
	return fmt.Sprintf("%x:%x:%x:%x", st.Dev, st.Ino, st.Size, st.Mtim.Nano()), st.Blocks * 512, nil
}

func workspaceName(attempt int64, n int) string {
	if n == 1 {
		return fmt.Sprintf("attempt-%d", attempt)
	}
	return fmt.Sprintf("attempt-%d.%d", attempt, n)
}

func (j download) round(size int64) int64 {
	if size <= 0 {
		return 0
	}
	if j.block <= 0 {
		return size
	}
	if size > math.MaxInt64-(j.block-1) {
		return math.MaxInt64
	}
	return (size + j.block - 1) / j.block * j.block
}

// failpoint marks a crash-consistency boundary. Tests replace it to kill the
// process or inject an outcome there. Production never changes it.
var failpoint = func(string) error { return nil }

// failure is a definitive terminal outcome. Every other error leaves the job
// resumable.
type failure struct{ reason string }

func (f failure) Error() string { return f.reason }
