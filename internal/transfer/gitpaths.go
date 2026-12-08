package transfer

import (
	"path/filepath"
	"strings"
)

// GitPaths tells, for the destination paths of ONE manifest, which are part
// of a git directory rather than of a working tree. Both ends ask it — the
// destination before it replaces a file (update.go), the driver when it
// words a stop — so both answer alike, from the manifest alone.
//
// A path is in a git directory when
//
//   - below the repository root it belongs to, it has a ".git" component:
//     everything under a checkout's .git (refs, logs, HEAD, config, the
//     index, worktrees/<n>/…, modules/<m>/…), and the ".git" FILE of a
//     linked worktree or submodule. Only the part below the declared root
//     counts: a repository that itself lives under a directory named
//     ".git" has working-tree files like any other. The name is compared
//     without regard to case, since on a case-insensitive filesystem
//     ".GIT/config" is the repository's configuration;
//
//   - or it lies in a directory that the manifest shows to be a git
//     directory by content — it carries HEAD, and something at or below
//     objects and refs. That is a bare repository kept inside the working
//     tree (testdata/remote.git), whose refs are as dependent on its
//     objects as any other repository's.
type GitPaths struct {
	roots []Root
	heads map[string]bool // directories the manifest places a HEAD in
	bare  map[string]bool // those of them that also have objects and refs
}

// NewGitPaths reads m's entries once.
func NewGitPaths(m *Manifest) *GitPaths {
	g := &GitPaths{roots: m.Roots, heads: map[string]bool{}, bare: map[string]bool{}}
	for _, e := range m.Entries {
		if filepath.Base(e.Dst) == "HEAD" {
			g.heads[filepath.Dir(filepath.Clean(e.Dst))] = true
		}
	}
	if len(g.heads) == 0 {
		return g
	}
	objects, refs := map[string]bool{}, map[string]bool{}
	for _, e := range m.Entries {
		for p := filepath.Clean(e.Dst); ; {
			parent := filepath.Dir(p)
			if parent == p {
				break
			}
			if g.heads[parent] {
				switch filepath.Base(p) {
				case "objects":
					objects[parent] = true
				case "refs":
					refs[parent] = true
				}
			}
			p = parent
		}
	}
	for dir := range g.heads {
		if objects[dir] && refs[dir] {
			g.bare[dir] = true
		}
	}
	return g
}

// below returns dst's components below the declared root it belongs to
// (the longest one). A path under no declared root is taken whole, which
// can only make more of it count as repository state.
func (g *GitPaths) below(dst string) []string {
	c := filepath.Clean(dst)
	rel := c
	if root, ok := entryRoot(c, g.roots); ok {
		if r, err := filepath.Rel(root.Path, c); err == nil {
			rel = r
		}
	}
	return strings.Split(filepath.ToSlash(rel), "/")
}

// InGitDir reports whether dst is part of a git directory.
func (g *GitPaths) InGitDir(dst string) bool {
	for _, part := range g.below(dst) {
		if strings.EqualFold(part, ".git") {
			return true
		}
	}
	for p := filepath.Clean(dst); ; {
		parent := filepath.Dir(p)
		if parent == p {
			return false
		}
		if g.bare[parent] {
			return true
		}
		p = parent
	}
}

// IsIndex reports whether dst is a git index file: the file named index
// that sits next to a HEAD in a git directory. That is .git/index of a
// checkout, .git/worktrees/<name>/index of a linked worktree, and
// .git/modules/<m>/index of a submodule — git rewrites each of them on any
// status query, on either host, without anything having been staged.
//
// With the repository already on the destination the manifest carries the
// index alone, without its HEAD; the two fixed places are then recognised
// by their path.
func (g *GitPaths) IsIndex(dst string) bool {
	c := filepath.Clean(dst)
	if filepath.Base(c) != "index" || !g.InGitDir(c) {
		return false
	}
	parts := g.below(c)
	for _, part := range parts {
		if part == "refs" || part == "logs" || part == "objects" {
			return false
		}
	}
	if g.heads[filepath.Dir(c)] {
		return true
	}
	isGit := func(i int) bool { return i >= 0 && strings.EqualFold(parts[i], ".git") }
	n := len(parts)
	return isGit(n-2) || (n >= 4 && parts[n-3] == "worktrees" && isGit(n-4))
}
