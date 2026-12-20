package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func findTool(names ...string) string {
	for _, name := range names {
		if name == "7z" || name == "7za" {
			// Several distributions wrap the native executable in /bin/sh.
			for _, dir := range []string{"/usr/lib/7zip", "/usr/lib/p7zip", "/usr/libexec/p7zip"} {
				if f, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
					return f
				}
			}
		}
		if f, err := exec.LookPath(name); err == nil {
			if name == "7z" || name == "7za" || name == "7zz" {
				file, err := os.Open(f)
				if err != nil {
					continue
				}
				var magic [4]byte
				_, err = io.ReadFull(file, magic[:])
				file.Close()
				if err != nil || string(magic[:]) != "\x7fELF" {
					continue
				}
			}
			return f
		}
	}
	return ""
}

func toolProblems() []string {
	var problems []string
	for _, names := range [][]string{{"bwrap"}, {"ionice"}, {"nice"}, {"par2cmdline-turbo", "par2", "par2cmdline"}, {"unrar"}, {"7zz", "7za", "7z"}} {
		if findTool(names...) == "" {
			if names[0] == "bwrap" {
				problems = append(problems, "install bubblewrap (bwrap)")
				continue
			}
			problems = append(problems, "install "+strings.Join(names, " or "))
		}
	}
	return problems
}

const writebackChunk = 16 << 20

type limitedOutput struct {
	w       io.Writer
	left    int64
	written int64
	synced  int64
	err     error
	// timing, when set, receives the time spent writing and flushing.
	timing *extractTiming
}

func (o *limitedOutput) Write(data []byte) (int, error) {
	if int64(len(data)) > o.left {
		o.err = failure{"tool output exceeds declared limit"}
		return 0, o.err
	}
	at := time.Now()
	n, err := o.w.Write(data)
	if o.timing != nil {
		o.timing.write += time.Since(at)
	}
	o.left -= int64(n)
	o.written += int64(n)
	if f, ok := o.w.(*os.File); ok && err == nil {
		if o.written-o.synced >= writebackChunk {
			at = time.Now()
			_ = unix.SyncFileRange(int(f.Fd()), o.synced, o.written-o.synced, unix.SYNC_FILE_RANGE_WRITE)
			if o.timing != nil {
				o.timing.syncRange += time.Since(at)
			}
			o.synced = o.written
		}
		err = failpoint("extracting-member")
	}
	o.err = err
	return n, err
}

// Only selected open input files cross the sandbox boundary. The archive
// tools have no writable output directory. Passwords travel over stdin.
func (p *processing) tool(binary string, args []string, files []payload, input string, output io.Writer, scratch int64) (*os.File, int, error) {
	if binary == "" {
		return nil, -1, errors.New("post-processing tool missing, check installed par2, unrar and 7zip")
	}
	opts := []string{"--die-with-parent", "--unshare-all", "--unshare-user", "--disable-userns", "--new-session",
		"--clearenv", "--setenv", "LANG", "C.UTF-8", "--ro-bind", "/usr/lib", "/usr/lib", "--ro-bind-try", "/usr/lib64", "/usr/lib64",
		"--ro-bind-try", "/lib", "/lib", "--ro-bind-try", "/lib64", "/lib64", "--proc", "/proc",
		"--ro-bind", binary, binary, "--chdir", "/work"}
	var fds []*os.File
	var recv, send *os.File
	if scratch > 0 {
		// The repair helper passes back a descriptor to its bounded, private
		// tmpfs. Even SIGKILL leaves no writable scratch tree on the host.
		pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			return nil, -1, err
		}
		recv, send = os.NewFile(uintptr(pair[0]), "recv"), os.NewFile(uintptr(pair[1]), "send")
		defer recv.Close()
		defer send.Close()
		self, err := os.Executable()
		if err != nil {
			return nil, -1, err
		}
		opts = append(opts, "--size", strconv.FormatInt(scratch, 10), "--tmpfs", "/work", "--ro-bind", self, "/repair")
		args = append([]string{binary}, args...)
		binary = "/repair"
		output = send
	} else {
		opts = append(opts, "--dir", "/work")
	}
	for _, f := range files {
		opts = append(opts, "--ro-bind-fd", strconv.Itoa(3+len(fds)), "/work/"+f.name)
		fds = append(fds, f.file)
	}
	opts = append(opts, "--remount-ro", "/", "--", binary)
	opts = append(opts, args...)
	ctx, cancel := context.WithTimeout(p.ctx, 2*time.Hour)
	defer cancel()
	bw, nice := findTool("bwrap"), findTool("nice")
	if bw == "" || nice == "" || findTool("ionice") == "" {
		return nil, -1, errors.New("install bubblewrap, nice and ionice for isolated processing")
	}
	cmd := exec.CommandContext(ctx, "ionice", append([]string{"-c3", nice, "-n", "10", bw}, opts...)...)
	cmd.Env = []string{"LANG=C", "PATH=/usr/bin:/bin"}
	cmd.ExtraFiles = fds
	cmd.Stdin = strings.NewReader(input)
	var pipe io.ReadCloser
	var streamOut *limitedOutput
	if o, ok := output.(*limitedOutput); ok {
		if _, isFile := o.w.(*os.File); isFile {
			streamOut = o
		}
	}
	if streamOut != nil {
		var err error
		if pipe, err = cmd.StdoutPipe(); err != nil {
			return nil, -1, err
		}
		if f, ok := pipe.(*os.File); ok {
			_, _ = unix.FcntlInt(f.Fd(), unix.F_SETPIPE_SZ, 1<<20)
		}
	} else {
		cmd.Stdout = output
	}
	var diagnostic bytes.Buffer
	cmd.Stderr = &limitedOutput{w: &diagnostic, left: 64 << 10}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return unix.Kill(-cmd.Process.Pid, unix.SIGKILL) }
	cmd.WaitDelay = 3 * time.Second
	started := time.Now()
	if err := cmd.Start(); err != nil {
		return nil, -1, err
	}
	var copyDone chan struct{}
	if pipe != nil {
		copyDone = make(chan struct{})
		go func() {
			defer close(copyDone)
			var src io.Reader = pipe
			if streamOut.timing != nil {
				src = &timedReader{r: pipe, since: started, t: streamOut.timing}
			}
			buf := make([]byte, 256<<10)
			if _, err := io.CopyBuffer(streamOut, src, buf); err != nil {
				cmd.Cancel()
			}
		}()
	}
	hook := failpoint("tool-started")
	if hook != nil {
		cmd.Cancel()
	}
	if copyDone != nil {
		<-copyDone
	}
	err := cmd.Wait()
	if hook != nil {
		return nil, -1, hook
	}
	if ctx.Err() != nil {
		return nil, -1, ctx.Err()
	}
	if o, ok := output.(*limitedOutput); ok && o.err != nil {
		return nil, -1, o.err
	}
	if err != nil {
		code := cmd.ProcessState.ExitCode()
		msg := strings.ToLower(diagnostic.String())
		if strings.Contains(msg, "bwrap:") || strings.Contains(msg, "ionice:") || strings.Contains(msg, "nice:") || code < 0 || code >= 125 {
			return nil, -1, errors.New("isolated tool failed to start or was killed, check bubblewrap, user namespaces and memory")
		}
		if strings.Contains(msg, "password") {
			return nil, code, errPassword
		}
		return nil, code, nil
	}
	if recv == nil {
		return nil, 0, nil
	}
	buf := make([]byte, unix.CmsgSpace(4))
	_, n, _, _, err := unix.Recvmsg(int(recv.Fd()), nil, buf, unix.MSG_DONTWAIT|unix.MSG_CMSG_CLOEXEC)
	if err != nil {
		return nil, -1, err
	}
	msgs, err := unix.ParseSocketControlMessage(buf[:n])
	if err != nil || len(msgs) != 1 {
		return nil, -1, errors.New("invalid repair result")
	}
	rights, err := unix.ParseUnixRights(&msgs[0])
	if err != nil || len(rights) != 1 {
		return nil, -1, errors.New("missing repair result")
	}
	return os.NewFile(uintptr(rights[0]), "repair"), 0, nil
}

// Runs inside bubblewrap before par2. Pass the private directory to the
// parent, then replace this process and close the socket before parsing data.
func init() {
	if os.Args[0] != "/repair" || len(os.Args) < 3 {
		return
	}
	fd, err := unix.Open("/work", unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err == nil {
		err = unix.Sendmsg(1, []byte{1}, unix.UnixRights(fd), nil, 0)
	}
	if err == nil {
		err = unix.Dup3(2, 1, 0)
	}
	if err == nil {
		err = unix.Exec(os.Args[1], os.Args[1:], os.Environ())
	}
	fmt.Fprintln(os.Stderr, "repair helper:", err)
	os.Exit(125)
}
