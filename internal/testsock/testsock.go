// Package testsock gives tests a directory short enough to bind a unix
// socket in. It is imported by tests only.
//
// A unix socket's path must fit sockaddr_un.sun_path: 108 bytes on Linux
// and 104 on the BSDs, the terminating NUL included. t.TempDir() is
// $TMPDIR/<test name><random>/<nnn> ($GOTMPDIR, when set, since Go 1.26),
// so a long $TMPDIR or a long test name is enough to push a socket under it
// past the limit: bind(2) then fails
// with ENAMETOOLONG ("File name too long", which is what tmux prints) or
// EINVAL ("invalid argument", which is what Go's net package returns).
package testsock

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// MaxPath is the longest socket path Dir plans for: the smallest sun_path
// of the systems above, less its NUL.
const MaxPath = 103

// Dir returns a private (0700) directory in which a socket whose file name
// is up to nameLen bytes long can be bound, and removes it, with whatever
// is still in it, when the test ends.
//
// The test's own temp directory is used when it is short enough, which it
// is on a default $TMPDIR. Otherwise a directory is made under the first of
// $XDG_RUNTIME_DIR and /run/user/<uid> that is writable and gives a short
// enough path. Nothing else is tried: /tmp in particular is not this
// package's to write in.
//
// When none of them does, the test is skipped, naming what was tried. Under
// CI ($CI is "true") it fails instead, so that a runner without a short
// directory cannot quietly stop running these tests.
func Dir(t testing.TB, nameLen int) string {
	t.Helper()
	dir, tried := pick(t, nameLen, bases())
	if dir == "" {
		msg := fmt.Sprintf("no directory short enough for a unix socket (a %d byte name, a path of at most %d bytes); set $XDG_RUNTIME_DIR to a short private directory; tried: %s", nameLen, MaxPath, strings.Join(tried, "; "))
		if os.Getenv("CI") == "true" {
			t.Fatal(msg)
		}
		t.Skip(msg)
	}
	return dir
}

// bases lists the short directories Dir falls back to, in order.
func bases() []string {
	var out []string
	if d := os.Getenv("XDG_RUNTIME_DIR"); filepath.IsAbs(d) {
		out = append(out, filepath.Clean(d))
	}
	return append(out, fmt.Sprintf("/run/user/%d", os.Getuid()))
}

// fits reports whether a socket named with nameLen bytes can be bound in dir.
func fits(dir string, nameLen int) bool {
	return len(dir)+1+nameLen <= MaxPath
}

// pick is Dir without the skip: it returns "" and what it tried when no
// candidate is usable.
func pick(t testing.TB, nameLen int, bases []string) (dir string, tried []string) {
	t.Helper()
	tmp := t.TempDir()
	if fits(tmp, nameLen) {
		own(tmp)
		t.Cleanup(func() { disown(tmp) })
		return tmp, nil
	}
	tried = append(tried, fmt.Sprintf("%s (%d bytes)", tmp, len(tmp)))
	seen := map[string]bool{}
	for _, base := range bases {
		if seen[base] {
			continue
		}
		seen[base] = true
		d, err := os.MkdirTemp(base, "ct-test-")
		if err != nil {
			tried = append(tried, err.Error())
			continue
		}
		if !fits(d, nameLen) {
			os.Remove(d)
			tried = append(tried, fmt.Sprintf("%s (%d bytes)", d, len(d)))
			continue
		}
		own(d)
		t.Cleanup(func() {
			disown(d)
			if err := os.RemoveAll(d); err != nil {
				t.Errorf("remove socket directory: %v", err)
			}
		})
		return d, tried
	}
	return "", tried
}
