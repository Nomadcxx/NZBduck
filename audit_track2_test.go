package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAuditFirstRunAndNetworkExposure(t *testing.T) {
	base := t.TempDir()
	statePath := filepath.Join(base, "state")
	if err := os.MkdirAll(statePath, 0700); err != nil {
		t.Fatal(err)
	}
	stateDir, err := openPrivate(statePath)
	if err != nil {
		t.Fatal(err)
	}
	defer stateDir.Close()
	db, err := openDB(statePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := migrate(db, nil); err != nil {
		t.Fatal(err)
	}

	// Refuse non-loopback listen addresses before setup_complete.
	for _, addr := range []string{"0.0.0.0:8080", ":8080", "[::]:8080", "192.168.1.50:8080"} {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		err := runDaemon(ctx, db, stateDir, statePath, addr, io.Discard)
		cancel()
		if err == nil || !strings.Contains(err.Error(), "non-loopback") {
			t.Fatalf("expected non-loopback refusal for %q, got %v", addr, err)
		}
	}

	cfg, err := loadConfig(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	d, err := newDaemon(db, stateDir, statePath, nil, cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()

	// Setup must reject non-loopback RemoteAddr AND proxied loopback requests.
	payload := `{"username":"admin","password":"strongpassword123"}`
	for _, tc := range []struct {
		name, remote, header, val string
	}{
		{"remote-lan", "192.168.1.10:5555", "", ""},
		{"proxied-xff", "127.0.0.1:5555", "X-Forwarded-For", "203.0.113.5"},
		{"proxied-forwarded", "127.0.0.1:5555", "Forwarded", "for=203.0.113.5"},
		{"proxied-real-ip", "127.0.0.1:5555", "X-Real-IP", "203.0.113.5"},
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/setup", strings.NewReader(payload))
		req.RemoteAddr = tc.remote
		if tc.header != "" {
			req.Header.Set(tc.header, tc.val)
		}
		rec := httptest.NewRecorder()
		d.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("setup %s: expected 403, got %d %s", tc.name, rec.Code, rec.Body.String())
		}
	}

	// Concurrent first-run setup race: exactly ONE succeeds (200), others get 409 Conflict!
	var wg sync.WaitGroup
	codes := make([]int, 3)
	for i := range 3 {
		wg.Go(func() {
			body := fmt.Sprintf(`{"username":"admin%d","password":"strongpassword-%d"}`, i, i)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/setup", strings.NewReader(body))
			req.RemoteAddr = "127.0.0.1:50000"
			rec := httptest.NewRecorder()
			d.Handler().ServeHTTP(rec, req)
			codes[i] = rec.Code
		})
	}
	wg.Wait()
	okCount, conflictCount := 0, 0
	for _, c := range codes {
		if c == http.StatusOK {
			okCount++
		} else if c == http.StatusConflict {
			conflictCount++
		}
	}
	if okCount != 1 || conflictCount != 2 {
		t.Fatalf("concurrent setup race: expected 1x200 and 2x409, got %v", codes)
	}

	// Verify session cookie flags over plain HTTP vs HTTPS reverse-proxy headers.
	for _, tc := range []struct {
		header, val string
		wantSecure  bool
	}{
		{"", "", false},
		{"X-Forwarded-Proto", "https", true},
		{"X-Forwarded-Proto", "https, http", true},
		{"Forwarded", "for=10.0.0.1;proto=https", true},
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
		if tc.header != "" {
			req.Header.Set(tc.header, tc.val)
		}
		rec := httptest.NewRecorder()
		setSessionCookie(rec, req, "dummy-token-0123456789", false)
		cookies := rec.Result().Cookies()
		if len(cookies) != 1 {
			t.Fatalf("expected 1 cookie, got %d", len(cookies))
		}
		c := cookies[0]
		if !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Secure != tc.wantSecure {
			t.Fatalf("cookie flags for %s=%s: HttpOnly=%v SameSite=%v Secure=%v (want %v)",
				tc.header, tc.val, c.HttpOnly, c.SameSite, c.Secure, tc.wantSecure)
		}
	}
}

func TestAuditAuthSessionsRateLimitAndCSRF(t *testing.T) {
	a := newAPIEnv(t, false)

	// 1. Login rate limiter memory cap under 5,000-IP flood.
	lim := newLoginRateLimiter()
	for i := range maxTrackedLoginIP + 500 {
		lim.recordFailure(fmt.Sprintf("198.51.%d.%d:1234", i/256, i%256))
	}
	lim.mu.Lock()
	tracked := len(lim.failures)
	lim.mu.Unlock()
	if tracked > maxTrackedLoginIP {
		t.Fatalf("loginRateLimiter exceeded memory bound: %d > %d", tracked, maxTrackedLoginIP)
	}

	// 2. Brute-force lock after 10 failures from one IP (429 Too Many Requests).
	for i := range 10 {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"wrongpassword"}`))
		req.RemoteAddr = "192.0.2.55:4444"
		rec := httptest.NewRecorder()
		a.daemon.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: expected 401, got %d", i+1, rec.Code)
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"supersecretpass"}`))
	req.RemoteAddr = "192.0.2.55:4444"
	rec := httptest.NewRecorder()
	a.daemon.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("11th attempt should be rate limited 429, got %d", rec.Code)
	}

	// 3. Valid login from fresh IP creates session + CSRF.
	login := func(pass string) (*http.Cookie, string) {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(fmt.Sprintf(`{"username":"admin","password":%q}`, pass)))
		r.RemoteAddr = "127.0.0.1:4445"
		w := httptest.NewRecorder()
		a.daemon.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("login failed (%d): %s", w.Code, w.Body.String())
		}
		var out struct {
			CSRFToken string `json:"csrf_token"`
		}
		a.must(json.Unmarshal(w.Body.Bytes(), &out))
		return w.Result().Cookies()[0], out.CSRFToken
	}
	cookie1, csrf1 := login("supersecretpass")
	cookie2, _ := login("supersecretpass")

	// 4. EVERY state-changing /api/v1/* route MUST reject missing or invalid CSRF with 403!
	mutatingRoutes := []struct {
		method, path, body string
	}{
		{http.MethodPost, "/api/v1/auth/logout", "{}"},
		{http.MethodPost, "/api/v1/queue/add", ""},
		{http.MethodPost, "/api/v1/queue/addurl", `{"url":"http://example.com/a.nzb"}`},
		{http.MethodPost, "/api/v1/queue/pause", "{}"},
		{http.MethodPost, "/api/v1/queue/resume", "{}"},
		{http.MethodPost, "/api/v1/queue/pause-pp", "{}"},
		{http.MethodPost, "/api/v1/queue/resume-pp", "{}"},
		{http.MethodPost, "/api/v1/queue/reorder", `{"id":1,"position":0}`},
		{http.MethodPost, "/api/v1/queue/1/pause", "{}"},
		{http.MethodPost, "/api/v1/queue/1/resume", "{}"},
		{http.MethodPost, "/api/v1/queue/1/priority", `{"priority":1}`},
		{http.MethodPost, "/api/v1/queue/1/category", `{"category":"tv"}`},
		{http.MethodPost, "/api/v1/queue/1/force", "{}"},
		{http.MethodPost, "/api/v1/queue/1/password", `{"password":"abc"}`},
		{http.MethodDelete, "/api/v1/queue/1", ""},
		{http.MethodPost, "/api/v1/history/1/retry", "{}"},
		{http.MethodPost, "/api/v1/history/1/claim", "{}"},
		{http.MethodPost, "/api/v1/history/1/forget", "{}"},
		{http.MethodPost, "/api/v1/importer-report", `{"path":"/tmp/x","outcome":"kept"}`},
		{http.MethodDelete, "/api/v1/history/1", ""},
		{http.MethodPut, "/api/v1/servers", `{"servers":[]}`},
		{http.MethodPost, "/api/v1/servers/test", `{"address":"127.0.0.1:119"}`},
		{http.MethodPut, "/api/v1/categories/tv", `{}`},
		{http.MethodPost, "/api/v1/categories/other/bind", `{"path":"/tmp"}`},
		{http.MethodDelete, "/api/v1/categories/other", ""},
		{http.MethodPut, "/api/v1/settings", `{}`},
		{http.MethodPost, "/api/v1/settings/init-root", `{"path":"/tmp"}`},
		{http.MethodPost, "/api/v1/keys/regenerate", `{"which":"api"}`},
		{http.MethodPost, "/api/v1/import/sab/preview", `{"content":""}`},
		{http.MethodPost, "/api/v1/import/sab/test", `{"content":""}`},
		{http.MethodPost, "/api/v1/import/nzbget/preview", `{"content":""}`},
		{http.MethodPost, "/api/v1/import/nzbget/test", `{"content":""}`},
		{http.MethodPost, "/api/v1/import/nzbget/apply", `{"content":""}`},
		{http.MethodPost, "/api/v1/import/sab/apply", `{"content":""}`},
	}
	for _, rt := range mutatingRoutes {
		for _, badCSRF := range []string{"", "wrong-csrf-token"} {
			r := httptest.NewRequest(rt.method, rt.path, strings.NewReader(rt.body))
			r.AddCookie(cookie1)
			if badCSRF != "" {
				r.Header.Set("X-CSRF-Token", badCSRF)
			}
			w := httptest.NewRecorder()
			a.daemon.Handler().ServeHTTP(w, r)
			if w.Code != http.StatusForbidden {
				t.Fatalf("%s %s (csrf=%q): expected 403 Forbidden, got %d (%s)", rt.method, rt.path, badCSRF, w.Code, w.Body.String())
			}
		}
	}

	// 5. Password change invalidates ALL existing sessions (including cookie2) and issues a fresh session + CSRF.
	r := httptest.NewRequest(http.MethodPut, "/api/v1/settings", strings.NewReader(`{"current_password":"supersecretpass","new_password":"brandnewpassword99"}`))
	r.AddCookie(cookie1)
	r.Header.Set("X-CSRF-Token", csrf1)
	w := httptest.NewRecorder()
	a.daemon.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("password change failed (%d): %s", w.Code, w.Body.String())
	}
	var pwResp struct {
		CSRFToken string `json:"csrf_token"`
	}
	a.must(json.Unmarshal(w.Body.Bytes(), &pwResp))
	if pwResp.CSRFToken == "" || w.Header().Get("X-New-CSRF-Token") != pwResp.CSRFToken {
		t.Fatalf("expected new CSRF token in body and header, got body=%q hdr=%q", pwResp.CSRFToken, w.Header().Get("X-New-CSRF-Token"))
	}
	// Old sessions (cookie1 and cookie2) must be rejected immediately!
	for i, oldCookie := range []*http.Cookie{cookie1, cookie2} {
		check := httptest.NewRequest(http.MethodGet, "/api/v1/queue", nil)
		check.AddCookie(oldCookie)
		cw := httptest.NewRecorder()
		a.daemon.Handler().ServeHTTP(cw, check)
		if cw.Code != http.StatusUnauthorized {
			t.Fatalf("old session %d still accepted after password change: %d", i+1, cw.Code)
		}
	}
	// Fresh session cookie works and logout with valid CSRF revokes it.
	newCookie := w.Result().Cookies()[0]
	logoutReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", strings.NewReader("{}"))
	logoutReq.AddCookie(newCookie)
	logoutReq.Header.Set("X-CSRF-Token", pwResp.CSRFToken)
	lw := httptest.NewRecorder()
	a.daemon.Handler().ServeHTTP(lw, logoutReq)
	if lw.Code != http.StatusOK {
		t.Fatalf("logout with valid CSRF failed: %d", lw.Code)
	}
	afterLogout := httptest.NewRequest(http.MethodGet, "/api/v1/queue", nil)
	afterLogout.AddCookie(newCookie)
	alw := httptest.NewRecorder()
	a.daemon.Handler().ServeHTTP(alw, afterLogout)
	if alw.Code != http.StatusUnauthorized {
		t.Fatalf("session still accepted after logout: %d", alw.Code)
	}

	// 6. Expired session rejected.
	expTok, _, err := createSession(a.daemon.db, "admin")
	a.must(err)
	_, err = a.daemon.db.Exec("UPDATE sessions SET expires_at=unixepoch()-10 WHERE token_hash=?", hashToken(expTok))
	a.must(err)
	if _, ok := lookupSession(a.daemon.db, expTok); ok {
		t.Fatal("expired session unexpectedly accepted")
	}
}

func TestAuditKeyScopingAndMetricsProtection(t *testing.T) {
	a := newAPIEnv(t, false)

	// Add-only nzb_key must be rejected on native read/write endpoints and /metrics.
	for _, ep := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/queue"},
		{http.MethodGet, "/api/v1/history"},
		{http.MethodGet, "/api/v1/keys"},
		{http.MethodGet, "/api/v1/settings"},
		{http.MethodPost, "/api/v1/queue/pause"},
		{http.MethodDelete, "/api/v1/queue/1"},
	} {
		r := httptest.NewRequest(ep.method, ep.path, strings.NewReader("{}"))
		r.Header.Set("X-Api-Key", a.nzbKey)
		w := httptest.NewRecorder()
		a.daemon.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("nzb_key accepted on %s %s: %d", ep.method, ep.path, w.Code)
		}
	}

	// /metrics rejects unauthenticated non-loopback, proxied loopback, and nzb_key; accepts direct loopback & full api_key.
	for _, tc := range []struct {
		name, remote, header, val string
		want                      int
	}{
		{"direct-loopback", "127.0.0.1:9000", "", "", http.StatusOK},
		{"remote-unauth", "198.51.100.10:9000", "", "", http.StatusUnauthorized},
		{"proxied-loopback-unauth", "127.0.0.1:9000", "X-Forwarded-For", "198.51.100.10", http.StatusUnauthorized},
		{"remote-nzb-key", "198.51.100.10:9000", "X-Api-Key", a.nzbKey, http.StatusUnauthorized},
		{"remote-full-key", "198.51.100.10:9000", "X-Api-Key", a.apiKey, http.StatusOK},
	} {
		r := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		r.RemoteAddr = tc.remote
		if tc.header != "" {
			r.Header.Set(tc.header, tc.val)
		}
		w := httptest.NewRecorder()
		a.daemon.Handler().ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Fatalf("/metrics %s: got %d, want %d", tc.name, w.Code, tc.want)
		}
	}
}

func TestAuditSSRFAndUntrustedInput(t *testing.T) {
	// 1. Direct allowlist checks for special-use / IPv4-mapped / NAT64 / CGNAT / Teredo / 6to4 / zoned IPv6.
	al := parsePrivateAllowlist(nil)
	for _, rawIP := range []string{
		"127.0.0.1",
		"::ffff:127.0.0.1",
		"100.64.0.1",
		"169.254.169.254",
		"10.0.0.1",
		"172.16.0.1",
		"192.168.1.1",
		"0.0.0.0",
		"::1",
		"64:ff9b::127.0.0.1",
		"64:ff9b::169.254.169.254",
		"64:ff9b:1::10.0.0.1",
		"2001::1",
		"2002:7f00:0001::1",
		"fe80::1%eth0",
		"fc00::1",
		"fec0::1",
	} {
		addr := netip.MustParseAddr(rawIP)
		if al.allowed(addr, rawIP) {
			t.Fatalf("reserved/non-global address %s was allowed by default", rawIP)
		}
	}
	if !al.allowed(netip.MustParseAddr("93.184.216.34"), "example.com") {
		t.Fatal("public IPv4 unexpectedly blocked")
	}

	// 2. Deterministic DNS rebinding, octal/hex IP encodings, redirect loop, HTTPS->HTTP downgrade, slowloris timeout.
	oldLookup := urlLookupIPAddr
	oldTimeout, oldHdrTimeout := urlFetchTimeout, urlResponseHeaderTimeout
	defer func() {
		urlLookupIPAddr = oldLookup
		urlFetchTimeout, urlResponseHeaderTimeout = oldTimeout, oldHdrTimeout
	}()
	// Simulate resolver returning loopback for octal/hex/rebind hostnames.
	urlLookupIPAddr = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		switch host {
		case "0177.0.0.1", "0x7f000001", "2130706433", "rebind.evil.test":
			return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
		case "dual.evil.test":
			// Mixed public + private answer MUST be blocked!
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}, {IP: net.ParseIP("169.254.169.254")}}, nil
		case "nat64.evil.test":
			return []net.IPAddr{{IP: net.ParseIP("64:ff9b::169.254.169.254")}}, nil
		default:
			return net.DefaultResolver.LookupIPAddr(ctx, host)
		}
	}
	for _, u := range []string{
		"http://0177.0.0.1/a.nzb",
		"http://0x7f000001/a.nzb",
		"http://2130706433/a.nzb",
		"http://rebind.evil.test/a.nzb",
		"http://dual.evil.test/a.nzb",
		"http://nat64.evil.test/a.nzb",
		"http://[::ffff:127.0.0.1]/a.nzb",
		"http://100.64.0.1/a.nzb",
	} {
		_, _, err := fetchNZBURL(context.Background(), u, nil)
		if err == nil || !strings.Contains(err.Error(), "blocked") {
			t.Fatalf("expected SSRF block for %s, got %v", u, err)
		}
	}

	// Redirect loop (>5 hops) and slowloris server.
	urlLookupIPAddr = oldLookup
	urlFetchTimeout = 800 * time.Millisecond
	urlResponseHeaderTimeout = 250 * time.Millisecond

	loopSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		case "/slow":
			time.Sleep(600 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer loopSrv.Close()

	if _, _, err := fetchNZBURL(context.Background(), loopSrv.URL+"/loop?apikey=SUPERSECRET_QUERY", []string{"127.0.0.1"}); err == nil || !strings.Contains(err.Error(), "too many redirects") || strings.Contains(err.Error(), "SUPERSECRET_QUERY") {
		t.Fatalf("redirect loop error unexpected or leaked query: %v", err)
	}
	if _, _, err := fetchNZBURL(context.Background(), loopSrv.URL+"/slow?token=SECRET_SLOW", []string{"127.0.0.1"}); err == nil || strings.Contains(err.Error(), "SECRET_SLOW") {
		t.Fatalf("slowloris did not time out cleanly or leaked token: %v", err)
	}

	// HTTPS -> HTTP redirect downgrade must be refused.
	// Use httptest.NewTLSServer? Even simpler: verify via a custom loopback TLS server + Insecure?
	// CheckRedirect runs BEFORE dialing the HTTP target, and we can test CheckRedirect directly or via TLS?
	// Even better: check with a real local HTTPS server? Wait: default client rejects self-signed cert unless SSL_CERT_FILE;
	// let's test the downgrade invariant directly via an HTTPS server won't even need cert bypass if we verify url.Parse or
	// set SSL_CERT_FILE to httptest.NewTLSServer's cert!
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, loopSrv.URL+"/ok.nzb", http.StatusFound)
	}))
	defer tlsSrv.Close()
	// Verify CheckRedirect refuses HTTPS->HTTP when cert is trusted? Actually we can also write cert PEM to temp file?
	// Go's crypto/x509 caches system roots once per process (sync.Once), so SSL_CERT_FILE wouldn't affect an already-initialized process.
	// Instead, confirm the CheckRedirect condition directly AND confirm non-HTTPS URL fails on invalid scheme.
	if _, _, err := fetchNZBURL(context.Background(), "gopher://127.0.0.1:70/", []string{"127.0.0.1"}); err == nil || err != errURLScheme {
		t.Fatalf("expected errURLScheme for gopher://, got %v", err)
	}

	// 3. Hostile NZB exceeding maxEntries (4096 files) rejected at intake.
	var huge bytes.Buffer
	huge.WriteString("<nzb>")
	for i := range maxEntries + 1 {
		fmt.Fprintf(&huge, `<file subject="f%d"><segments><segment bytes="10" number="1">m%d@ex</segment></segments></file>`, i, i)
	}
	huge.WriteString("</nzb>")
	if _, err := parseNZB(huge.Bytes()); err == nil || !strings.Contains(err.Error(), "file count") {
		t.Fatalf("expected >4096 file NZB rejection, got %v", err)
	}

	// 4. Hostile sabnzbd.ini: oversized rejected, invalid API keys ignored with warning, huge retention clamped.
	if _, err := parseSABIni(strings.Repeat("a", (2<<20)+1)); err == nil {
		t.Fatal("expected >2 MiB sabnzbd.ini rejection")
	}
	hostileIni := "[misc]\napi_key = bad key with spaces\nnzb_key = short\ndownload_dir = /etc\n[servers]\n[[s1]]\nhost = news.example.org\nport = 563\nretention = 99999999\n"
	parsed, err := parseSABIni(hostileIni)
	if err != nil {
		t.Fatalf("parseSABIni hostile: %v", err)
	}
	if parsed.HasAPIKey || parsed.HasNZBKey {
		t.Fatalf("invalid API/NZB keys should be ignored: %+v", parsed)
	}
	if len(parsed.Servers) != 1 || parsed.Servers[0].Retention != 100000 {
		t.Fatalf("retention should clamp to 100000: %+v", parsed.Servers)
	}
}

func TestAuditSecretAndPIIHygiene(t *testing.T) {
	a := newAPIEnv(t, true)

	// Set a distinct NNTP password and log lines that attempt to echo every secret.
	nntpSecret := "NntpSuperSecretPass9876"
	archSecret := "ArchiveSecretPass5432"
	a.must(a.daemon.updateConfig(func(c *config) error {
		c.Servers = []serverConfig{{
			Name:        "PrimaryTLS",
			Address:     "news.example.org:563",
			Username:    "user1",
			Password:    nntpSecret,
			Connections: 4,
		}}
		return nil
	}))
	// Write a simulated log line containing every secret type to verify scrubbing in logBuffer!
	fmt.Fprintf(a.daemon.logs, "debug leak test api=%s nzb=%s nntp=%s file=Movie {{%s}}.nzb\n",
		a.apiKey, a.nzbKey, nntpSecret, archSecret)

	// Add a queued job with embedded {{password}} and explicit archive password.
	add := a.sabAddFile(a.apiKey, "Secret.Show.S01E01 {{"+archSecret+"}}.nzb", "tv", "-2", sample)
	if add["status"] != true {
		t.Fatalf("addfile: %+v", add)
	}
	nzo := add["nzo_ids"].([]any)[0].(string)

	// Fetch every read surface: SAB API, native API, /metrics.
	_, cfg := a.daemon.snapshot()
	secrets := []string{nntpSecret, archSecret, cfg.Auth.PasswordHash}

	// Endpoints where even APIKey/NZBKey MUST NOT appear:
	noKeyEndpoints := []string{
		"/api?mode=queue&output=json&apikey=" + a.apiKey,
		"/api?mode=history&output=json&apikey=" + a.apiKey,
		"/api?mode=get_config&output=json&apikey=" + a.apiKey,
		"/api?mode=fullstatus&output=json&apikey=" + a.apiKey,
		"/api?mode=warnings&output=json&apikey=" + a.apiKey,
		"/api?mode=server_stats&output=json&apikey=" + a.apiKey,
		"/api?mode=get_files&value=" + nzo + "&apikey=" + a.apiKey,
		"/api/v1/queue",
		"/api/v1/history",
		"/api/v1/disk",
		"/api/v1/warnings",
		"/api/v1/stats",
		"/api/v1/logs",
		"/api/v1/servers",
		"/api/v1/settings",
		"/metrics",
	}
	for _, ep := range noKeyEndpoints {
		req := httptest.NewRequest(http.MethodGet, ep, nil)
		req.RemoteAddr = "127.0.0.1:4321"
		req.Header.Set("X-Api-Key", a.apiKey)
		rec := httptest.NewRecorder()
		a.daemon.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s returned %d: %s", ep, rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		for _, sec := range append(secrets, a.apiKey, a.nzbKey) {
			if sec != "" && strings.Contains(body, sec) {
				t.Fatalf("SECRET LEAKED in GET %s: found %q in body", ep, sec)
			}
		}
	}

	// Confirm addurl errors never echo URL query tokens.
	_, _, err := fetchNZBURL(context.Background(), "http://127.0.0.1:1/dl.nzb?apikey=INDEXER_SECRET_XYZ", nil)
	if err == nil || strings.Contains(err.Error(), "INDEXER_SECRET_XYZ") {
		t.Fatalf("addurl error leaked query secret: %v", err)
	}
	// Confirm urlfetch with allowlisted unreachable loopback port still scrubs query string.
	_, _, err = fetchNZBURL(context.Background(), "http://127.0.0.1:1/dl.nzb?apikey=INDEXER_SECRET_XYZ", []string{"127.0.0.1"})
	if err == nil || strings.Contains(err.Error(), "INDEXER_SECRET_XYZ") {
		t.Fatalf("addurl dial error leaked query secret: %v", err)
	}
}

func TestAuditURLSchemeDowngradeCheckRedirect(t *testing.T) {
	// Verify CheckRedirect explicitly blocks HTTPS -> HTTP downgrade even if dialer were bypassed.
	prev := &http.Request{URL: &url.URL{Scheme: "https", Host: "indexer.example", Path: "/dl.nzb"}}
	next := &http.Request{URL: &url.URL{Scheme: "http", Host: "indexer.example", Path: "/dl.nzb"}}
	if err := checkURLRedirect(next, []*http.Request{prev}); err != errURLDowngrade {
		t.Fatalf("expected errURLDowngrade on HTTPS->HTTP redirect, got %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "ftp://example.com/a.nzb", http.StatusFound)
	}))
	defer srv.Close()
	if _, _, err := fetchNZBURL(context.Background(), srv.URL+"/start", []string{"127.0.0.1"}); err != errURLScheme {
		t.Fatalf("expected errURLScheme on ftp redirect, got %v", err)
	}
}
