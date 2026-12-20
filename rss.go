package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	maxFeeds        = 32
	maxFeedFilters  = 32
	minFeedInterval = 15
	maxFeedInterval = 1440
	maxFeedBytes    = 8 << 20
	// rssSeenDays keeps item history well past any feed's own window.
	rssSeenDays = 120
)

var supportedFilterModes = []string{"accept", "reject", "require"}

// rssFilter decides on feed items. A filter matches an item when its
// pattern matches the title and the item's size, if known, fits its bounds.
// A pattern is plain text with * and ? wildcards found anywhere in the
// title, or a regular expression after "re:". Matching ignores case.
type rssFilter struct {
	Mode     string `toml:"mode" json:"mode"`
	Pattern  string `toml:"pattern,omitempty" json:"pattern"`
	MinBytes int64  `toml:"min_bytes,omitempty" json:"min_bytes"`
	MaxBytes int64  `toml:"max_bytes,omitempty" json:"max_bytes"`
}

// rssConfig is one feed. Its URL usually carries an indexer API key, so
// the API never returns it, and neither does it return item links.
type rssConfig struct {
	ID              string      `toml:"id"`
	Name            string      `toml:"name"`
	URL             string      `toml:"url"`
	Enabled         *bool       `toml:"enabled,omitempty"`
	IntervalMinutes int         `toml:"interval_minutes,omitempty"`
	Category        string      `toml:"category,omitempty"`
	Priority        *int        `toml:"priority,omitempty"`
	Filters         []rssFilter `toml:"filter,omitempty"`
}

func (f rssConfig) isEnabled() bool { return f.Enabled == nil || *f.Enabled }

func (f rssConfig) interval() time.Duration {
	return time.Duration(cmp.Or(f.IntervalMinutes, minFeedInterval)) * time.Minute
}

func compileFilterPattern(p string) (*regexp.Regexp, error) {
	if expr, ok := strings.CutPrefix(p, "re:"); ok {
		return regexp.Compile("(?i)" + expr)
	}
	glob := regexp.QuoteMeta(p)
	glob = strings.NewReplacer(`\*`, ".*", `\?`, ".").Replace(glob)
	return regexp.Compile("(?i)" + glob)
}

func validateRSS(i int, f rssConfig) error {
	id := strings.TrimSpace(f.ID)
	if !notificationIDRe.MatchString(id) {
		return fmt.Errorf("feed %d: id must match [A-Za-z0-9._-] (1-64 chars)", i+1)
	}
	if name := strings.TrimSpace(f.Name); name == "" || len(name) > 120 || strings.ContainsAny(name, "\r\n\x00") {
		return fmt.Errorf("feed %q: name must be 1-120 characters", id)
	}
	u, err := url.Parse(f.URL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || strings.ContainsAny(f.URL, "\r\n\x00 ") || len(f.URL) > 2048 {
		return fmt.Errorf("feed %q: url must be an http or https address", id)
	}
	if f.IntervalMinutes != 0 && (f.IntervalMinutes < minFeedInterval || f.IntervalMinutes > maxFeedInterval) {
		return fmt.Errorf("feed %q: interval must be %d-%d minutes", id, minFeedInterval, maxFeedInterval)
	}
	if f.Category != "" && !categoryName.MatchString(f.Category) {
		return fmt.Errorf("feed %q: invalid category", id)
	}
	if f.Priority != nil && (*f.Priority < -1 || *f.Priority > 1) {
		return fmt.Errorf("feed %q: priority must be -1, 0 or 1", id)
	}
	if len(f.Filters) > maxFeedFilters {
		return fmt.Errorf("feed %q: at most %d filters", id, maxFeedFilters)
	}
	for k, flt := range f.Filters {
		if !slices.Contains(supportedFilterModes, flt.Mode) {
			return fmt.Errorf("feed %q filter %d: mode must be accept, reject or require", id, k+1)
		}
		if len(flt.Pattern) > 200 || strings.ContainsAny(flt.Pattern, "\r\n\x00") {
			return fmt.Errorf("feed %q filter %d: pattern must be at most 200 characters", id, k+1)
		}
		if _, err := compileFilterPattern(flt.Pattern); err != nil {
			return fmt.Errorf("feed %q filter %d: invalid regular expression", id, k+1)
		}
		if flt.MinBytes < 0 || flt.MaxBytes < 0 || flt.MaxBytes != 0 && flt.MaxBytes < flt.MinBytes {
			return fmt.Errorf("feed %q filter %d: invalid size bounds", id, k+1)
		}
		if flt.Pattern == "" && flt.MinBytes == 0 && flt.MaxBytes == 0 {
			return fmt.Errorf("feed %q filter %d: set a pattern or a size bound", id, k+1)
		}
	}
	return nil
}

// feedItem is one release a feed offers.
type feedItem struct {
	key       string // hash of the item's GUID; GUIDs may embed API keys
	title     string
	link      string
	size      int64
	published int64
}

// verdict says whether the filters accept an item, and why.
func (f rssConfig) verdict(it feedItem) (bool, string) {
	matches := func(flt rssFilter) bool {
		re, err := compileFilterPattern(flt.Pattern)
		if err != nil || !re.MatchString(it.title) {
			return false
		}
		if it.size > 0 && (it.size < flt.MinBytes || flt.MaxBytes > 0 && it.size > flt.MaxBytes) {
			return false
		}
		return true
	}
	accepts := false
	for k, flt := range f.Filters {
		switch {
		case flt.Mode == "reject" && matches(flt):
			return false, fmt.Sprintf("rejected by filter %d", k+1)
		case flt.Mode == "require" && !matches(flt):
			return false, fmt.Sprintf("does not match required filter %d", k+1)
		case flt.Mode == "accept":
			accepts = true
		}
	}
	if !accepts {
		return true, "accepted"
	}
	for k, flt := range f.Filters {
		if flt.Mode == "accept" && matches(flt) {
			return true, fmt.Sprintf("accepted by filter %d", k+1)
		}
	}
	return false, "no accept filter matches"
}

// parseFeed reads RSS 2.0 (with newznab size attributes) or Atom.
func parseFeed(data []byte) ([]feedItem, error) {
	type link struct {
		Href   string `xml:"href,attr"`
		Rel    string `xml:"rel,attr"`
		Type   string `xml:"type,attr"`
		Length int64  `xml:"length,attr"`
		Text   string `xml:",chardata"`
	}
	var doc struct {
		XMLName xml.Name
		Items   []struct {
			Title     string `xml:"title"`
			Links     []link `xml:"link"`
			GUID      string `xml:"guid"`
			PubDate   string `xml:"pubDate"`
			Enclosure struct {
				URL    string `xml:"url,attr"`
				Length int64  `xml:"length,attr"`
			} `xml:"enclosure"`
			Attrs []struct {
				Name  string `xml:"name,attr"`
				Value string `xml:"value,attr"`
			} `xml:"attr"`
		} `xml:"channel>item"`
		Entries []struct {
			Title   string `xml:"title"`
			ID      string `xml:"id"`
			Updated string `xml:"updated"`
			Links   []link `xml:"link"`
		} `xml:"entry"`
	}
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = false
	dec.Entity = xml.HTMLEntity
	dec.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	if err := dec.Decode(&doc); err != nil {
		return nil, errors.New("feed is not valid RSS or Atom")
	}
	if name := strings.ToLower(doc.XMLName.Local); name != "rss" && name != "feed" && name != "rdf" {
		return nil, errors.New("feed is not valid RSS or Atom")
	}
	var items []feedItem
	add := func(guid, title, href string, size int64, published string) {
		title = cleanFeedTitle(title)
		href = strings.TrimSpace(href)
		if title == "" || href == "" {
			return
		}
		sum := sha256.Sum256([]byte(cmp.Or(strings.TrimSpace(guid), href)))
		it := feedItem{key: hex.EncodeToString(sum[:8]), title: title, link: href, size: size}
		for _, layout := range []string{time.RFC1123Z, time.RFC1123, time.RFC3339} {
			if t, err := time.Parse(layout, strings.TrimSpace(published)); err == nil {
				it.published = t.Unix()
				break
			}
		}
		items = append(items, it)
	}
	for _, it := range doc.Items {
		href, size := it.Enclosure.URL, it.Enclosure.Length
		for _, a := range it.Attrs {
			if a.Name == "size" {
				if n, err := strconv.ParseInt(a.Value, 10, 64); err == nil && n > 0 {
					size = n
				}
			}
		}
		for _, l := range it.Links {
			if href == "" {
				href = cmp.Or(strings.TrimSpace(l.Text), l.Href)
			}
		}
		add(it.GUID, it.Title, href, size, it.PubDate)
	}
	for _, e := range doc.Entries {
		var href string
		var size int64
		for _, l := range e.Links {
			if l.Rel == "enclosure" || href == "" && (l.Rel == "" || l.Rel == "alternate") {
				href, size = l.Href, l.Length
			}
		}
		add(e.ID, e.Title, href, size, e.Updated)
	}
	return items, nil
}

// cleanFeedTitle makes an untrusted title safe as a job name. A "{{" would
// otherwise smuggle an archive password into the name.
func cleanFeedTitle(title string) string {
	title = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, title)
	title, _, _ = strings.Cut(title, "{{")
	title = strings.Join(strings.Fields(title), " ")
	if len(title) > 200 {
		title = strings.ToValidUTF8(title[:200], "")
	}
	return title
}

type rssTelemetry struct {
	LastReadAt int64  `json:"last_read_at,omitempty"`
	LastError  string `json:"last_error,omitempty"`
	Items      int    `json:"items"`
	Queued     int    `json:"queued"`
}

type rssReader struct {
	mu      sync.Mutex
	stats   map[string]*rssTelemetry
	reading map[string]bool
}

func newRSSReader() *rssReader {
	return &rssReader{stats: map[string]*rssTelemetry{}, reading: map[string]bool{}}
}

func (r *rssReader) telemetry(id string) rssTelemetry {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t := r.stats[id]; t != nil {
		return *t
	}
	return rssTelemetry{}
}

// claim marks a feed as being read so two reads never overlap.
func (r *rssReader) claim(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.reading[id] {
		return false
	}
	r.reading[id] = true
	return true
}

func (r *rssReader) release(id string, items, queued int, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.reading, id)
	t := r.stats[id]
	if t == nil {
		t = &rssTelemetry{}
		r.stats[id] = t
	}
	t.LastReadAt, t.Items, t.LastError = time.Now().Unix(), items, ""
	t.Queued += queued
	if err != nil {
		t.LastError = err.Error()
	}
}

// rssItemView is a feed item as the API shows it, without its link.
type rssItemView struct {
	Key       string `json:"key"`
	Title     string `json:"title"`
	Size      int64  `json:"size,omitempty"`
	Published int64  `json:"published,omitempty"`
	Matched   bool   `json:"matched"`
	Reason    string `json:"reason"`
	Seen      bool   `json:"seen"`
	Job       int64  `json:"job,omitempty"`
}

func (d *daemon) fetchFeed(ctx context.Context, f rssConfig) ([]feedItem, error) {
	_, cfg := d.snapshot()
	_, data, err := fetchURL(ctx, f.URL, cfg.AllowPrivateURLs, maxFeedBytes)
	if errors.Is(err, errURLTooLarge) {
		return nil, fmt.Errorf("feed exceeds %d MiB", maxFeedBytes>>20)
	}
	if err != nil {
		return nil, err
	}
	return parseFeed(data)
}

// readFeed fetches a feed and judges its items. With queue set it records
// them as seen and downloads new matches; a feed's first read only records
// its items, so adding a feed never grabs its whole backlog.
func (d *daemon) readFeed(ctx context.Context, f rssConfig, queue bool) ([]rssItemView, int, error) {
	items, err := d.fetchFeed(ctx, f)
	if err != nil {
		return nil, 0, err
	}
	first := false
	if queue {
		var n int
		if err = d.db.QueryRow("SELECT count(*) FROM rss_seen WHERE feed_id=?", f.ID).Scan(&n); err != nil {
			return nil, 0, err
		}
		first = n == 0 && getRuntimeState(d.db, "rss_read/"+f.ID) == ""
	}
	views := make([]rssItemView, 0, len(items))
	queued := 0
	var problems []error
	for _, it := range items {
		ok, why := f.verdict(it)
		v := rssItemView{Key: it.key, Title: it.title, Size: it.size, Published: it.published, Matched: ok, Reason: why}
		var job sql.NullInt64
		switch err := d.db.QueryRow("SELECT job_id FROM rss_seen WHERE feed_id=? AND guid=?", f.ID, it.key).Scan(&job); {
		case err == nil:
			v.Seen, v.Job = true, job.Int64
		case err != sql.ErrNoRows:
			return nil, 0, err
		}
		if queue && !v.Seen {
			switch {
			case ok && !first:
				id, err := d.queueFeedItem(ctx, f, it)
				if errors.Is(err, errFeedFetch) {
					// The indexer may answer next time; leave it unseen.
					problems = append(problems, err)
					break
				}
				if err != nil {
					problems = append(problems, fmt.Errorf("%s: %w", it.title, err))
					v.Reason = err.Error()
				} else {
					v.Job = id
					queued++
				}
				v.Seen = true
			default:
				if first && ok {
					v.Reason = "already in the feed when it was added"
				}
				v.Seen = true
				_, err = d.db.Exec("INSERT OR IGNORE INTO rss_seen(feed_id,guid,title,matched,seen_at) VALUES(?,?,?,?,unixepoch())", f.ID, it.key, it.title, ok)
				if err != nil {
					return nil, 0, err
				}
			}
		}
		views = append(views, v)
	}
	if queue {
		if err = setRuntimeState(d.db, "rss_read/"+f.ID, strconv.FormatInt(time.Now().Unix(), 10)); err != nil {
			return nil, 0, err
		}
		if _, err = d.db.Exec("DELETE FROM rss_seen WHERE feed_id=? AND seen_at<unixepoch()-?", f.ID, rssSeenDays*86400); err != nil {
			return nil, 0, err
		}
	}
	return views, queued, errors.Join(problems...)
}

var errFeedFetch = errors.New("could not fetch the NZB")

// queueFeedItem downloads an item's NZB, queues it, and records the item.
func (d *daemon) queueFeedItem(ctx context.Context, f rssConfig, it feedItem) (int64, error) {
	_, cfg := d.snapshot()
	_, data, err := fetchNZBURL(ctx, it.link, cfg.AllowPrivateURLs)
	if err != nil {
		return 0, fmt.Errorf("%w for %s: %v", errFeedFetch, it.title, err)
	}
	cat := cmp.Or(f.Category, "default")
	prio := cfg.rules(cat).Priority
	if f.Priority != nil {
		prio = *f.Priority
	}
	id, qerr := enqueueBytes(d.db, d.stateDir, it.title+".nzb", data, cat, prio, "", false)
	var job any
	if qerr == nil {
		job = id
		d.notifyJobAdded(id)
		d.wake()
	}
	if _, err = d.db.Exec(`INSERT INTO rss_seen(feed_id,guid,title,matched,job_id,seen_at) VALUES(?,?,?,1,?,unixepoch())
		ON CONFLICT(feed_id,guid) DO UPDATE SET job_id=coalesce(excluded.job_id,job_id),seen_at=excluded.seen_at`, f.ID, it.key, it.title, job); err != nil {
		return 0, err
	}
	return id, qerr
}

func (d *daemon) feed(id string) (rssConfig, bool) {
	_, cfg := d.snapshot()
	for _, f := range cfg.RSS {
		if strings.EqualFold(f.ID, id) {
			return f, true
		}
	}
	return rssConfig{}, false
}

// readFeedOnce reads one feed unless a read is already running.
func (d *daemon) readFeedOnce(ctx context.Context, f rssConfig, queue bool) ([]rssItemView, int, error) {
	if !queue {
		return d.readFeed(ctx, f, false)
	}
	if !d.rss.claim(f.ID) {
		return nil, 0, errors.New("this feed is being read already")
	}
	views, queued, err := d.readFeed(ctx, f, true)
	d.rss.release(f.ID, len(views), queued, err)
	return views, queued, err
}

// rssLoop reads each enabled feed once its interval has passed since the
// last read, which survives restarts.
func (d *daemon) rssLoop(ctx context.Context, logger *log.Logger) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		_, cfg := d.snapshot()
		var ids []any
		for _, f := range cfg.RSS {
			ids = append(ids, f.ID)
			last, _ := strconv.ParseInt(getRuntimeState(d.db, "rss_read/"+f.ID), 10, 64)
			if !f.isEnabled() || time.Since(time.Unix(last, 0)) < f.interval() {
				continue
			}
			read, cancel := context.WithTimeout(ctx, 5*time.Minute)
			_, queued, err := d.readFeedOnce(read, f, true)
			cancel()
			if err != nil && logger != nil {
				logger.Printf("rss feed %s: %v", f.ID, err)
			} else if queued > 0 && logger != nil {
				logger.Printf("rss feed %s queued %d releases", f.ID, queued)
			}
		}
		// Forget feeds the owner removed.
		query := "DELETE FROM rss_seen"
		if len(ids) > 0 {
			query += " WHERE feed_id NOT IN (?" + strings.Repeat(",?", len(ids)-1) + ")"
		}
		_, _ = d.db.Exec(query, ids...)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// readAllFeeds reads every enabled feed now, in the background, as SAB's
// rss_now does.
func (d *daemon) readAllFeeds() {
	_, cfg := d.snapshot()
	go func() {
		for _, f := range cfg.RSS {
			if f.isEnabled() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
				_, _, _ = d.readFeedOnce(ctx, f, true)
				cancel()
			}
		}
	}()
}

// sabRSSConfig shows feeds the way SAB's get_config does, URLs masked.
// SAB filter types: A accept, R reject, M must match.
func sabRSSConfig(feeds []rssConfig) []map[string]any {
	types := map[string]string{"accept": "A", "reject": "R", "require": "M"}
	out := make([]map[string]any, 0, len(feeds))
	for _, f := range feeds {
		filters := make([][]any, 0, len(f.Filters))
		for _, flt := range f.Filters {
			filters = append(filters, []any{"", "", "", types[flt.Mode], flt.Pattern, "", "1"})
		}
		prio := ""
		if f.Priority != nil {
			prio = strconv.Itoa(*f.Priority)
		}
		out = append(out, map[string]any{
			"name": f.Name, "uri": maskNotificationURL(f.URL), "cat": cmp.Or(f.Category, "*"), "pp": "", "script": "",
			"enable": sabBool(f.isEnabled()), "priority": prio, "filters": filters,
		})
	}
	return out
}

type apiRSSView struct {
	ID              string       `json:"id"`
	Name            string       `json:"name"`
	URLMasked       string       `json:"url_masked"`
	HasURL          bool         `json:"has_url"`
	Enabled         bool         `json:"enabled"`
	IntervalMinutes int          `json:"interval_minutes"`
	Category        string       `json:"category"`
	Priority        *int         `json:"priority"`
	Filters         []rssFilter  `json:"filters"`
	Stats           rssTelemetry `json:"stats"`
}

func (d *daemon) handleAPIRSSGet(w http.ResponseWriter, r *http.Request) {
	_, cfg := d.snapshot()
	out := make([]apiRSSView, 0, len(cfg.RSS))
	for _, f := range cfg.RSS {
		filters := f.Filters
		if filters == nil {
			filters = []rssFilter{}
		}
		out = append(out, apiRSSView{
			ID: f.ID, Name: f.Name, URLMasked: maskNotificationURL(f.URL), HasURL: f.URL != "", Enabled: f.isEnabled(),
			IntervalMinutes: cmp.Or(f.IntervalMinutes, minFeedInterval), Category: cmp.Or(f.Category, "default"),
			Priority: f.Priority, Filters: filters, Stats: d.rss.telemetry(f.ID),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"feeds": out, "min_interval": minFeedInterval})
}

func (d *daemon) handleAPIRSSPut(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Feeds []struct {
			ID              string      `json:"id"`
			Name            string      `json:"name"`
			URL             string      `json:"url"`
			Enabled         *bool       `json:"enabled"`
			IntervalMinutes int         `json:"interval_minutes"`
			Category        string      `json:"category"`
			Priority        *int        `json:"priority"`
			Filters         []rssFilter `json:"filters"`
		} `json:"feeds"`
	}
	if err := decodeJSON(r, &req, 256<<10); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.Feeds) > maxFeeds {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("at most %d feeds are allowed", maxFeeds))
		return
	}
	if err := d.updateConfig(func(c *config) error {
		old := map[string]string{}
		taken := map[string]bool{}
		for _, f := range c.RSS {
			old[strings.ToLower(f.ID)] = f.URL
		}
		for _, in := range req.Feeds {
			if id := strings.TrimSpace(in.ID); id != "" {
				taken[strings.ToLower(id)] = true
			}
		}
		next := make([]rssConfig, 0, len(req.Feeds))
		for _, in := range req.Feeds {
			id := strings.TrimSpace(in.ID)
			if id == "" {
				id = makeNotificationID(in.Name, "feed", taken)
			}
			en := in.Enabled == nil || *in.Enabled
			cat := strings.TrimSpace(in.Category)
			if strings.EqualFold(cat, "default") {
				cat = ""
			}
			f := rssConfig{ID: id, Name: strings.TrimSpace(in.Name), URL: strings.TrimSpace(in.URL), Enabled: &en,
				IntervalMinutes: in.IntervalMinutes, Category: cat, Priority: in.Priority}
			if f.IntervalMinutes == minFeedInterval {
				f.IntervalMinutes = 0
			}
			if f.URL == "" {
				// An unchanged feed keeps its secret URL.
				f.URL = old[strings.ToLower(id)]
			}
			for _, flt := range in.Filters {
				flt.Mode = strings.ToLower(strings.TrimSpace(flt.Mode))
				flt.Pattern = strings.TrimSpace(flt.Pattern)
				f.Filters = append(f.Filters, flt)
			}
			next = append(next, f)
		}
		c.RSS = next
		return nil
	}); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	d.handleAPIRSSGet(w, r)
}

func (d *daemon) handleAPIRSSRead(w http.ResponseWriter, r *http.Request) {
	d.handleRSSItems(w, r, true)
}

func (d *daemon) handleAPIRSSPreview(w http.ResponseWriter, r *http.Request) {
	d.handleRSSItems(w, r, false)
}

func (d *daemon) handleRSSItems(w http.ResponseWriter, r *http.Request, queue bool) {
	f, ok := d.feed(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "feed not found")
		return
	}
	views, queued, err := d.readFeedOnce(r.Context(), f, queue)
	if views == nil && err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	out := map[string]any{"items": views, "queued": queued}
	if err != nil {
		out["error"] = err.Error()
	}
	writeJSON(w, http.StatusOK, out)
}

// handleAPIRSSDownload queues one item by its key, matched or not.
func (d *daemon) handleAPIRSSDownload(w http.ResponseWriter, r *http.Request) {
	f, ok := d.feed(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "feed not found")
		return
	}
	var req struct {
		Key string `json:"key"`
	}
	if err := decodeJSON(r, &req, 4<<10); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	items, err := d.fetchFeed(r.Context(), f)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	for _, it := range items {
		if it.key == req.Key {
			id, err := d.queueFeedItem(r.Context(), f, it)
			if err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			writeJSON(w, http.StatusCreated, map[string]any{"id": id, "nzo_id": fmt.Sprintf("SABnzbd_nzo_%d", id)})
			return
		}
	}
	writeErr(w, http.StatusNotFound, "item is no longer in the feed")
}
