package main

import (
	"cmp"
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/javi11/nntppool/v5"
	"golang.org/x/sys/unix"
)

// attemptTimeout replaces nntppool's adaptive 2s dispatch deadline, which a
// cold TLS pool can exceed on a STAT burst. It keeps room for a backup
// attempt inside the 60s pre-check batch deadline.
var attemptTimeout = 25 * time.Second

const maxActiveFiles = 16

func (cfg config) mainConnections() int {
	n := 0
	for _, s := range cfg.Servers {
		if s.isEnabled() && !s.Backup {
			n += max(1, s.Connections)
		}
	}
	return max(1, n)
}

// inflight bounds the articles a download keeps in flight: two per main
// connection, so connections stay busy while the writer catches up, but no
// more than 64 beyond one each, since each buffers at most maxArticle.
func (cfg config) inflight() int {
	n := cfg.mainConnections()
	return max(2, min(2*n, n+64))
}

// activeFiles bounds how many files may be open or finishing concurrently.
// Single-connection downloads stay strictly file-at-a-time; multi-connection
// downloads overlap files so one slow article or fdatasync cannot stall slots.
func (cfg config) activeFiles() int {
	return min(maxActiveFiles, cfg.mainConnections())
}

// connect opens a client for the usable servers. used holds each quota
// server's bytes this cycle. The lowest priority present forms the main tier
// and the rest become backups in priority order. A server past its retention
// never receives older articles.
func (cfg config) connect(ctx context.Context, timing *downloadTiming, used map[string]int64) (*nntppool.Client, error) {
	type tiered struct {
		provider nntppool.Provider
		priority int
	}
	var servers []tiered
	var sitting []string
	now := time.Now()
	for i, s := range cfg.Servers {
		if !s.isEnabled() {
			continue
		}
		if err := validateServer(i, s); err != nil {
			return nil, err
		}
		if why := s.unavailable(used[s.label(i)], now); why != "" {
			sitting = append(sitting, s.label(i)+": "+why)
			continue
		}
		host, _, _ := net.SplitHostPort(s.Address)
		server := nntppool.Provider{
			Name: s.label(i), Host: s.Address,
			Connections: max(1, s.Connections), SkipPing: true, // ponytail: StatInflight>Inflight lets busy nntppool v5.0.2 conns steal a second BODY off hotReqCh and block on bodySem
			AttemptTimeout: attemptTimeout,
			Auth:           nntppool.Auth{Username: s.Username, Password: s.Password},
		}
		if s.Retention > 0 {
			server.MaxArticleAge = time.Duration(s.Retention) * 24 * time.Hour
			server.StrictMaxAge = true
		}
		if s.QuotaBytes > 0 {
			// The client stops using the server once this job spends the rest.
			server.QuotaBytes, server.QuotaUsed = s.QuotaBytes, used[s.label(i)]
		}
		if !s.Plaintext {
			server.TLSConfig = &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
			if timing != nil {
				server.TLSConfig.VerifyConnection = timing.verified
			}
		}
		servers = append(servers, tiered{server, s.priority()})
	}
	if len(servers) == 0 {
		if len(sitting) > 0 {
			return nil, fmt.Errorf("no server available (%s)", strings.Join(sitting, "; "))
		}
		return nil, errors.New("configure at least one [[server]] in config.toml")
	}
	slices.SortStableFunc(servers, func(a, b tiered) int { return a.priority - b.priority })
	providers := make([]nntppool.Provider, len(servers))
	for i, t := range servers {
		t.provider.Backup = t.priority > servers[0].priority
		providers[i] = t.provider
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
	timing                    *downloadTiming
	postStarted               time.Time
	// stats receives the providers' statistics when run returns, if set.
	stats        *nntppool.ClientStats
	tracker      *runtimeTracker
	short        *shortfall
	digests      map[string][16]byte
	hashOnFinish bool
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
// next claims job id, or with id 0 the first dispatchable job not in skip.
func next(db *sql.DB, root, stateDir *os.File, cfg config, id int64, skip ...int64) (download, *nzb, error) {
	j := download{db: db, root: root, state: stateDir, floor: cfg.Floor, digests: map[string][16]byte{}}
	if id == 0 {
		if paused, _ := getGlobalPause(db); paused {
			return j, nil, errNoJob
		}
	}
	const pick = `SELECT j.id,j.attempt,j.nzb,j.state,j.name,a.forced,j.reason,j.category FROM jobs j JOIN attempts a ON a.id=j.attempt
		WHERE j.request='' AND `
	var args []any
	passOver := ""
	if len(skip) > 0 {
		passOver = " AND j.id NOT IN (?" + strings.Repeat(",?", len(skip)-1) + ")"
		for _, s := range skip {
			args = append(args, s)
		}
	}
	query := pick + `(j.state IN ('waiting','checking','downloading') OR (j.state='held' AND j.hold_until<=unixepoch()))` + passOver + `
		ORDER BY j.state IN ('waiting','held'),j.priority DESC,j.position ASC,j.id ASC LIMIT 1`
	if id != 0 {
		query = pick + "j.id=? AND j.password_until IS NULL AND j.state IN ('waiting','held','checking','downloading')"
		args = []any{id}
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
		if j.dest != nil && j.dest.work != nil {
			wRoot, werr := j.dest.work.open()
			if werr != nil {
				if id != 0 {
					return j, nil, werr
				}
				until := time.Now().Unix() + max(1, int64(spaceRetry/time.Second))
				if _, err = db.Exec("UPDATE jobs SET state='held',reason=?,hold_until=? WHERE id=? AND state=?", werr.Error(), until, j.id, state); err != nil {
					return j, nil, err
				}
				continue
			}
			j.root = wRoot
		}
		j.resuming = strings.HasPrefix(reason, errSpace.Error())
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
		reason := errSpace.Error()
		if short, ok := errors.AsType[spaceShortage](err); ok {
			reason = short.Error()
		}
		appendStageLog(j.db, j.attempt, "Space", reason)
		return errors.Join(err, j.transition("waiting", 0, reason))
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
			reason += "; retrying after " + at.Format("15:04")
		} else {
			reason += fmt.Sprintf("; retries exhausted after %d tries, resume the job to try again", maxRetries)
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
	return j.reserveWith(state, remaining, done, nil)
}

func (j download) reserveWith(state string, remaining, done int64, extra func(*sql.Tx) error) error {
	if remaining < 0 || done < 0 || remaining > math.MaxInt64/3 || done > (math.MaxInt64-3*remaining)/2 {
		return errors.New("reservation size overflow")
	}
	need := remaining*3 + done*2
	return j.budgetWith(state, need, remaining+done, extra)
}

func (j download) budget(state string, need, copyBytes int64) error {
	return j.budgetWith(state, need, copyBytes, nil)
}

func (j download) budgetWith(state string, need, copyBytes int64, extra func(*sql.Tx) error) error {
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
	if extra != nil {
		if err = extra(tx); err != nil {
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
	var name, directory, ramDirectory string
	if err = j.db.QueryRow("SELECT workspace,directory,ram_directory FROM attempts WHERE id=?", j.attempt).Scan(&name, &directory, &ramDirectory); err != nil {
		return err
	}
	var dir, ramDir *os.File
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
		if ramDirectory != "" {
			if ramRoot, _ := openRamRoot(j.db, false); ramRoot != nil {
				defer ramRoot.Close()
				ramDir, err = locate(ramRoot, name, ramDirectory)
				if err != nil {
					return err
				}
				if ramDir != nil {
					defer ramDir.Close()
				}
			}
		}
	}
	loadDir := dir
	if ramDirectory != "" {
		loadDir = ramDir
	}
	parts := make([]*part, len(n.Files))
	defer func() {
		for _, p := range parts {
			if p != nil && p.file != nil {
				p.file.Close()
			}
		}
	}()
	partial := false
	for i, f := range n.Files {
		p := newPart(i, len(f.Segments))
		if dir != nil {
			if p, err = j.load(loadDir, i, len(f.Segments)); err != nil {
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
	}
	deferred := deferParity(n, parts, cfg.rules(j.cat).KeepParity, j.dest != nil)
	if j.dest != nil && j.digests != nil {
		for _, f := range n.Files {
			name := subjectName(f.Subject)
			if strings.HasSuffix(strings.ToLower(name), ".par2") || obfuscatedYEnc.MatchString(name) {
				j.hashOnFinish = true
				break
			}
		}
	}
	collectIDs := func(skip []bool) ([]string, int64) {
		var out []string
		var total int64
		for i, f := range n.Files {
			if i < len(skip) && skip[i] {
				continue
			}
			for _, s := range f.Segments {
				total += s.Bytes
				if !parts[i].complete && parts[i].done[s.Number-1].size == 0 {
					out = append(out, s.ID)
				}
			}
		}
		return out, total
	}
	ids, targetBytes := collectIDs(deferred)
	if ramDirectory != "" && ramDir == nil && done == 0 {
		ramDirectory = ""
		_, _ = j.db.Exec("UPDATE attempts SET ram_directory='' WHERE id=?", j.attempt)
	}
	if len(ids) == 0 && !partial {
		if deferred != nil {
			checkDir := dir
			if ramDir != nil {
				checkDir = ramDir
			}
			ok, err := j.parityUnneeded(ctx, checkDir, parts)
			if err != nil {
				return err
			}
			if !ok {
				deferred = nil
				ids, targetBytes = collectIDs(nil)
			}
		}
	}
	if len(ids) == 0 && !partial {
		return j.reserve("verifying", 0, done)
	}
	if err = j.reserve("checking", remaining, done); err != nil {
		return err
	}
	j.tracker.startJob(j.id, j.attempt, targetBytes, verifiedBytes)
	j.resuming = false
	// Only a job with a destination fails on missing articles. Others hold,
	// since a provider that loses everything may be having an outage.
	if j.dest != nil {
		j.short = newShortfall(n)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	j.timing = &downloadTiming{start: started}
	if os.Getenv("NZBDUCK_FILE_TIMINGS") == "1" {
		j.timing.files = make([]fileTiming, len(n.Files))
	}
	used, err := quotaUsed(j.db, cfg, time.Now())
	if err != nil {
		return err
	}
	client, err := cfg.connect(ctx, j.timing, used)
	if err != nil {
		return err
	}
	defer j.timing.log(j)
	defer client.Close()
	// Live per-server statistics; cleared before the client closes.
	j.tracker.setClient(client)
	defer j.tracker.setClient(nil)
	if j.stats != nil {
		defer func() { *j.stats = client.Stats() }()
	}
	if cfg.Precheck {
		at := time.Now()
		missing, err := precheck(ctx, client, ids)
		switch {
		case errors.Is(err, errUnchecked):
			// Slow STAT replies prove nothing, so download anyway.
			// A failed BODY probes the outstanding articles again.
			appendStageLog(j.db, j.attempt, "Precheck", "skipped: "+err.Error())
		case err != nil:
			return err
		default:
			if len(missing) > 0 {
				if err := j.short.add(slices.Collect(maps.Keys(missing))...); err != nil {
					return err
				}
				result := health(ctx, client, n, missing)
				if _, ok := errors.AsType[repairCandidate](result); j.dest == nil || (!ok && !errors.Is(result, errCoverage)) {
					return result
				}
				j.missing = missing
				if deferred != nil {
					deferred = nil
					j.tracker.setTotal(n.Bytes)
				}
			}
			appendStageLog(j.db, j.attempt, "Precheck", fmt.Sprintf("checked %d articles, %d missing in %d ms", len(ids), len(missing), time.Since(at).Milliseconds()))
		}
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
	if ramDir == nil && done == 0 && j.dest != nil && currentBoot() != "" {
		rules := cfg.rules(j.cat)
		hasArchive := false
		for _, f := range n.Files {
			if archiveName.MatchString(subjectName(f.Subject)) {
				hasArchive = true
				break
			}
		}
		if hasArchive && !rules.KeepArchives && !rules.KeepParity && ((cfg.RAMCacheBytes != nil && *cfg.RAMCacheBytes > 0) || (cfg.RAMCacheBytes == nil && n.Bytes >= 16<<20)) {
			if rr, _ := openRamRoot(j.db, true); rr != nil {
				defer rr.Close()
				if budget := ramBudget(rr, cfg.RAMCacheBytes); budget > 0 && n.Bytes+(64<<20) <= budget {
					if mkErr := unix.Mkdirat(int(rr.Fd()), name, 0700); mkErr == nil || errors.Is(mkErr, unix.EEXIST) {
						if rd, oErr := openChild(rr, name, unix.O_DIRECTORY, 0); oErr == nil {
							if rid, idErr := dirIdentity(rd); idErr == nil {
								if _, dbErr := j.db.Exec("UPDATE attempts SET ram_directory=? WHERE id=?", rid, j.attempt); dbErr == nil {
									ramDir, ramDirectory = rd, rid
									defer ramDir.Close()
								} else {
									rd.Close()
								}
							} else {
								rd.Close()
							}
						}
					}
				}
				if ramDir == nil {
					_ = os.Remove(rr.Name())
				}
			}
		}
	}
	writeDir := dir
	if ramDir != nil {
		writeDir = ramDir
		j.timing.ram = true
	}
	// The tracker carries live speed-limit changes into a running download.
	lim := newLimiter(cfg.effectiveRateLimit())
	if j.tracker != nil {
		lim = newDynamicLimiter(j.tracker.rateLimitBytes)
	}
	fetch := fetcher{client, cfg.inflight(), cfg.activeFiles(), lim}
	skipped := 0
	for {
		err = j.writeFiles(ctx, fetch, writeDir, parts, n, deferred, sizes, &remaining, &done)
		if err == nil {
			if deferred == nil {
				break
			}
			ok, perr := j.parityUnneeded(ctx, writeDir, parts)
			if perr != nil {
				return perr
			}
			if ok {
				for _, skip := range deferred {
					if skip {
						skipped++
					}
				}
				j.timing.paritySkipped = skipped
				break
			}
			deferred = nil
			j.tracker.setTotal(n.Bytes)
			continue
		}
		lost, damaged, ok := j.lostArticle(err)
		if !ok {
			break
		}
		if deferred != nil {
			deferred = nil
			j.tracker.setTotal(n.Bytes)
		}
		// A job with a destination finds the other missing articles as it
		// downloads, at full speed, and lets PAR2 decide at the end. Probing
		// every outstanding article first ran at a few dozen STATs a second.
		if j.dest != nil {
			if err := j.short.lose(lost.ID, damaged); err != nil {
				return err
			}
			if j.missing == nil {
				j.missing = map[string]bool{}
			}
			j.missing[lost.ID] = true
			continue
		}
		// BODY can fail after a successful STAT or with pre-check off.
		// Probe only outstanding articles. A provider outage proves nothing.
		var pending []string
		for k, f := range n.Files {
			if parts[k].complete {
				continue
			}
			for _, s := range f.Segments {
				if !j.missing[s.ID] && s.ID != lost.ID && parts[k].done[s.Number-1].size == 0 {
					pending = append(pending, s.ID)
				}
			}
		}
		missing, checkErr := precheck(ctx, client, pending)
		if checkErr != nil {
			return checkErr
		}
		missing[lost.ID] = true
		// Without a destination the job holds unless repair is impossible.
		if result := health(ctx, client, n, missing); !errors.Is(result, errCoverage) {
			return result
		}
		break
	}
	if err != nil {
		return err
	}
	if skipped > 0 {
		appendStageLog(j.db, j.attempt, "Download", fmt.Sprintf("fetched %d files (%d bytes, skipped %d unused parity files)", len(n.Files)-skipped, targetBytes, skipped))
	} else {
		appendStageLog(j.db, j.attempt, "Download", fmt.Sprintf("fetched %d files (%d bytes)", len(n.Files), n.Bytes))
	}
	return j.reserve("verifying", 0, done)
}

// errUnchecked reports a pre-check that slow or failing providers cut short.
var errUnchecked = errors.New("NNTP pre-check incomplete, check connectivity")

// precheck returns the articles that every provider reports missing. A
// refused login or certificate fails it. Any other provider error leaves
// the articles unchecked.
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
				return nil, cmp.Or(ctx.Err(), providerRefusal(r.Err), errUnchecked)
			}
			count++
		}
		cancel()
		if count != len(batch) {
			return nil, cmp.Or(ctx.Err(), errUnchecked)
		}
		ids = ids[len(batch):]
	}
	return missing, nil
}

// providerError names what the owner must fix when a provider refuses
// service, or summary otherwise. The job holds for a retry either way and
// the error never counts as a failure.
func providerError(summary string, err error) error {
	return cmp.Or(providerRefusal(err), errors.New(summary))
}

// providerRefusal names a rejected certificate or login, or returns nil.
// ponytail: nntppool v5.0.2 keeps its AUTHINFO error type unexported, so its
// message identifies it. Match a typed error once upstream exports one.
func providerRefusal(err error) error {
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return errors.New("NNTP TLS certificate rejected, check the server name or trust its CA with SSL_CERT_FILE")
	}
	if errors.Is(err, nntppool.ErrMaxConnections) {
		return errors.New("NNTP connection limit reached, reduce server connections or wait for stale connections to close")
	}
	if strings.Contains(err.Error(), "nntp auth: unexpected response to ") || strings.Contains(err.Error(), "nntp auth: password required") {
		return errors.New("NNTP authentication rejected, check username and password")
	}
	return nil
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
