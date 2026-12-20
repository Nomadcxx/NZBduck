package main

import (
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBudget(t *testing.T) {
	d := diskReport{Available: 100, Floor: 10, Reserved: 60}
	if d.check(30) != nil || !errors.Is(d.check(31), errSpace) {
		t.Fatal("admitted overlapping reservations or rejected exact fit")
	}
	d.Available, d.Reserved = 60, 20
	if d.check(30) != nil || d.check(31) == nil {
		t.Fatal("double-counted allocated blocks")
	}
	d.Floor, d.Reserved = math.MaxInt64, math.MaxInt64
	if d.check(1) == nil {
		t.Fatal("overflow bypassed safety floor")
	}

	base := t.TempDir()
	state, path := filepath.Join(base, "state"), filepath.Join(base, "job.nzb")
	if err := os.WriteFile(path, []byte(sample), 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := run(state, []string{"add", path}, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	db, err := sql.Open("sqlite", filepath.Join(state, "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	root, err := os.Open(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	d, err = diskStatus(db, root, root, 1<<20, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Two jobs each want 75% of the available space. No payload is allocated.
	need := (d.Available - d.Floor) / 4
	j := download{db: db, root: root, state: root, id: 1, attempt: 1, floor: d.Floor}
	if err = j.reserve("checking", need, 0); err != nil {
		t.Fatal(err)
	}
	j.id, j.attempt = 2, 2
	if err = j.reserve("checking", need, 0); !errors.Is(err, errSpace) {
		t.Fatalf("second reservation: %v", err)
	}
	j.id, j.attempt = 1, 1
	if err = j.reserve("downloading", need, 0); err != nil {
		t.Fatalf("job counted its own reservation twice: %v", err)
	}

	// A competing admission on another connection lands between job 1's
	// budget check and its update. At most one may spend the bytes.
	if err = j.transition("waiting", 0, ""); err != nil {
		t.Fatal(err)
	}
	other, err := sql.Open("sqlite", filepath.Join(state, "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	k := download{db: other, root: root, state: root, id: 2, attempt: 2, floor: d.Floor}
	var competing error
	raced := false
	inject(t, func(name string) error {
		if name == "admission-checked" && !raced {
			raced = true
			competing = k.reserve("checking", need, 0)
		}
		return nil
	})
	first := j.reserve("checking", need, 0)
	var total int64
	if err = db.QueryRow("SELECT sum(reserved) FROM attempts").Scan(&total); err != nil {
		t.Fatal(err)
	}
	t.Logf("admission race: first %v, competing %v", first, competing)
	if !raced || (first == nil && competing == nil) || total > 3*need {
		t.Fatalf("both admitted: %v, %v, %d reserved", first, competing, total)
	}
}

func TestRoot(t *testing.T) {
	base := t.TempDir()
	state, root := filepath.Join(base, "state"), filepath.Join(base, "download")
	setup := []string{"init", root}
	if err := run(state, setup, io.Discard); err == nil {
		t.Fatal("created an absent root")
	}
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := run(state, setup, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := run(filepath.Join(base, "other"), setup, io.Discard); err == nil {
		t.Fatal("adopted nonempty root")
	}
	if err := run(state, []string{"disk"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, marker)
	if err := os.Rename(path, filepath.Join(base, "original")); err != nil {
		t.Fatal(err)
	}
	if err := run(state, []string{"disk"}, io.Discard); err == nil {
		t.Fatal("missing marker accepted")
	}
	if err := os.Rename(root, root+"-mounted"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := run(state, setup, io.Discard); err == nil {
		t.Fatal("rebound the underlying mountpoint")
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(root+"-mounted", root); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "original"), path); err != nil {
		t.Fatal(err)
	}
	if err := run(state, []string{"disk"}, io.Discard); err == nil {
		t.Fatal("symlink marker accepted")
	}
	if err := run(state, []string{"queue"}, io.Discard); err != nil {
		t.Fatal(err)
	}
}

// trusted is the certificate that SSL_CERT_FILE names for the test binary
// and its children.
var trusted tls.Certificate

// trustTestCertificate writes a fresh certificate where Go's standard
// SSL_CERT_FILE override makes TLS trust it. The caller removes dir.
func trustTestCertificate() (dir string, err error) {
	var data []byte
	if trusted, data, err = selfSigned(); err != nil {
		return "", err
	}
	if dir, err = os.MkdirTemp("", "nzbduck-tls"); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "ca.pem")
	if err = os.WriteFile(path, data, 0600); err == nil {
		err = os.Setenv("SSL_CERT_FILE", path)
	}
	return dir, err
}

// selfSigned returns a loopback server certificate and its PEM encoding.
func selfSigned() (tls.Certificate, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "nzbduck test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, BasicConstraintsValid: true, IsCA: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}

type mockNNTP struct {
	addr                            string
	bodies, stats                   atomic.Int32
	missing, corrupt, stall, reject atomic.Bool
	maxConns                        atomic.Int32
	// drop closes the connection partway through the second file's body.
	// misplace makes the first file's second part overlap its first.
	drop, misplace atomic.Bool
	// flaky drops that many second-file bodies before answering normally.
	flaky atomic.Int32
	// hang leaves STAT unanswered until the client drops the connection.
	statLies atomic.Bool
	hang     atomic.Bool
	// posts serves articles that tests add by message ID, with brackets.
	// gone answers 430 for the IDs it holds.
	posts, gone sync.Map
	// stagger delays each posted part by stagger times the parts after it,
	// so later parts arrive first. active and peak count BODY commands in
	// progress.
	stagger      atomic.Int64
	active, peak atomic.Int32
	// delay holds every posted part's BODY reply this long.
	delay   atomic.Int64
	fetches sync.Map // "<id>" → *atomic.Int32 BODY commands
}

// fetched counts the BODY commands for id, given with brackets.
func (m *mockNNTP) fetched(id string) int32 {
	if n, ok := m.fetches.Load(id); ok {
		return n.(*atomic.Int32).Load()
	}
	return 0
}
func (m *mockNNTP) hitMaxConns() bool {
	for {
		n := m.maxConns.Load()
		if n == 0 {
			return false
		}
		if n < 0 {
			return true
		}
		if m.maxConns.CompareAndSwap(n, n-1) {
			return true
		}
	}
}

// mockPost is one yEnc article of a posted file.
type mockPost struct {
	header string
	data   []byte
	after  int  // parts that follow this one
	badCRC bool // serve a trailer whose CRC does not match the data
}

// serveNNTP answers STAT and BODY for the sample NZB on loopback. Each decoded
// part has 3 bytes. The NZB deliberately overestimates all three.
func serveNNTP(t *testing.T) *mockNNTP { return listenNNTP(t, nil) }

// serveNNTPS serves the same articles over TLS with cert.
func serveNNTPS(t *testing.T, cert tls.Certificate) *mockNNTP {
	return listenNNTP(t, &tls.Config{Certificates: []tls.Certificate{cert}})
}

func listenNNTP(t *testing.T, secure *tls.Config) *mockNNTP {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	if secure != nil {
		l = tls.NewListener(l, secure)
	}
	m := &mockNNTP{addr: l.Addr().String()}
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go m.handle(conn)
		}
	}()
	return m
}

func (m *mockNNTP) handle(conn net.Conn) {
	defer conn.Close()
	fmt.Fprint(conn, "200 ready\r\n")
	s := bufio.NewScanner(conn)
	for s.Scan() {
		cmd, id, _ := strings.Cut(s.Text(), " ")
		if cmd == "AUTHINFO" {
			switch {
			case strings.HasPrefix(id, "USER "):
				fmt.Fprint(conn, "381 password required\r\n")
			case m.hitMaxConns():
				fmt.Fprint(conn, "502 too many connections\r\n")
			case m.reject.Load():
				fmt.Fprint(conn, "481 rejected\r\n")
			default:
				fmt.Fprint(conn, "281 accepted\r\n")
			}
			continue
		}
		_, gone := m.gone.Load(id)
		if cmd == "STAT" {
			m.stats.Add(1)
			if m.hang.Load() {
				io.Copy(io.Discard, conn)
				return
			}
			if !m.statLies.Load() && (m.missing.Load() || gone) {
				fmt.Fprint(conn, "430 missing\r\n")
			} else {
				fmt.Fprintf(conn, "223 0 %s\r\n", id)
			}
			continue
		}
		if cmd != "BODY" {
			break
		}
		m.bodies.Add(1)
		n, _ := m.fetches.LoadOrStore(id, new(atomic.Int32))
		n.(*atomic.Int32).Add(1)
		if m.missing.Load() || gone {
			fmt.Fprint(conn, "430 missing\r\n")
			continue
		}
		if p, ok := m.posts.Load(id); ok {
			post := p.(mockPost)
			now := m.active.Add(1)
			for peak := m.peak.Load(); now > peak && !m.peak.CompareAndSwap(peak, now); peak = m.peak.Load() {
			}
			time.Sleep(time.Duration(m.stagger.Load()*int64(post.after) + m.delay.Load()))
			m.active.Add(-1)
			// Escape every byte that is not alphanumeric once encoded.
			var encoded []byte
			for _, b := range post.data {
				if c := b + 42; c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' {
					encoded = append(encoded, c)
				} else {
					encoded = append(encoded, '=', c+64)
				}
			}
			crc := crc32.ChecksumIEEE(post.data)
			if post.badCRC {
				crc ^= 1
			}
			fmt.Fprintf(conn, "222 0 %s\r\n=ybegin %s\r\n%s\r\n=yend size=%d pcrc32=%08x\r\n.\r\n",
				id, post.header, encoded, len(post.data), crc)
			continue
		}
		text := "abc"
		header := "part=1 total=2 line=128 size=6 name=../unsafe\r\n=ypart begin=1 end=3"
		if id == "<b@example>" {
			text = "def"
			header = "part=2 total=2 line=128 size=6 name=../unsafe\r\n=ypart begin=4 end=6"
			if m.misplace.Load() {
				header = "part=2 total=2 line=128 size=6 name=../unsafe\r\n=ypart begin=3 end=5"
			}
		}
		if id == "<c@example>" {
			text = "xyz"
			header = "line=128 size=3 name=second"
			// A stall holds the second file while the first stays finished.
			for m.stall.Load() {
				time.Sleep(10 * time.Millisecond)
			}
			if m.drop.Load() || m.flaky.Add(-1) >= 0 {
				fmt.Fprintf(conn, "222 0 %s\r\n=ybegin %s\r\n", id, header)
				return
			}
		}
		crc := crc32.ChecksumIEEE([]byte(text))
		if id == "<c@example>" && m.corrupt.Load() {
			crc++
		}
		encoded := []byte(text)
		for i := range encoded {
			encoded[i] += 42
		}
		fmt.Fprintf(conn, "222 0 %s\r\n=ybegin %s\r\n%s\r\n=yend size=3 pcrc32=%08x\r\n.\r\n", id, header, encoded, crc)
	}
}

func TestFetch(t *testing.T) {
	m := serveNNTP(t)
	base := t.TempDir()
	state, root, path := filepath.Join(base, "state"), filepath.Join(base, "root"), filepath.Join(base, "example.nzb")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(sample), 0600); err != nil {
		t.Fatal(err)
	}
	call := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := run(state, args, &out); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out.String()
	}
	configure := func(floor int64) {
		t.Helper()
		data := fmt.Sprintf("floor_bytes=%d\n[[server]]\naddress=%q\nplaintext=true\n", floor, m.addr)
		if err := os.WriteFile(filepath.Join(state, "config.toml"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	call("init", root)
	call("add", path)
	configure(math.MaxInt64)
	if err := run(state, []string{"fetch"}, io.Discard); !errors.Is(err, errSpace) || !strings.Contains(call("queue"), "waiting for disk space") {
		t.Fatalf("floor: %v", err)
	}
	configure(1 << 20)
	m.missing.Store(true)
	if err := run(state, []string{"fetch"}, io.Discard); err == nil || !strings.Contains(err.Error(), "article unavailable") {
		t.Fatalf("pre-check: %v", err)
	}
	workspace := filepath.Join(root, "attempt-1")
	if _, err := os.Stat(workspace); !os.IsNotExist(err) || m.bodies.Load() != 0 {
		t.Fatal("wrote payload before pre-check")
	}
	m.missing.Store(false)
	m.corrupt.Store(true)
	if err := run(state, []string{"fetch", "1"}, io.Discard); err == nil || !strings.Contains(err.Error(), "CRC") {
		t.Fatalf("expected CRC error, got %v", err)
	}
	if entries, err := os.ReadDir(workspace); err != nil || len(entries) != 1 {
		t.Fatal("invalid file retained", err)
	}
	if err := os.Rename(workspace, workspace+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	if err := run(state, []string{"fetch", "1"}, io.Discard); err == nil || !strings.Contains(err.Error(), "workspace replaced") {
		t.Fatalf("workspace swap: %v", err)
	}
	if err := os.Remove(workspace); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(workspace+"-old", workspace); err != nil {
		t.Fatal(err)
	}
	m.corrupt.Store(false)
	if call("fetch", "1") != "1\n" || m.bodies.Load() != 4 {
		t.Fatalf("expected one refetch, got %d bodies", m.bodies.Load())
	}
	for i, want := range []string{"abcdef", "xyz"} {
		data, err := os.ReadFile(filepath.Join(workspace, partName(i)))
		if err != nil || string(data) != want {
			t.Fatalf("file %d: %q %v", i, data, err)
		}
	}
	var report diskReport
	if err := json.Unmarshal([]byte(call("disk")), &report); err != nil || report.Reserved != 4*report.Block || report.Allocated < 9 {
		t.Fatalf("disk: %+v %v", report, err)
	}
	if !strings.Contains(call("queue"), "verifying") {
		t.Fatal("did not advance to verification")
	}

	// Replace a recorded path and interrupt cleanup just after quarantine.
	first := filepath.Join(workspace, partName(0))
	quarantine := filepath.Join(workspace, ".discard-"+partName(0))
	if err := os.Rename(first, quarantine); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(first, []byte("stranger"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(state, []string{"discard", "1"}, io.Discard); err == nil || !strings.Contains(call("queue"), "cleanup pending") {
		t.Fatalf("replacement: %v", err)
	}
	if data, err := os.ReadFile(first); err != nil || string(data) != "stranger" {
		t.Fatal("replacement was changed")
	}
	unknown := filepath.Join(workspace, "unowned")
	if err := os.Rename(first, unknown); err != nil {
		t.Fatal(err)
	}
	if err := run(state, []string{"discard", "1"}, io.Discard); err == nil || !strings.Contains(err.Error(), "unknown files") {
		t.Fatalf("unknown file: %v", err)
	}
	if entries, err := os.ReadDir(workspace); err != nil || len(entries) != 1 || entries[0].Name() != "unowned" {
		t.Fatalf("cleanup left %v: %v", entries, err)
	}
	if err := os.Rename(unknown, filepath.Join(base, "saved")); err != nil {
		t.Fatal(err)
	}
	call("discard", "1")
	if _, err := os.Stat(workspace); !os.IsNotExist(err) || call("queue") != "" {
		t.Fatal("workspace or job still queued")
	}
	if err := json.Unmarshal([]byte(call("disk")), &report); err != nil || report.Reserved != 0 || report.Allocated != 0 {
		t.Fatalf("disk after discard: %+v %v", report, err)
	}
}

func TestPrecheckSwitch(t *testing.T) {
	e := newEnv(t)
	e.configure("precheck = false")
	e.nntp.missing.Store(true)
	// Without the pre-check the 430 arrives at BODY and holds the job.
	if err := e.try("fetch"); err == nil || !strings.Contains(err.Error(), "article unavailable at segment") {
		t.Fatalf("fetch: %v", err)
	}
	if j := e.job(1); j.State != "held" || !strings.Contains(j.Reason, "retrying after") || e.nntp.bodies.Load() == 0 {
		t.Fatalf("job %+v after %d bodies", j, e.nntp.bodies.Load())
	}
	if h := e.list("history"); len(h) != 0 {
		t.Fatalf("history %+v", h)
	}
}

func TestPrecheckTimeout(t *testing.T) {
	old := attemptTimeout
	attemptTimeout = 100 * time.Millisecond
	t.Cleanup(func() { attemptTimeout = old })
	e := newEnv(t)
	e.nntp.hang.Store(true)
	// Unanswered STATs leave the articles unchecked. The job downloads
	// instead of holding.
	if e.call("fetch") != "1\n" || e.nntp.bodies.Load() == 0 {
		t.Fatalf("job %+v after %d bodies", e.job(1), e.nntp.bodies.Load())
	}
	var log string
	e.must(e.db().QueryRow("SELECT stage_log FROM attempts WHERE id=1").Scan(&log))
	if !strings.Contains(log, "skipped: NNTP pre-check incomplete") {
		t.Fatalf("stage log %s", log)
	}
}

func TestFetchAhead(t *testing.T) {
	e := newEnv(t)
	e.call("discard", "1")
	m := e.nntp
	e.must(os.WriteFile(filepath.Join(e.state, "config.toml"), fmt.Appendf(nil, "floor_bytes=%d\n[[server]]\naddress=%q\nplaintext=true\nconnections=4\n", 1<<20, m.addr), 0600))
	m.delay.Store(int64(50 * time.Millisecond))
	var files []string
	for i := range 4 {
		files = append(files, m.post(fmt.Sprintf("part%d.bin", i), []byte("data"), 4))
	}
	e.must(os.WriteFile(e.nzb, []byte("<nzb>"+strings.Join(files, "")+"</nzb>"), 0600))
	id := strings.TrimSpace(e.call("add", e.nzb))
	if e.call("fetch", id) != id+"\n" {
		t.Fatal("fetch did not finish")
	}
	// Each file has one article, so only fetching ahead of the file being
	// written keeps more than one connection busy.
	if p := m.peak.Load(); p < 2 {
		t.Fatalf("peak %d concurrent articles", p)
	}
	for i := range 4 {
		if e.read(filepath.Join(e.root, "attempt-2", partName(i))) != "data" {
			t.Fatalf("file %d not written", i+1)
		}
	}
}

func TestBackupProvider(t *testing.T) {
	e := newEnv(t)
	backup := serveNNTP(t)
	servers := func() {
		t.Helper()
		data := fmt.Sprintf("floor_bytes=%d\n[[server]]\naddress=%q\nplaintext=true\n[[server]]\naddress=%q\nplaintext=true\nbackup=true\n",
			1<<20, e.nntp.addr, backup.addr)
		e.must(os.WriteFile(filepath.Join(e.state, "config.toml"), []byte(data), 0600))
	}
	servers()
	// The backup stays idle while the main provider has every article.
	if e.call("fetch") != "1\n" || backup.bodies.Load() != 0 {
		t.Fatalf("backup served %d bodies", backup.bodies.Load())
	}
	// It serves what the main provider lacks, from pre-check to the last body.
	e.call("add", e.nzb)
	e.nntp.missing.Store(true)
	if e.call("fetch") != "2\n" || backup.bodies.Load() != 3 {
		t.Fatalf("backup served %d bodies", backup.bodies.Load())
	}
	for i, want := range []string{"abcdef", "xyz"} {
		if got := e.read(filepath.Join(e.root, "attempt-2", partName(i))); got != want {
			t.Fatalf("file %d: %q", i, got)
		}
	}
	// A segment counts as missing only once every provider lacks it.
	e.call("add", e.nzb)
	backup.missing.Store(true)
	if err := e.try("fetch"); err == nil || !strings.Contains(err.Error(), "article unavailable") {
		t.Fatalf("both missing: %v", err)
	}
	if j := e.job(3); j.State != "held" || len(e.list("history")) != 0 {
		t.Fatalf("job %+v", j)
	}
}

// secure points config.toml at one TLS server with credentials.
func (e *env) secure(m *mockNNTP) {
	e.t.Helper()
	data := fmt.Sprintf("floor_bytes=%d\n[[server]]\naddress=%q\nusername=\"user\"\npassword=\"secret\"\n", 1<<20, m.addr)
	e.must(os.WriteFile(filepath.Join(e.state, "config.toml"), []byte(data), 0600))
}

// expire ends every hold so the next fetch can dispatch.
func (e *env) expire() {
	e.t.Helper()
	_, err := e.db().Exec("UPDATE jobs SET hold_until=unixepoch()-1 WHERE hold_until IS NOT NULL")
	e.must(err)
}

func TestProviderTLS(t *testing.T) {
	e := newEnv(t)
	stranger, _, err := selfSigned()
	e.must(err)
	untrusted := serveNNTPS(t, stranger)
	e.secure(untrusted)
	// An unverified certificate holds the job before credentials leave.
	if err := e.try("fetch"); err == nil || !strings.Contains(err.Error(), "TLS certificate") {
		t.Fatalf("untrusted: %v", err)
	}
	if j := e.job(1); j.State != "held" || !strings.Contains(j.Reason, "TLS certificate") || untrusted.bodies.Load() != 0 {
		t.Fatalf("job %+v", j)
	}
	e.expire()
	e.secure(serveNNTPS(t, trusted))
	if e.call("fetch") != "1\n" {
		t.Fatal("trusted server did not finish the job")
	}
}

func TestProviderAuthentication(t *testing.T) {
	e := newEnv(t)
	m := serveNNTPS(t, trusted)
	m.reject.Store(true)
	e.secure(m)
	// A rejected login is the owner's to fix. It holds the job and never
	// counts as a failure.
	for _, precheck := range []string{"true", "false"} {
		e.secure(m)
		cfg := filepath.Join(e.state, "config.toml")
		data := e.read(cfg)
		e.must(os.WriteFile(cfg, []byte("precheck="+precheck+"\n"+data), 0600))
		if err := e.try("fetch"); err == nil || !strings.Contains(err.Error(), "authentication rejected") {
			t.Fatalf("precheck=%s: %v", precheck, err)
		}
		if j := e.job(1); j.State != "held" || !strings.Contains(j.Reason, "authentication rejected") || !strings.Contains(j.Reason, "retrying after") {
			t.Fatalf("precheck=%s: job %+v", precheck, j)
		}
		e.expire()
	}
	var failed int
	e.must(e.db().QueryRow("SELECT count(*) FROM attempts WHERE outcome!=''").Scan(&failed))
	if failed != 0 || len(e.list("history")) != 0 || m.bodies.Load() != 0 {
		t.Fatalf("%d ended attempts, %d bodies", failed, m.bodies.Load())
	}
	m.reject.Store(false)
	if e.call("fetch") != "1\n" {
		t.Fatal("accepted login did not finish the job")
	}
}

func TestInterruptedBody(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fault func(*mockNNTP) *atomic.Bool
	}{
		{"dropped", func(m *mockNNTP) *atomic.Bool { return &m.drop }},
		{"slow", func(m *mockNNTP) *atomic.Bool { return &m.stall }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := segmentTimeout
			segmentTimeout = 300 * time.Millisecond
			t.Cleanup(func() { segmentTimeout = old })
			e := newEnv(t)
			fault := tc.fault(e.nntp)
			fault.Store(true)
			start := time.Now()
			if err := e.try("fetch"); err == nil || !strings.Contains(err.Error(), "file 2: NNTP fetch failed at segment 1 after 3 tries: ") {
				t.Fatalf("fetch: %v", err)
			}
			if elapsed := time.Since(start); elapsed > promptly {
				t.Fatalf("fault held the fetch for %v", elapsed)
			}
			first := filepath.Join(e.root, "attempt-1", partName(0))
			before, err := os.Stat(first)
			e.must(err)
			if j := e.job(1); j.State != "held" || !strings.Contains(j.Reason, "retrying after") || j.Reserved != 0 {
				t.Fatalf("job %+v", j)
			}
			// The retry keeps the finished file and fetches only the rest.
			fault.Store(false)
			e.expire()
			if e.call("fetch") != "1\n" {
				t.Fatal("retry did not finish")
			}
			after, err := os.Stat(first)
			e.must(err)
			if !os.SameFile(before, after) || e.read(first) != "abcdef" || e.read(filepath.Join(e.root, "attempt-1", partName(1))) != "xyz" {
				t.Fatal("finished file did not survive")
			}
		})
	}
}

// TestFlakyBody retries a dropped body on another connection instead of
// holding the job and refetching what already arrived.
func TestFlakyBody(t *testing.T) {
	e := newEnv(t)
	e.nntp.flaky.Store(2)
	if e.call("fetch") != "1\n" {
		t.Fatal("dropped bodies held the job")
	}
	if n := e.nntp.fetched("<c@example>"); n != 3 {
		t.Fatalf("second file fetched %d times, want 3", n)
	}
	var log string
	e.must(e.db().QueryRow("SELECT stage_log FROM attempts WHERE job=1").Scan(&log))
	if !strings.Contains(log, "segment_retries=2") {
		t.Fatalf("retries not timed: %s", log)
	}
}

func TestMisplacedSegment(t *testing.T) {
	e := newEnv(t)
	e.nntp.misplace.Store(true)
	// A part that overlaps a verified one never reaches the file.
	if err := e.try("fetch"); err == nil || !strings.Contains(err.Error(), "yEnc offset does not fit at segment 2") {
		t.Fatalf("fetch: %v", err)
	}
	if j := e.job(1); j.State != "held" {
		t.Fatalf("job %+v", j)
	}
	// Part 1 may or may not have landed first.
	partial := filepath.Join(e.root, "attempt-1", partName(0)+".partial")
	if got := e.read(partial); len(got) != 6 || strings.ContainsAny(got, "def") {
		t.Fatalf("partial file %q", got)
	}
	e.nntp.misplace.Store(false)
	e.expire()
	if e.call("fetch") != "1\n" || e.read(filepath.Join(e.root, "attempt-1", partName(0))) != "abcdef" {
		t.Fatal("retry did not finish")
	}
}

func TestConcurrentSegments(t *testing.T) {
	e := newEnv(t)
	e.call("discard", "1")
	m := e.nntp
	data := []byte("abcdefgh" + "ijklmnop" + "qrstuvwx" + "yzABCDEF" + "GHIJKLMN" + "OPQRSTUV" + "WXYZ0123" + "456789+/")
	nzb := `<?xml version="1.0"?><nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">` + m.post("big.bin", data, 8, 8, 8, 8, 8, 8, 8, 8) + `</nzb>`
	path := filepath.Join(e.base, "big.nzb")
	e.must(os.WriteFile(path, []byte(nzb), 0600))
	e.call("add", path)
	config := fmt.Sprintf("floor_bytes=%d\n[[server]]\naddress=%q\nplaintext=true\nconnections=2\n", 1<<20, m.addr)
	e.must(os.WriteFile(filepath.Join(e.state, "config.toml"), []byte(config), 0600))
	m.stagger.Store(int64(10 * time.Millisecond))
	if e.call("fetch") != "2\n" {
		t.Fatal("fetch did not finish")
	}
	// Two connections keep two parts in flight. Later parts land first.
	if got := e.read(filepath.Join(e.root, "attempt-2", partName(0))); got != string(data) || m.peak.Load() != 2 {
		t.Fatalf("payload %q with %d parts in flight", got, m.peak.Load())
	}

	// A failed part stops the rest. Providers may answer in any order, so a
	// few parts that started before the failure still arrive.
	sizes := make([]int, 24)
	for i := range sizes {
		sizes[i] = 2
	}
	nzb = `<?xml version="1.0"?><nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">` + m.post("many.bin", data[:48], sizes...) + `</nzb>`
	e.must(os.WriteFile(path, []byte(nzb), 0600))
	e.call("add", path)
	cfg := filepath.Join(e.state, "config.toml")
	e.must(os.WriteFile(cfg, []byte("precheck=false\n"+e.read(cfg)), 0600))
	m.stagger.Store(0)
	m.lose("many.bin", 1)
	before := m.bodies.Load()
	if err := e.try("fetch"); err == nil || !strings.Contains(err.Error(), "article unavailable at segment 1") {
		t.Fatalf("fetch: %v", err)
	}
	if n := m.bodies.Load() - before; n >= 24 {
		t.Fatalf("fetched all %d parts after the first failed", n)
	}
}

func TestRateLimit(t *testing.T) {
	e := newEnv(t)
	// The sample's parts weigh 10, 20 and 12 bytes in the NZB. At 100 bytes
	// a second the last part waits for the first two, 0.3 s.
	e.configure("rate_limit_bytes = 100")
	start := time.Now()
	if e.call("fetch") != "1\n" {
		t.Fatal("fetch did not finish")
	}
	if elapsed := time.Since(start); elapsed < 300*time.Millisecond {
		t.Fatalf("finished in %v", elapsed)
	}
	e.configure("rate_limit_bytes = -1")
	if err := e.try("queue"); err != nil {
		t.Fatal(err)
	}
	if err := e.try("fetch"); err == nil || !strings.Contains(err.Error(), "rate_limit_bytes") {
		t.Fatalf("negative limit: %v", err)
	}
}

func TestProviderMaxConnections(t *testing.T) {
	e := newEnv(t)
	m := serveNNTPS(t, trusted)
	e.secure(m)

	// Persistent 502 during AUTHINFO PASS must report connection limit, not
	// rejected credentials.
	m.maxConns.Store(-1)
	for _, precheck := range []string{"true", "false"} {
		e.secure(m)
		cfg := filepath.Join(e.state, "config.toml")
		data := e.read(cfg)
		e.must(os.WriteFile(cfg, []byte("precheck="+precheck+"\n"+data), 0600))
		if err := e.try("fetch"); err == nil || !strings.Contains(err.Error(), "connection limit reached") || strings.Contains(err.Error(), "authentication rejected") {
			t.Fatalf("precheck=%s: %v", precheck, err)
		}
		if j := e.job(1); j.State != "held" || !strings.Contains(j.Reason, "connection limit reached") {
			t.Fatalf("precheck=%s: job %+v", precheck, j)
		}
		e.expire()
	}

	// A single transient 502 during BODY auth retry recovers without holding.
	m.maxConns.Store(1)
	e.secure(m)
	cfg := filepath.Join(e.state, "config.toml")
	e.must(os.WriteFile(cfg, []byte("precheck=false\n"+strings.Replace(e.read(cfg), "password=\"secret\"", "password=\"secret\"\nconnections=2", 1)), 0600))
	if out := e.call("fetch"); out != "1\n" {
		t.Fatalf("transient 502 did not recover: %q", out)
	}
}
