package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestRSSFilters(t *testing.T) {
	f := rssConfig{Filters: []rssFilter{
		{Mode: "reject", Pattern: "cam"},
		{Mode: "require", Pattern: "re:s\\d\\de\\d\\d"},
		{Mode: "accept", Pattern: "1080p", MaxBytes: 5 << 30},
		{Mode: "accept", Pattern: "2160p*remux"},
	}}
	for _, tc := range []struct {
		title string
		size  int64
		want  bool
	}{
		{"Show.S01E01.1080p.WEB", 2 << 30, true},
		{"Show.S01E01.1080p.WEB", 9 << 30, false}, // over the accept filter's size
		{"Show.S01E01.1080p.WEB", 0, true},        // unknown size passes
		{"Show.S01E01.2160p.UHD.REMUX", 60 << 30, true},
		{"Show.S01E01.720p.WEB", 1 << 30, false},   // no accept filter matches
		{"Show.Special.1080p.WEB", 1 << 30, false}, // lacks the required episode
		{"Show.S01E01.1080p.CAM", 1 << 30, false},  // rejected
	} {
		if got, why := f.verdict(feedItem{title: tc.title, size: tc.size}); got != tc.want {
			t.Errorf("%s (%d): %v %s", tc.title, tc.size, got, why)
		}
	}
	if ok, _ := (rssConfig{}).verdict(feedItem{title: "anything"}); !ok {
		t.Error("a feed without filters must accept everything")
	}
	base := rssConfig{ID: "tv", Name: "TV", URL: "https://indexer.example/rss?apikey=x"}
	if err := validateRSS(0, base); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []rssConfig{
		{ID: "tv", Name: "TV", URL: "ftp://indexer.example/rss"},
		{ID: "tv", Name: "TV", URL: base.URL, IntervalMinutes: 5},
		{ID: "tv", Name: "TV", URL: base.URL, Filters: []rssFilter{{Mode: "maybe", Pattern: "x"}}},
		{ID: "tv", Name: "TV", URL: base.URL, Filters: []rssFilter{{Mode: "accept", Pattern: "re:("}}},
		{ID: "tv", Name: "TV", URL: base.URL, Filters: []rssFilter{{Mode: "accept"}}},
		{ID: "tv", Name: "TV", URL: base.URL, Filters: []rssFilter{{Mode: "accept", MinBytes: 10, MaxBytes: 5}}},
	} {
		if validateRSS(0, bad) == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestParseFeed(t *testing.T) {
	rss := `<?xml version="1.0"?><rss version="2.0" xmlns:newznab="http://www.newznab.com/DTD/2010/feeds/attributes/"><channel>
<item><title>Show.S01E01 &amp; More {{secret}}</title><guid>https://indexer.example/details/1?apikey=k</guid>
<link>https://indexer.example/get/1?apikey=k</link><pubDate>Mon, 21 Dec 2026 01:02:03 +0000</pubDate>
<enclosure url="https://indexer.example/nzb/1?apikey=k" length="100" type="application/x-nzb"/>
<newznab:attr name="size" value="123456"/></item>
<item><title>Untitled link only&nbsp;here</title><link>https://indexer.example/get/2</link></item>
<item><title></title><link>https://indexer.example/get/3</link></item>
</channel></rss>`
	items, err := parseFeed([]byte(rss))
	if err != nil || len(items) != 2 {
		t.Fatalf("items %+v %v", items, err)
	}
	if it := items[0]; it.title != "Show.S01E01 & More" || it.link != "https://indexer.example/nzb/1?apikey=k" || it.size != 123456 || it.published == 0 || len(it.key) != 16 || strings.Contains(it.key, "apikey") {
		t.Fatalf("rss item %+v", it)
	}
	if items[1].link != "https://indexer.example/get/2" {
		t.Fatalf("link fallback %+v", items[1])
	}
	atom := `<feed xmlns="http://www.w3.org/2005/Atom"><entry><title>Movie.2026</title><id>urn:1</id>
<link rel="alternate" href="https://indexer.example/page"/><link rel="enclosure" href="https://indexer.example/nzb/9" length="42"/></entry></feed>`
	items, err = parseFeed([]byte(atom))
	if err != nil || len(items) != 1 || items[0].link != "https://indexer.example/nzb/9" || items[0].size != 42 {
		t.Fatalf("atom %+v %v", items, err)
	}
	if _, err = parseFeed([]byte("<html><body>login</body></html>")); err == nil {
		t.Fatal("parsed an HTML page as a feed")
	}
}

// TestRSSFeed reads a feed through the API: the first read only records
// the backlog, later reads queue new matches once, and no response leaks
// the feed's or an item's URL.
func TestRSSFeed(t *testing.T) {
	a := newAPIEnv(t, false)
	ep := a.nntp.post("Show.S01E02.mkv", []byte("episode"), 7)
	nzb := "<nzb>" + ep + "</nzb>"
	var mu sync.Mutex
	items := []string{"Show.S01E01.1080p", "Show.S01E01.720p"}
	var nzbHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/nzb/") {
			nzbHits.Add(1)
			fmt.Fprint(w, nzb)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprint(w, `<rss><channel>`)
		for i, title := range items {
			fmt.Fprintf(w, `<item><title>%s</title><guid>g%d</guid><enclosure url="http://%s/nzb/%d?apikey=itemsecret" length="7"/></item>`, title, i, r.Host, i)
		}
		fmt.Fprint(w, `</channel></rss>`)
	}))
	defer srv.Close()
	a.must(a.daemon.updateConfig(func(c *config) error { c.AllowPrivateURLs = []string{"127.0.0.1"}; return nil }))
	feed := map[string]any{"name": "Indexer TV", "url": srv.URL + "/rss?apikey=feedsecret", "category": "tv", "interval_minutes": 15,
		"filters": []map[string]any{{"mode": "accept", "pattern": "1080p"}}}
	code, body := a.native(http.MethodPut, "/api/v1/rss", map[string]any{"feeds": []any{feed}})
	if code != http.StatusOK || strings.Contains(fmt.Sprint(body), "feedsecret") {
		t.Fatalf("put %d %+v", code, body)
	}
	feeds := body["feeds"].([]any)
	id := feeds[0].(map[string]any)["id"].(string)
	if feeds[0].(map[string]any)["url_masked"] != srv.URL+"/•••" {
		t.Fatalf("masked %+v", feeds[0])
	}

	code, body = a.native(http.MethodPost, "/api/v1/rss/"+id+"/preview", nil)
	if code != http.StatusOK || len(body["items"].([]any)) != 2 || strings.Contains(fmt.Sprint(body), "secret") {
		t.Fatalf("preview %d %+v", code, body)
	}
	read := func() map[string]any {
		code, body := a.native(http.MethodPost, "/api/v1/rss/"+id+"/read", nil)
		if code != http.StatusOK || body["error"] != nil || strings.Contains(fmt.Sprint(body), "secret") {
			t.Fatalf("read %d %+v", code, body)
		}
		return body
	}
	if body := read(); body["queued"].(float64) != 0 || nzbHits.Load() != 0 {
		t.Fatalf("first read queued the backlog: %+v", body)
	}
	mu.Lock()
	items = append(items, "Show.S01E02.1080p", "Show.S01E02.720p")
	mu.Unlock()
	if body := read(); body["queued"].(float64) != 1 || nzbHits.Load() != 1 {
		t.Fatalf("second read: %+v after %d NZBs", body, nzbHits.Load())
	}
	if body := read(); body["queued"].(float64) != 0 || nzbHits.Load() != 1 {
		t.Fatalf("third read requeued: %+v", body)
	}
	var cat, name string
	a.must(a.daemon.db.QueryRow("SELECT category,name FROM jobs ORDER BY id DESC LIMIT 1").Scan(&cat, &name))
	if cat != "tv" || name != "Show.S01E02.1080p.nzb" {
		t.Fatalf("queued %s in %s", name, cat)
	}

	// The backlog item downloads on request by its key.
	_, body = a.native(http.MethodPost, "/api/v1/rss/"+id+"/preview", nil)
	var key string
	for _, it := range body["items"].([]any) {
		if it := it.(map[string]any); it["title"] == "Show.S01E01.720p" {
			key = it["key"].(string)
		}
	}
	if code, body := a.native(http.MethodPost, "/api/v1/rss/"+id+"/download", map[string]any{"key": key}); code != http.StatusCreated {
		t.Fatalf("download %d %+v", code, body)
	}
	if code, _ := a.native(http.MethodPost, "/api/v1/rss/"+id+"/download", map[string]any{"key": "gone"}); code != http.StatusNotFound {
		t.Fatalf("missing item answered %d", code)
	}

	// Saving without a URL keeps the secret one; the loop reads nothing
	// before the interval passes.
	feed["id"], feed["url"] = id, ""
	if code, body := a.native(http.MethodPut, "/api/v1/rss", map[string]any{"feeds": []any{feed}}); code != http.StatusOK {
		t.Fatalf("resave %d %+v", code, body)
	}
	if f, _ := a.daemon.feed(id); !strings.Contains(f.URL, "feedsecret") {
		t.Fatal("resave dropped the feed URL")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a.daemon.rssLoop(ctx, nil)
	if nzbHits.Load() != 2 {
		t.Fatalf("loop read a fresh feed: %d NZBs", nzbHits.Load())
	}
}
