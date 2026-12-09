package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mithro/go-claude-teleport/internal/testsock"
	"github.com/mithro/go-claude-teleport/internal/tmuxx"
)

// TestMain keeps every test of this package away from the developer's own
// tmux servers (testsock.Main hides them from the process environment, and
// hermeticTmuxEnv from the environments the tests hand to Main), and
// removes the build directory buildTeleportExe fills in: the binary is
// cached for the whole test binary, so no single test's t.Cleanup can
// remove it and it would otherwise be left behind in the system temp
// directory by every run (finding A19). PATH is not touched here — the
// callers use t.Setenv, which testing restores.
func TestMain(m *testing.M) {
	tmuxTestEnv = hermeticTmuxEnv
	code := testsock.Main(m)
	if builtTeleportExeDir != "" {
		os.RemoveAll(builtTeleportExeDir)
	}
	os.Exit(code)
}

// hermeticTmuxEnv is what Main and tmuxSocketDir make of env under test
// (see tmuxTestEnv): env with this test binary's private $TMUX_TMPDIR
// unless it names one, and with $TMUX and $TMUX_PANE present and empty
// unless it sets them. It panics if tmux discovery could still leave the
// tests' own directories.
func hermeticTmuxEnv(env []string) []string {
	env = append([]string(nil), env...)
	if envValue(env, "TMUX_TMPDIR") == "" {
		env = append(env, "TMUX_TMPDIR="+os.Getenv("TMUX_TMPDIR"))
	}
	for _, key := range []string{"TMUX", "TMUX_PANE"} {
		if _, set := parseEnv(env)[key]; !set {
			env = append(env, key+"=")
		}
	}
	if err := testsock.TmuxHidden(env); err != nil {
		panic("internal/cli: a test's environment reaches a tmux server it did not start: " + err.Error())
	}
	return env
}

// fakeTmuxDir returns a private $TMUX_TMPDIR and, made under it, the
// directory tmux keeps its sockets in, short enough to bind a socket called
// name there.
func fakeTmuxDir(t *testing.T, name string) (tmuxTmpdir, socketDir string) {
	t.Helper()
	sub := filepath.Base(tmuxx.SocketDir("", os.Getuid()))
	tmuxTmpdir = testsock.Dir(t, len(sub)+1+len(name))
	socketDir = filepath.Join(tmuxTmpdir, sub)
	if err := os.Mkdir(socketDir, 0o700); err != nil {
		t.Fatal(err)
	}
	return tmuxTmpdir, socketDir
}

// The guard itself: an environment without $TMUX_TMPDIR gets the private
// one, and one that names the developer's servers is refused.
func TestTmuxDiscoveryStaysInTheTestsOwnDirectories(t *testing.T) {
	private := os.Getenv("TMUX_TMPDIR")
	if private == "" || os.Getenv("TMUX") != "" || os.Getenv("TMUX_PANE") != "" {
		t.Fatalf("TestMain left TMUX_TMPDIR=%q TMUX=%q TMUX_PANE=%q", private, os.Getenv("TMUX"), os.Getenv("TMUX_PANE"))
	}
	uid := os.Getuid()
	if got, want := tmuxSocketDir([]string{"HOME=/nonexistent"}), tmuxx.SocketDir(private, uid); got != want {
		t.Errorf("tmuxSocketDir with no TMUX_TMPDIR = %q, want %q under the private directory", got, want)
	}
	mine := filepath.Join(testsock.TempDir(t), "x")
	if got, want := tmuxSocketDir([]string{"TMUX_TMPDIR=" + mine}), tmuxx.SocketDir(mine, uid); got != want {
		t.Errorf("tmuxSocketDir = %q, want %q", got, want)
	}
	for _, env := range [][]string{
		{"TMUX_TMPDIR=/tmp"},
		{"TMUX_TMPDIR=" + mine, "TMUX=" + tmuxx.SocketDir("", uid) + "/default,1,0"},
		{"TMUX=/somewhere/else/sock,1,0"},
	} {
		func() {
			defer func() {
				if r := recover(); r == nil {
					t.Errorf("tmuxSocketDir(%q) did not refuse", env)
				} else if s, _ := r.(string); !strings.Contains(s, "did not start") {
					panic(r)
				}
			}()
			tmuxSocketDir(env)
		}()
	}
}
