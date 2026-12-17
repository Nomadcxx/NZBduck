package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const (
	maxEntries  = 4096
	maxExpanded = int64(256) << 30
	maxDepth    = 4
	// A 32 MiB NZB cannot encode a million nonempty file records.
	derivedBase = 1000000
)

type processing struct {
	remaining, copyBytes int64
	download
	ctx      context.Context
	dir      *os.File
	policy   policy
	password string
	inputs   []payload
	created  []*os.File
	count    int
	expanded int64
}

func validName(name string) bool {
	return name != "" && len(name) <= 240 && utf8.ValidString(name) && !strings.ContainsAny(name, "/\\:") &&
		!strings.HasPrefix(name, ".") && !strings.HasPrefix(name, "@") && !strings.HasPrefix(name, "-") &&
		!strings.Contains(name, "{{") && strings.TrimSpace(name) == name && strings.IndexFunc(name, unicode.IsControl) < 0
}

func supplyPassword(db *sql.DB, arg string, input io.Reader) error {
	id, err := jobID(arg)
	if err != nil {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(input, 1026))
	if err != nil {
		return err
	}
	pw := strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
	if !validPassword(pw) || pw == "" {
		return errors.New("invalid password")
	}
	n, err := affected(db.Exec(`UPDATE jobs SET password=?,state='verifying',reason='',hold_until=NULL
 WHERE id=? AND state='held' AND password_until>unixepoch()`, pw, id))
	if err == nil && n != 1 {
		return errors.New("no job waiting for a password")
	}
	return err
}

func validPassword(pw string) bool { return len(pw) <= 1024 && !strings.ContainsAny(pw, "\x00\r\n") }

func (p *processing) load() error {
	var workspace, identity, name string
	var data []byte
	err := p.db.QueryRow(`SELECT a.workspace,a.directory,j.password,j.name,j.nzb FROM jobs j JOIN attempts a ON a.id=j.attempt WHERE j.id=?`, p.id).Scan(&workspace, &identity, &p.password, &name, &data)
	if err != nil {
		return err
	}
	p.dir, err = locate(p.root, workspace, identity)
	if err != nil || p.dir == nil {
		return errors.New("workspace unavailable or replaced")
	}
	if p.password == "" {
		n, err := parseNZB(data)
		if err != nil {
			return err
		}
		for _, m := range n.Meta {
			if strings.EqualFold(m.Type, "password") {
				p.password = m.Value
				break
			}
		}
		if p.password == "" {
			if _, tail, ok := strings.Cut(name, "{{"); ok {
				if pw, _, ok := strings.Cut(tail, "}}"); ok {
					p.password = pw
				}
			}
		}
	}
	if !validPassword(p.password) {
		return failure{"invalid archive password metadata"}
	}
	// Only derived files are rebuilt. Never refetch an interrupted extraction.
	for {
		var idx int
		var size int64
		err = p.db.QueryRow("SELECT idx,identity,size FROM files WHERE attempt=? AND idx>=? AND disposed_at IS NULL LIMIT 1", p.attempt, derivedBase).Scan(&idx, &identity, &size)
		if err == sql.ErrNoRows {
			break
		}
		if err != nil {
			return err
		}
		if _, err = p.db.Exec("UPDATE jobs SET reason='rebuilding interrupted processing' WHERE id=?", p.id); err != nil {
			return err
		}
		if err = removeOwned(p.dir, partName(idx), identity, false); err != nil {
			return err
		}
		if err = recordDisposal(p.db, p.attempt, idx, path.Join(workspace, partName(idx)), size, "rebuilding interrupted processing"); err != nil {
			return err
		}
	}
	rows, err := p.db.Query("SELECT idx,name,identity,size,complete FROM files WHERE attempt=? AND idx<? AND disposed_at IS NULL ORDER BY idx", p.attempt, derivedBase)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var f payload
		var idx int
		var complete bool
		if err = rows.Scan(&idx, &f.name, &f.identity, &f.size, &complete); err != nil {
			return err
		}
		if len(p.inputs) >= maxEntries {
			return failure{"file count limit exceeded"}
		}
		if !validName(f.name) {
			return failure{"unsafe yEnc filename"}
		}
		f.partial = !complete
		part := partName(idx)
		if !complete {
			part = partialName(idx)
		}
		f.file, err = openChild(p.dir, part, unix.O_RDONLY, 0)
		if err != nil {
			return err
		}
		p.created = append(p.created, f.file)
		actual, _, err := fileIdentity(f.file)
		if err != nil || !sameFile(actual, f.identity) {
			return errors.New("downloaded file changed before verification")
		}
		f.identity = actual
		p.inputs = append(p.inputs, f)
	}
	return rows.Err()
}

func (p *processing) close() {
	for _, f := range p.created {
		f.Close()
	}
	if p.dir != nil {
		p.dir.Close()
	}
}

// Derived files remain anonymous until their contents and identity are durable.
func (p *processing) store(name string, size int64, stage string, write func(*os.File) error) (payload, error) {
	f := payload{name: name, size: size}
	if err := p.ctx.Err(); err != nil {
		return f, err
	}
	if !validName(name) {
		return f, failure{"unsafe output filename"}
	}
	if size < 0 || size > maxExpanded-p.expanded || p.count >= maxEntries {
		return f, failure{"post-processing limits exceeded"}
	}
	p.count++
	p.expanded += size
	if err := checkRoot(p.db, p.root); err != nil {
		return f, err
	}
	need := p.round(size)
	if need > p.remaining {
		return f, errors.New("post-processing reservation underflow")
	}
	if err := p.budget(stage, p.remaining, p.copyBytes); err != nil {
		return f, err
	}
	var err error
	f.file, err = openChild(p.dir, ".", unix.O_TMPFILE|unix.O_RDWR, 0600)
	if err != nil {
		return f, err
	}
	defer f.file.Close()
	if size > 0 {
		if err = unix.Fallocate(int(f.file.Fd()), 0, 0, size); err != nil {
			return f, err
		}
	}
	p.remaining -= need
	if err = p.budget(stage, p.remaining, p.copyBytes); err != nil {
		return f, err
	}
	if err = write(f.file); err != nil {
		return f, err
	}
	if err = f.file.Sync(); err != nil {
		return f, err
	}
	f.identity, _, err = fileIdentity(f.file)
	if err != nil {
		return f, err
	}
	idx := derivedBase + p.count
	if _, err = p.db.Exec(`INSERT OR REPLACE INTO files(attempt,idx,name,identity,size,complete) VALUES(?,?,?,?,?,1)`, p.attempt, idx, name, f.identity, size); err != nil {
		return f, err
	}
	if err = linkFile(f.file, p.dir, partName(idx)); err != nil {
		return f, err
	}
	// O_TMPFILE descriptors retain an anonymous /proc name after linkat.
	// Reopen the link for bubblewrap's descriptor validation on nested archives.
	f.file, err = openChild(p.dir, partName(idx), unix.O_RDONLY, 0)
	if err != nil {
		return f, err
	}
	p.created = append(p.created, f.file)
	actual, _, err := fileIdentity(f.file)
	if err != nil || actual != f.identity {
		return f, errors.New("derived file replaced")
	}
	return f, failpoint("derived-linked")
}

var video = regexp.MustCompile(`(?i)\.(mkv|mp4|avi|mov|wmv|flv|webm|m4v|mpg|mpeg|m2ts|ts)$`)
var subtitle = regexp.MustCompile(`(?i)\.(srt|ass|ssa|vtt|idx|sub|smi|sup)$`)
var unsafeMedia = regexp.MustCompile(`(?i)\.(iso|img|bin|cue|nrg|mdf|vhd|dmg|exe|com|dll|cmd|bat|scr|ps1|msi|sh|js|lnk|vbs|jar|apk|desktop|appimage)$`)
var extra = regexp.MustCompile(`(?i)\.(nfo|sfv|md5|jpg|jpeg|png|url|txt)$`)

func (p *processing) classify(files []payload) ([]payload, error) {
	names := map[string]bool{}
	var kept []payload
	mains := 0
	for _, f := range files {
		v := video.MatchString(f.name)
		parity := strings.HasSuffix(strings.ToLower(f.name), ".par2")
		archive := archiveName.MatchString(f.name)
		if *p.policy.VideoOnly && unsafeMedia.MatchString(f.name) {
			return nil, failure{"category rejects executable or disc image"}
		}
		if parity && f.partial {
			continue
		}
		if parity && !p.policy.KeepParity || archive && !p.policy.KeepArchives {
			continue
		}
		if !parity && !archive && !v && !subtitle.MatchString(f.name) && !*p.policy.KeepExtras && (*p.policy.VideoOnly || extra.MatchString(f.name)) {
			continue
		}
		if names[f.name] {
			return nil, errors.New("duplicate output filename, needs review")
		}
		names[f.name] = true
		f.main = v || !*p.policy.VideoOnly && !subtitle.MatchString(f.name) && !archive && !parity && !extra.MatchString(f.name)
		if f.main && f.size > 0 {
			mains++
		}
		kept = append(kept, f)
	}
	if mains == 0 && !*p.policy.VideoOnly {
		for i, f := range kept {
			if !archiveName.MatchString(f.name) && !strings.HasSuffix(strings.ToLower(f.name), ".par2") && f.size > 0 {
				kept[i].main = true
				mains++
			}
		}
	}
	if mains == 0 {
		if *p.policy.VideoOnly {
			return nil, failure{"category requires video, no video survived"}
		}
		return nil, failure{"no payload survived"}
	}
	return kept, nil
}

func (p *processing) run() error {
	_, block, err := capacity(p.root)
	if err != nil {
		return err
	}
	p.block = block
	if err = p.load(); err != nil {
		return err
	}
	if _, _, err = p.dest.dirs(p.root); err != nil {
		return err
	}
	if err = p.verify(); err != nil {
		return err
	}
	appendStageLog(p.db, p.attempt, "Verify", "PAR2 verification complete")
	for _, f := range p.inputs {
		if f.partial && !volumeName.MatchString(f.name) {
			return errors.New("unverified partial not covered by PAR2")
		}
		if !archiveName.MatchString(f.name) && !strings.HasSuffix(strings.ToLower(f.name), ".par2") {
			p.copyBytes = capped(p.copyBytes, p.round(f.size))
		}
	}
	files, err := p.unpack(p.inputs, 0)
	if err != nil {
		return err
	}
	appendStageLog(p.db, p.attempt, "Extract", fmt.Sprintf("prepared %d files", len(files)))
	files, err = p.classify(files)
	if err != nil {
		return err
	}
	if err = checkRoot(p.db, p.root); err != nil {
		return err
	}
	if err = p.publish(p.ctx, files); err != nil {
		return err
	}
	appendStageLog(p.db, p.attempt, "Publish", fmt.Sprintf("published %d files to %s", len(files), p.cat))
	return nil
}

var errPassword = errors.New("encrypted archive needs a usable password")

func (j download) process(ctx context.Context, cfg config) error {
	started := time.Now()
	p := processing{download: j, ctx: ctx, policy: cfg.rules(j.cat)}
	err := p.run()
	p.close()
	if secs := int64(time.Since(started).Seconds()); secs > 0 {
		_, _ = j.db.Exec("UPDATE attempts SET postproc_seconds=postproc_seconds+? WHERE id=?", secs, j.attempt)
	}
	if err == nil {
		return nil
	}
	var state string
	if e := j.db.QueryRow("SELECT state FROM jobs WHERE id=?", j.id).Scan(&state); e != nil {
		return errors.Join(err, e)
	}
	if state == "completed" || state == "publishing" {
		return err
	}
	if errors.Is(err, errPassword) {
		if p.policy.PasswordHours > 0 {
			var until int64
			e := inTx(j.db, func(tx *sql.Tx) error {
				if e := j.update(tx, "held", 0, errPassword.Error()); e != nil {
					return e
				}
				return tx.QueryRow("UPDATE jobs SET password='',password_until=coalesce(password_until,unixepoch()+?) WHERE id=? RETURNING password_until", p.policy.PasswordHours*3600, j.id).Scan(&until)
			})
			if e != nil || until > time.Now().Unix() {
				appendStageLog(j.db, j.attempt, "Password", "holding for archive password")
				return errors.Join(err, e)
			}
		}
		err = failure{err.Error()}
	}
	if _, ok := errors.AsType[failure](err); ok {
		return j.settle(err, "")
	}
	// Keep the original articles on operational failures. Retry the stage,
	// not the download. An explicit process command ignores the timer.
	delay := max(1, int64(spaceRetry/time.Second))
	if ctx.Err() != nil {
		delay = 0
	}
	if errors.Is(err, unix.ENOSPC) || errors.Is(err, unix.EDQUOT) {
		err = errors.Join(errSpace, err)
	}
	appendStageLog(j.db, j.attempt, "PostProcess", err.Error())
	return errors.Join(err, inTx(j.db, func(tx *sql.Tx) error {
		if e := j.update(tx, "verifying", 0, err.Error()); e != nil {
			return e
		}
		_, e := tx.Exec("UPDATE jobs SET hold_until=unixepoch()+? WHERE id=?", delay, j.id)
		return e
	}))
}

func ready(db *sql.DB, root, state *os.File, cfg config, after, active int64, manual bool) (download, error) {
	j := download{db: db, root: root, state: state, floor: cfg.Floor}
	if !manual && getGlobalPausePP(db) {
		return j, sql.ErrNoRows
	}
	var reason string
	err := db.QueryRow(`SELECT id,attempt,category,reason FROM jobs WHERE id>? AND id!=? AND state IN ('verifying','extracting','repairing')
 AND request='' AND category IN (SELECT category FROM roots WHERE staging=0 AND ready=1)
 AND (? OR hold_until IS NULL OR hold_until<=unixepoch())
 AND NOT EXISTS(SELECT 1 FROM publications p WHERE p.attempt=jobs.attempt) ORDER BY id LIMIT 1`, after, active, manual).Scan(&j.id, &j.attempt, &j.cat, &reason)
	j.resuming = strings.Contains(reason, errSpace.Error())
	j.dest = cfg.roots[j.cat]
	return j, err
}

func processReady(ctx context.Context, db *sql.DB, root, state *os.File, cfg config) error {
	var after int64
	var problems []error
	for {
		j, err := ready(db, root, state, cfg, after, 0, true)
		if err == sql.ErrNoRows {
			return errors.Join(problems...)
		}
		if err != nil {
			return err
		}
		if err = j.process(ctx, cfg); err != nil {
			problems = append(problems, fmt.Errorf("job %d: %w", j.id, err))
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		after = j.id
	}
}
