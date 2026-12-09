//go:build tmuxlive

package testsock

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mithro/go-claude-teleport/internal/procx"
)

// recordingTB is a testing.TB whose Errorf is kept instead of failing the
// test: the leak report is what is under test here.
type recordingTB struct {
	testing.TB
	errors []string
	logs   []string
}

func (r *recordingTB) Errorf(format string, a ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, a...))
}

func (r *recordingTB) Logf(format string, a ...any) {
	r.logs = append(r.logs, fmt.Sprintf(format, a...))
	r.TB.Logf(format, a...)
}

// A server whose pid never came back, or that could not be identified,
// is not watched for leaks, and the test's log says so rather than
// staying quiet. The socket is private and has no server on it, so the
// tmux commands the cleanup runs find nothing.
func TestStopTmuxServerLogsWhatItCannotCheck(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	sock := filepath.Join(Dir(t, len("none")), "none")
	for _, c := range []struct {
		server leftover
		want   string
	}{
		{leftover{what: "the tmux server"}, "was never identified"},
		{leftover{pid: os.Getpid(), what: "the tmux server"}, "could not be identified"},
	} {
		r := &recordingTB{TB: t}
		stopTmuxServer(r, sock, c.server)
		if len(r.errors) != 0 {
			t.Errorf("%+v: errors %q", c.server, r.errors)
		}
		if runtime.GOOS == "linux" && (len(r.logs) != 1 || !strings.Contains(r.logs[0], c.want) || !strings.Contains(r.logs[0], "not checked for leaks")) {
			t.Errorf("%+v: logs %q, want one saying %q and not checked for leaks", c.server, r.logs, c.want)
		}
	}
}

// A pane process that ignores the hangup outlives its server. The cleanup
// must say so, naming the test, and must not leave it running.
func TestTmuxServerReportsAndKillsALeftoverPaneProcess(t *testing.T) {
	old := leakWait
	leakWait = time.Second
	defer func() { leakWait = old }()

	var rec *recordingTB
	var pane, server int
	t.Run("leaky", func(t *testing.T) {
		rec = &recordingTB{TB: t}
		sock, _ := TmuxServer(rec)
		ready := filepath.Join(t.TempDir(), "ready")
		out, err := tmuxCmd(sock, "new-session", "-d", "-s", "stubborn", "-P", "-F", "#{pane_pid} #{pid}",
			`trap "" HUP; : > '`+ready+`'; while :; do sleep 1; done`).Output()
		if err != nil {
			t.Fatalf("new-session: %v", err)
		}
		// Not before the trap is set: until then the hangup kills it.
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if _, err := os.Stat(ready); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the pane's shell never started")
			}
		}
		f := strings.Fields(string(out))
		if len(f) != 2 {
			t.Fatalf("new-session printed %q", out)
		}
		pane, _ = strconv.Atoi(f[0])
		server, _ = strconv.Atoi(f[1])
	})
	if t.Failed() || t.Skipped() {
		return
	}
	if len(rec.errors) != 1 || !strings.Contains(rec.errors[0], "a pane's process (pid "+strconv.Itoa(pane)+")") ||
		!strings.Contains(rec.errors[0], t.Name()+"/leaky") || !strings.Contains(rec.errors[0], "still running") {
		t.Errorf("cleanup reported %q, want one report of pane process %d naming the test", rec.errors, pane)
	}
	deadline := time.Now().Add(10 * time.Second)
	for _, pid := range []int{pane, server} {
		for {
			st, err := procx.ProcState("/proc", pid)
			if err != nil || st == 'Z' {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("pid %d is still running after the cleanup", pid)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}
