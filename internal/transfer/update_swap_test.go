package transfer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// swapFixture is an updateHost whose a.go is about to be replaced by v2.
type swapFixture struct {
	*updateHost
	dst string
	m   *Manifest
	st  map[int]Status
}

const v2 = "v2 of a, newer"

func newSwapFixture(t *testing.T) *swapFixture {
	t.Helper()
	h := newUpdateHost(t)
	f := &swapFixture{updateHost: h, dst: filepath.Join(h.root, "a.go"), m: h.manifest(v2, "index v1")}
	writeFile(t, StagedPath(h.staging, 0), v2)
	f.st = h.diff(t, f.m)
	if f.st[0] != StagedUpdate {
		t.Fatalf("fixture: %s", f.st[0])
	}
	return f
}

// at runs act when the replacement reaches step.
func at(t *testing.T, step string, act func(dst string)) {
	t.Helper()
	reached := false
	replaceHook = func(s, dst string) {
		if s == step {
			reached = true
			act(dst)
		}
	}
	t.Cleanup(func() {
		replaceHook = nil
		if !reached {
			t.Errorf("the replacement never reached step %q", step)
		}
	})
}

func fallback(t *testing.T) {
	t.Helper()
	noExchange = true
	t.Cleanup(func() { noExchange = false })
}

func (f *swapFixture) install() error {
	_, err := Install(context.Background(), f.m, f.st, f.staging, f.p, InstallExtras{})
	return err
}

// noLeftovers fails when one of the replacement's own names is still there.
func (f *swapFixture) noLeftovers(t *testing.T) {
	t.Helper()
	for _, name := range []string{f.dst + newSuffix, f.dst + asideSuffix} {
		if _, err := os.Lstat(name); !os.IsNotExist(err) {
			t.Errorf("%s was left behind (err=%v)", name, err)
		}
	}
}

// userRenamesOver writes content the way an editor saves: to a temporary
// file that is then renamed over the path.
func userRenamesOver(t *testing.T, path, content string) {
	t.Helper()
	tmp := path + ".editor-tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		t.Error(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Error(err)
	}
}

// The exchange: at no step is the path missing, and when it is over the
// newer copy is in place and nothing else is left.
func TestReplaceByExchangeNeverLeavesThePathEmpty(t *testing.T) {
	f := newSwapFixture(t)
	steps := 0
	replaceHook = func(step, dst string) {
		steps++
		if _, err := os.Lstat(dst); err != nil {
			t.Errorf("at %q the path is missing: %v", step, err)
		}
	}
	t.Cleanup(func() { replaceHook = nil })
	if err := f.install(); err != nil {
		t.Fatal(err)
	}
	if steps != 2 {
		t.Errorf("saw %d steps, want ready and exchanged", steps)
	}
	if got := mustRead(t, f.dst); got != v2 {
		t.Errorf("destination holds %q", got)
	}
	if fi, err := os.Stat(f.dst); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("mode: %v %v", fi, err)
	}
	f.noLeftovers(t)
	if _, err := os.Lstat(StagedPath(f.staging, 0)); !os.IsNotExist(err) {
		t.Errorf("the staged copy was left behind (err=%v)", err)
	}
}

// A second process watches the path for the whole replacement of a larger
// file — the window in which the copy used to be aside while it was hashed
// — and never finds it missing.
func TestReplaceByExchangeIsNeverSeenMissing(t *testing.T) {
	h := newUpdateHost(t)
	dst := filepath.Join(h.root, "a.go")
	big := strings.Repeat("0123456789abcdef", 1<<20) // 16 MiB
	m := h.manifest(big, "index v1")
	writeFile(t, StagedPath(h.staging, 0), big)
	if _, err := Install(context.Background(), m, h.diff(t, m), h.staging, h.p, InstallExtras{}); err != nil {
		t.Fatal(err)
	}
	m2 := h.manifest(v2, "index v1")
	writeFile(t, StagedPath(h.staging, 0), v2)
	st := h.diff(t, m2)
	stop, missing := make(chan struct{}), make(chan int, 1)
	go func() {
		n := 0
		for {
			select {
			case <-stop:
				missing <- n
				return
			default:
			}
			if _, err := os.Lstat(dst); errors.Is(err, os.ErrNotExist) {
				n++
			}
		}
	}()
	_, err := Install(context.Background(), m2, st, h.staging, h.p, InstallExtras{})
	close(stop)
	if n := <-missing; n > 0 {
		t.Errorf("the path was missing %d times during the replacement", n)
	}
	if err != nil || mustRead(t, dst) != v2 {
		t.Errorf("replacement: %v", err)
	}
}

// What the destination's user does at each step of an exchange is kept.
func TestReplaceByExchangeKeepsWhatIsWrittenMeanwhile(t *testing.T) {
	const user = "USER DATA written meanwhile"
	t.Run("saved over the path just before the exchange", func(t *testing.T) {
		f := newSwapFixture(t)
		at(t, "ready", func(dst string) { userRenamesOver(t, dst, user) })
		if err := f.install(); err == nil || !strings.Contains(err.Error(), "not the one this job installed") {
			t.Fatalf("err = %v, want a refusal", err)
		}
		if got := mustRead(t, f.dst); got != user {
			t.Errorf("the write was lost: destination holds %q", got)
		}
		f.noLeftovers(t)
	})
	t.Run("the displaced copy changes before it is verified", func(t *testing.T) {
		f := newSwapFixture(t)
		// A process that had the file open writes to it: the file it
		// writes to is by now under the other name.
		at(t, "exchanged", func(dst string) {
			if err := os.WriteFile(dst+newSuffix, []byte(user), 0o644); err != nil {
				t.Error(err)
			}
		})
		if err := f.install(); err == nil || !strings.Contains(err.Error(), f.dst) || !strings.Contains(err.Error(), "put back") {
			t.Fatalf("err = %v, want a stop naming the file", err)
		}
		if got := mustRead(t, f.dst); got != user {
			t.Errorf("the write was lost: destination holds %q", got)
		}
		f.noLeftovers(t)
		if st := f.diff(t, f.m); st[0] != PresentDifferent {
			t.Errorf("afterwards: %s, want %s", st[0], PresentDifferent)
		}
	})
	t.Run("a chmod of the displaced copy", func(t *testing.T) {
		f := newSwapFixture(t)
		at(t, "exchanged", func(dst string) { os.Chmod(dst+newSuffix, 0o600) })
		if err := f.install(); err == nil {
			t.Fatal("a copy whose mode changed was replaced")
		}
		if fi, err := os.Stat(f.dst); err != nil || fi.Mode().Perm() != 0o600 || mustRead(t, f.dst) != "v1 of a" {
			t.Errorf("the destination's copy was not put back as it was: %v %v", fi, err)
		}
		f.noLeftovers(t)
	})
	t.Run("both the displaced copy and the path are written", func(t *testing.T) {
		f := newSwapFixture(t)
		at(t, "exchanged", func(dst string) {
			os.WriteFile(dst+newSuffix, []byte("the old file, edited"), 0o644)
			userRenamesOver(t, dst, user)
		})
		err := f.install()
		if err == nil || !strings.Contains(err.Error(), f.dst+newSuffix) {
			t.Fatalf("err = %v, want it to say where the second write is kept", err)
		}
		if got := mustRead(t, f.dst); got != "the old file, edited" {
			t.Errorf("destination holds %q", got)
		}
		if got := mustRead(t, f.dst+newSuffix); got != user {
			t.Errorf("the write to the path was lost: %q", got)
		}
	})
	t.Run("saved over the path after the exchange", func(t *testing.T) {
		f := newSwapFixture(t)
		at(t, "exchanged", func(dst string) { userRenamesOver(t, dst, user) })
		if err := f.install(); err != nil {
			t.Fatal(err)
		}
		if got := mustRead(t, f.dst); got != user {
			t.Errorf("the write was lost: destination holds %q", got)
		}
		f.noLeftovers(t)
	})
}

// Where two names cannot be exchanged the copy is moved aside, and the
// newer one is placed without replacing: whatever appears at the path while
// it is empty is kept, and the install stops.
func TestReplaceWithoutExchange(t *testing.T) {
	const user = "USER DATA written while the copy was aside"
	t.Run("undisturbed", func(t *testing.T) {
		f := newSwapFixture(t)
		fallback(t)
		at(t, "aside", func(dst string) {
			if _, err := os.Lstat(dst); !os.IsNotExist(err) {
				t.Errorf("fixture: the path is not empty at this step: %v", err)
			}
		})
		if err := f.install(); err != nil {
			t.Fatal(err)
		}
		if got := mustRead(t, f.dst); got != v2 {
			t.Errorf("destination holds %q", got)
		}
		f.noLeftovers(t)
		if st := f.diff(t, f.m); st[0] != PresentSame {
			t.Errorf("afterwards: %s", st[0])
		}
	})
	for how, write := range map[string]func(t *testing.T, dst string){
		"a file is created at the empty path": func(t *testing.T, dst string) {
			if err := os.WriteFile(dst, []byte(user), 0o644); err != nil {
				t.Error(err)
			}
		},
		"a file is renamed to the empty path": func(t *testing.T, dst string) { userRenamesOver(t, dst, user) },
	} {
		t.Run(how, func(t *testing.T) {
			f := newSwapFixture(t)
			fallback(t)
			at(t, "aside", func(dst string) { write(t, dst) })
			err := f.install()
			if err == nil || !strings.Contains(err.Error(), f.dst) || !strings.Contains(err.Error(), "it was kept") {
				t.Fatalf("err = %v, want a stop naming the file", err)
			}
			if got := mustRead(t, f.dst); got != user {
				t.Errorf("the user's write was overwritten: destination holds %q", got)
			}
			f.noLeftovers(t)
		})
	}
	t.Run("written at the last moment", func(t *testing.T) {
		f := newSwapFixture(t)
		fallback(t)
		at(t, "ready", func(dst string) { os.WriteFile(dst, []byte(user), 0o644) })
		if err := f.install(); err == nil || !strings.Contains(err.Error(), "not the one this job installed") {
			t.Fatalf("err = %v, want a refusal", err)
		}
		if got := mustRead(t, f.dst); got != user {
			t.Errorf("the write was lost: destination holds %q", got)
		}
		f.noLeftovers(t)
	})
	t.Run("a directory takes the path at the last moment", func(t *testing.T) {
		f := newSwapFixture(t)
		fallback(t)
		at(t, "ready", func(dst string) {
			os.Remove(dst)
			writeFile(t, filepath.Join(dst, "users-file.txt"), user)
		})
		if err := f.install(); err == nil {
			t.Fatal("a directory was replaced")
		}
		if got := mustRead(t, filepath.Join(f.dst, "users-file.txt")); got != user {
			t.Errorf("the directory is not back at its path: %q", got)
		}
		f.noLeftovers(t)
	})
}

// A directory at the path at the last moment, with the exchange: it is
// exchanged back, never stranded under the other name.
func TestReplaceByExchangePutsADirectoryBack(t *testing.T) {
	f := newSwapFixture(t)
	at(t, "ready", func(dst string) {
		os.Remove(dst)
		writeFile(t, filepath.Join(dst, "users-file.txt"), "user data in a directory")
	})
	if err := f.install(); err == nil {
		t.Fatal("a directory was replaced")
	}
	if got := mustRead(t, filepath.Join(f.dst, "users-file.txt")); got != "user data in a directory" {
		t.Errorf("the directory is not back at its path: %q", got)
	}
	f.noLeftovers(t)
}

// Nothing but a regular file is ever displaced: a directory or a symlink
// that is at the path when the replacement starts is refused where it is,
// with either mechanism.
func TestReplaceRefusesWhatIsNotARegularFile(t *testing.T) {
	for _, exch := range []bool{true, false} {
		for what, put := range map[string]func(t *testing.T, dst string){
			"directory": func(t *testing.T, dst string) { writeFile(t, filepath.Join(dst, "users-file.txt"), "kept") },
			"symlink": func(t *testing.T, dst string) {
				writeFile(t, dst+".target", "v1 of a")
				if err := os.Symlink(dst+".target", dst); err != nil {
					t.Fatal(err)
				}
			},
		} {
			f := newSwapFixture(t)
			noExchange = !exch
			moved := false
			replaceHook = func(string, string) { moved = true }
			os.Remove(f.dst)
			put(t, f.dst)
			err := f.install()
			noExchange, replaceHook = false, nil
			if err == nil || !strings.Contains(err.Error(), f.dst) {
				t.Errorf("%s (exchange %v): err = %v, want a refusal naming the path", what, exch, err)
			}
			if moved {
				t.Errorf("%s (exchange %v): the replacement got as far as preparing a copy", what, exch)
			}
			if fi, err := os.Lstat(f.dst); err != nil || fi.Mode().IsRegular() {
				t.Errorf("%s (exchange %v): the path no longer holds it: %v", what, exch, err)
			}
			f.noLeftovers(t)
		}
	}
}

// A known limit, pinned so that the README's wording stays true: a program
// that opened the file before the replacement and writes to it afterwards
// writes to the displaced copy, which is removed; the write is lost and the
// file at the path is the source's newer copy. Inherent to replacing a file
// by name (git checkout does the same).
func TestAWriteThroughADescriptorOpenedBeforeTheReplacementIsLost(t *testing.T) {
	for name, exch := range map[string]bool{"exchange": true, "fallback": false} {
		t.Run(name, func(t *testing.T) {
			f := newSwapFixture(t)
			if !exch {
				fallback(t)
			}
			var fd *os.File
			at(t, "ready", func(dst string) {
				var err error
				if fd, err = os.OpenFile(dst, os.O_WRONLY|os.O_APPEND, 0); err != nil {
					t.Fatal(err)
				}
			})
			if err := f.install(); err != nil {
				t.Fatal(err)
			}
			if _, err := fd.WriteString(" + appended by a program that had it open"); err != nil {
				t.Fatal(err)
			}
			fd.Close()
			if got := mustRead(t, f.dst); got != v2 {
				t.Errorf("the path holds %q, want the newer copy %q", got, v2)
			}
			f.noLeftovers(t)
		})
	}
}
