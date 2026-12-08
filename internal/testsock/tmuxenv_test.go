package testsock

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOwnPathIsOnlyWhatThisBinaryMade(t *testing.T) {
	mine := t.TempDir()
	uid := os.Getuid()
	for _, p := range []string{mine, filepath.Join(mine, "tmux-1000", "default"), filepath.Join(mine, "not", "made", "yet")} {
		if !ownPath(p) {
			t.Errorf("ownPath(%q) = false for a path in this test's temp directory", p)
		}
	}
	foreign := []string{
		fmt.Sprintf("/tmp/tmux-%d/default", uid),
		"/tmp",
		os.TempDir(),
		filepath.Join(os.TempDir(), fmt.Sprintf("tmux-%d", uid), "default"), // TMUX_TMPDIR=$TMPDIR
		filepath.Join(os.TempDir(), "TMUX-is-not-a-test-name"),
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

	var dir string
	t.Run("x", func(t *testing.T) {
		dir = Dir(t, 4)
		if !ownPath(filepath.Join(dir, "sock")) {
			t.Errorf("ownPath is false inside Dir's %s", dir)
		}
	})
	_ = dir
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

func TestTmuxHiddenRefusals(t *testing.T) {
	mine := t.TempDir()
	uid := os.Getuid()
	for _, c := range []struct {
		env  []string
		want string // "" = hidden
	}{
		{[]string{"TMUX_TMPDIR=" + mine}, ""},
		{[]string{"TMUX_TMPDIR=" + mine, "TMUX=", "TMUX_PANE="}, ""},
		{[]string{"TMUX_TMPDIR=" + mine, "TMUX=" + mine + "/tmux-1/s,1,0"}, ""},
		{[]string{"HOME=/h"}, "TMUX_TMPDIR is not set"},
		{[]string{"TMUX_TMPDIR=/tmp"}, "not a directory a test made"},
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
