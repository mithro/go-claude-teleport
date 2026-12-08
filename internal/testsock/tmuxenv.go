package testsock

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Main runs a package's tests with the developer's own tmux servers out of
// reach, and returns the exit code. Every package whose tests can probe,
// attach to or start tmux, or start a program that does, has
//
//	func TestMain(m *testing.M) { os.Exit(testsock.Main(m)) }
//
// so that a test added later is safe without having to think of it.
func Main(m *testing.M) int {
	restore := HideTmux()
	defer restore()
	return m.Run()
}

// noTmuxPrefix names the empty directories HideTmux makes.
const noTmuxPrefix = "ct-no-tmux-"

// HideTmux takes the developer's tmux out of this process's environment,
// and so out of every child's that inherits it:
//
//   - $TMUX and $TMUX_PANE are unset. They name the server and pane the
//     tests were started from, and code that honours them (this tool's own
//     discovery, test/fakeclaude) would go and ask that server.
//   - $TMUX_TMPDIR is pointed at a new, empty directory. Unset, tmux and
//     this tool both look for servers in /tmp/tmux-<uid>, which is where
//     the developer's are.
//
// The directory is made under $XDG_RUNTIME_DIR, else /run/user/<uid> (the
// bases Dir falls back to), and only when neither can be written to under
// the temp directory, which is /tmp where $TMPDIR is unset. The returned
// function removes it. A test binary that is killed cannot, so each call
// also removes what such runs left behind in the directory it uses: this
// user's empty ct-no-tmux-* directories more than a day old, with rmdir,
// which removes nothing that has anything in it.
func HideTmux() (restore func()) {
	os.Unsetenv("TMUX")
	os.Unsetenv("TMUX_PANE")
	var dir string
	var errs []string
	for _, base := range append(bases(), os.TempDir()) {
		removeStaleNoTmux(base, time.Now())
		d, err := os.MkdirTemp(base, noTmuxPrefix)
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		dir = d
		break
	}
	if dir == "" {
		panic("testsock: a private TMUX_TMPDIR: " + strings.Join(errs, "; "))
	}
	own(dir)
	os.Setenv("TMUX_TMPDIR", dir)
	return func() {
		os.RemoveAll(dir)
		disown(dir)
	}
}

// removeStaleNoTmux removes this user's empty ct-no-tmux-* directories in
// base that were last changed more than a day before now.
func removeStaleNoTmux(base string, now time.Time) {
	entries, err := os.ReadDir(base)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), noTmuxPrefix) {
			continue
		}
		info, err := e.Info()
		if err != nil || now.Sub(info.ModTime()) < 24*time.Hour {
			continue
		}
		if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() {
			continue
		}
		syscall.Rmdir(filepath.Join(base, e.Name())) // fails, harmlessly, on anything not empty
	}
}

// The directories this test binary made for sockets and for TMUX_TMPDIR.
var (
	ownedMu sync.Mutex
	owned   = map[string]bool{}
)

func own(dir string) {
	ownedMu.Lock()
	owned[filepath.Clean(dir)] = true
	ownedMu.Unlock()
}

func disown(dir string) {
	ownedMu.Lock()
	delete(owned, filepath.Clean(dir))
	ownedMu.Unlock()
}

// TmuxHidden reports what in env (KEY=VALUE strings) would let tmux
// discovery leave the tests' own directories: nil when nothing would.
func TmuxHidden(env []string) error {
	var tmpdir string
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		switch k {
		case "TMUX": // "<socket path>,<server pid>,<session>"
			if v != "" && !ownPath(strings.SplitN(v, ",", 2)[0]) {
				return fmt.Errorf("$TMUX is %q: it names a tmux server no test started", v)
			}
		case "TMUX_TMPDIR":
			tmpdir = v
		}
	}
	if tmpdir == "" {
		return fmt.Errorf("$TMUX_TMPDIR is not set, so tmux discovery looks in /tmp/tmux-%d, where the developer's own servers are", os.Getuid())
	}
	if !ownPath(tmpdir) {
		return fmt.Errorf("$TMUX_TMPDIR is %q, which is not a directory a test made", tmpdir)
	}
	return nil
}

// ownPath reports whether p is, or is inside, a directory this test binary
// made: one of this package's (Dir, TmuxServer, HideTmux), or a test's
// t.TempDir(). Being somewhere under $XDG_RUNTIME_DIR or the temp directory
// is not enough: a developer may keep their real servers there, as
// TMUX_TMPDIR=$XDG_RUNTIME_DIR does.
func ownPath(p string) bool {
	p = filepath.Clean(p)
	ownedMu.Lock()
	for dir := range owned {
		if p == dir || strings.HasPrefix(p, dir+"/") {
			ownedMu.Unlock()
			return true
		}
	}
	ownedMu.Unlock()
	// t.TempDir() is <temp root>/<test name><digits>/<nnn>, and a test's
	// name starts with one of these.
	roots := []string{os.TempDir()}
	if d := os.Getenv("GOTMPDIR"); d != "" {
		roots = append(roots, d)
	}
	for _, root := range roots {
		rest, ok := strings.CutPrefix(p, strings.TrimRight(filepath.Clean(root), "/")+"/")
		if !ok {
			continue
		}
		first, _, _ := strings.Cut(rest, "/")
		for _, kind := range []string{"Test", "Benchmark", "Fuzz", "Example"} {
			if strings.HasPrefix(first, kind) {
				return true
			}
		}
	}
	return false
}
