package testsock

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mithro/go-claude-teleport/internal/procx"
)

// TmuxServer starts a throwaway tmux server (session "default", window
// "h") and returns its socket's path and the directory it is in. It skips
// the test if tmux is not installed.
//
// The server is private to the test:
//
//   - Its socket is where a real tmux would put it, $TMUX_TMPDIR/tmux-<uid>/,
//     under a directory made for this test (Dir: short enough to bind a
//     unix socket in, whatever $TMPDIR and the test's name are), and every
//     tmux command here names that socket with -S.
//   - For the length of the test $TMUX_TMPDIR is that directory and $TMUX
//     and $TMUX_PANE are empty, so neither a tmux started without -S nor
//     code that follows $TMUX can reach the developer's own server, and the
//     server's global environment, which its panes inherit, names none.
//   - -f /dev/null keeps the developer's ~/.tmux.conf (hooks, continuum) out.
//
// When the test ends the server is killed. If the server, or the process
// it started in one of its panes, is still running 15 seconds later, the
// test fails and that process is killed.
func TmuxServer(t testing.TB) (socketPath, socketDir string) {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	sub := fmt.Sprintf("tmux-%d", os.Getuid())
	name := "claude-teleport-test-" + strconv.Itoa(os.Getpid())
	base := Dir(t, len(sub)+1+len(name))
	socketDir = filepath.Join(base, sub)
	if err := os.Mkdir(socketDir, 0o700); err != nil {
		t.Fatal(err)
	}
	socketPath = filepath.Join(socketDir, name)
	t.Setenv("TMUX_TMPDIR", base)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	if out, err := tmuxCmd(socketPath, "-f", "/dev/null", "new-session", "-d", "-s", "default", "-n", "h", "tail -f /dev/null").CombinedOutput(); err != nil {
		t.Fatalf("start tmux: %v: %s", err, out)
	}
	// Registered before anything else can fail: a started server is killed.
	var server int
	t.Cleanup(func() { stopTmuxServer(t, socketPath, server) })
	out, err := tmuxCmd(socketPath, "display-message", "-p", "#{pid}").Output()
	if err != nil {
		t.Fatalf("ask the test tmux server for its pid: %v", err)
	}
	if server, err = strconv.Atoi(strings.TrimSpace(string(out))); err != nil || server <= 1 {
		t.Fatalf("test tmux server pid = %q (%v)", out, err)
	}
	return socketPath, socketDir
}

// tmuxCmd is a tmux command on socketPath whose environment has no $TMUX
// or $TMUX_PANE in it at all.
func tmuxCmd(socketPath string, args ...string) *exec.Cmd {
	cmd := exec.Command("tmux", append([]string{"-S", socketPath}, args...)...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "TMUX=") && !strings.HasPrefix(kv, "TMUX_PANE=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	return cmd
}

// leftover is a process the test's server started, or the server itself.
type leftover struct {
	what  string
	start string // procx.StartTime when listed: the pid alone can be reused
}

// leakWait is how long a killed server and its panes' processes get to go
// away before they are reported and killed.
var leakWait = 15 * time.Second

// stopTmuxServer kills the server on socketPath and waits for it, and for
// the process tmux started in each of its panes, to be gone.
func stopTmuxServer(t testing.TB, socketPath string, server int) {
	t.Helper()
	checked := runtime.GOOS == "linux"
	pids := map[int]leftover{}
	note := func(pid int, what string) {
		if start, err := procx.StartTime("/proc", pid); err == nil {
			pids[pid] = leftover{what, start}
		}
	}
	if checked {
		if server > 1 {
			note(server, "the tmux server")
		}
		// No pane left to list is fine: the test may have killed the server.
		if out, err := tmuxCmd(socketPath, "list-panes", "-a", "-F", "#{pane_pid}").Output(); err == nil {
			for _, f := range strings.Fields(string(out)) {
				if pid, err := strconv.Atoi(f); err == nil && pid > 1 {
					note(pid, "a pane's process")
				}
			}
		}
	} else {
		t.Logf("%s: whether the test tmux server left processes behind is not checked on %s", t.Name(), runtime.GOOS)
	}
	tmuxCmd(socketPath, "kill-server").Run()
	// Still ours: the same pid with the same start time.
	alive := func(pid int) bool {
		start, err := procx.StartTime("/proc", pid)
		return err == nil && start == pids[pid].start && !zombie(pid)
	}
	deadline := time.Now().Add(leakWait)
	for len(pids) > 0 {
		for pid := range pids {
			if !alive(pid) {
				delete(pids, pid)
			}
		}
		if len(pids) == 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	for pid, l := range pids {
		t.Errorf("%s: %s (pid %d) of the test tmux server on %s was still running %s after kill-server; killing it", t.Name(), l.what, pid, socketPath, leakWait)
		if alive(pid) {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	// tmux leaves its socket file behind when it exits.
	if err := os.Remove(socketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s: remove the test tmux server's socket: %v", t.Name(), err)
	}
}

// zombie reports whether pid has exited and only awaits its parent.
func zombie(pid int) bool {
	st, err := procx.ProcState("/proc", pid)
	return err == nil && st == 'Z'
}
