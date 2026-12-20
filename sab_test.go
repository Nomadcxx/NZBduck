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
