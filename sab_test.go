package main

import (
	"fmt"
	"strings"
	"testing"
)

func TestSABQueueBatch(t *testing.T) {
	a := newAPIEnv(t, false)
	var ids []string
	for i := range 3 {
		vid := a.nntp.post(fmt.Sprintf("Show.S01E0%d.mkv", i+1), []byte("episode"), 7)
		add := a.sabAddFile(a.apiKey, fmt.Sprintf("Show.S01E0%d.nzb", i+1), "tv", "0", "<nzb>"+vid+"</nzb>")
		ids = append(ids, add["nzo_ids"].([]any)[0].(string))
	}
	queue := func(extra string) []map[string]any {
		var out []map[string]any
		for _, s := range a.sabGet("mode=queue&output=json&apikey=" + a.apiKey + extra)["queue"].(map[string]any)["slots"].([]any) {
			out = append(out, s.(map[string]any))
		}
		return out
	}
	statuses := func() string {
		var s []string
		for _, slot := range queue("") {
			s = append(s, slot["status"].(string))
		}
		return strings.Join(s, ",")
	}
	if r := a.sabGet("mode=queue&name=pause&value=all&apikey=" + a.apiKey); r["status"] != true || len(r["nzo_ids"].([]any)) != 3 {
		t.Fatalf("pause all %+v", r)
	}
	if got := statuses(); got != "Paused,Paused,Paused" {
		t.Fatalf("after pause all: %s", got)
	}
	if slots := queue("&nzo_ids=" + ids[1]); len(slots) != 1 || slots[0]["nzo_id"] != ids[1] {
		t.Fatalf("nzo_ids filter %+v", slots)
	}
	a.sabGet("mode=queue&name=resume&value=all&apikey=" + a.apiKey)
	if got := statuses(); strings.Contains(got, "Paused") {
		t.Fatalf("after resume all: %s", got)
	}
	if r := a.sabGet("mode=queue&name=delete&value=" + ids[0] + "," + ids[2] + "&apikey=" + a.apiKey); len(r["nzo_ids"].([]any)) != 2 {
		t.Fatalf("delete list %+v", r)
	}
	if slots := queue(""); len(slots) != 1 || slots[0]["nzo_id"] != ids[1] {
		t.Fatalf("after delete %+v", slots)
	}
	if r := a.sabGet("mode=queue&name=pause&value=bogus&apikey=" + a.apiKey); r["status"] != false {
		t.Fatalf("bad value %+v", r)
	}
}

// LunaSea sorts the queue and clears history by scope.
func TestSABQueueSortAndHistoryScopes(t *testing.T) {
	a := newAPIEnv(t, false)
	a.sabGet("mode=pause&apikey=" + a.apiKey)
	var ids []string
	for _, j := range []struct {
		name, priority string
		date, bytes    int
	}{{"Bravo", "0", 300, 2000}, {"Alpha", "0", 100, 3000}, {"Charlie", "0", 200, 1000}, {"Zulu", "1", 400, 500}} {
		nzb := fmt.Sprintf(`<nzb><file subject="&quot;%s.mkv&quot; yEnc (1/1)" date="%d"><segments><segment number="1" bytes="%d">%s.1@test</segment></segments></file></nzb>`, j.name, j.date, j.bytes, j.name)
		ids = append(ids, a.sabAddFile(a.apiKey, j.name+".nzb", "tv", j.priority, nzb)["nzo_ids"].([]any)[0].(string))
	}
	order := func() string {
		var names []string
		for _, s := range a.sabGet("mode=queue&apikey=" + a.apiKey)["queue"].(map[string]any)["slots"].([]any) {
			names = append(names, s.(map[string]any)["filename"].(string))
		}
		return strings.Join(names, ",")
	}
	// The high-priority job stays ahead whatever the sort.
	for _, c := range []struct{ params, want string }{
		{"sort=name", "Zulu,Alpha,Bravo,Charlie"},
		{"sort=name&dir=desc", "Zulu,Charlie,Bravo,Alpha"},
		{"sort=size", "Zulu,Charlie,Bravo,Alpha"},
		{"sort=size&dir=desc", "Zulu,Alpha,Bravo,Charlie"},
		{"sort=avg_age", "Zulu,Alpha,Charlie,Bravo"},
		{"sort=avg_age&dir=desc", "Zulu,Bravo,Charlie,Alpha"},
	} {
		if r := a.sabGet("mode=queue&name=sort&" + c.params + "&apikey=" + a.apiKey); r["status"] != true {
			t.Fatalf("%s: %+v", c.params, r)
		}
		if got := order(); got != c.want {
			t.Fatalf("%s: got %s, want %s", c.params, got, c.want)
		}
	}
	if r := a.sabGet("mode=queue&name=sort&sort=colour&apikey=" + a.apiKey); r["status"] != false {
		t.Fatalf("unknown field %+v", r)
	}

	// value=completed clears finished entries and keeps failed ones.
	sql := func(q string, args ...any) {
		if _, err := a.daemon.db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	for i, state := range []string{"failed", "completed", "claimed"} {
		id, _ := jobID(ids[i])
		sql("UPDATE jobs SET state=? WHERE id=?", state, id)
	}
	history := func() []string {
		var out []string
		for _, s := range a.sabGet("mode=history&apikey=" + a.apiKey)["history"].(map[string]any)["slots"].([]any) {
			out = append(out, s.(map[string]any)["nzo_id"].(string))
		}
		return out
	}
	if r := a.sabGet("mode=history&name=delete&value=completed&apikey=" + a.apiKey); r["status"] != true || len(r["nzo_ids"].([]any)) != 2 {
		t.Fatalf("delete completed %+v", r)
	}
	if got := history(); len(got) != 1 || got[0] != ids[0] {
		t.Fatalf("after delete completed %v", got)
	}

	// 100% with no maximum means no limit rather than an error.
	if r := a.sabGet("mode=config&name=speedlimit&value=100&apikey=" + a.apiKey); r["status"] != true {
		t.Fatalf("speedlimit 100 %+v", r)
	}
	if r := a.sabGet("mode=config&name=speedlimit&value=50&apikey=" + a.apiKey); r["status"] != false {
		t.Fatalf("speedlimit 50 without a maximum %+v", r)
	}
}
