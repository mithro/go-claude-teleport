package transfer

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// killedAt runs the replacement of a.go and "kills" the helper at step: the
// hook panics, so nothing after that step runs — no verification, no
// removal, no flush of the record.
func killedAt(t *testing.T, step string, exch bool) (f *swapFixture) {
	t.Helper()
	f = newSwapFixture(t)
	noExchange = !exch
	replaceHook = func(s, _ string) {
		if s == step {
			panic("killed")
		}
	}
	defer func() {
		noExchange, replaceHook = false, nil
		if recover() == nil {
			t.Fatalf("fixture: the replacement never reached %q", step)
		}
	}()
	v, err := newValidator(f.m, f.p, modeInstall)
	if err != nil {
		t.Fatal(err)
	}
	v.replacePlaced(f.staging, f.m.Entries[0])
	return f
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// Whatever step the helper is killed at, the next attempt finishes the job
// and nothing is left next to the file.
func TestTheNextContinueClearsWhatAKilledReplacementLeft(t *testing.T) {
	for _, tc := range []struct {
		step string
		exch bool
		left string // the name the kill leaves behind
		path string // what the path holds after the kill ("" = nothing)
	}{
		{"ready", true, newSuffix, "v1 of a"},
		{"exchanged", true, newSuffix, v2},
		{"aside", false, asideSuffix, ""},
	} {
		f := killedAt(t, tc.step, tc.exch)
		if !exists(f.dst + tc.left) {
			t.Fatalf("%s: fixture: no %s", tc.step, tc.left)
		}
		if tc.path == "" {
			if exists(f.dst) {
				t.Fatalf("%s: fixture: the path is not empty", tc.step)
			}
		} else if got := mustRead(t, f.dst); got != tc.path {
			t.Fatalf("%s: fixture: the path holds %q", tc.step, got)
		}
		// The driver asks again and installs what the answer calls for.
		writeFile(t, StagedPath(f.staging, 0), v2)
		st := f.diff(t, f.m)
		if _, err := Install(context.Background(), f.m, st, f.staging, f.p, InstallExtras{}); err != nil {
			t.Fatalf("%s: the next attempt (status %s): %v", tc.step, st[0], err)
		}
		if got := mustRead(t, f.dst); got != v2 {
			t.Errorf("%s: destination holds %q", tc.step, got)
		}
		f.noLeftovers(t)
	}
}

// A job that ends instead — finished or abandoned — clears them as it
// closes its record, and abandon's deletion removes them with the file.
func TestEndingTheJobClearsWhatAKilledReplacementLeft(t *testing.T) {
	f := killedAt(t, "exchanged", true)
	if err := CloseInstalled(f.p.DataDir, f.jobID); err != nil {
		t.Fatal(err)
	}
	f.noLeftovers(t)
	if got := mustRead(t, f.dst); got != v2 {
		t.Errorf("destination holds %q", got)
	}

	f = killedAt(t, "aside", false)
	if err := CloseInstalled(f.p.DataDir, f.jobID); err != nil {
		t.Fatal(err)
	}
	f.noLeftovers(t)
	if got := mustRead(t, f.dst); got != "v1 of a" {
		t.Errorf("the copy that was aside was not put back: %q", got)
	}

	f = killedAt(t, "ready", true)
	removed, err := Uninstall(f.m, f.p)
	if err != nil || !contains(removed, f.dst) || !contains(removed, f.dst+newSuffix) {
		t.Errorf("Uninstall removed %v (%v), want the file and the copy next to it", removed, err)
	}
	// With nothing left in it, the root this job created went too.
	if exists(f.root) {
		entries, _ := os.ReadDir(f.root)
		t.Errorf("left in the repository root: %v", entries)
	}
}

// A file under one of the two names that is NOT a copy this job made is
// never removed; the replacement stops next to it instead.
func TestAForeignFileUnderALeftoverNameIsKept(t *testing.T) {
	for _, suffix := range []string{newSuffix, asideSuffix} {
		f := newSwapFixture(t)
		writeFile(t, f.dst+suffix, "the user's own file")
		if err := f.install(); err == nil {
			t.Errorf("%s: the replacement went ahead", suffix)
		}
		if err := CloseInstalled(f.p.DataDir, f.jobID); err != nil {
			t.Fatal(err)
		}
		if got := mustRead(t, f.dst+suffix); got != "the user's own file" {
			t.Errorf("%s: holds %q", suffix, got)
		}
		if got := mustRead(t, f.dst); got != "v1 of a" {
			t.Errorf("%s: destination holds %q", suffix, got)
		}
	}
	// Also when its content happens to be the job's but the record knows
	// of no replacement of that file: nothing licenses touching it.
	h := newUpdateHost(t)
	twin := filepath.Join(h.root, "a.go") + newSuffix
	writeFile(t, twin, "v1 of a")
	if err := CloseInstalled(h.p.DataDir, h.jobID); err != nil {
		t.Fatal(err)
	}
	if !exists(twin) {
		t.Error("a file next to a.go that no replacement made was removed")
	}
}

func TestIsReplacementLeftover(t *testing.T) {
	for path, want := range map[string]bool{
		"/r/a.go" + newSuffix:    true,
		"/r/a.go" + asideSuffix:  true,
		"/r/a.go":                false,
		"/r/claude-teleport.new": false,
	} {
		if got := IsReplacementLeftover(path); got != want {
			t.Errorf("IsReplacementLeftover(%q) = %v", path, got)
		}
	}
}
