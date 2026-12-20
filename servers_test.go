package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestQuotaCycleStart(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.Parse(time.DateOnly, s)
		if err != nil {
			t.Fatal(err)
		}
		return v.Add(12 * time.Hour)
	}
	for _, tc := range []struct {
		day       int
		now, want string
	}{
		{0, "2026-12-21", ""},
		{1, "2026-12-21", "2026-12-01"},
		{21, "2026-12-21", "2026-12-21"},
		{25, "2026-12-21", "2026-11-25"},
		{25, "2026-01-10", "2025-12-25"},
		// A reset day past the month's end falls on its last day.
		{31, "2026-03-10", "2026-02-28"},
	} {
		if got := quotaCycleStart(tc.day, at(tc.now)); got != tc.want {
			t.Errorf("day %d on %s: got %q, want %q", tc.day, tc.now, got, tc.want)
		}
	}
	now := at("2026-12-21")
	if why := (serverConfig{ExpireDate: "2026-12-21"}).unavailable(0, now); why != "" {
		t.Errorf("account unavailable on its last day: %s", why)
	}
	if why := (serverConfig{ExpireDate: "2026-12-20"}).unavailable(0, now); !strings.Contains(why, "expired") {
		t.Errorf("expired account available: %q", why)
	}
	if why := (serverConfig{QuotaBytes: 100, QuotaResetDay: 1}).unavailable(100, now); !strings.Contains(why, "resets on day 1") {
		t.Errorf("spent quota available: %q", why)
	}
}

// twoServers writes a config for a and b in that order with extra settings.
func twoServers(e *env, a, b *mockNNTP, extraA, extraB string) {
	e.t.Helper()
	data := fmt.Sprintf("floor_bytes=%d\n[[server]]\nname='a'\naddress=%q\nplaintext=true\n%s\n[[server]]\nname='b'\naddress=%q\nplaintext=true\n%s\n",
		1<<20, a.addr, extraA, b.addr, extraB)
	e.must(os.WriteFile(filepath.Join(e.state, "config.toml"), []byte(data), 0600))
}

func TestServerTiers(t *testing.T) {
	e := newEnv(t)
	e.call("discard", "1")
	out := e.bind("tv")
	a, b := e.nntp, serveNNTP(t)
	a.missing.Store(true)
	post := func(date string) string {
		file := b.post("Show.S01E01.mkv", []byte("episode"), 7)
		if date != "" {
			file = strings.Replace(file, "<file ", `<file date="`+date+`" `, 1)
		}
		return e.post("tv", file)
	}

	// b's lower priority makes it the main tier although a comes first.
	twoServers(e, a, b, "priority = 5", "priority = 1")
	e.call("fetch", post(""))
	if a.bodies.Load() != 0 || e.read(filepath.Join(out, "example", "Show.S01E01.mkv")) != "episode" {
		t.Fatalf("backup a saw %d bodies before main b", a.bodies.Load())
	}

	// Of two main servers, the one with a day of retention never sees older
	// articles. (nntppool ignores the limit only when no main server is in range.)
	a.missing.Store(false)
	twoServers(e, a, b, "", "retention = 1")
	before := b.bodies.Load()
	old := fmt.Sprint(time.Now().AddDate(0, 0, -30).Unix())
	var files []string
	for i := range 8 {
		name := fmt.Sprintf("Show.S01E%02d.mkv", 10+i)
		a.post(name, []byte("episode"), 7)
		files = append(files, strings.Replace(b.post(name, []byte("episode"), 7), "<file ", `<file date="`+old+`" `, 1))
	}
	e.call("fetch", e.post("tv", files...))
	if b.bodies.Load() != before {
		t.Fatalf("server past its retention received %d bodies", b.bodies.Load()-before)
	}
}

func TestServerQuota(t *testing.T) {
	e := newEnv(t)
	e.call("discard", "1")
	e.bind("tv")
	db := e.db()
	_, err := db.Exec("INSERT INTO provider_stats(day,server,bytes) VALUES(?,?,?)", time.Now().UTC().Format(time.DateOnly), "a", 950)
	e.must(err)
	a, b := e.nntp, serveNNTP(t)
	b.missing.Store(true)
	post := func() string { return e.post("tv", a.post("Show.S01E02.mkv", []byte("episode"), 7)) }

	// 950 of 1000 bytes spent: a still works and warns.
	twoServers(e, a, b, "quota_bytes = 1000\nquota_reset_day = 1", "priority = 1")
	cfg, err := loadConfigPath(e.state)
	e.must(err)
	if w := serverWarnings(db, cfg, time.Now()); len(w) != 1 || w[0].Level != "WARNING" || !strings.Contains(w[0].Message, "Server a has used") {
		t.Fatalf("warnings %+v", w)
	}
	e.call("fetch", post())

	// The finished job's bytes land in provider_stats and spend the quota.
	twoServers(e, a, b, "quota_bytes = 900", "priority = 1")
	cfg, err = loadConfigPath(e.state)
	e.must(err)
	if w := serverWarnings(db, cfg, time.Now()); len(w) != 1 || w[0].Level != "ERROR" {
		t.Fatalf("spent quota warnings %+v", w)
	}
	// With a sitting out, only b (which has nothing) remains.
	if err := e.try("fetch", post()); err == nil {
		t.Fatal("spent server was used")
	}
	twoServers(e, a, b, "expire_date = '2020-01-01'", "enabled = false")
	if err := e.try("fetch", post()); err == nil || !strings.Contains(err.Error(), "no server available (a: account expired on 2020-01-01)") {
		t.Fatalf("expired only server: %v", err)
	}
}

func TestServersAPIQuota(t *testing.T) {
	a := newAPIEnv(t, false)
	_, err := a.daemon.db.Exec("INSERT INTO provider_stats(day,server,bytes) VALUES(?,?,?)", time.Now().UTC().Format(time.DateOnly), "server-1", 400)
	a.must(err)
	_, out := a.native(http.MethodGet, "/api/v1/servers", nil)
	srv := out["servers"].([]any)[0].(map[string]any)
	code, out := a.native(http.MethodPut, "/api/v1/servers", map[string]any{"servers": []map[string]any{{
		"address": srv["address"], "connections": 4, "plaintext": true, "priority": 3,
		"quota_bytes": 1000, "quota_reset_day": 1, "expire_date": "2099-01-31",
	}}})
	if code != http.StatusOK {
		t.Fatalf("put: %d %v", code, out)
	}
	srv = out["servers"].([]any)[0].(map[string]any)
	if srv["priority"] != 3.0 || srv["quota_used"] != 400.0 || srv["quota_bytes"] != 1000.0 || srv["expire_date"] != "2099-01-31" || srv["quota_cycle_start"] == "" {
		t.Fatalf("server view %v", srv)
	}
	if code, _ := a.native(http.MethodPut, "/api/v1/servers", map[string]any{"servers": []map[string]any{{
		"address": srv["address"], "plaintext": true, "expire_date": "31/01/2099",
	}}}); code != http.StatusBadRequest {
		t.Fatalf("bad expire date accepted: %d", code)
	}
	q := a.sabGet("mode=queue&apikey=" + a.apiKey)["queue"].(map[string]any)
	if q["have_quota"] != true || q["left_quota"] != formatSABSize(600) {
		t.Fatalf("sab quota %v left %v", q["have_quota"], q["left_quota"])
	}
	st := a.sabGet("mode=fullstatus&apikey=" + a.apiKey)["status"].(map[string]any)
	if s := st["servers"].([]any)[0].(map[string]any); s["serverpriority"] != 3.0 || s["serveroptional"] != true {
		t.Fatalf("sab fullstatus server %v", s)
	}
}

func loadConfigPath(state string) (config, error) {
	dir, err := openPrivate(state)
	if err != nil {
		return config{}, err
	}
	defer dir.Close()
	return loadConfig(dir)
}
