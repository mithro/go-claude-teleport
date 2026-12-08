package testsock

import (
	"fmt"
	"os"
	"strings"
	"testing"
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
// The returned function removes that directory.
func HideTmux() (restore func()) {
	os.Unsetenv("TMUX")
	os.Unsetenv("TMUX_PANE")
	dir, err := os.MkdirTemp("", "ct-no-tmux-")
	if err != nil {
		panic(fmt.Sprintf("testsock: a private TMUX_TMPDIR: %v", err))
	}
	os.Setenv("TMUX_TMPDIR", dir)
	return func() { os.RemoveAll(dir) }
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

// ownPath reports whether p is under a directory tests make things in: the
// temp directory, or one of Dir's short bases, and never /tmp/tmux-<uid>.
func ownPath(p string) bool {
	if strings.HasPrefix(p, fmt.Sprintf("/tmp/tmux-%d", os.Getuid())) {
		return false
	}
	roots := append(bases(), os.TempDir())
	if d := os.Getenv("GOTMPDIR"); d != "" {
		roots = append(roots, d)
	}
	for _, root := range roots {
		if strings.HasPrefix(p, strings.TrimRight(root, "/")+"/") {
			return true
		}
	}
	return false
}
