package main

import (
	"cmp"
	"crypto/md5"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// post serves data as name in parts of the given sizes and returns its NZB
// entry. The NZB records each part's decoded size as its bytes.
func (m *mockNNTP) post(name string, data []byte, sizes ...int) string {
	var segments strings.Builder
	begin := 0
	for k, size := range sizes {
		chunk := data[begin : begin+size]
		id := fmt.Sprintf("%s.%d@test", name, k+1)
		header := fmt.Sprintf("line=128 size=%d name=%s", len(data), name)
		if len(sizes) > 1 {
			header = fmt.Sprintf("part=%d total=%d %s\r\n=ypart begin=%d end=%d", k+1, len(sizes), header, begin+1, begin+size)
		}
		m.posts.Store("<"+id+">", mockPost{header: header, data: chunk, after: len(sizes) - k - 1})
		fmt.Fprintf(&segments, `<segment number="%d" bytes="%d">%s</segment>`, k+1, size, id)
		begin += size
	}
	return fmt.Sprintf(`<file subject="[1/1] - &quot;%s&quot; yEnc (1/%d)"><segments>%s</segments></file>`, name, len(sizes), segments.String())
}

// lose makes part k of a posted file unavailable everywhere.
func (m *mockNNTP) lose(name string, k int) { m.gone.Store(fmt.Sprintf("<%s.%d@test>", name, k), true) }

// par2Packet frames body as one PAR2 packet of kind for set.
func par2Packet(set [16]byte, kind string, body []byte) []byte {
	b := make([]byte, 64+len(body))
	copy(b, "PAR2\x00PKT")
	binary.LittleEndian.PutUint64(b[8:], uint64(len(b)))
	copy(b[32:], set[:])
	copy(b[48:], "PAR 2.0\x00"+kind)
	copy(b[64:], body)
	sum := md5.Sum(b[32:])
	copy(b[16:], sum[:])
	return b
}

// par2Index describes one file of size bytes in slices of slice bytes.
func par2Index(slice uint64, name string, size uint64) []byte {
	id := md5.Sum([]byte(name))
	main := binary.LittleEndian.AppendUint64(nil, slice)
	main = binary.LittleEndian.AppendUint32(main, 1)
	main = append(main, id[:]...)
	set := md5.Sum(main)
	desc := append(id[:], make([]byte, 32)...)
	desc = binary.LittleEndian.AppendUint64(desc, size)
	desc = append(desc, name...)
	for len(desc)%4 != 0 {
		desc = append(desc, 0)
	}
	// Creator and IFSC packets ride along, as real index files carry them.
	creator := par2Packet(set, "Creator\x00", []byte("test"))
	ifsc := par2Packet(set, "IFSC\x00\x00\x00\x00", append(id[:], make([]byte, 20)...))
	return append(append(append(par2Packet(set, "Main\x00\x00\x00\x00", main), par2Packet(set, "FileDesc", desc)...), ifsc...), creator...)
}

// release describes a test post: media.bin of 46 bytes, a PAR2 index with
// 8-byte slices, a volume claiming three recovery slices and a text file.
type release struct {
	parts   []int  // media part sizes, 12, 12, 12 and 10 by default
	desc    string // the media name inside the index
	size    uint64 // the media size inside the index, 46 by default
	claim   int    // recovery slices the volume's name claims, 3 by default
	edit    func(index []byte) []byte
	unnamed int // bytes of a file with no name in its subject
	lost    []int
	volume  bool // lose the volume's only article
	noIndex bool // lose the index's only article
	// second adds another set: other.bin, which could hold two slices by
	// size, its index and a volume claiming nine slices.
	second bool
	// recover adds recovery slices to the index. extra adds a .par2 file
	// that is no index and might hold two slices.
	recover int
	extra   bool
	// loseExtra loses that file's only article.
	loseExtra bool
}

// volumeFile names a volume that claims count recovery slices.
func volumeFile(count int) string { return fmt.Sprintf("media.vol0+%d.par2", count) }

func healthEnv(t *testing.T, r release) *env {
	e := newEnv(t)
	e.call("discard", "1")
	m := e.nntp
	media := []byte("0123456789ab" + "cdefghijklmn" + "opqrstuvwxyz" + "ABCDEFGHIJ")
	if r.parts == nil {
		r.parts = []int{12, 12, 12, 10}
	}
	if r.desc == "" {
		r.desc = "media.bin"
	}
	if r.size == 0 {
		r.size = uint64(len(media))
	}
	if r.claim == 0 {
		r.claim = 3
	}
	index := par2Index(8, r.desc, r.size)
	for range r.recover {
		set := [16]byte(index[32:48])
		index = append(index, par2Packet(set, "RecvSlic", make([]byte, 4+8))...)
	}
	if r.edit != nil {
		index = r.edit(index)
	}
	nzb := `<?xml version="1.0"?><nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">` +
		m.post("media.bin", media, r.parts...) + m.post("media.par2", index, len(index)) +
		m.post(volumeFile(r.claim), make([]byte, 3*(8+68)), 3*(8+68)) + m.post("media.nfo", []byte("notes"), 5)
	if r.second {
		other := make([]byte, 160)
		index := par2Index(8, "other.bin", uint64(len(other)))
		nzb += m.post("other.bin", other, 80, 80) + m.post("other.par2", index, len(index)) +
			m.post("other.vol0+9.par2", make([]byte, 9*(8+68)), 9*(8+68))
	}
	if r.extra {
		nzb += m.post("media.extra.par2", make([]byte, 2*(8+68)), 2*(8+68))
	}
	if r.unnamed > 0 {
		nzb += strings.ReplaceAll(m.post("x7f3k", make([]byte, r.unnamed), r.unnamed), "&quot;", "")
	}
	nzb += `</nzb>`
	for _, k := range r.lost {
		m.lose("media.bin", k)
	}
	if r.volume {
		m.lose(volumeFile(r.claim), 1)
	}
	if r.noIndex {
		m.lose("media.par2", 1)
	}
	if r.loseExtra {
		m.lose("media.extra.par2", 1)
	}
	path := filepath.Join(e.base, "Media.2024.1080p-GRP.nzb")
	e.must(os.WriteFile(path, []byte(nzb), 0600))
	if out := e.call("add", path); out != "2\n" {
		t.Fatalf("add %q", out)
	}
	return e
}

func TestHealthAbort(t *testing.T) {
	for _, tc := range []struct {
		name string
		r    release
		want string
	}{
		// Parts 1 to 3 cover slices 0-1, 1-2 and 3-4. The short last part
		// gives the part size. The volume holds at most three slices.
		{"partial", release{lost: []int{1, 2, 3}}, "PAR2 repair impossible: 5 damaged blocks, but the release has at most 3 recovery blocks"},
		{"whole file", release{lost: []int{1, 2, 3, 4}}, "PAR2 repair impossible: 6 damaged blocks, but the release has at most 3 recovery blocks"},
		// Another set's files and volumes cannot repair this one.
		{"second set", release{lost: []int{1, 2, 3}, second: true}, "PAR2 repair impossible: 5 damaged blocks, but the release has at most 3 recovery blocks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := healthEnv(t, tc.r)
			if err := e.try("fetch"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("fetch: %v", err)
			}
			h := e.list("history")
			if len(h) != 1 || h[0].ID != 2 || h[0].State != "failed" || h[0].Reason != tc.want || h[0].Cleanup != "" {
				t.Fatalf("history %+v", h)
			}
			if d := e.disk(); d.Reserved != 0 || d.Allocated != 0 || len(d.Items) != 0 || len(d.Unknown) != 0 {
				t.Fatalf("disk %+v", d)
			}
			entries, err := os.ReadDir(e.root)
			if err != nil || len(entries) != 1 || entries[0].Name() != marker {
				t.Fatalf("root holds %v: %v", entries, err)
			}
		})
	}
}

func TestHealthHolds(t *testing.T) {
	corrupt := func(index []byte) []byte {
		index[70] ^= 1
		return index
	}
	unknown := "repair coverage unknown"
	for _, tc := range []struct {
		name   string
		r      release
		reason string
	}{
		// Parts 1 and 2 share slice 1, so three slices need repair.
		{"repairable", release{lost: []int{1, 2}}, "PAR2 may repair 3 damaged blocks with up to 3 recovery blocks"},
		// A damaged volume may still hold usable recovery slices.
		{"damaged volume", release{lost: []int{1, 2}, volume: true}, "PAR2 may repair 3 damaged blocks with up to 3 recovery blocks"},
		// A file without a name might be a volume with two slices.
		{"unnamed file", release{lost: []int{1, 2, 3}, unnamed: 2 * (8 + 68)}, "PAR2 may repair 5 damaged blocks with up to 5 recovery blocks"},
		// Recovery slices may ride in the index or in a file of any name.
		{"index slices", release{lost: []int{1, 2, 3}, recover: 2}, "PAR2 may repair 5 damaged blocks with up to 5 recovery blocks"},
		{"unparsed par2", release{lost: []int{1, 2, 3}, extra: true}, "PAR2 may repair 5 damaged blocks with up to 5 recovery blocks"},
		// Even damaged, it might be a volume with intact slices.
		{"damaged par2", release{lost: []int{1, 2, 3}, extra: true, loseExtra: true}, unknown},
		// A volume's name may claim more slices than its bytes show.
		{"claimed slices", release{lost: []int{1, 2, 3}, claim: 5}, "PAR2 may repair 5 damaged blocks with up to 5 recovery blocks"},
		// Part 2 does not start where equal parts would put it.
		{"irregular parts", release{lost: []int{1}, parts: []int{10, 14, 12, 10}}, unknown},
		// Equal 12-byte parts would need four parts, not three.
		{"long last part", release{lost: []int{1}, parts: []int{12, 12, 22}}, unknown},
		{"size mismatch", release{lost: []int{1}, size: 48}, unknown},
		{"no index", release{lost: []int{1, 2, 3, 4}, noIndex: true}, unknown},
		{"corrupt index", release{lost: []int{1, 2, 3, 4}, edit: corrupt}, unknown},
		{"obfuscated", release{lost: []int{1, 2, 3, 4}, desc: "other.bin"}, unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := healthEnv(t, tc.r)
			if err := e.try("fetch"); err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("fetch: %v", err)
			}
			if j := e.job(2); j.State != "held" || !strings.Contains(j.Reason, tc.reason) || !strings.Contains(j.Reason, "retrying after") {
				t.Fatalf("job %+v", j)
			}
			if h := e.list("history"); len(h) != 0 {
				t.Fatalf("history %+v", h)
			}
		})
	}
}

// TestMixedReplay exercises the worker with real 430s after payload allocation.
// Each failed release has a different media key, so none hits the repeat cap.
func TestMixedReplay(t *testing.T) {
	if !inMountNamespace(t) {
		return
	}
	e := newEnvAt(t, t.TempDir(), filepath.Join(mount(t, 4), "work"))
	e.configure("precheck=false")
	m := e.nntp
	// The 258 first files alone exceed the volume. They must be disposed
	// before more releases can fit. The notes cannot hold a recovery packet.
	const slice = 16 << 10
	const part = 24 << 10
	const volume = 3 * (slice + 68)
	index := par2Index(slice, "media.bin", 6*slice)
	bad := "<nzb>" + m.post("notes.txt", make([]byte, slice), slice) + m.post("media.bin", make([]byte, 6*slice), part, part, part, part) +
		m.post("media.par2", index, len(index)) + m.post(volumeFile(3), make([]byte, volume), volume) + "</nzb>"
	for i := 1; i <= 4; i++ {
		m.lose("media.bin", i)
	}
	db := e.db()
	good := map[int64]bool{1: true}
	root, err := os.Open(e.root)
	e.must(err)
	defer root.Close()
	initial := e.disk()
	var id int64 = 1
	for batch, point := range []string{"segments-recorded", "file-done", "terminal-committed", "quarantined", "unlinked", "file-renamed"} {
		for i := range 43 {
			id++
			path := filepath.Join(e.base, fmt.Sprintf("Series.S01E%03d.nzb", batch*43+i+1))
			e.must(os.WriteFile(path, []byte(bad), 0600))
			e.call("add", path)
			if i == 14 || i == 28 || i == 42 {
				id++
				good[id] = true
				e.call("add", e.nzb)
			}
		}
		if !e.crash(point, "", "worker") {
			t.Fatalf("did not reach %s", point)
		}
		stop := e.startWorker()
		e.eventually("batch to drain", func() bool {
			free, _, err := capacity(root)
			e.must(err)
			if free < initial.Floor {
				t.Fatalf("floor breached at %d", free)
			}
			var state string
			e.must(db.QueryRow("SELECT state FROM jobs WHERE id=?", id).Scan(&state))
			return state == "verifying"
		})
		stop()
		h := e.list("history")
		if len(h) != (batch+1)*43 {
			t.Fatalf("after %s: %d failures, queue length %d", point, len(h), len(e.list("queue")))
		}
		for _, j := range h {
			if good[j.ID] || j.Cleanup != "" || j.Reserved != 0 || j.Reason != "PAR2 repair impossible: 6 damaged blocks, but the release has at most 3 recovery blocks" {
				t.Fatalf("history %+v", j)
			}
		}
		var cleaned int
		e.must(db.QueryRow(`SELECT count(DISTINCT a.id) FROM attempts a JOIN disposals d ON d.attempt=a.id
			WHERE a.outcome='failed' AND a.cleaned_at IS NOT NULL AND d.bytes=?`, slice).Scan(&cleaned))
		if cleaned != len(h) {
			t.Fatalf("confirmed payload disposals %d, want %d", cleaned, len(h))
		}
		d := e.disk()
		if d.Pending != 0 || d.Unresolved != 0 || len(d.Unknown) != 0 || len(d.Items) != len(good) || d.Available-d.Reserved < d.Floor {
			t.Fatalf("disk after %s: %+v", point, d)
		}
		var bytes int64
		for _, item := range d.Items {
			if !good[item.Job] || item.State != "verifying" || item.Allocated != 2*d.Block || item.Reserved != 4*d.Block {
				t.Fatalf("retained %+v", item)
			}
			bytes += item.Allocated
		}
		if d.Allocated != bytes || d.Reserved != 2*bytes || initial.Available-d.Available != bytes {
			t.Fatalf("totals %+v", d)
		}
		t.Logf("%s: %d failures cleaned, %d downloads retained, %d allocated, %d reserved", point, cleaned, len(good), bytes, d.Reserved)
	}
}

// postAs serves data with an NZB subject filename distinct from its yEnc
// header filename, modeling indexers that rewrite subjects or posters that
// obfuscate yEnc names.
func (m *mockNNTP) postAs(idPrefix, subjectFile, yencFile string, data []byte, sizes ...int) string {
	var segments strings.Builder
	begin := 0
	for k, size := range sizes {
		chunk := data[begin : begin+size]
		id := fmt.Sprintf("%s.%d@test", idPrefix, k+1)
		header := fmt.Sprintf("line=128 size=%d name=%s", len(data), yencFile)
		if len(sizes) > 1 {
			header = fmt.Sprintf("part=%d total=%d %s\r\n=ypart begin=%d end=%d", k+1, len(sizes), header, begin+1, begin+size)
		}
		m.posts.Store("<"+id+">", mockPost{header: header, data: chunk, after: len(sizes) - k - 1})
		fmt.Fprintf(&segments, `<segment number="%d" bytes="%d">%s</segment>`, k+1, size, id)
		begin += size
	}
	return fmt.Sprintf(`<file subject="[1/1] - &quot;%s&quot; yEnc (1/%d)"><segments>%s</segments></file>`, subjectFile, len(sizes), segments.String())
}

func TestSeqVolumeHealth(t *testing.T) {
	// Indexers frequently rewrite all PAR2 subjects to sequential .vol-NN.par2
	// names (with the index in any position, e.g., vol-01 or vol-03).
	for _, tc := range []struct {
		name     string
		idxPos   int
		lost     []int
		loseVol  bool
		wantFail bool
		wantMsg  string
	}{
		{"unrecoverable vol-01 index", 1, []int{1, 2, 3}, false, true, "PAR2 repair impossible: 5 damaged blocks, but the release has at most 3 recovery blocks"},
		{"unrecoverable vol-02 index", 2, []int{1, 2, 3}, false, true, "PAR2 repair impossible: 5 damaged blocks, but the release has at most 3 recovery blocks"},
		{"missing only in vol-02 recovery", 1, nil, true, false, "PAR2 may repair 0 damaged blocks with up to 3 recovery blocks"},
		{"repairable payload with vol-NN", 2, []int{1, 2}, true, false, "PAR2 may repair 3 damaged blocks with up to 3 recovery blocks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.call("discard", "1")
			m := e.nntp
			media := []byte("0123456789ab" + "cdefghijklmn" + "opqrstuvwxyz" + "ABCDEFGHIJ")
			index := par2Index(8, "media.bin", uint64(len(media)))
			vol := make([]byte, 3*(8+68))
			idxSubj, volSubj := "media.vol-01.par2", "media.vol-02.par2"
			if tc.idxPos == 2 {
				idxSubj, volSubj = "media.vol-02.par2", "media.vol-01.par2"
			}
			nzb := `<?xml version="1.0"?><nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">` +
				m.postAs("idx", idxSubj, "media.par2", index, len(index)) +
				m.post("media.bin", media, 12, 12, 12, 10) +
				m.postAs("vol", volSubj, "media.vol0+3.par2", vol, len(vol)/2, len(vol)-len(vol)/2) +
				`</nzb>`
			for _, k := range tc.lost {
				m.lose("media.bin", k)
			}
			if tc.loseVol {
				m.lose("vol", 1)
			}
			path := filepath.Join(e.base, "Seq.2026.1080p-GRP.nzb")
			e.must(os.WriteFile(path, []byte(nzb), 0600))
			if out := e.call("add", path); out != "2\n" {
				t.Fatalf("add %q", out)
			}
			err := e.try("fetch")
			if err == nil || !strings.Contains(err.Error(), tc.wantMsg) {
				t.Fatalf("fetch: %v, want %q", err, tc.wantMsg)
			}
			if tc.wantFail {
				h := e.list("history")
				if len(h) != 1 || h[0].State != "failed" || !strings.Contains(h[0].Reason, tc.wantMsg) {
					t.Fatalf("history %+v", h)
				}
			} else {
				if j := e.job(2); j.State != "held" || !strings.Contains(j.Reason, tc.wantMsg) {
					t.Fatalf("job %+v", j)
				}
			}
		})
	}
}

func TestShortfall(t *testing.T) {
	file := func(name string, sizes ...int64) string {
		subject := `[1/1] - &quot;` + name + `&quot; yEnc`
		if name == "" {
			subject = "hidden"
		}
		var segs strings.Builder
		for k, b := range sizes {
			fmt.Fprintf(&segs, `<segment number="%d" bytes="%d">%s.%d@test</segment>`, k+1, b, cmp.Or(name, "hidden"), k+1)
		}
		return fmt.Sprintf(`<file subject="%s"><segments>%s</segments></file>`, subject, segs.String())
	}
	parse := func(files ...string) *nzb {
		n, err := parseNZB([]byte("<nzb>" + strings.Join(files, "") + "</nzb>"))
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	n := parse(
		file("a.part01.rar", 100, 100),
		file("a.part02.rar", 100),
		file("a.sample.mkv", 40),
		file("a.par2", 10),
		file("a.vol0+1.par2", 110),
		file("", 25),
	)
	s := newShortfall(n)
	// Recovery can come from the sample, the PAR2 files and the hidden file.
	if s.total != 7 || s.recovery != 185 {
		t.Fatalf("total %d recovery %d", s.total, s.recovery)
	}
	if err := s.add("a.part01.rar.1@test", "unknown", "a.part01.rar.1@test"); err != nil {
		t.Fatalf("one lost part: %v", err)
	}
	if err := s.add("a.vol0+1.par2.1@test"); err == nil || !strings.HasPrefix(err.Error(), "Too much is missing to repair: 2 of 7 articles") {
		t.Fatalf("lost recovery: %v", err)
	}
	if _, ok := errors.AsType[failure](s.add()); !ok {
		t.Fatal("a shortfall must stay a terminal failure")
	}

	// Hidden names never count as payload, so only total loss fails.
	hidden := newShortfall(parse(file("", 10, 10)))
	if err := hidden.add("hidden.1@test"); err != nil {
		t.Fatal(err)
	}
	if err := hidden.add("hidden.2@test"); err == nil || err.Error() != "Every article was missing from your provider (2 of 2); the release has probably been removed." {
		t.Fatalf("all missing: %v", err)
	}
	var none *shortfall
	if none.add("x") != nil {
		t.Fatal("nil shortfall failed")
	}
}

// TestEarlyAbort fails a job with a destination as soon as more payload is
// missing than PAR2 could rebuild, without probing every article first.
func TestEarlyAbort(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		lose       []int
	}{
		{"beyond parity", "Too much is missing to repair", []int{1, 2, 3}},
		{"within parity", "", []int{2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			out := e.bind("movies")
			e.configure("precheck=false")
			dir := t.TempDir()
			name := "Gone.2026.mkv"
			data := make([]byte, 8*1024)
			for i := range data {
				data[i] = byte(i * 7)
			}
			e.must(os.WriteFile(filepath.Join(dir, name), data, 0600))
			e.tool(dir, "par2", "c", "-q", "-t1", "-s1024", "-c1", "-n1", "set.par2", name)
			files := []string{e.nntp.post(name, data, 1024, 1024, 1024, 1024, 1024, 1024, 1024, 1024)}
			paths, err := filepath.Glob(filepath.Join(dir, "*.par2"))
			e.must(err)
			for _, p := range paths {
				b := []byte(e.read(p))
				files = append(files, e.nntp.post(filepath.Base(p), b, len(b)))
			}
			for _, k := range tc.lose {
				e.nntp.lose(name, k)
			}
			id := e.post("movies", files...)
			err = e.try("fetch", id)
			if n := e.nntp.stats.Load(); n != 0 {
				t.Fatalf("sent %d STAT commands with pre-check off", n)
			}
			if tc.want == "" {
				if err != nil || e.read(filepath.Join(out, "example", name)) != string(data) {
					t.Fatalf("repair: %v", err)
				}
				return
			}
			h := e.list("history")
			if err == nil || len(h) != 1 || h[0].State != "failed" || !strings.Contains(h[0].Reason, tc.want) {
				t.Fatalf("fetch %v, history %+v", err, h)
			}
			if d := e.disk(); d.Allocated != 0 || d.Reserved != 0 {
				t.Fatalf("disk not cleaned: %+v", d)
			}
		})
	}
}
