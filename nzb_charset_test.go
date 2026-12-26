package main

import (
	"fmt"
	"testing"
)

func TestParseNZBCharsets(t *testing.T) {
	doc := func(label, subject string) []byte {
		return fmt.Appendf(nil, `<?xml version="1.0" encoding="%s"?>
<!DOCTYPE nzb PUBLIC "-//newzBin//DTD NZB 0.9//EN" "http://www.newzbin.com/DTD/nzb/nzb-0.9.dtd">
<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb"><file subject="%s"><segments><segment bytes="10" number="1">a@b</segment></segments></file></nzb>`, label, subject)
	}
	for _, c := range []struct{ label, subject, want string }{
		{"iso-8859-1", "Caf\xe9", "Café"},
		{"ISO-8859-1", "Caf\xe9", "Café"},
		{"iso-8859-15", "\xa4", "€"},
		{"windows-1252", "it\x92s", "it’s"},
		{"us-ascii", "Cafe", "Cafe"},
		{"UTF-8", "Café", "Café"},
	} {
		n, err := parseNZB(doc(c.label, c.subject))
		if err != nil || n.Files[0].Subject != c.want || n.Articles != 1 {
			t.Errorf("%s: %+v, %v", c.label, n, err)
		}
	}
	if _, err := parseNZB(doc("no-such-charset", "x")); err == nil {
		t.Error("accepted an unknown encoding")
	}
}

func TestSABAddFileTakesLatin1(t *testing.T) {
	a := newAPIEnv(t, false)
	got := a.sabAddFile(a.nzbKey, "Book.nzb", "", "", `<?xml version="1.0" encoding="iso-8859-1"?>
<nzb><file subject="Caf`+"\xe9"+`"><segments><segment bytes="10" number="1">a@b</segment></segments></file></nzb>`)
	if ids, _ := got["nzo_ids"].([]any); got["status"] != true || len(ids) != 1 {
		t.Fatalf("addfile: %v", got)
	}
}
