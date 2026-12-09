package testsock

import (
	"fmt"
	"io"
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
//
// A test binary started by another one (a test that runs itself again, as
// a child to kill) inherits the parent's directory in $TMUX_TMPDIR and
// keeps it rather than making one of its own, which it would leave behind
// when it is killed. The parent removes it.
func HideTmux() (restore func()) {
	os.Unsetenv("TMUX")
	os.Unsetenv("TMUX_PANE")
	if d := inheritedNoTmux(); d != "" {
		if ownPath(d) {
			return func() {}
		}
		own(d)
		return func() { disown(d) }
	}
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

// inheritedNoTmux is $TMUX_TMPDIR when it is a directory HideTmux made in
// another process: named ct-no-tmux-*, directly in one of the places
// HideTmux makes them, a real directory (not a link) of this user's with
// mode 0700, and empty. HideTmux never puts anything in it, so one that
// has anything in it (a tmux-<uid> with a server's socket) is not taken on
// its name: it is replaced. Otherwise "".
func inheritedNoTmux() string {
	d := os.Getenv("TMUX_TMPDIR")
	if d == "" || !filepath.IsAbs(d) || !strings.HasPrefix(filepath.Base(d), noTmuxPrefix) {
		return ""
	}
	d = filepath.Clean(d)
	inBase := false
	for _, base := range append(bases(), filepath.Clean(os.TempDir())) {
		if filepath.Dir(d) == base {
			inBase = true
		}
	}
	info, err := os.Lstat(d)
	if !inBase || err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		return ""
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() {
		return ""
	}
	f, err := os.Open(d)
	if err != nil {
		return ""
	}
	defer f.Close()
	if _, err := f.Readdirnames(1); err != io.EOF {
		return ""
	}
	return d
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

// The directories this test binary made for sockets and for TMUX_TMPDIR,
// keyed by the path each was registered under and holding that path with
// its symlinks resolved, as it was when it was registered.
var (
	ownedMu sync.Mutex
	owned   = map[string]string{}
)

func own(dir string) {
	ownedMu.Lock()
	owned[filepath.Clean(dir)] = resolve(dir)
	ownedMu.Unlock()
}

func disown(dir string) {
	ownedMu.Lock()
	delete(owned, filepath.Clean(dir))
	ownedMu.Unlock()
}

// TempDir is t.TempDir(), registered as a directory this test made until
// the test ends, so that it, or a path inside it, may be a $TMUX_TMPDIR or
// the socket in a $TMUX that TmuxHidden accepts. A plain t.TempDir() is
// not accepted: the testing package does not say which directories it
// made, and one cannot be told from another program's by its name.
func TempDir(t testing.TB) string {
	t.Helper()
	dir := t.TempDir()
	Own(t, dir)
	return dir
}

// Own registers dir, which the test made itself and in which no tmux
// server other than its own can be listening, as the test's own until the
// test ends. It is for a directory made other than with TempDir or Dir.
func Own(t testing.TB, dir string) {
	t.Helper()
	if !filepath.IsAbs(dir) {
		t.Fatalf("testsock.Own(%q): not an absolute path", dir)
	}
	own(dir)
	t.Cleanup(func() { disown(dir) })
}

// resolve is p, made absolute, with the symlinks in the longest part of it
// that exists resolved and the rest, which does not exist yet, appended as
// it is.
func resolve(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	p = filepath.Clean(p)
	var rest []string
	for {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(append([]string{r}, rest...)...)
		}
		parent := filepath.Dir(p)
		if parent == p {
			return filepath.Join(append([]string{p}, rest...)...)
		}
		rest = append([]string{filepath.Base(p)}, rest...)
		p = parent
	}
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
		return fmt.Errorf("$TMUX_TMPDIR is %q, which is not a directory registered as a test's own (testsock.TempDir, Own or Dir)", tmpdir)
	}
	return nil
}

// ownPath reports whether p is, or is inside, a directory this test binary
// made and registered: one of this package's (Dir, TmuxServer, HideTmux),
// or one a test registered with TempDir or Own. Symlinks are resolved
// first, on both sides, so a link inside such a directory that leads out of
// it does not count. Being somewhere under $XDG_RUNTIME_DIR or the temp
// directory is not enough: a developer may keep their real servers there,
// as TMUX_TMPDIR=$XDG_RUNTIME_DIR does, and another test binary's
// t.TempDir() is there too.
//
// A path with a ".." in it is refused outright. resolve cleans the path
// before it resolves links, so <dir>/link/.. would count as <dir> on paper
// while the kernel follows link first and then goes up from wherever it
// leads.
func ownPath(p string) bool {
	for _, c := range strings.Split(p, "/") {
		if c == ".." {
			return false
		}
	}
	p = resolve(p)
	ownedMu.Lock()
	defer ownedMu.Unlock()
	for _, dir := range owned {
		if p == dir || strings.HasPrefix(p, dir+"/") {
			return true
		}
	}
	return false
}
