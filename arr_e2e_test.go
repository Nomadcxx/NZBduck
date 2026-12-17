package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}

func startArrContainer(t *testing.T, image, namePrefix string, port int, apiKey string, extraBinds ...string) string {
	t.Helper()
	cfgDir := t.TempDir()
	// Pre-seed config.xml so the Arr boots on an ephemeral port with a known
	// API key and never collides with any host service.
	cfgXML := fmt.Sprintf(`<Config>
  <BindAddress>127.0.0.1</BindAddress>
  <Port>%d</Port>
  <SslPort>%d</SslPort>
  <EnableSsl>False</EnableSsl>
  <LaunchBrowser>False</LaunchBrowser>
  <ApiKey>%s</ApiKey>
  <AuthenticationMethod>External</AuthenticationMethod>
  <AuthenticationRequired>DisabledForLocalAddresses</AuthenticationRequired>
  <Branch>main</Branch>
  <LogLevel>info</LogLevel>
  <UrlBase></UrlBase>
  <InstanceName>%s-e2e</InstanceName>
</Config>
`, port, port+1, apiKey, namePrefix)
	if err := os.WriteFile(filepath.Join(cfgDir, "config.xml"), []byte(cfgXML), 0644); err != nil {
		t.Fatal(err)
	}
	cname := fmt.Sprintf("nzbduck-e2e-%s-%d", namePrefix, time.Now().UnixNano())
	args := []string{
		"run", "-d", "--rm",
		"--name", cname,
		"--network", "host",
		"-e", fmt.Sprintf("PUID=%d", os.Getuid()),
		"-e", fmt.Sprintf("PGID=%d", os.Getgid()),
		"-v", cfgDir + ":/config",
	}
	for _, b := range extraBinds {
		args = append(args, "-v", b)
	}
	args = append(args, image)
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker run %s failed: %v\n%s", image, err, out)
	}
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", cname).Run()
	})

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	apiPrefix := "/api/v3"
	if namePrefix == "prowlarr" {
		apiPrefix = "/api/v1"
	}
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		req, _ := http.NewRequest(http.MethodGet, baseURL+apiPrefix+"/system/status", nil)
		req.Header.Set("X-Api-Key", apiKey)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return baseURL
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	logs, _ := exec.Command("docker", "logs", "--tail", "80", cname).CombinedOutput()
	t.Fatalf("%s container did not become ready at %s\n%s", namePrefix, baseURL, logs)
	return ""
}

func arrRequest(t *testing.T, method, urlStr, apiKey string, body any) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, urlStr, r)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Api-Key", apiKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, data
}

func TestArrContainersE2E(t *testing.T) {
	if os.Getenv("NZBDUCK_E2E_DOCKER") != "1" {
		t.Skip("set NZBDUCK_E2E_DOCKER=1 to run real Sonarr/Radarr/Prowlarr container E2E tests")
	}
	a := newAPIEnv(t, true)
	_, portStr, err := net.SplitHostPort(strings.TrimPrefix(a.ts.URL, "http://"))
	a.must(err)
	duckPort, err := strconv.Atoi(portStr)
	a.must(err)

	var sabModes []string
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/api") {
			if m := r.URL.Query().Get("mode"); m != "" {
				if n := r.URL.Query().Get("name"); n != "" {
					sabModes = append(sabModes, m+":"+n)
				} else {
					sabModes = append(sabModes, m)
				}
			}
		}
		a.daemon.Handler().ServeHTTP(w, r)
	})
	a.ts.Config.Handler = wrapped

	t.Run("sonarr", func(t *testing.T) {
		port := freeTCPPort(t)
		key := "sonarrtestapikey0123456789abcdef"
		base := startArrContainer(t, "lscr.io/linuxserver/sonarr:latest", "sonarr", port, key, a.tvOut+":"+a.tvOut)

		payload := func(sabKey string) map[string]any {
			return map[string]any{
				"enable":         true,
				"protocol":       "usenet",
				"priority":       1,
				"name":           "NZBduck",
				"implementation": "Sabnzbd",
				"configContract": "SabnzbdSettings",
				"fields": []map[string]any{
					{"name": "host", "value": "127.0.0.1"},
					{"name": "port", "value": duckPort},
					{"name": "useSsl", "value": false},
					{"name": "urlBase", "value": ""},
					{"name": "apiKey", "value": sabKey},
					{"name": "username", "value": ""},
					{"name": "password", "value": ""},
					{"name": "tvCategory", "value": "tv"},
					{"name": "recentTvPriority", "value": -100},
					{"name": "olderTvPriority", "value": -100},
				},
			}
		}

		// Wrong key and add-only nzb_key must fail Sonarr's connection test.
		for _, badKey := range []string{"badkey", a.nzbKey} {
			code, resp := arrRequest(t, http.MethodPost, base+"/api/v3/downloadclient/test", key, payload(badKey))
			if code == http.StatusOK || code == http.StatusNoContent {
				t.Fatalf("Sonarr accepted bad/add-only key %q: %s", badKey, resp)
			}
		}

		// Full API key must pass Sonarr's connection test completely.
		code, resp := arrRequest(t, http.MethodPost, base+"/api/v3/downloadclient/test", key, payload(a.apiKey))
		if code != http.StatusOK && code != http.StatusNoContent {
			t.Fatalf("Sonarr downloadclient/test failed (%d): %s", code, resp)
		}
		code, resp = arrRequest(t, http.MethodPost, base+"/api/v3/downloadclient", key, payload(a.apiKey))
		if code != http.StatusCreated {
			t.Fatalf("Sonarr create downloadclient failed (%d): %s", code, resp)
		}

		// Complete a real TV episode and queue a paused (repeat-failure-cap style)
		// episode in tv, then run Sonarr's RefreshMonitoredDownloads.
		vid := a.nntp.post("Test.Show.S01E01.mkv", []byte("episode-data-12345"), 18)
		add := a.sabAddFile(a.apiKey, "Test.Show.S01E01.1080p.WEB-DL.nzb", "tv", "0", "<nzb>"+vid+"</nzb>")
		if add["status"] != true {
			t.Fatalf("addfile: %+v", add)
		}
		a.eventually("tv episode completes", func() bool {
			h := a.sabGet("mode=history&output=json&category=tv&apikey=" + a.apiKey)
			return len(h["history"].(map[string]any)["slots"].([]any)) == 1
		})
		addPaused := a.sabAddFile(a.apiKey, "Test.Show.S01E02.1080p.WEB-DL.nzb", "tv", "-2", "<nzb>"+vid+"</nzb>")
		if addPaused["status"] != true {
			t.Fatalf("addfile paused: %+v", addPaused)
		}
		code, resp = arrRequest(t, http.MethodPost, base+"/api/v3/command", key, map[string]any{"name": "RefreshMonitoredDownloads"})
		if code != http.StatusCreated {
			t.Fatalf("RefreshMonitoredDownloads failed (%d): %s", code, resp)
		}
		var cmd struct {
			ID int `json:"id"`
		}
		a.must(json.Unmarshal(resp, &cmd))
		a.eventually("Sonarr RefreshMonitoredDownloads finishes", func() bool {
			c, body := arrRequest(t, http.MethodGet, fmt.Sprintf("%s/api/v3/command/%d", base, cmd.ID), key, nil)
			if c != http.StatusOK {
				return false
			}
			var st struct {
				Status string `json:"status"`
			}
			_ = json.Unmarshal(body, &st)
			return st.Status == "completed"
		})
		code, hBody := arrRequest(t, http.MethodGet, base+"/api/v3/health", key, nil)
		if code != http.StatusOK || strings.Contains(strings.ToLower(string(hBody)), "sabnzbd") || strings.Contains(strings.ToLower(string(hBody)), "nzbduck") {
			t.Fatalf("Sonarr health warning (%d): %s", code, hBody)
		}
		// Verify Sonarr sees the paused item as an active queue entry AND can remove it via SAB queue delete.
		code, qBody := arrRequest(t, http.MethodGet, base+"/api/v3/queue?includeUnknownSeriesItems=true", key, nil)
		if code != http.StatusOK {
			t.Fatalf("Sonarr queue (%d): %s", code, qBody)
		}
		var qParsed struct {
			Records []struct {
				ID     int    `json:"id"`
				Title  string `json:"title"`
				Status string `json:"status"`
			} `json:"records"`
		}
		a.must(json.Unmarshal(qBody, &qParsed))
		pausedRecID := 0
		for _, rec := range qParsed.Records {
			if strings.Contains(rec.Title, "Test.Show.S01E02") && strings.EqualFold(rec.Status, "paused") {
				pausedRecID = rec.ID
			}
		}
		if pausedRecID == 0 {
			t.Fatalf("Sonarr did not track paused queue item as active: %s", qBody)
		}
		code, dBody := arrRequest(t, http.MethodDelete, fmt.Sprintf("%s/api/v3/queue/%d?removeFromClient=true&blocklist=false", base, pausedRecID), key, nil)
		if code != http.StatusOK && code != http.StatusNoContent {
			t.Fatalf("Sonarr queue delete failed (%d): %s", code, dBody)
		}
		a.eventually("Sonarr removed paused item from NZBduck", func() bool {
			q := a.sabGet("mode=queue&output=json&category=tv&apikey=" + a.apiKey)
			return len(q["queue"].(map[string]any)["slots"].([]any)) == 0
		})

		// Expanded Track 3 E2E: addurl grab + failure/retry + history delete (del_files=0 vs del_files=1).
		a.must(a.daemon.updateConfig(func(c *config) error {
			c.AllowPrivateURLs = []string{"127.0.0.1"}
			return nil
		}))
		vidURL := a.nntp.post("URLShow.S01E03.mkv", []byte("episode-via-addurl"), 18)
		nzbURLSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("<nzb>" + vidURL + "</nzb>"))
		}))
		defer nzbURLSrv.Close()
		addURL := a.sabGet("mode=addurl&cat=tv&name=" + url.QueryEscape(nzbURLSrv.URL+"/URLShow.S01E03.nzb") + "&apikey=" + a.nzbKey)
		if addURL["status"] != true {
			t.Fatalf("addurl failed: %+v", addURL)
		}
		urlNZO := addURL["nzo_ids"].([]any)[0].(string)
		var urlStorage string
		a.eventually("addurl episode completes", func() bool {
			h := a.sabGet("mode=history&output=json&category=tv&apikey=" + a.apiKey)
			for _, raw := range h["history"].(map[string]any)["slots"].([]any) {
				s := raw.(map[string]any)
				if s["nzo_id"] == urlNZO && s["status"] == "Completed" {
					urlStorage = s["storage"].(string)
					return true
				}
			}
			return false
		})
		// Failure & retry flow.
		badISO := a.nntp.post("BadDisc.iso", []byte("iso-data"), 8)
		addFail := a.sabAddFile(a.apiKey, "FailShow.S01E04.nzb", "tv", "0", "<nzb>"+badISO+"</nzb>")
		failNZO := addFail["nzo_ids"].([]any)[0].(string)
		a.eventually("disc image fails", func() bool {
			h := a.sabGet("mode=history&output=json&failed_only=1&apikey=" + a.apiKey)
			for _, raw := range h["history"].(map[string]any)["slots"].([]any) {
				if raw.(map[string]any)["nzo_id"] == failNZO {
					return true
				}
			}
			return false
		})
		a.sabGet("mode=pause&apikey=" + a.apiKey)
		if ret := a.sabGet("mode=retry&value=" + failNZO + "&apikey=" + a.apiKey); ret["status"] != true {
			t.Fatalf("retry failed: %+v", ret)
		}
		a.sabGet("mode=queue&name=delete&value=" + failNZO + "&apikey=" + a.apiKey)
		a.sabGet("mode=resume&apikey=" + a.apiKey)
		// history&name=delete del_files=0 preserves files; del_files=1 removes them.
		hAll := a.sabGet("mode=history&output=json&category=tv&apikey=" + a.apiKey)
		var firstNZO, firstStorage string
		for _, raw := range hAll["history"].(map[string]any)["slots"].([]any) {
			s := raw.(map[string]any)
			if s["nzo_id"] != urlNZO {
				firstNZO = s["nzo_id"].(string)
				firstStorage = s["storage"].(string)
			}
		}
		a.sabGet("mode=history&name=delete&del_files=0&value=" + firstNZO + "&apikey=" + a.apiKey)
		a.daemon.wakeCleanup()
		time.Sleep(250 * time.Millisecond)
		if _, err := os.Stat(firstStorage); err != nil {
			t.Fatalf("del_files=0 removed output %s: %v", firstStorage, err)
		}
		a.sabGet("mode=history&name=delete&del_files=1&value=" + urlNZO + "&apikey=" + a.apiKey)
		a.eventually("del_files=1 removes output", func() bool {
			_, err := os.Stat(urlStorage)
			return os.IsNotExist(err)
		})
		// Re-verify zero Sonarr health warnings after all operations.
		code, hBody = arrRequest(t, http.MethodGet, base+"/api/v3/health", key, nil)
		if code != http.StatusOK || strings.Contains(strings.ToLower(string(hBody)), "sabnzbd") || strings.Contains(strings.ToLower(string(hBody)), "nzbduck") {
			t.Fatalf("Sonarr post-E2E health warning (%d): %s", code, hBody)
		}
	})

	t.Run("radarr", func(t *testing.T) {
		port := freeTCPPort(t)
		key := "radarrtestapikey0123456789abcdef"
		base := startArrContainer(t, "lscr.io/linuxserver/radarr:latest", "radarr", port, key, a.movOut+":"+a.movOut)

		payload := map[string]any{
			"enable":         true,
			"protocol":       "usenet",
			"priority":       1,
			"name":           "NZBduck",
			"implementation": "Sabnzbd",
			"configContract": "SabnzbdSettings",
			"fields": []map[string]any{
				{"name": "host", "value": "127.0.0.1"},
				{"name": "port", "value": duckPort},
				{"name": "useSsl", "value": false},
				{"name": "urlBase", "value": ""},
				{"name": "apiKey", "value": a.apiKey},
				{"name": "username", "value": ""},
				{"name": "password", "value": ""},
				{"name": "movieCategory", "value": "movies"},
				{"name": "recentMoviePriority", "value": -100},
				{"name": "olderMoviePriority", "value": -100},
			},
		}
		code, resp := arrRequest(t, http.MethodPost, base+"/api/v3/downloadclient/test", key, payload)
		if code != http.StatusOK && code != http.StatusNoContent {
			t.Fatalf("Radarr downloadclient/test failed (%d): %s", code, resp)
		}
		code, resp = arrRequest(t, http.MethodPost, base+"/api/v3/downloadclient", key, payload)
		if code != http.StatusCreated {
			t.Fatalf("Radarr create downloadclient failed (%d): %s", code, resp)
		}
		mov := a.nntp.post("Example.Movie.2024.mkv", []byte("movie-payload-bytes"), 19)
		add := a.sabAddFile(a.apiKey, "Example.Movie.2024.1080p.BluRay.nzb", "movies", "0", "<nzb>"+mov+"</nzb>")
		if add["status"] != true {
			t.Fatalf("addfile movie: %+v", add)
		}
		a.eventually("movie completes", func() bool {
			h := a.sabGet("mode=history&output=json&category=movies&apikey=" + a.apiKey)
			return len(h["history"].(map[string]any)["slots"].([]any)) == 1
		})
		code, resp = arrRequest(t, http.MethodPost, base+"/api/v3/command", key, map[string]any{"name": "RefreshMonitoredDownloads"})
		if code != http.StatusCreated {
			t.Fatalf("Radarr RefreshMonitoredDownloads failed (%d): %s", code, resp)
		}
		var cmd struct {
			ID int `json:"id"`
		}
		a.must(json.Unmarshal(resp, &cmd))
		a.eventually("Radarr RefreshMonitoredDownloads finishes", func() bool {
			c, body := arrRequest(t, http.MethodGet, fmt.Sprintf("%s/api/v3/command/%d", base, cmd.ID), key, nil)
			if c != http.StatusOK {
				return false
			}
			var st struct {
				Status string `json:"status"`
			}
			_ = json.Unmarshal(body, &st)
			return st.Status == "completed"
		})
		code, hBody := arrRequest(t, http.MethodGet, base+"/api/v3/health", key, nil)
		if code != http.StatusOK || strings.Contains(strings.ToLower(string(hBody)), "sabnzbd") || strings.Contains(strings.ToLower(string(hBody)), "nzbduck") {
			t.Fatalf("Radarr health issue (%d): %s", code, hBody)
		}
	})

	t.Run("prowlarr", func(t *testing.T) {
		port := freeTCPPort(t)
		key := "prowlarrtestapikey0123456789abcd"
		base := startArrContainer(t, "lscr.io/linuxserver/prowlarr:latest", "prowlarr", port, key)

		payload := map[string]any{
			"enable":         true,
			"protocol":       "usenet",
			"priority":       1,
			"name":           "NZBduck",
			"implementation": "Sabnzbd",
			"configContract": "SabnzbdSettings",
			"categories":     []any{},
			"fields": []map[string]any{
				{"name": "host", "value": "127.0.0.1"},
				{"name": "port", "value": duckPort},
				{"name": "useSsl", "value": false},
				{"name": "urlBase", "value": ""},
				{"name": "apiKey", "value": a.apiKey},
				{"name": "username", "value": ""},
				{"name": "password", "value": ""},
				{"name": "category", "value": "default"},
				{"name": "priority", "value": -100},
			},
		}
		code, resp := arrRequest(t, http.MethodPost, base+"/api/v1/downloadclient/test", key, payload)
		if code != http.StatusOK && code != http.StatusNoContent {
			t.Fatalf("Prowlarr downloadclient/test failed (%d): %s", code, resp)
		}
	})

	t.Logf("observed SAB modes from real Arr clients: %v", sabModes)
}
