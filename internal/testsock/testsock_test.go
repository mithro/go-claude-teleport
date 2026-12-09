package testsock

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// shortBase is a private directory under one of the short bases Dir itself
// falls back to, removed when the test ends. Without one there is nothing
// to test with: that is a skip, and under CI a failure (as for Dir).
func shortBase(t *testing.T) string {
	t.Helper()
	var tried []string
	for _, base := range bases() {
		d, err := os.MkdirTemp(base, "ct-test-")
		if err != nil {
			tried = append(tried, err.Error())
			continue
		}
		t.Cleanup(func() { os.RemoveAll(d) })
		return d
	}
	msg := "no short directory to test in; set $XDG_RUNTIME_DIR to a short private directory; tried: " + strings.Join(tried, "; ")
	if os.Getenv("CI") == "true" {
		t.Fatal(msg)
	}
	t.Skip(msg)
	return ""
}

// longTmpdir points $TMPDIR at a directory whose path alone is longer than
// a socket path may be, as a developer's or a CI runner's $TMPDIR can be.
func longTmpdir(t *testing.T) string {
	t.Helper()
	long := filepath.Join(t.TempDir(), strings.Repeat("long-tmpdir-", 10))
	if err := os.Mkdir(long, 0o700); err != nil {
		t.Fatal(err)
	}
	if len(long) <= MaxPath {
		t.Fatalf("%s is only %d bytes", long, len(long))
	}
	setTmpdir(t, long)
	return long
}

// setTmpdir makes dir the place t.TempDir() makes its directories in, for
// tests started from here on. Since Go 1.26 $GOTMPDIR, when set, decides
// that rather than $TMPDIR.
func setTmpdir(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("TMPDIR", dir)
	t.Setenv("GOTMPDIR", dir)
}

func listen(t *testing.T, path string) {
	t.Helper()
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen on a %d byte path: %v", len(path), err)
	}
	ln.Close()
}

func gone(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("%s outlived its test: %v", dir, err)
	}
}

func TestDirUsesTheTestTempDirWhenItIsShort(t *testing.T) {
	short := shortBase(t)
	setTmpdir(t, short)
	var dir string
	t.Run("x", func(t *testing.T) {
		dir = Dir(t, len("s"))
		if !strings.HasPrefix(dir, short+"/Test") {
			t.Errorf("Dir = %s, want the test's own temp directory under %s", dir, short)
		}
		listen(t, filepath.Join(dir, "s"))
	})
	gone(t, dir)
}

func TestDirIsShortUnderALongTmpdir(t *testing.T) {
	shortBase(t) // skips where Dir itself would
	long := longTmpdir(t)
	const name = "tmux-4294967295/claude-teleport-test-1234567"
	var dir string
	t.Run("x", func(t *testing.T) {
		if d := t.TempDir(); !strings.HasPrefix(d, long) {
			t.Fatalf("t.TempDir() = %s, not under the long $TMPDIR", d)
		}
		dir = Dir(t, len(name))
		if strings.HasPrefix(dir, long) || len(dir)+1+len(name) > MaxPath {
			t.Fatalf("Dir = %s (%d bytes), want a short directory outside $TMPDIR", dir, len(dir))
		}
		if strings.HasPrefix(dir, "/tmp/") || strings.HasPrefix(dir, "/var/tmp/") {
			t.Fatalf("Dir = %s: /tmp is not for this", dir)
		}
		fi, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o700 {
			t.Errorf("mode of %s = %o, want 700", dir, fi.Mode().Perm())
		}
		// A socket left behind must go with the directory.
		sub := filepath.Join(dir, filepath.Dir(name))
		if err := os.Mkdir(sub, 0o700); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("unix", filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		ln.Close()
	})
	gone(t, dir)
}

func TestPickSkipsUnusableBases(t *testing.T) {
	short := shortBase(t)
	long := longTmpdir(t)
	missing := filepath.Join(long, "missing")
	var dir string
	t.Run("x", func(t *testing.T) {
		var tried []string
		dir, tried = pick(t, 10, []string{missing, long, short})
		if !strings.HasPrefix(dir, short+"/") {
			t.Fatalf("pick = %q, want a directory under %s; tried %q", dir, short, tried)
		}
		if len(tried) != 3 {
			t.Errorf("tried = %q, want the test temp dir, the missing base and the long base", tried)
		}
	})
	gone(t, dir)
	left, err := os.ReadDir(long)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range left {
		if strings.HasPrefix(e.Name(), "ct-test-") {
			t.Errorf("the rejected directory %s was left behind", e.Name())
		}
	}
}

func TestPickReportsWhatItTried(t *testing.T) {
	long := longTmpdir(t)
	// A subtest: this test's own temp directory was made, under the short
	// $TMPDIR, before longTmpdir changed it.
	t.Run("x", func(t *testing.T) {
		dir, tried := pick(t, 10, []string{long, long})
		if dir != "" {
			t.Fatalf("pick = %q, want none", dir)
		}
		if len(tried) != 2 {
			t.Errorf("tried = %q, want the test temp dir and the long base once", tried)
		}
	})
}

// /tmp is the repository owner's to keep clean: the fallback never names it.
func TestBasesNeverNameTmp(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "relative/is/ignored")
	for _, b := range bases() {
		if b == "/tmp" || b == "/var/tmp" || !filepath.IsAbs(b) {
			t.Errorf("bases() has %q", b)
		}
	}
}
