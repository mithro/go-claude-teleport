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
//   - The server is started without $DBUS_SESSION_BUS_ADDRESS and
//     $XDG_RUNTIME_DIR, so it does not connect to the developer's D-Bus
//     session bus (withoutUserBus). Its panes have neither variable.
//
// When the test ends the server is killed. If the server, or the process
// it started in one of its panes, is still running 15 seconds later, the
// test fails and that process is killed. A process whose start time could
// not be read (or a server whose pid never came back) is not checked, and
// the test's log says so.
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
	start := tmuxCmd(socketPath, "-f", "/dev/null", "new-session", "-d", "-s", "default", "-n", "h", "tail -f /dev/null")
	start.Env = withoutUserBus(start.Env)
	if out, err := start.CombinedOutput(); err != nil {
		t.Fatalf("start tmux: %v: %s", err, out)
	}
	// Registered before anything else can fail: a started server is killed.
	server := leftover{what: "the tmux server"} // no pid until display-message answers
	t.Cleanup(func() { stopTmuxServer(t, socketPath, server) })
	out, err := tmuxCmd(socketPath, "display-message", "-p", "#{pid}").Output()
	if err != nil {
		t.Fatalf("ask the test tmux server for its pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 1 {
		t.Fatalf("test tmux server pid = %q (%v)", out, err)
	}
	// Its start time is read now, while the server has just answered and
	// the pid is certainly its own. Read at cleanup, it could be that of a
	// stranger the pid was reused for after the server died mid-test, and
	// the stranger is what would then be watched, reported and killed.
	server = identify(pid, "the tmux server", startTime)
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

// withoutUserBus is env without what leads to the developer's D-Bus session
// bus. A tmux built with systemd support asks the user's systemd, over that
// bus, for a scope for each pane it starts, so the server would otherwise
// connect to /run/user/<uid>/bus. libsystemd finds the bus through
// $DBUS_SESSION_BUS_ADDRESS, else $XDG_RUNTIME_DIR/bus; with neither it
// gives up, and tmux carries on without a scope. Only the command that
// starts the server needs this: the server keeps the environment of the
// client that started it, and no later client talks to the bus. The panes
// therefore have no $XDG_RUNTIME_DIR either.
func withoutUserBus(env []string) []string {
	var out []string
	for _, kv := range env {
		if !strings.HasPrefix(kv, "DBUS_SESSION_BUS_ADDRESS=") && !strings.HasPrefix(kv, "XDG_RUNTIME_DIR=") {
			out = append(out, kv)
		}
	}
	return out
}

// leftover is a process the test's server started, or the server itself.
// A pid alone can be reused; a pid with its start time cannot.
type leftover struct {
	pid   int
	what  string
	start string // "" when it could not be read: then never waited for or killed
}

// startTime is procx.StartTime on the real /proc.
func startTime(pid int) (string, error) { return procx.StartTime("/proc", pid) }

// identify records pid's start time as it is now.
func identify(pid int, what string, startTime func(int) (string, error)) leftover {
	l := leftover{pid: pid, what: what}
	if s, err := startTime(pid); err == nil {
		l.start = s
	}
	return l
}

// running reports whether l is still the process that was identified: the
// same pid with the same start time, and not a zombie. A pid whose start
// time was never read, cannot be read now, or has changed (the pid went to
// another process) is gone as far as this package is concerned.
func (l leftover) running(startTime func(int) (string, error), zombie func(int) bool) bool {
	if l.pid <= 1 || l.start == "" {
		return false
	}
	s, err := startTime(l.pid)
	return err == nil && s == l.start && !zombie(l.pid)
}

// leakWait is how long a killed server and its panes' processes get to go
// away before they are reported and killed.
var leakWait = 15 * time.Second

// reap waits up to wait for every one of procs to be gone, then kills
// those that are not and returns them. Nothing is ever killed that
// running does not say is still the identified process.
func reap(procs []leftover, wait time.Duration, startTime func(int) (string, error), zombie func(int) bool, kill func(int)) (killed []leftover) {
	deadline := time.Now().Add(wait)
	for {
		var left []leftover
		for _, l := range procs {
			if l.running(startTime, zombie) {
				left = append(left, l)
			}
		}
		procs = left
		if len(procs) == 0 || !time.Now().Before(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, l := range procs {
		if l.running(startTime, zombie) {
			kill(l.pid)
			killed = append(killed, l)
		}
	}
	return killed
}

// stopTmuxServer kills the server on socketPath and waits for it, and for
// the process tmux started in each of its panes, to be gone.
func stopTmuxServer(t testing.TB, socketPath string, server leftover) {
	t.Helper()
	var procs []leftover
	if runtime.GOOS == "linux" {
		procs = append(procs, server)
		// The server has just answered, so these pids are its panes' now.
		// No pane left to list is fine: the test may have killed the server.
		if out, err := tmuxCmd(socketPath, "list-panes", "-a", "-F", "#{pane_pid}").Output(); err == nil {
			for _, f := range strings.Fields(string(out)) {
				if pid, err := strconv.Atoi(f); err == nil && pid > 1 {
					procs = append(procs, identify(pid, "a pane's process", startTime))
				}
			}
		}
	} else {
		t.Logf("%s: whether the test tmux server left processes behind is not checked on %s", t.Name(), runtime.GOOS)
	}
	for _, l := range procs {
		switch {
		case l.pid <= 1:
			// TmuxServer failed before display-message gave the server's pid.
			t.Logf("%s: %s on %s was never identified, so it is not checked for leaks", t.Name(), l.what, socketPath)
		case l.start == "":
			t.Logf("%s: %s (pid %d) on %s could not be identified (no start time), so it is not checked for leaks", t.Name(), l.what, l.pid, socketPath)
		}
	}
	tmuxCmd(socketPath, "kill-server").Run()
	for _, l := range reap(procs, leakWait, startTime, zombie, func(pid int) { syscall.Kill(pid, syscall.SIGKILL) }) {
		t.Errorf("%s: %s (pid %d) of the test tmux server on %s was still running %s after kill-server; killed", t.Name(), l.what, l.pid, socketPath, leakWait)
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
