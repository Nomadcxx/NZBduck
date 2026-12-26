package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"
)

const usage = "usage: nzbduck -state DIR [-listen ADDR] (init DOWNLOAD_DIR | bind CATEGORY OUTPUT [STAGE | --work WORK] | add FILE.nzb [CATEGORY] | process | claim ID | password ID | queue | history | disk | fetch [ID] | worker | serve [ADDR] | import-sab FILE.ini [--import-keys] | import-nzbget FILE.conf | " +
	"discard ID | retry ID | force ID | forget ID | pause ID | resume ID | priority ID -1|0|1)"

func main() {
	state := flag.String("state", "", "private state directory")
	listen := flag.String("listen", "", "HTTP listen address for serve (overrides config.toml)")
	flag.Usage = func() { fmt.Fprintln(os.Stderr, usage) }
	flag.Parse()
	args := flag.Args()
	if len(args) > 0 && args[0] == "serve" && *listen != "" && len(args) == 1 {
		args = append(args, *listen)
	}
	if err := run(*state, args, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(state string, args []string, out io.Writer) error {
	if state == "" || len(args) == 0 {
		return errors.New(usage)
	}
	switch args[0] {
	case "bind":
		if len(args) != 3 && len(args) != 4 && !(len(args) == 5 && args[3] == "--work") {
			return errors.New(usage)
		}
		for _, arg := range args[1:] {
			if arg == "" {
				return errors.New(usage)
			}
		}
	case "add":
		if len(args) == 2 {
			args = append(args, "default")
		}
		if len(args) != 3 || args[1] == "" || !categoryName.MatchString(args[2]) {
			return errors.New(usage)
		}
	case "import-sab", "import-nzbget":
		if len(args) < 2 || len(args) > 3 || args[1] == "" || (len(args) == 3 && (args[0] != "import-sab" || args[2] != "--import-keys")) {
			return errors.New(usage)
		}
	case "serve":
		if len(args) > 2 {
			return errors.New(usage)
		}
	case "init", "claim", "password", "discard", "retry", "force", "forget", "pause", "resume":
		if len(args) != 2 || args[1] == "" {
			return errors.New(usage)
		}
	case "priority":
		if len(args) != 3 {
			return errors.New(usage)
		}
	case "disk", "queue", "history", "worker", "process":
		if len(args) != 1 {
			return errors.New(usage)
		}
	case "fetch":
		if len(args) > 2 {
			return errors.New(usage)
		}
	default:
		return errors.New(usage)
	}
	path, err := filepath.Abs(state)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	dir, err := openPrivate(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	// The state lock's owner, normally the worker, alone touches the roots.
	// Everyone else is its client.
	var busy error
	if err = unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return err
		}
		busy = fmt.Errorf("another process, normally the worker, owns %s: %w", path, err)
	}
	db, err := openDB(path)
	if err != nil {
		return err
	}
	defer db.Close()
	if err = migrate(db, busy); err != nil {
		return err
	}
	switch args[0] {
	case "queue", "history":
		return listJobs(db, out, args[0] == "history")
	case "add":
		id, err := enqueue(db, dir, args[1], args[2])
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, id)
		return err
	case "password":
		return supplyPassword(db, args[1], os.Stdin)
	case "claim":
		id, err := jobID(args[1])
		if err != nil {
			return err
		}
		if err = claimJob(db, id); err != nil {
			return err
		}
		if busy != nil {
			return nil
		}
	case "retry":
		return retry(db, args[1])
	case "force":
		return force(db, args[1])
	case "forget":
		return forget(db, args[1])
	case "pause":
		return pause(db, args[1], busy == nil)
	case "resume":
		return resume(db, args[1])
	case "priority":
		return setPriority(db, args[1], args[2])
	case "discard":
		if busy != nil {
			return requestDiscard(db, args[1])
		}
	case "disk":
	default:
		if busy != nil {
			return busy
		}
	}
	if args[0] == "import-sab" || args[0] == "import-nzbget" {
		raw, err := os.ReadFile(args[1])
		if err != nil {
			return err
		}
		parse := parseSABIni
		if args[0] == "import-nzbget" {
			parse = parseNZBGet
		}
		parsed, err := parse(string(raw))
		if err != nil {
			return err
		}
		cfg, err := loadConfig(dir)
		if err != nil {
			return err
		}
		importKeys := len(args) == 3 && args[2] == "--import-keys"
		added, skipped, err := applySABImport(dir, &cfg, parsed, sabImportOptions{
			ImportServers:    true,
			ImportCategories: true,
			ImportAPIKey:     importKeys,
			ImportNZBKey:     importKeys,
			ImportMisc:       true,
		})
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "imported %d server(s), skipped %d already configured, and %d category policy entries\n", added, skipped, len(parsed.Categories))
		for _, wn := range parsed.Warnings {
			fmt.Fprintln(out, "note:", wn)
		}
		return nil
	}
	if args[0] == "serve" {
		listen := ""
		if len(args) == 2 {
			listen = args[1]
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, unix.SIGTERM)
		defer stop()
		return runDaemon(ctx, db, dir, path, listen, out)
	}
	if args[0] == "init" {
		return bindRoot(db, path, args[1])
	}
	root, err := openRoot(db, path, busy == nil)
	if err != nil {
		return err
	}
	defer root.Close()
	if args[0] == "bind" {
		if len(args) == 5 && args[3] == "--work" {
			return bindCategoryWithWork(db, path, root, args[1], args[2], "", args[4])
		}
		return bindCategory(db, path, root, args[1], args[2:])
	}
	cfg, err := loadConfig(dir)
	if err != nil {
		return err
	}
	defer cfg.closeRoots()
	if err = cfg.openDestinations(db, busy == nil); err != nil {
		return err
	}
	if args[0] == "discard" {
		return discard(db, root, cfg, args[1])
	}
	if args[0] == "disk" {
		disk, err := diskStatus(db, root, dir, cfg.Floor, 0)
		if err != nil {
			return err
		}
		disk.ToolErrors = toolProblems()
		if err = disk.measure(db, root, cfg); err != nil {
			return err
		}
		if err = disk.outputs(db, root, dir, cfg); err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(disk)
	}
	if err = reconcile(db, root, cfg, 0); err != nil {
		return err
	}
	if err = applyRequests(db, root, cfg, 0, 0); err != nil {
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, unix.SIGTERM)
	defer stop()
	if err = reconcileOutputs(db, root, cfg, 0); err != nil {
		return err
	}
	if args[0] == "claim" {
		var problem string
		if err = db.QueryRow("SELECT problem FROM publications WHERE attempt=(SELECT attempt FROM jobs WHERE id=?)", args[1]).Scan(&problem); err != nil {
			return err
		}
		if problem != "" {
			return errors.New(problem)
		}
		return nil
	}
	if args[0] == "process" {
		return processReady(ctx, db, root, dir, cfg)
	}
	if args[0] == "worker" {
		return serve(ctx, db, root, dir, cfg, out)
	}
	return fetch(ctx, db, root, dir, cfg, args[1:], out)
}

// openDB opens the queue with a busy timeout and IMMEDIATE transactions, so
// the worker and its clients queue up as writers instead of failing on reads
// that went stale.
func openDB(state string) (*sql.DB, error) {
	u := url.URL{Scheme: "file", Path: filepath.Join(state, "queue.db"), RawQuery: "_pragma=busy_timeout(10000)&_txlock=immediate"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	var mode string
	if err = db.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode); err == nil && mode != "wal" {
		err = errors.New("state filesystem does not support SQLite WAL")
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func enqueue(db *sql.DB, state *os.File, path, cat string) (int64, error) {
	data, err := readNZB(path)
	if err != nil {
		// The path can include a {{password}}.
		if e, ok := errors.AsType[*os.PathError](err); ok {
			return 0, fmt.Errorf("%s NZB: %w", e.Op, e.Err)
		}
		return 0, err
	}
	return enqueueBytes(db, state, filepath.Base(path), data, cat, 0, "", false)
}

func readNZB(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("expected a regular NZB file")
	}
	if info.Size() > maxNZBSize {
		return nil, errNZBSize
	}
	return io.ReadAll(io.LimitReader(f, maxNZBSize+1))
}

// publishedPath is where a job's output is: its library folder after a
// handoff, otherwise its folder in the completion root.
const publishedPath = `CASE WHEN pub.published IS NULL THEN '' ELSE
 coalesce((SELECT value FROM runtime_state WHERE key='library_path/'||pub.attempt),
 coalesce((SELECT value FROM runtime_state WHERE key='published_root/'||pub.attempt),r.path)||'/'||pub.target) END`

// The queue holds unfinished jobs. History holds visible failed jobs. Cleanup
// reports pending disposal from any attempt of the job.
func listJobs(db *sql.DB, out io.Writer, history bool) error {
	filter := "j.state NOT IN ('failed','discarded','completed','claimed')"
	if history {
		filter = "j.state IN ('failed','completed','claimed') AND NOT j.hidden"
	}
	rows, err := db.Query(`SELECT j.id,j.category,` + publishedPath + `,
		j.name,j.state,j.added_at,j.files,j.articles,j.bytes,j.reason,j.priority,j.request,coalesce(a.reserved,0),
		coalesce(a.destination_reserved,0),coalesce(pub.problem,''),
		(SELECT count(*) FROM attempts p WHERE p.job=j.id AND ` + cleanupPending + `)+coalesce(pub.cleanup!='' AND pub.claimed IS NULL,0),
		(SELECT coalesce(max(cleanup_error),'') FROM attempts p WHERE p.job=j.id AND ` + cleanupPending + `)
	FROM jobs j LEFT JOIN attempts a ON a.id=j.attempt LEFT JOIN publications pub ON pub.attempt=j.attempt
	LEFT JOIN roots r ON r.category=j.category AND r.staging=0 WHERE ` + filter + " ORDER BY j.id")
	if err != nil {
		return err
	}
	defer rows.Close()
	enc := json.NewEncoder(out)
	for rows.Next() {
		var job struct {
			ID                  int64  `json:"id"`
			Category            string `json:"category"`
			Storage             string `json:"storage,omitempty"`
			Warning             string `json:"warning,omitempty"`
			DestinationReserved int64  `json:"destination_reserved,omitempty"`
			Name                string `json:"name"`
			State               string `json:"state"`
			AddedAt             int64  `json:"added_at"`
			Files               int    `json:"files"`
			Articles            int    `json:"articles"`
			Bytes               int64  `json:"bytes"`
			Reason              string `json:"reason,omitempty"`
			Priority            int    `json:"priority,omitempty"`
			Request             string `json:"request,omitempty"`
			Reserved            int64  `json:"reserved,omitempty"`
			Cleanup             string `json:"cleanup,omitempty"`
		}
		var pending int
		var problem string
		if err := rows.Scan(&job.ID, &job.Category, &job.Storage, &job.Name, &job.State, &job.AddedAt, &job.Files, &job.Articles, &job.Bytes, &job.Reason, &job.Priority, &job.Request, &job.Reserved, &job.DestinationReserved, &job.Warning, &pending, &problem); err != nil {
			return err
		}
		job.Cleanup = cleanupStatus(pending, problem)
		job.Name, _, _ = strings.Cut(job.Name, "{{")
		job.Name = strings.TrimSpace(job.Name)
		if err := enc.Encode(job); err != nil {
			return err
		}
	}
	return rows.Err()
}
