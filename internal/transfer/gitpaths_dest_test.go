package transfer

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-git/go-git/v5/plumbing/format/index"

	"github.com/mithro/go-claude-teleport/internal/job"
	"github.com/mithro/go-claude-teleport/internal/session"
)

// The manifest Install is given can be a reduced one: the driver leaves out
// what this job installed and the destination has changed since. A bare
// repository whose HEAD was changed on the destination then reaches Install
// without its HEAD; its refs must still be known as part of a git
// directory, so that the destination never replaces one.
func TestAReducedManifestDoesNotHideABareRepository(t *testing.T) {
	for _, tc := range []struct {
		name string
		// onDest acts as the destination's user on the installed HEAD;
		// saveFull says whether manifest-diff saved the full manifest.
		onDest   func(t *testing.T, head string)
		saveFull bool
	}{
		// HEAD is still on disk: the destination sees the repository itself.
		{"HEAD changed, no saved manifest", func(t *testing.T, head string) { writeFile(t, head, "ref: refs/heads/other\n") }, false},
		// HEAD is gone from disk: the full manifest saved at manifest-diff
		// still places one there.
		{"HEAD deleted, full manifest saved", func(t *testing.T, head string) {
			if err := os.Remove(head); err != nil {
				t.Fatal(err)
			}
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			h := &updateHost{p: hostPaths(home), jobID: "99999999-9999-4999-8999-999999999999", root: filepath.Join(home, "github", "proj")}
			h.staging = job.StagingDir(h.p.DataDir, h.jobID)
			bare := filepath.Join(h.root, "testdata", "r.git")
			ref := filepath.Join(bare, "refs", "heads", "main")
			files := []struct{ dst, content string }{
				{filepath.Join(bare, "HEAD"), "ref: refs/heads/main\n"},
				{filepath.Join(bare, "objects", "ab", "cdef"), "obj1"},
				{ref, "1111111111111111111111111111111111111111\n"},
			}
			mk := func(refContent string, withHead bool) *Manifest {
				m := &Manifest{Version: 1, JobID: h.jobID, SessionID: sid, Roots: declRoots(h.root), Attempt: "attempt-1"}
				for id, f := range files {
					c := f.content
					if id == 2 {
						c = refContent
					}
					if id == 0 && !withHead {
						continue
					}
					m.Entries = append(m.Entries, Entry{ID: id, Category: session.CatRepo, Dst: f.dst, Size: int64(len(c)), Mode: 0o644, SHA256: sha(c)})
				}
				return m
			}
			m := mk(files[2].content, true)
			for id, f := range files {
				writeFile(t, StagedPath(h.staging, id), f.content)
			}
			if _, err := Install(context.Background(), m, h.diff(t, m), h.staging, h.p, InstallExtras{}); err != nil {
				t.Fatal(err)
			}
			tc.onDest(t, files[0].dst)

			newRef := "2222222222222222222222222222222222222222\n"
			if tc.saveFull {
				if err := mk(newRef, true).Save(filepath.Join(job.Dir(h.p.DataDir, h.jobID), "manifest.json")); err != nil {
					t.Fatal(err)
				}
			}
			reduced := mk(newRef, false)
			writeFile(t, StagedPath(h.staging, 2), newRef)
			st := h.diff(t, reduced)
			if st[2] != PresentDifferentInGitDir {
				t.Errorf("status of the ref with a reduced manifest = %s, want %s", st[2], PresentDifferentInGitDir)
			}
			// Even told it is an update, Install refuses.
			st[2] = StagedUpdate
			if _, err := Install(context.Background(), reduced, st, h.staging, h.p, InstallExtras{}); err == nil {
				t.Error("Install replaced a file with a reduced manifest and a status that says so, without an error")
			}
			if got := mustRead(t, ref); got != files[2].content {
				t.Errorf("a ref inside a bare repository was replaced: now %q", got)
			}
		})
	}
}

// writeEmptyIndex writes a valid (empty) git index, so that the record of
// placing it can carry the digest of what it stages.
func writeEmptyIndex(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := index.NewEncoder(f).Encode(&index.Index{Version: 2}); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// A submodule's index installed from a manifest that does not carry its
// HEAD is still known to be an index, so the record of placing it keeps
// what it stages (abandon compares that, not the bytes git refreshes).
func TestASubmoduleIndexIsKnownWithoutItsHEADInTheManifest(t *testing.T) {
	for _, tc := range []struct {
		name string
		// prepare makes the destination know the module's git directory:
		// on disk, or from the saved full manifest.
		prepare func(t *testing.T, h *updateHost, modDir string, full *Manifest)
	}{
		// An earlier install placed the module's git directory, all but
		// its index; the saved manifest is not this job's.
		{"git directory on disk", func(t *testing.T, h *updateHost, modDir string, full *Manifest) {
			first := *full
			first.Entries = nil
			for _, e := range full.Entries {
				if e.ID != 1 {
					first.Entries = append(first.Entries, e)
				}
			}
			if _, err := Install(context.Background(), &first, h.diff(t, &first), h.staging, h.p, InstallExtras{}); err != nil {
				t.Fatal(err)
			}
		}},
		{"full manifest saved", func(t *testing.T, h *updateHost, _ string, full *Manifest) {
			if err := full.Save(filepath.Join(job.Dir(h.p.DataDir, h.jobID), "manifest.json")); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			h := &updateHost{p: hostPaths(home), jobID: "99999999-9999-4999-8999-999999999999", root: filepath.Join(home, "github", "proj")}
			h.staging = job.StagingDir(h.p.DataDir, h.jobID)
			modDir := filepath.Join(h.root, ".git", "modules", "m")
			idx := filepath.Join(modDir, "index")
			writeEmptyIndex(t, StagedPath(h.staging, 1))
			sum, size, err := HashFile(StagedPath(h.staging, 1))
			if err != nil {
				t.Fatal(err)
			}
			full := &Manifest{Version: 1, JobID: h.jobID, SessionID: sid, Roots: declRoots(h.root), Attempt: "attempt-1"}
			for id, f := range []struct{ rel, content string }{{"HEAD", "ref: refs/heads/main\n"}, {"index", ""}, {"objects/ab/cd", "blob"}, {"refs/heads/main", "c1\n"}} {
				e := Entry{ID: id, Category: session.CatRepo, Dst: filepath.Join(modDir, f.rel), Size: int64(len(f.content)), Mode: 0o644, SHA256: sha(f.content)}
				if id == 1 {
					e.Size, e.SHA256 = size, sum
				} else {
					writeFile(t, StagedPath(h.staging, id), f.content)
				}
				full.Entries = append(full.Entries, e)
			}
			tc.prepare(t, h, modDir, full)
			reduced := *full
			reduced.Entries = full.Entries[1:2]
			if _, err := Install(context.Background(), &reduced, h.diff(t, &reduced), h.staging, h.p, InstallExtras{}); err != nil {
				t.Fatal(err)
			}
			placed, err := loadInstalled(h.p.DataDir, h.jobID)
			if err != nil {
				t.Fatal(err)
			}
			if rec, ok := placed[idx]; !ok || rec.IndexSum == "" {
				t.Errorf("record of %s = %+v (found %v), want an IndexSum", idx, rec, ok)
			}
		})
	}
}
