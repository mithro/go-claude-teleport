package transfer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mithro/go-claude-teleport/internal/job"
	"github.com/mithro/go-claude-teleport/internal/session"
)

// TestNothingInAGitDirectoryIsUpdatable: a repository's own files are not
// independent of each other. A ref that moved to a commit made after the
// transfer was planned would arrive without the objects it names, so
// nothing with a ".git" component is ever replaced — refs, logs, HEAD,
// config, a linked worktree's or a submodule's git directory, and the
// ".git" file of a linked worktree.
func TestNothingInAGitDirectoryIsUpdatable(t *testing.T) {
	for path, want := range map[string]bool{
		"/r/.git/refs/heads/main":        true,
		"/r/.git/HEAD":                   true,
		"/r/.git/logs/HEAD":              true,
		"/r/.git/packed-refs":            true,
		"/r/.git/config":                 true,
		"/r/.git/COMMIT_EDITMSG":         true,
		"/r/.git/index":                  true,
		"/r/.git/worktrees/w/HEAD":       true,
		"/r/.git/modules/m/index":        true,
		"/r/.git/modules/m/refs/heads/x": true,
		"/r/.worktrees/w/.git":           true,
		"/r/vendor/lib/.git":             true,
		"/r/.gitignore":                  false,
		"/r/.github/workflows/ci.yml":    false,
		"/r/src/git/.gitkeep":            false,
		"/r/a.git/x":                     false,
	} {
		g := NewGitPaths(&Manifest{Roots: declRoots("/r")})
		if got := g.InGitDir(path); got != want {
			t.Errorf("InGitDir(%q) = %v, want %v", path, got, want)
		}
		if e := (Entry{Category: session.CatRepo, Dst: path, Mode: 0o644}); updatable(e, g) == want {
			t.Errorf("updatable(%q) = %v", path, !want)
		}
	}
	// On a real destination: the branch ref is exactly as this job placed
	// it and the source's has moved on. It stays present-different.
	h := newUpdateHost(t)
	m := h.manifest("v1 of a", "index v1")
	ref := Entry{ID: 2, Category: session.CatRepo, Dst: filepath.Join(h.root, ".git", "refs", "heads", "main"), Size: 3, Mode: 0o644, SHA256: sha("c1\n")}
	m.Entries = append(m.Entries, ref)
	writeFile(t, StagedPath(h.staging, 2), "c1\n")
	if _, err := Install(context.Background(), m, h.diff(t, m), h.staging, h.p, InstallExtras{}); err != nil {
		t.Fatal(err)
	}
	m.Entries[2].SHA256 = sha("c2\n")
	writeFile(t, StagedPath(h.staging, 2), "c2\n")
	if st := h.diff(t, m); st[2] != PresentDifferentInGitDir {
		t.Errorf("ref status = %s, want %s", st[2], PresentDifferentInGitDir)
	}
	if _, err := Install(context.Background(), m, map[int]Status{0: PresentSame, 1: PresentSame, 2: StagedUpdate}, h.staging, h.p, InstallExtras{}); err == nil {
		t.Error("Install replaced a ref")
	}
	if got := mustRead(t, ref.Dst); got != "c1\n" {
		t.Errorf("the ref was overwritten: %q", got)
	}
}

// TestAClosedRecordLicensesNothing: the job id is the session id, so
// installed.json outlives the job. Once the job is over (CloseInstalled,
// which the destination runs when it is told to clean up) a later teleport
// of the same session meets the file as the collision it always was. A
// record written before records were marked open is closed too.
func TestAClosedRecordLicensesNothing(t *testing.T) {
	h := newUpdateHost(t)
	dst := filepath.Join(h.root, "a.go")
	m := h.manifest("v2 of a, newer", "index v1")
	if st := h.diff(t, m); st[0] != UpdateCandidate {
		t.Fatalf("fixture: while the job is open: %s", st[0])
	}
	if err := CloseInstalled(h.p.DataDir, h.jobID); err != nil {
		t.Fatal(err)
	}
	st := h.diff(t, m)
	if st[0] != PresentDifferent || len(Blocking(m, st, false)) != 1 {
		t.Errorf("after the job ended: %s, blocking %v; want a collision", st[0], Blocking(m, st, false))
	}
	writeFile(t, StagedPath(h.staging, 0), "v2 of a, newer")
	if _, err := Install(context.Background(), m, map[int]Status{0: StagedUpdate, 1: PresentSame}, h.staging, h.p, InstallExtras{}); err == nil {
		t.Error("Install replaced a file on a closed record")
	}
	if got := mustRead(t, dst); got != "v1 of a" {
		t.Errorf("destination content was overwritten: %q", got)
	}
	// Still the licence to delete what the job installed.
	if removed, err := Uninstall(h.manifest("v1 of a", "index v1"), h.p); err != nil || !contains(removed, dst) {
		t.Errorf("Uninstall removed %v (%v)", removed, err)
	}
	// Closing a job that installed nothing is not an error.
	if err := CloseInstalled(h.p.DataDir, "11111111-1111-4111-8111-111111111111"); err != nil {
		t.Errorf("close with no record: %v", err)
	}

	old := newUpdateHost(t)
	rec := filepath.Join(job.Dir(old.p.DataDir, old.jobID), "installed.json")
	writeFile(t, rec, strings.ReplaceAll(mustRead(t, rec), `"open": true`, `"open": false`))
	if st := old.diff(t, old.manifest("v2 of a, newer", "index v1")); st[0] != PresentDifferent {
		t.Errorf("a record that is not marked open: %s, want %s", st[0], PresentDifferent)
	}
}

// TestStillAsPlacedIsContentModeAndCategory: a chmod on the destination is
// a change made there, and a record of another category is not this entry's.
func TestStillAsPlacedIsContentModeAndCategory(t *testing.T) {
	h := newUpdateHost(t)
	dst := filepath.Join(h.root, "a.go")
	m := h.manifest("v2 of a, newer", "index v1")
	m.Entries[0].Category = session.CatWorktree
	if st := h.diff(t, m); st[0] != PresentDifferent {
		t.Errorf("recorded as repo, offered as worktree: %s, want %s", st[0], PresentDifferent)
	}
	m.Entries[0].Category = session.CatRepo
	if err := os.Chmod(dst, 0o600); err != nil {
		t.Fatal(err)
	}
	if st := h.diff(t, m); st[0] != PresentDifferent {
		t.Errorf("after a chmod on the destination: %s, want %s", st[0], PresentDifferent)
	}
	// With the source unchanged a chmod is not a difference at all.
	if st := h.diff(t, h.manifest("v1 of a", "index v1")); st[0] != PresentSame {
		t.Errorf("chmod, same content: %s, want %s", st[0], PresentSame)
	}
}

// TestReplaceLosesNoWriteThatLandsAtTheLastMoment: the destination's copy
// is judged again after the exchange has taken it from its path, so a write
// between "it is as placed" and the replacement is seen — and kept, at its
// path.
func TestReplaceLosesNoWriteThatLandsAtTheLastMoment(t *testing.T) {
	h := newUpdateHost(t)
	dst := filepath.Join(h.root, "a.go")
	m := h.manifest("v2 of a, newer", "index v1")
	writeFile(t, StagedPath(h.staging, 0), "v2 of a, newer")
	st := h.diff(t, m)
	if st[0] != StagedUpdate {
		t.Fatalf("fixture: %s", st[0])
	}
	at(t, "ready", func(path string) {
		if err := os.WriteFile(path, []byte("written at the last moment"), 0o644); err != nil {
			t.Error(err)
		}
	})
	_, err := Install(context.Background(), m, st, h.staging, h.p, InstallExtras{})
	if err == nil || !strings.Contains(err.Error(), "not the one this job installed") {
		t.Fatalf("err = %v, want a refusal", err)
	}
	if got := mustRead(t, dst); got != "written at the last moment" {
		t.Errorf("the write was lost: destination holds %q", got)
	}
	for _, name := range []string{dst + newSuffix, dst + asideSuffix} {
		if _, err := os.Lstat(name); !os.IsNotExist(err) {
			t.Errorf("%s was left behind (err=%v)", name, err)
		}
	}
	// The newer copy is still staged, and nothing claims it was installed.
	replaceHook = nil
	if st := h.diff(t, m); st[0] != PresentDifferent {
		t.Errorf("afterwards: %s, want %s", st[0], PresentDifferent)
	}
}

// TestAReplacementIsRecordedBeforeInstallReturns: a helper killed after
// the rename and before Install's final flush must not leave new content
// under an old record — the file would then read as changed on the
// destination, and abandon could no longer delete it.
func TestAReplacementIsRecordedBeforeInstallReturns(t *testing.T) {
	h := newUpdateHost(t)
	dst := filepath.Join(h.root, "a.go")
	m := h.manifest("v2 of a, newer", "index v1")
	writeFile(t, StagedPath(h.staging, 0), "v2 of a, newer")
	v, err := newValidator(m, h.p, modeInstall)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.replacePlaced(h.staging, m.Entries[0]); err != nil {
		t.Fatal(err)
	}
	// Killed here: v.flushInstalled never runs.
	if got := mustRead(t, dst); got != "v2 of a, newer" {
		t.Fatalf("fixture: destination holds %q", got)
	}
	if st := h.diff(t, m); st[0] != PresentSame {
		t.Errorf("the same manifest again: %s", st[0])
	}
	if st := h.diff(t, h.manifest("v3", "index v1")); st[0] != UpdateCandidate {
		t.Errorf("the source changes once more: %s, want %s", st[0], UpdateCandidate)
	}
	if removed, err := Uninstall(m, h.p); err != nil || !contains(removed, dst) {
		t.Errorf("Uninstall removed %v (%v), want the replaced file among them", removed, err)
	}
}

// TestUpdatingManyFilesReadsTheRecordOnce: replacing a file used to read
// the whole record again, which made a `continue` after a large change on
// the source quadratic (4000 files: minutes). The record is read a fixed
// number of times per Install, and the journal is folded in at the end.
func TestUpdatingManyFilesReadsTheRecordOnce(t *testing.T) {
	const n = 300
	home := t.TempDir()
	h := &updateHost{p: hostPaths(home), jobID: "99999999-9999-4999-8999-999999999999", root: filepath.Join(home, "github", "proj")}
	h.staging = job.StagingDir(h.p.DataDir, h.jobID)
	build := func(ver string) *Manifest {
		m := &Manifest{Version: 1, JobID: h.jobID, SessionID: sid, Roots: declRoots(h.root), Attempt: "attempt-1"}
		for i := 0; i < n; i++ {
			c := fmt.Sprintf("%s of file %d", ver, i)
			m.Entries = append(m.Entries, Entry{ID: i, Category: session.CatRepo, Dst: filepath.Join(h.root, "d", fmt.Sprintf("f%05d.go", i)), Size: int64(len(c)), Mode: 0o644, SHA256: sha(c)})
			writeFile(t, StagedPath(h.staging, i), c)
		}
		return m
	}
	m := build("v1")
	if _, err := Install(context.Background(), m, h.diff(t, m), h.staging, h.p, InstallExtras{}); err != nil {
		t.Fatal(err)
	}
	m2 := build("v2")
	st := h.diff(t, m2)
	before := installedReads.Load()
	rep, err := Install(context.Background(), m2, st, h.staging, h.p, InstallExtras{})
	if err != nil || len(rep.UpdatedIDs) != n {
		t.Fatalf("update: %v, %d updated", err, len(rep.UpdatedIDs))
	}
	if reads := installedReads.Load() - before; reads > 3 {
		t.Errorf("the record was read %d times for %d replacements", reads, n)
	}
	if _, err := os.Lstat(filepath.Join(job.Dir(h.p.DataDir, h.jobID), "installed.json"+journalSuffix)); !os.IsNotExist(err) {
		t.Errorf("the journal was not folded into the record (err=%v)", err)
	}
	if st := h.diff(t, m2); st[0] != PresentSame || st[n-1] != PresentSame {
		t.Errorf("after the update: %s, %s", st[0], st[n-1])
	}
}
