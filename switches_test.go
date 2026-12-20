package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// published lists the file names a job published under out/example.
func published(t *testing.T, out string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(out, "example"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	return names
}

func TestUnwantedExtensions(t *testing.T) {
	for _, mode := range []string{"reject", "delete"} {
		t.Run(mode, func(t *testing.T) {
			e := newEnv(t)
			e.call("discard", "1")
			e.configure("unwanted_extensions = ['EXE', '.lnk']", "unwanted_mode = '"+mode+"'")
			out := e.bind("default")
			id := e.post("default", e.nntp.post("notes.txt", []byte("notes"), 5), e.nntp.post("setup.exe", []byte("bad"), 3))
			err := e.try("fetch", id)
			if mode == "reject" {
				if err == nil || !strings.Contains(err.Error(), "unwanted .exe file") {
					t.Fatalf("reject: %v", err)
				}
				return
			}
			e.must(err)
			if got := published(t, out); !slices.Equal(got, []string{"notes.txt"}) {
				t.Fatalf("delete published %v", got)
			}
		})
	}
}

func TestIgnoreSamples(t *testing.T) {
	for _, tc := range []struct {
		setting string
		want    []string
	}{
		// Where extras are kept, a sample stays as an extra by default.
		{"", []string{"Film.2026.mkv", "Film.2026.sample.mkv"}},
		{"ignore_samples = 'delete'", []string{"Film.2026.mkv"}},
	} {
		e := newEnv(t)
		e.call("discard", "1")
		e.configure(tc.setting, "[category.movies]", "keep_extras = true")
		out := e.bind("movies")
		movie := []byte(strings.Repeat("feature-", 8))
		id := e.post("movies", e.nntp.post("Film.2026.mkv", movie, len(movie)), e.nntp.post("Film.2026.sample.mkv", []byte("prev"), 4))
		e.call("fetch", id)
		if got := published(t, out); !slices.Equal(got, tc.want) {
			t.Fatalf("%q published %v, want %v", tc.setting, got, tc.want)
		}
		var mains int
		e.must(e.db().QueryRow("SELECT count(*) FROM manifest WHERE main=1").Scan(&mains))
		if mains != 1 {
			t.Fatalf("%q: %d main files", tc.setting, mains)
		}
	}
}

func TestSavedPasswords(t *testing.T) {
	for _, tc := range []struct {
		name   string
		header string
	}{
		{"encrypted headers", "-mhe=on"},
		{"encrypted contents", "-mhe=off"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.call("discard", "1")
			dir := t.TempDir()
			e.must(os.WriteFile(filepath.Join(dir, "Film.2026.mkv"), []byte("secret-movie"), 0600))
			e.tool(dir, "7z", "a", "-pmoviepw", tc.header, "locked.7z", "Film.2026.mkv")
			data := []byte(e.read(filepath.Join(dir, "locked.7z")))
			post := func() string { return e.post("movies", e.nntp.post("locked.7z", data, len(data))) }

			out := e.bind("movies")
			if err := e.try("fetch", post()); err == nil || !strings.Contains(err.Error(), "password") {
				t.Fatalf("no saved passwords: %v", err)
			}
			e.configure("passwords = ['wrong-one', 'moviepw']")
			e.call("fetch", post())
			if got := published(t, out); !slices.Equal(got, []string{"Film.2026.mkv"}) {
				t.Fatalf("published %v", got)
			}
		})
	}
}

func TestPPModes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setting string
		job     int // -1 keeps the category's mode
		want    []string
	}{
		{"default unpacks and deletes", "", -1, []string{"Film.2026.mkv"}},
		{"category repair only", "pp_mode = 1", -1, []string{"Film.2026.zip"}},
		{"category keeps archives", "pp_mode = 2", -1, []string{"Film.2026.mkv", "Film.2026.zip"}},
		{"job download only", "", 0, []string{"Film.2026.zip"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.call("discard", "1")
			e.configure("[category.movies]", tc.setting)
			out := e.bind("movies")
			archive := zipFile(t, "Film.2026.mkv", []byte("feature-film"))
			id := e.post("movies", e.nntp.post("Film.2026.zip", archive, len(archive)))
			if tc.job >= 0 {
				if ok, err := setJobPP(e.db(), mustID(t, id), tc.job); err != nil || !ok {
					t.Fatalf("set pp: %v %v", ok, err)
				}
			}
			e.call("fetch", id)
			if got := published(t, out); !slices.Equal(got, tc.want) {
				t.Fatalf("published %v, want %v", got, tc.want)
			}
		})
	}
}

func TestHistoryRetention(t *testing.T) {
	e := newEnv(t)
	e.call("discard", "1")
	e.bind("tv")
	db := e.db()
	ids := make([]int64, 5)
	for i := range ids {
		ids[i] = mustID(t, e.post("tv", e.nntp.post("Show.S01E0"+string(rune('1'+i))+".mkv", []byte("ep"), 2)))
	}
	// Oldest first: claimed, failed, completed (output still waiting), claimed, claimed.
	for i, state := range []string{"claimed", "failed", "completed", "claimed", "claimed"} {
		_, err := db.Exec("UPDATE jobs SET state=? WHERE id=?", state, ids[i])
		e.must(err)
		_, err = db.Exec("UPDATE attempts SET ended_at=unixepoch()-?*86400 WHERE job=?", 10-i, ids[i])
		e.must(err)
	}
	hidden := func() []int64 {
		rows, err := db.Query("SELECT id FROM jobs WHERE hidden=1 AND id IN (?,?,?,?,?) ORDER BY id", ids[0], ids[1], ids[2], ids[3], ids[4])
		e.must(err)
		defer rows.Close()
		var out []int64
		for rows.Next() {
			var id int64
			e.must(rows.Scan(&id))
			out = append(out, id)
		}
		return out
	}
	e.must(pruneHistory(db, 0, 0))
	if h := hidden(); len(h) != 0 {
		t.Fatalf("retention off hid %v", h)
	}
	// Rows ended 10 and 9 days ago pass an 8-day window; the completed job, 8 days old, never hides.
	e.must(pruneHistory(db, 8, 0))
	if h := hidden(); !slices.Equal(h, []int64{ids[0], ids[1]}) {
		t.Fatalf("days hid %v", h)
	}
	// Keeping only the newest row hides the older claimed one; the completed job stays.
	e.must(pruneHistory(db, 0, 1))
	if h := hidden(); !slices.Equal(h, []int64{ids[0], ids[1], ids[3]}) {
		t.Fatalf("count hid %v", h)
	}
}

func TestSwitchSettingsAPI(t *testing.T) {
	a := newAPIEnv(t, false)
	code, out := a.native(http.MethodPut, "/api/v1/settings", map[string]any{
		"duplicate_mode": "pause", "smart_duplicate_mode": "fail", "duplicate_window_days": 7,
		"unwanted_extensions": []string{"EXE", "lnk", "exe"}, "unwanted_mode": "delete", "ignore_samples": "delete",
		"passwords": []string{"first-secret", "", "second-secret"}, "history_retention_days": 30,
	})
	if code != http.StatusOK {
		t.Fatalf("put: %d %v", code, out)
	}
	_, out = a.native(http.MethodGet, "/api/v1/settings", nil)
	if out["duplicate_mode"] != "pause" || out["smart_duplicate_mode"] != "fail" || out["duplicate_window_days"] != 7.0 || out["unwanted_mode"] != "delete" ||
		out["ignore_samples"] != "delete" || out["saved_password_count"] != 2.0 || out["history_retention_days"] != 30.0 {
		t.Fatalf("settings %v", out)
	}
	if ext := out["unwanted_extensions"].([]any); len(ext) != 2 || ext[0] != "exe" {
		t.Fatalf("unwanted extensions %v", ext)
	}
	raw, err := json.Marshal(out)
	a.must(err)
	if strings.Contains(string(raw), "secret") {
		t.Fatal("saved passwords returned by the API")
	}
	misc := a.sabGet("mode=get_config&section=misc&apikey=" + a.apiKey)["config"].(map[string]any)["misc"].(map[string]any)
	if misc["no_dupes"] != 2.0 || misc["no_smart_dupes"] != 3.0 || misc["history_retention_option"] != "days-archive" || misc["history_retention_number"] != 30.0 {
		t.Fatalf("sab misc %v %v %v", misc["no_dupes"], misc["history_retention_option"], misc["history_retention_number"])
	}
	for _, bad := range []map[string]any{
		{"duplicate_mode": "maybe"},
		{"smart_duplicate_mode": "maybe"},
		{"unwanted_extensions": []string{"tar.gz"}},
		{"ignore_samples": "keep"},
		{"history_retention_count": -1},
	} {
		if code, _ := a.native(http.MethodPut, "/api/v1/settings", bad); code != http.StatusBadRequest {
			t.Errorf("accepted %v: %d", bad, code)
		}
	}
}

func TestJobInspectorAPI(t *testing.T) {
	a := newAPIEnv(t, false)
	vid := a.nntp.post("Show.S01E01.mkv", []byte("episode-video"), 13)
	par := a.nntp.post("Show.S01E01.par2", []byte("index"), 5)
	add := a.sabAddFile(a.apiKey, "Show.S01E01.nzb", "tv", "0", "<nzb>"+vid+par+"</nzb>")
	nzo := add["nzo_ids"].([]any)[0].(string)
	id := strings.TrimPrefix(nzo, "SABnzbd_nzo_")

	code, out := a.native(http.MethodGet, "/api/v1/queue/"+id+"/files", nil)
	if code != http.StatusOK {
		t.Fatalf("files: %d %v", code, out)
	}
	files := out["files"].([]any)
	first, second := files[0].(map[string]any), files[1].(map[string]any)
	if len(files) != 2 || first["name"] != "Show.S01E01.mkv" || first["status"] != "queued" || first["bytes"] != 13.0 ||
		first["parity"] != false || second["parity"] != true {
		t.Fatalf("files %v", files)
	}
	if _, ok := out["stage_log"].([]any); !ok {
		t.Fatalf("stage log missing: %v", out)
	}
	if code, _ := a.native(http.MethodGet, "/api/v1/queue/999/files", nil); code != http.StatusNotFound {
		t.Fatalf("unknown job: %d", code)
	}

	if code, out := a.native(http.MethodPost, "/api/v1/queue/"+id+"/rename", map[string]any{"name": "Show.S01E01.PROPER"}); code != http.StatusOK {
		t.Fatalf("rename: %d %v", code, out)
	}
	_, q := a.native(http.MethodGet, "/api/v1/queue", nil)
	if name := q["items"].([]any)[0].(map[string]any)["name"]; name != "Show.S01E01.PROPER" {
		t.Fatalf("renamed to %v", name)
	}
	if code, _ := a.native(http.MethodPost, "/api/v1/queue/"+id+"/rename", map[string]any{"name": "  "}); code != http.StatusBadRequest {
		t.Fatalf("blank name accepted: %d", code)
	}
	if code, _ := a.native(http.MethodPost, "/api/v1/queue/"+id+"/pp", map[string]any{"pp": 1}); code != http.StatusOK {
		t.Fatalf("set pp: %d", code)
	}
	if code, _ := a.native(http.MethodPost, "/api/v1/queue/"+id+"/pp", map[string]any{"pp": 4}); code != http.StatusBadRequest {
		t.Fatalf("pp 4 accepted: %d", code)
	}
	_, q = a.native(http.MethodGet, "/api/v1/queue", nil)
	if pp := q["items"].([]any)[0].(map[string]any)["pp"]; pp != 1.0 {
		t.Fatalf("queue pp %v", pp)
	}
	sab := a.sabGet("mode=get_files&value=" + nzo + "&apikey=" + a.apiKey)
	if len(sab["files"].([]any)) != 2 {
		t.Fatalf("sab get_files %v", sab)
	}
}
