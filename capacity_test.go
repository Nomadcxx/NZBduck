package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Mount only in a disposable user and mount namespace. No root or loop device.
func inMountNamespace(t *testing.T) bool {
	t.Helper()
	if os.Getenv("NZBDUCK_TEST_MOUNTS") != "" {
		return true
	}
	cmd := exec.Command("unshare", "-rm", "--", os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
	cmd.Env = append(os.Environ(), "NZBDUCK_TEST_MOUNTS=1")
	log, err := cmd.CombinedOutput()
	if errors.Is(err, exec.ErrNotFound) || strings.HasPrefix(string(log), "unshare: unshare failed:") {
		t.Skipf("user namespaces unavailable: %v %s", err, log)
	}
	if err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	t.Logf("\n%s", log)
	return false
}

func mount(t *testing.T, mb int) string {
	t.Helper()
	path := t.TempDir()
	if err := unix.Mount("tmpfs", path, "tmpfs", 0, fmt.Sprintf("size=%dm,mode=700", mb)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Unmount(path, 0); err != nil {
			t.Error(err)
		}
	})
	return path
}

func TestCapacity(t *testing.T) {
	if !inMountNamespace(t) {
		return
	}
	small := func(t *testing.T) *env {
		return newEnvAt(t, t.TempDir(), filepath.Join(mount(t, 4), "root"))
	}
	for _, point := range []string{"before-fallocate", "before-write"} {
		t.Run(point, func(t *testing.T) {
			e := small(t)
			fill := competingWriter(t, filepath.Dir(e.root))
			fired := false
			inject(t, func(name string) error {
				if name != point || fired {
					return nil
				}
				fired = true
				if point == "before-write" {
					// tmpfs guarantees writes into preallocated blocks. Remove
					// one page just before WriteAt to force an actual ENOSPC.
					f, err := os.OpenFile(filepath.Join(e.root, "attempt-1", partialName(0)), os.O_RDWR, 0)
					if err != nil {
						return err
					}
					defer f.Close()
					if err = unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, 0, 4096); err != nil {
						return err
					}
				}
				return fill(0)
			})
			err := e.try("fetch")
			if !fired || !errors.Is(err, errSpace) || !errors.Is(err, unix.ENOSPC) {
				t.Fatalf("out of space: %v", err)
			}
			if j := e.job(1); j.State != "waiting" || j.Reserved != 0 || !strings.HasPrefix(j.Reason, errSpace.Error()) {
				t.Fatalf("job %+v", j)
			}
			if d := e.disk(); d.Available != 0 || d.Pending != 0 || d.Unresolved != 0 || len(d.Unknown) != 0 {
				t.Fatalf("disk %+v", d)
			}
			e.must(fill(4 << 20))
			if point == "before-write" {
				inject(t, func(name string) error {
					if name == "before-write" && e.disk().Allocated == 0 {
						return errors.New("resumed without preallocation")
					}
					return nil
				})
			}
			e.call("fetch")
			if got := e.read(filepath.Join(e.root, "attempt-1", partName(0))); got != "abcdef" {
				t.Fatalf("resumed %q", got)
			}
		})
	}
	t.Run("lost-checkpoint-block", func(t *testing.T) {
		e := small(t)
		if !e.crash("segments-recorded", "", "fetch") {
			t.Fatal("segment was not recorded")
		}
		dir := filepath.Join(e.root, "attempt-1")
		f, err := os.OpenFile(filepath.Join(dir, partialName(0)), os.O_RDWR, 0)
		e.must(err)
		defer f.Close()
		e.must(unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, 0, 4096))
		e.call("fetch")
		if data := e.read(filepath.Join(dir, partName(0))); data != "abcdef" {
			t.Fatalf("accepted damaged checkpoint %q", data)
		}
	})
	t.Run("floor-during-download", func(t *testing.T) {
		e := small(t)
		fill := competingWriter(t, filepath.Dir(e.root))
		inject(t, func(point string) error {
			if point == "file-done" {
				return fill(1 << 19)
			}
			return nil
		})
		if err := e.try("fetch"); !errors.Is(err, errSpace) {
			t.Fatalf("download continued below floor: %v", err)
		}
		d := e.disk()
		if d.Allocated != d.Block || d.Reserved != 0 || len(d.Items) != 1 || !strings.HasPrefix(d.Items[0].Reason, errSpace.Error()) {
			t.Fatalf("interrupted %+v", d)
		}
		e.call("discard", "1")
		if d := e.disk(); d.Allocated != 0 || d.Pending != 0 {
			t.Fatalf("cleanup below floor %+v", d)
		}
	})
	t.Run("race", func(t *testing.T) {
		e := small(t)
		e.call("add", e.nzb)
		root, err := os.Open(e.root)
		e.must(err)
		defer root.Close()
		state, err := os.Open(e.state)
		e.must(err)
		defer state.Close()
		start, results := make(chan struct{}), make(chan error, 2)
		for id := int64(1); id <= 2; id++ {
			db, err := openDB(e.state)
			e.must(err)
			defer db.Close()
			j := download{db: db, root: root, state: state, id: id, attempt: id, floor: 1 << 20}
			go func() { <-start; results <- j.reserve("checking", 1<<19, 0) }()
		}
		close(start)
		a, b := <-results, <-results
		if a != nil {
			a, b = b, a
		}
		if a != nil || !errors.Is(b, errSpace) || e.disk().Reserved != 3<<19 {
			t.Fatalf("race %v, %v", a, b)
		}
	})
	t.Run("worker", func(t *testing.T) {
		if spaceRetry != 30*time.Second {
			t.Fatal(spaceRetry)
		}
		e := small(t)
		e.call("fetch")
		e.call("add", e.nzb)
		fill := competingWriter(t, filepath.Dir(e.root))
		e.must(fill(1 << 19))
		stop := e.startWorker()
		e.eventually("space wait", func() bool { return strings.HasPrefix(e.job(2).Reason, errSpace.Error()) })
		waited := time.Now()
		e.call("discard", "1")
		e.within(promptly, "cleanup while paused", func() bool { return e.disk().Allocated == 0 })
		// A new higher-priority job must respect the same filesystem pause.
		e.call("add", e.nzb)
		e.call("priority", "3", "1")
		// Now the job fits by a few blocks. Require a margin before resuming.
		e.must(fill((1 << 20) + (48 << 10)))
		e.within(promptly, "space check for job 3", func() bool { return strings.HasPrefix(e.job(3).Reason, errSpace.Error()) || e.nntp.bodies.Load() > 3 })
		if time.Since(waited) < 200*time.Millisecond || e.nntp.bodies.Load() != 3 {
			t.Fatal("retried before sufficient space returned")
		}
		e.must(fill(4 << 20))
		e.within(promptly, "automatic resume", func() bool { return e.job(2).State == "verifying" })
		if n := strings.Count(stop(), ": attempt "); n < 4 || n > 5 {
			t.Fatalf("unexpected retry count %d", n)
		}
	})
	for _, shared := range []bool{false, true} {
		t.Run(fmt.Sprintf("state-shared-%t", shared), func(t *testing.T) {
			base := mount(t, 24)
			root := filepath.Join(t.TempDir(), "work")
			if shared {
				root = filepath.Join(base, "work")
			}
			e := newEnvAt(t, base, root)
			fill := competingWriter(t, base)
			e.must(fill(15 << 20))
			if err := e.try("add", e.nzb); !errors.Is(err, errSpace) || len(e.list("queue")) != 1 {
				t.Fatalf("admitted NZB without WAL headroom: %v", err)
			}
			if err := e.try("fetch"); !errors.Is(err, errSpace) || e.nntp.bodies.Load() != 0 {
				t.Fatalf("fetched with low state space: %v", err)
			}
			e.must(fill((16 << 20) + (512 << 10)))
			if err := e.try("fetch"); !errors.Is(err, errSpace) {
				t.Fatalf("no state resume margin: %v", err)
			}
			e.must(fill(20 << 20))
			if d := e.disk(); d.Shared != shared || d.StateHeadroom != 16<<20 || d.StateAvailable <= d.StateHeadroom {
				t.Fatalf("state report %+v", d)
			}
			large := filepath.Join(t.TempDir(), "large.nzb")
			e.must(os.WriteFile(large, []byte(sample+strings.Repeat(" ", 2<<20)), 0600))
			if err := e.try("add", large); !errors.Is(err, errSpace) {
				t.Fatalf("ignored WAL copy: %v", err)
			}
			if shared {
				db := e.db()
				_, err := db.Exec("UPDATE attempts SET reserved=?", 3<<20)
				e.must(err)
				if err := e.try("add", e.nzb); !errors.Is(err, errSpace) {
					t.Fatalf("spent existing reservation: %v", err)
				}
			}
			e.call("fetch")
			e.call("discard", "1")
		})
	}
}

// The competing writer lives outside the root on the same bounded mount.
func competingWriter(t *testing.T, dir string) func(int64) error {
	t.Helper()
	f, err := os.Create(filepath.Join(dir, "competitor"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return func(leave int64) error {
		if err := f.Truncate(0); err != nil {
			return err
		}
		var fs unix.Statfs_t
		if err := unix.Fstatfs(int(f.Fd()), &fs); err != nil {
			return err
		}
		if fs.Type != unix.TMPFS_MAGIC || fs.Blocks*uint64(fs.Frsize) > 24<<20 {
			return errors.New("expected bounded tmpfs")
		}
		n := int64(fs.Bavail)*fs.Frsize - leave
		if n <= 0 {
			return nil
		}
		return unix.Fallocate(int(f.Fd()), 0, 0, n)
	}
}
