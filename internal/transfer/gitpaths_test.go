package transfer

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/mithro/go-claude-teleport/internal/session"
)

func gitPathsOf(root string, dsts ...string) *GitPaths {
	m := &Manifest{Roots: declRoots(root)}
	for i, d := range dsts {
		m.Entries = append(m.Entries, Entry{ID: i, Category: session.CatRepo, Dst: d, Mode: 0o644})
	}
	return NewGitPaths(m)
}

// Only the part of a path below its repository root decides: a repository
// that lives under a directory named ".git" (or "x.git", or ".git-stuff")
// has working-tree files like any other.
func TestGitPathsLookBelowTheRoot(t *testing.T) {
	for root, files := range map[string]map[string]bool{
		"/home/u/backup/.git/proj": {"a.go": false, ".git/config": true, "sub/.git": true},
		"/home/u/x.git/proj":       {"a.go": false, ".gitignore": false, ".github/workflows/x.yml": false, ".gitmodules": false},
		"/home/u/.git-stuff/proj":  {"a.go": false, ".git/refs/heads/main": true},
	} {
		g := gitPathsOf(root)
		for rel, want := range files {
			if got := g.InGitDir(filepath.Join(root, rel)); got != want {
				t.Errorf("root %s: InGitDir(%s) = %v, want %v", root, rel, got, want)
			}
		}
	}
	// A path under no declared root is judged whole.
	if !gitPathsOf("/home/u/proj").InGitDir("/home/u/other/.git/config") {
		t.Error("a path outside every root with a .git component must count as repository state")
	}
}

// On a case-insensitive filesystem .GIT/config is the repository's
// configuration, so the name is compared without regard to case.
func TestGitPathsIgnoreTheCaseOfDotGit(t *testing.T) {
	g := gitPathsOf("/r")
	for path, want := range map[string]bool{"/r/.GIT/config": true, "/r/.Git/refs/heads/main": true, "/r/sub/.GIT": true, "/r/.GITIGNORE": false} {
		if got := g.InGitDir(path); got != want {
			t.Errorf("InGitDir(%q) = %v, want %v", path, got, want)
		}
	}
	if !g.IsIndex("/r/.GIT/index") {
		t.Error(".GIT/index is a git index")
	}
}

// A bare repository kept in the working tree is recognised by what the
// manifest places in it — HEAD, objects and refs — whatever it is called.
func TestGitPathsRecogniseABareRepositoryByContent(t *testing.T) {
	bare := "/r/testdata/remote.git"
	g := gitPathsOf("/r",
		bare+"/HEAD", bare+"/config", bare+"/objects/ab/cdef", bare+"/refs/heads/main", bare+"/packed-refs",
		"/r/docs/HEAD", "/r/docs/refs/notes.md", // HEAD and refs, no objects: not a repository
		"/r/a.go")
	for path, want := range map[string]bool{
		bare + "/refs/heads/main": true,
		bare + "/HEAD":            true,
		bare + "/config":          true,
		bare + "/packed-refs":     true,
		bare + "/objects/ab/cdef": true,
		"/r/testdata/other.txt":   false,
		"/r/docs/refs/notes.md":   false,
		"/r/docs/HEAD":            false,
		"/r/a.go":                 false,
	} {
		if got := g.InGitDir(path); got != want {
			t.Errorf("InGitDir(%q) = %v, want %v", path, got, want)
		}
	}
}

// Every git index is one: the checkout's, a linked worktree's, a
// submodule's (also a nested one, and one whose name has a slash).
func TestGitPathsKnowEveryIndex(t *testing.T) {
	g := gitPathsOf("/r",
		"/r/.git/HEAD", "/r/.git/index",
		"/r/.git/worktrees/w/HEAD", "/r/.git/worktrees/w/index",
		"/r/.git/modules/m/HEAD", "/r/.git/modules/m/index",
		"/r/.git/modules/lib/foo/HEAD", "/r/.git/modules/lib/foo/index",
		"/r/.git/modules/m/modules/n/HEAD", "/r/.git/modules/m/modules/n/index",
		"/r/.git/logs/HEAD", "/r/.git/refs/heads/index")
	for path, want := range map[string]bool{
		"/r/.git/index":                     true,
		"/r/.git/worktrees/w/index":         true,
		"/r/.git/modules/m/index":           true,
		"/r/.git/modules/lib/foo/index":     true,
		"/r/.git/modules/m/modules/n/index": true,
		"/r/index":                          false,
		"/r/src/index":                      false,
		"/r/.git/index.lock":                false,
		"/r/worktrees/w/index":              false,
		"/r/.git/refs/heads/index":          false, // a branch named index
		"/r/.git/logs/index":                false,
		"/r/.git/modules/m/refs/index":      false,
	} {
		if got := g.IsIndex(path); got != want {
			t.Errorf("IsIndex(%q) = %v, want %v", path, got, want)
		}
	}
	// With the repository already on the destination the manifest carries
	// no HEAD; the two fixed places are still known.
	g = gitPathsOf("/r", "/r/.git/index")
	for path, want := range map[string]bool{"/r/.git/index": true, "/r/.git/worktrees/w/index": true, "/r/.git/modules/m/index": false} {
		if got := g.IsIndex(path); got != want {
			t.Errorf("without HEAD: IsIndex(%q) = %v, want %v", path, got, want)
		}
	}
}

// On a real destination a ref inside a bare repository in the working tree
// is exactly as this job placed it and the source's has moved on: it is not
// an update candidate, because the objects it names would not come along.
func TestARefInABareRepositoryInTheTreeIsNotUpdatable(t *testing.T) {
	h := newUpdateHost(t)
	bare := filepath.Join(h.root, "testdata", "remote.git")
	m := h.manifest("v1 of a", "index v1")
	for i, f := range []struct{ rel, content string }{{"HEAD", "ref: refs/heads/main\n"}, {"objects/ab/cd", "blob"}, {"refs/heads/main", "c1\n"}} {
		id := 2 + i
		m.Entries = append(m.Entries, Entry{ID: id, Category: session.CatRepo, Dst: filepath.Join(bare, f.rel), Size: int64(len(f.content)), Mode: 0o644, SHA256: sha(f.content)})
		writeFile(t, StagedPath(h.staging, id), f.content)
	}
	if _, err := Install(context.Background(), m, h.diff(t, m), h.staging, h.p, InstallExtras{}); err != nil {
		t.Fatal(err)
	}
	m.Entries[4].SHA256 = sha("c2\n")
	if st := h.diff(t, m); st[4] != PresentDifferentInGitDir {
		t.Errorf("ref status = %s, want %s", st[4], PresentDifferentInGitDir)
	}
}
