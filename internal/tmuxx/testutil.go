//go:build tmuxlive

// Copied from github.com/mithro/go-tmux-saver internal/tmuxctl
// (Apache-2.0, same author). Keep in sync by hand; do not import.

package tmuxx

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mithro/go-claude-teleport/internal/testsock"
)

// StartTestServer starts a throwaway tmux server (session "default",
// window "h") and returns its socket's path and the directory it is in.
// Skips if tmux is not installed.
//
// The server is private to the test. Its socket is the only thing in a
// directory made for it (testsock.Dir: short enough to bind a unix socket
// in, whatever $TMPDIR and the test's name are), and every tmux command
// here names that socket with -S. $TMUX_TMPDIR is pointed at the same
// directory for the length of the test, so a tmux started without -S by
// anything the test runs cannot reach the developer's own server either.
// -f /dev/null keeps the developer's ~/.tmux.conf (hooks, continuum) out.
//
// When the test ends the server is killed, and the test fails if the
// server, or a process it started in a pane, is still there afterwards.
func StartTestServer(t testing.TB) (socketPath, socketDir string) {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	name := "claude-teleport-test-" + strconv.Itoa(os.Getpid())
	socketDir = testsock.Dir(t, len(name))
	socketPath = filepath.Join(socketDir, name)
	t.Setenv("TMUX_TMPDIR", socketDir)
	if out, err := exec.Command("tmux", "-S", socketPath, "-f", "/dev/null", "new-session", "-d", "-s", "default", "-n", "h", "tail -f /dev/null").CombinedOutput(); err != nil {
		t.Fatalf("start tmux: %v: %s", err, out)
	}
	// Registered before anything else can fail: a started server is killed.
	var server int
	t.Cleanup(func() { stopTestServer(t, socketPath, server) })
	out, err := exec.Command("tmux", "-S", socketPath, "display-message", "-p", "#{pid}").Output()
	if err != nil {
		t.Fatalf("ask the test tmux server for its pid: %v", err)
	}
	if server, err = strconv.Atoi(strings.TrimSpace(string(out))); err != nil || server <= 1 {
		t.Fatalf("test tmux server pid = %q (%v)", out, err)
	}
	return socketPath, socketDir
}

// stopTestServer kills the server on socketPath and waits for it, and for
// the process tmux started in each of its panes, to be gone.
func stopTestServer(t testing.TB, socketPath string, server int) {
	t.Helper()
	pids := map[int]string{}
	if server > 1 {
		pids[server] = "the tmux server"
	}
	// No pane left to list is fine: the test may have killed the server.
	if out, err := exec.Command("tmux", "-S", socketPath, "list-panes", "-a", "-F", "#{pane_pid}").Output(); err == nil {
		for _, f := range strings.Fields(string(out)) {
			if pid, err := strconv.Atoi(f); err == nil && pid > 1 {
				pids[pid] = "a pane's process"
			}
		}
	}
	exec.Command("tmux", "-S", socketPath, "kill-server").Run()
	deadline := time.Now().Add(15 * time.Second)
	for len(pids) > 0 {
		for pid := range pids {
			if !processExists(pid) {
				delete(pids, pid)
			}
		}
		if len(pids) == 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	for pid, what := range pids {
		t.Errorf("%s (pid %d) of the test tmux server on %s is still running", what, pid, socketPath)
	}
	// tmux leaves its socket file behind when it exits.
	if err := os.Remove(socketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Errorf("remove the test tmux server's socket: %v", err)
	}
}

// processExists reports whether pid is a live process (a zombie is not).
func processExists(pid int) bool {
	if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
		return false
	}
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	// "<pid> (<comm>) <state> ...": comm may itself contain ") ".
	if i := strings.LastIndex(string(stat), ") "); i >= 0 && i+2 < len(stat) {
		return stat[i+2] != 'Z'
	}
	return true
}
