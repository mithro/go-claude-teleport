package testsock

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOwnPathIsOnlyWhatThisBinaryMade(t *testing.T) {
	mine := TempDir(t)
	uid := os.Getuid()
	// A link from elsewhere into a registered directory leads to it.
	elsewhere := t.TempDir()
	in := filepath.Join(elsewhere, "in")
	if err := os.Symlink(mine, in); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{mine, filepath.Join(mine, "tmux-1000", "default"), filepath.Join(mine, "not", "made", "yet"), in, filepath.Join(in, "tmux-1000", "default")} {
		if !ownPath(p) {
			t.Errorf("ownPath(%q) = false for a path in this test's registered temp directory", p)
		}
	}
	// A link inside a registered directory that leads out of it does not.
	out := filepath.Join(mine, "out")
	if err := os.Symlink("/tmp", out); err != nil {
		t.Fatal(err)
	}
	// Nor does going up from one: the kernel follows up, which leads to
	// elsewhere/sub, and .. from there is elsewhere, not mine. (Joined by
	// hand: filepath.Join would clean the .. away.)
	if err := os.Mkdir(filepath.Join(elsewhere, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(elsewhere, "sub"), filepath.Join(mine, "up")); err != nil {
		t.Fatal(err)
	}
	upAndOut := mine + "/up/.."
	foreign := []string{
		fmt.Sprintf("/tmp/tmux-%d/default", uid),
		"/tmp",
		os.TempDir(),
		filepath.Join(os.TempDir(), fmt.Sprintf("tmux-%d", uid), "default"), // TMUX_TMPDIR=$TMPDIR
		filepath.Join(os.TempDir(), "TMUX-is-not-a-test-name"),
		// Named like a t.TempDir(), but not registered: this binary's own
		// or another's, whose servers are not this test's.
		elsewhere,
		filepath.Join(os.TempDir(), "Testing"),
		filepath.Join(os.TempDir(), "TestOther123", "001", fmt.Sprintf("tmux-%d", uid), "default"),
		out,
		filepath.Join(out, fmt.Sprintf("tmux-%d", uid), "default"),
		upAndOut,
		upAndOut + fmt.Sprintf("/tmux-%d/default", uid),
		mine + "/x/..", // harmless here, but any .. is refused
	}
	// A developer's real servers under TMUX_TMPDIR=$XDG_RUNTIME_DIR.
	for _, base := range bases() {
		foreign = append(foreign, base, filepath.Join(base, fmt.Sprintf("tmux-%d", uid), "default"))
	}
	for _, p := range foreign {
		if ownPath(p) {
			t.Errorf("ownPath(%q) = true: no test made that", p)
		}
	}

	var dir, sub string
	t.Run("x", func(t *testing.T) {
		dir = Dir(t, 4)
		if !ownPath(filepath.Join(dir, "sock")) {
			t.Errorf("ownPath is false inside Dir's %s", dir)
		}
		sub = TempDir(t)
		if !ownPath(sub) {
			t.Errorf("ownPath is false for TempDir's %s", sub)
		}
	})
	// Registration ends with the test that made the directory.
	for _, p := range []string{dir, sub} {
		if ownPath(p) {
			t.Errorf("ownPath(%q) = true after its test ended", p)
		}
	}
}

func TestHideTmux(t *testing.T) {
	// Restored by t.Setenv whatever HideTmux does to them.
	t.Setenv("TMUX", fmt.Sprintf("/tmp/tmux-%d/default,1,0", os.Getuid()))
	t.Setenv("TMUX_PANE", "%1")
	t.Setenv("TMUX_TMPDIR", "")
	restore := HideTmux()
	dir := os.Getenv("TMUX_TMPDIR")
	if _, set := os.LookupEnv("TMUX"); set {
		t.Error("TMUX is still set")
	}
	if _, set := os.LookupEnv("TMUX_PANE"); set {
		t.Error("TMUX_PANE is still set")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("TMUX_TMPDIR = %q: %v, %d entries, want an empty directory", dir, err, len(entries))
	}
	if !strings.HasPrefix(filepath.Base(dir), noTmuxPrefix) || !ownPath(dir) {
		t.Errorf("TMUX_TMPDIR = %q", dir)
	}
	if bs := bases(); len(bs) > 0 {
		if fi, err := os.Stat(bs[0]); err == nil && fi.IsDir() && strings.HasPrefix(dir, os.TempDir()+"/") && !strings.HasPrefix(bs[0], os.TempDir()) {
			// Only wrong if the base was writable; MkdirTemp there is the test.
			if d, err := os.MkdirTemp(bs[0], "ct-test-"); err == nil {
				os.Remove(d)
				t.Errorf("TMUX_TMPDIR = %q under the temp directory although %s is writable", dir, bs[0])
			}
		}
	}
	if err := TmuxHidden(os.Environ()); err != nil {
		t.Errorf("TmuxHidden after HideTmux: %v", err)
	}
	restore()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("%s outlived restore: %v", dir, err)
	}
	if ownPath(dir) {
		t.Errorf("%s still counts as ours after restore", dir)
	}
}

// A test binary run again by one of its tests inherits the parent's
// directory and keeps it: it makes none of its own to leave behind when
// it is killed, and does not remove the parent's.
func TestHideTmuxKeepsAParentsDirectory(t *testing.T) {
	var parent string
	for _, base := range append(bases(), os.TempDir()) {
		if d, err := os.MkdirTemp(base, noTmuxPrefix); err == nil {
			parent = d
			break
		}
	}
	if parent == "" {
		t.Skip("nowhere to make a ct-no-tmux directory")
	}
	t.Cleanup(func() { os.Remove(parent) })
	t.Setenv("TMUX_TMPDIR", parent)
	restore := HideTmux()
	if got := os.Getenv("TMUX_TMPDIR"); got != parent {
		t.Errorf("TMUX_TMPDIR = %q, want the inherited %q", got, parent)
	}
	if !ownPath(parent) {
		t.Errorf("the inherited %s is not counted as this binary's", parent)
	}
	restore()
	if _, err := os.Stat(parent); err != nil {
		t.Errorf("restore removed the parent's directory: %v", err)
	}
	if ownPath(parent) {
		t.Errorf("%s still counts as ours after restore", parent)
	}

	// Anything else in $TMUX_TMPDIR is replaced.
	for _, other := range []string{TempDir(t), filepath.Join(t.TempDir(), noTmuxPrefix+"x"), "/tmp"} {
		os.Mkdir(other, 0o700)
		t.Setenv("TMUX_TMPDIR", other)
		restore := HideTmux()
		if got := os.Getenv("TMUX_TMPDIR"); got == other || !strings.HasPrefix(filepath.Base(got), noTmuxPrefix) {
			t.Errorf("with TMUX_TMPDIR=%s, HideTmux left %q", other, got)
		}
		restore()
	}
}

// A ct-no-tmux-* directory with anything in it was not made by HideTmux,
// whatever its name says: it may hold a tmux server, which must not
// become reachable by inheriting the directory. It is replaced.
func TestHideTmuxReplacesAnInheritedDirectoryThatIsNotEmpty(t *testing.T) {
	uid := os.Getuid()
	for _, fill := range []string{"socket", "file"} {
		t.Run(fill, func(t *testing.T) {
			var parent string
			for _, base := range append(bases(), os.TempDir()) {
				if d, err := os.MkdirTemp(base, noTmuxPrefix); err == nil {
					parent = d
					break
				}
			}
			if parent == "" {
				t.Skip("nowhere to make a ct-no-tmux directory")
			}
			t.Cleanup(func() { os.RemoveAll(parent) })
			sock := filepath.Join(parent, fmt.Sprintf("tmux-%d", uid), "default")
			if err := os.Mkdir(filepath.Dir(sock), 0o700); err != nil {
				t.Fatal(err)
			}
			if fill == "socket" {
				ln, err := net.Listen("unix", sock)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { ln.Close() })
			} else if err := os.WriteFile(sock, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("TMUX_TMPDIR", parent)
			restore := HideTmux()
			defer restore()
			got := os.Getenv("TMUX_TMPDIR")
			if got == parent || !strings.HasPrefix(filepath.Base(got), noTmuxPrefix) {
				t.Errorf("TMUX_TMPDIR = %q: the non-empty %s was kept", got, parent)
			}
			if ownPath(sock) {
				t.Errorf("ownPath(%q) = true", sock)
			}
			if err := TmuxHidden([]string{"TMUX_TMPDIR=" + got, "TMUX=" + sock + ",1,0"}); err == nil {
				t.Errorf("TmuxHidden accepted TMUX=%s", sock)
			}
		})
	}
}

func TestTmuxHiddenRefusals(t *testing.T) {
	mine := TempDir(t)
	uid := os.Getuid()
	for _, c := range []struct {
		env  []string
		want string // "" = hidden
	}{
		{[]string{"TMUX_TMPDIR=" + mine}, ""},
		{[]string{"TMUX_TMPDIR=" + mine, "TMUX=", "TMUX_PANE="}, ""},
		{[]string{"TMUX_TMPDIR=" + mine, "TMUX=" + mine + "/tmux-1/s,1,0"}, ""},
		{[]string{"HOME=/h"}, "TMUX_TMPDIR is not set"},
		{[]string{"TMUX_TMPDIR=/tmp"}, "not a directory registered"},
		{[]string{"TMUX_TMPDIR=" + t.TempDir()}, "not a directory registered"},
		{[]string{"TMUX_TMPDIR=" + mine, fmt.Sprintf("TMUX=/tmp/tmux-%d/default,1,0", uid)}, "no test started"},
	} {
		err := TmuxHidden(c.env)
		if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("TmuxHidden(%q) = %v, want %q", c.env, err, c.want)
		}
	}
}

func TestRemoveStaleNoTmux(t *testing.T) {
	base := t.TempDir()
	now := time.Now()
	old := now.Add(-48 * time.Hour)
	mk := func(name string, when time.Time, file bool) string {
		p := filepath.Join(base, name)
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
		if file {
			if err := os.WriteFile(filepath.Join(p, "f"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chtimes(p, when, when); err != nil {
			t.Fatal(err)
		}
		return p
	}
	stale := mk(noTmuxPrefix+"stale", old, false)
	keep := []string{
		mk(noTmuxPrefix+"fresh", now, false),      // another test binary's, running now
		mk(noTmuxPrefix+"full", old, true),        // not empty: never removed
		mk("something-else-entirely", old, false), // not ours by name
	}
	removeStaleNoTmux(base, now)
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("the stale empty directory is still there: %v", err)
	}
	for _, p := range keep {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s was removed: %v", filepath.Base(p), err)
		}
	}
}
