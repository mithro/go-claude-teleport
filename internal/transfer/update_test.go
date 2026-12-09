package transfer

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mithro/go-claude-teleport/internal/job"
	"github.com/mithro/go-claude-teleport/internal/session"
)

// updateHost is a destination on which this job has already installed a
// repository: a.go ("v1 of a") and .git/index ("index v1"), both placed by
// a real Install, so jobs/<id>/installed.json and roots.json are the ones
// production writes.
type updateHost struct {
	p       session.Paths
	jobID   string
	staging string
	root    string
}

func (h *updateHost) manifest(a, index string) *Manifest {
	m := &Manifest{Version: 1, JobID: h.jobID, SessionID: sid, Roots: declRoots(h.root), Attempt: "attempt-1"}
	m.Entries = []Entry{
		{ID: 0, Category: session.CatRepo, Dst: filepath.Join(h.root, "a.go"), Size: int64(len(a)), Mode: 0o644, SHA256: sha(a)},
		{ID: 1, Category: session.CatRepo, Dst: filepath.Join(h.root, ".git", "index"), Size: int64(len(index)), Mode: 0o644, SHA256: sha(index)},
	}
	return m
}

func (h *updateHost) diff(t *testing.T, m *Manifest) map[int]Status {
	t.Helper()
	st, err := Diff(context.Background(), m, h.staging, h.p)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func newUpdateHost(t *testing.T) *updateHost {
	t.Helper()
	home := t.TempDir()
	h := &updateHost{p: hostPaths(home), jobID: "99999999-9999-4999-8999-999999999999", root: filepath.Join(home, "github", "proj")}
	h.staging = job.StagingDir(h.p.DataDir, h.jobID)
	m := h.manifest("v1 of a", "index v1")
	writeFile(t, StagedPath(h.staging, 0), "v1 of a")
	writeFile(t, StagedPath(h.staging, 1), "index v1")
	rep, err := Install(context.Background(), m, h.diff(t, m), h.staging, h.p, InstallExtras{})
	if err != nil || rep.Installed != 2 {
		t.Fatalf("fixture install: %v, %+v", err, rep)
	}
	return h
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// TestDiffOffersAnUpdateOnlyForAFileStillAsThisJobPlacedIt is the
// destination's half of the `continue` case table. The manifest now carries
// a newer a.go (the source changed it); what Diff says depends on what the
// destination's copy is, and only "still exactly what this job installed"
// may ever lead to a replacement.
func TestDiffOffersAnUpdateOnlyForAFileStillAsThisJobPlacedIt(t *testing.T) {
	t.Run("as installed: an update, sent and then staged", func(t *testing.T) {
		h := newUpdateHost(t)
		m := h.manifest("v2 of a, newer", "index v1")
		st := h.diff(t, m)
		if st[0] != UpdateCandidate || st[1] != PresentSame {
			t.Fatalf("statuses = %v, want %s for a.go", st, UpdateCandidate)
		}
		if got := Need(m, st); len(got) != 1 || got[0] != 0 {
			t.Errorf("Need = %v, want the newer copy to be sent", got)
		}
		if got := Pending(m, st); len(got) != 1 || got[0] != 0 {
			t.Errorf("Pending = %v, want the transfer step to have work", got)
		}
		if b := Blocking(m, st, false); len(b) != 0 {
			t.Errorf("Blocking = %+v, want nothing", b)
		}
		writeFile(t, StagedPath(h.staging, 0), "v2 of a, newer")
		st = h.diff(t, m)
		if st[0] != StagedUpdate {
			t.Fatalf("staged: status = %s, want %s", st[0], StagedUpdate)
		}
		if len(Need(m, st)) != 0 || len(Pending(m, st)) != 0 {
			t.Errorf("staged: Need %v, Pending %v, want nothing left to send", Need(m, st), Pending(m, st))
		}
	})
	t.Run("changed on the destination: present-different", func(t *testing.T) {
		h := newUpdateHost(t)
		writeFile(t, filepath.Join(h.root, "a.go"), "edited on the destination")
		m := h.manifest("v2 of a, newer", "index v1")
		writeFile(t, StagedPath(h.staging, 0), "v2 of a, newer")
		if st := h.diff(t, m); st[0] != PresentDifferent {
			t.Errorf("status = %s, want %s", st[0], PresentDifferent)
		}
	})
	t.Run("gone from the destination: absent, an ordinary install", func(t *testing.T) {
		h := newUpdateHost(t)
		if err := os.Remove(filepath.Join(h.root, "a.go")); err != nil {
			t.Fatal(err)
		}
		if st := h.diff(t, h.manifest("v2 of a, newer", "index v1")); st[0] != Absent {
			t.Errorf("status = %s, want %s", st[0], Absent)
		}
	})
	t.Run("not placed by this job: present-different", func(t *testing.T) {
		h := newUpdateHost(t)
		// The same bytes, but no record that this job put them there.
		if err := os.Remove(filepath.Join(job.Dir(h.p.DataDir, h.jobID), "installed.json")); err != nil {
			t.Fatal(err)
		}
		if st := h.diff(t, h.manifest("v2 of a, newer", "index v1")); st[0] != PresentDifferent {
			t.Errorf("status = %s, want %s", st[0], PresentDifferent)
		}
	})
	t.Run("an unreadable record licenses nothing", func(t *testing.T) {
		h := newUpdateHost(t)
		writeFile(t, filepath.Join(job.Dir(h.p.DataDir, h.jobID), "installed.json"), "{not json")
		if st := h.diff(t, h.manifest("v2 of a, newer", "index v1")); st[0] != PresentDifferent {
			t.Errorf("status = %s, want %s", st[0], PresentDifferent)
		}
	})
	t.Run("git's index keeps its own rule", func(t *testing.T) {
		h := newUpdateHost(t)
		// Unchanged on the destination and different on the source — the
		// very case an ordinary file is updated in. The index is not: a
		// status query rewrites it on either host.
		if st := h.diff(t, h.manifest("v1 of a", "index as the source has it now")); st[1] != PresentDifferentInGitDir {
			t.Errorf("index status = %s, want %s", st[1], PresentDifferentInGitDir)
		}
	})
	t.Run("a stale staged copy of the same size is sent again", func(t *testing.T) {
		h := newUpdateHost(t)
		writeFile(t, StagedPath(h.staging, 0), "v2 of a, NEWER")
		m := h.manifest("v3 of a, newer", "index v1")
		if st := h.diff(t, m); st[0] != UpdateCandidate {
			t.Errorf("status = %s, want %s", st[0], UpdateCandidate)
		}
		// Diff also runs at preflight and removes nothing here; it is the
		// transfer step's Receive that replaces the stale copy.
		if got := mustRead(t, StagedPath(h.staging, 0)); got != "v2 of a, NEWER" {
			t.Errorf("Diff changed the staged copy: %q", got)
		}
		src := filepath.Join(t.TempDir(), "a.go")
		writeFile(t, src, "v3 of a, newer")
		m.Entries[0].Src = src
		var stream bytes.Buffer
		if err := Send(context.Background(), m, Need(m, h.diff(t, m)), &stream, nil); err != nil {
			t.Fatal(err)
		}
		if err := Receive(context.Background(), m, &stream, h.staging, nil); err != nil {
			t.Fatal(err)
		}
		if got := mustRead(t, StagedPath(h.staging, 0)); got != "v3 of a, newer" {
			t.Errorf("after the transfer the staged copy is %q", got)
		}
		if st := h.diff(t, m); st[0] != StagedUpdate {
			t.Errorf("status = %s, want %s", st[0], StagedUpdate)
		}
	})
}

// TestUpdatableLeavesSessionFilesAndDeferredEntriesAlone: the replacement
// is for regular repository files only.
func TestUpdatableLeavesSessionFilesAndDeferredEntriesAlone(t *testing.T) {
	for name, tc := range map[string]struct {
		e    Entry
		want bool
	}{
		"repo file":        {Entry{Category: session.CatRepo, Dst: "/r/a", Mode: 0o644}, true},
		"worktree file":    {Entry{Category: session.CatWorktree, Dst: "/r/w/a", Mode: 0o644}, true},
		"session file":     {Entry{Category: session.CatSession, Dst: "/c/projects/p/x.jsonl", Mode: 0o600, FFAllowed: true}, false},
		"session sidecar":  {Entry{Category: session.CatSession, Dst: "/c/todos/x.json", Mode: 0o600}, false},
		"capture":          {Entry{Category: session.CatCapture, Dst: "/d/jobs/j/capture.txt", Mode: 0o600}, false},
		"deferred":         {Entry{Category: session.CatWorktree, Dst: "/r/a", Mode: 0o644, Deferred: true}, false},
		"symlink":          {Entry{Category: session.CatRepo, Dst: "/r/l", Mode: uint32(os.ModeSymlink | 0o777)}, false},
		"directory":        {Entry{Category: session.CatRepo, Dst: "/r/d", Mode: uint32(os.ModeDir | 0o755)}, false},
		"git index":        {Entry{Category: session.CatRepo, Dst: "/r/.git/index", Mode: 0o644}, false},
		"worktree's index": {Entry{Category: session.CatRepo, Dst: "/r/.git/worktrees/w/index", Mode: 0o644}, false},
	} {
		g := NewGitPaths(&Manifest{Roots: declRoots("/r"), Entries: []Entry{tc.e}})
		if got := updatable(tc.e, g); got != tc.want {
			t.Errorf("%s: updatable = %v, want %v", name, got, tc.want)
		}
	}
}

// TestInstallReplacesAFileThisJobPlacedWithTheNewerCopy: the replacement
// itself, and its bookkeeping — the report names the id, and the record now
// holds the new hash, so a second change on the source can follow it and
// abandon can still delete what the job installed.
func TestInstallReplacesAFileThisJobPlacedWithTheNewerCopy(t *testing.T) {
	h := newUpdateHost(t)
	dst := filepath.Join(h.root, "a.go")
	m := h.manifest("v2 of a, newer", "index v1")
	writeFile(t, StagedPath(h.staging, 0), "v2 of a, newer")
	rep, err := Install(context.Background(), m, h.diff(t, m), h.staging, h.p, InstallExtras{})
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if len(rep.UpdatedIDs) != 1 || rep.UpdatedIDs[0] != 0 || len(rep.InstalledIDs) != 0 || rep.ForceOverwritten != 0 {
		t.Errorf("report = %+v, want UpdatedIDs [0] and nothing else placed", rep)
	}
	if got := mustRead(t, dst); got != "v2 of a, newer" {
		t.Errorf("destination holds %q", got)
	}
	if st := h.diff(t, m); st[0] != PresentSame {
		t.Errorf("after the update: %s, want %s", st[0], PresentSame)
	}
	// A third version follows the second: the record moved with the file.
	m3 := h.manifest("v3", "index v1")
	if st := h.diff(t, m3); st[0] != UpdateCandidate {
		t.Errorf("a later change on the source: %s, want %s", st[0], UpdateCandidate)
	}
	removed, err := Uninstall(m, h.p)
	if err != nil || !contains(removed, dst) {
		t.Errorf("Uninstall removed %v (%v), want the updated file among them", removed, err)
	}
}

// TestInstallNeverReplacesOnTheStatusAlone: Install establishes every
// condition again itself. A status map that says staged-update — stale
// because the destination's file changed after Diff ran, or simply hostile
// — replaces nothing.
func TestInstallNeverReplacesOnTheStatusAlone(t *testing.T) {
	hostile := map[int]Status{0: StagedUpdate, 1: PresentSame}
	t.Run("the file changed after the diff", func(t *testing.T) {
		h := newUpdateHost(t)
		dst := filepath.Join(h.root, "a.go")
		m := h.manifest("v2 of a, newer", "index v1")
		writeFile(t, StagedPath(h.staging, 0), "v2 of a, newer")
		st := h.diff(t, m)
		writeFile(t, dst, "edited on the destination, just now")
		_, err := Install(context.Background(), m, st, h.staging, h.p, InstallExtras{})
		if err == nil || !strings.Contains(err.Error(), dst) || !strings.Contains(err.Error(), "not the one this job installed") {
			t.Fatalf("err = %v, want a refusal naming %s", err, dst)
		}
		if got := mustRead(t, dst); got != "edited on the destination, just now" {
			t.Errorf("destination content was overwritten: %q", got)
		}
	})
	t.Run("a file this job never placed", func(t *testing.T) {
		h := newUpdateHost(t)
		dst := filepath.Join(h.root, "a.go")
		if err := os.Remove(filepath.Join(job.Dir(h.p.DataDir, h.jobID), "installed.json")); err != nil {
			t.Fatal(err)
		}
		m := h.manifest("v2 of a, newer", "index v1")
		writeFile(t, StagedPath(h.staging, 0), "v2 of a, newer")
		if _, err := Install(context.Background(), m, hostile, h.staging, h.p, InstallExtras{}); err == nil {
			t.Fatal("Install replaced a file with no record that this job placed it")
		}
		if got := mustRead(t, dst); got != "v1 of a" {
			t.Errorf("destination content was overwritten: %q", got)
		}
	})
	t.Run("the git index", func(t *testing.T) {
		h := newUpdateHost(t)
		m := h.manifest("v1 of a", "index as the source has it now")
		writeFile(t, StagedPath(h.staging, 1), "index as the source has it now")
		if _, err := Install(context.Background(), m, map[int]Status{0: PresentSame, 1: StagedUpdate}, h.staging, h.p, InstallExtras{}); err == nil {
			t.Fatal("Install replaced the git index")
		}
		if got := mustRead(t, filepath.Join(h.root, ".git", "index")); got != "index v1" {
			t.Errorf("the index was overwritten: %q", got)
		}
	})
	t.Run("a staged copy that is not the manifest's", func(t *testing.T) {
		h := newUpdateHost(t)
		m := h.manifest("v2 of a, newer", "index v1")
		writeFile(t, StagedPath(h.staging, 0), "v2 of a, NEWER")
		if _, err := Install(context.Background(), m, hostile, h.staging, h.p, InstallExtras{}); err == nil {
			t.Fatal("Install placed a staged copy that does not match the manifest hash")
		}
		if got := mustRead(t, filepath.Join(h.root, "a.go")); got != "v1 of a" {
			t.Errorf("destination content was overwritten: %q", got)
		}
	})
	t.Run("not staged yet", func(t *testing.T) {
		h := newUpdateHost(t)
		m := h.manifest("v2 of a, newer", "index v1")
		_, err := Install(context.Background(), m, h.diff(t, m), h.staging, h.p, InstallExtras{})
		if err == nil || !strings.Contains(err.Error(), string(UpdateCandidate)) {
			t.Fatalf("err = %v, want a refusal naming %s", err, UpdateCandidate)
		}
	})
}
