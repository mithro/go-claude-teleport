package transfer

import (
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/mithro/go-claude-teleport/internal/job"
)

// GitPaths tells, for the destination paths of ONE manifest, which are part
// of a git directory rather than of a working tree. Both ends ask it — the
// destination before it replaces a file (update.go), the driver when it
// words a stop — so both answer alike from the manifest; the destination
// also counts what it sees itself (DestGitPaths).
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
//
// The destination asks DestGitPaths instead, which also looks at its own
// disk and at the full manifest it saved: the manifest Install is given
// may be a reduced one.
type GitPaths struct {
	roots []Root
	heads map[string]bool // directories the manifest places a HEAD in
	bare  map[string]bool // those of them that also have objects and refs

	// onDisk also counts a directory that is, on this host, a git
	// directory (see gitDirOnDisk). disk keeps the answers: every "yes",
	// and with keepNo every "no" too. Diff sets keepNo, since it only
	// reads; Install does not, since it places a repository's files one by
	// one and a directory that is not a git directory yet may become one.
	onDisk bool
	keepNo bool
	disk   map[string]bool
}

// NewGitPaths reads m's entries once.
func NewGitPaths(m *Manifest) *GitPaths {
	return newGitPaths(m.Roots, m.Entries)
}

// DestGitPaths is GitPaths as the destination must ask it, from what it
// can see itself rather than from the manifest it was handed alone.
//
// The manifest Install places is not the whole transfer: the driver leaves
// out what the destination now owns, and what this job installed and the
// destination has changed since ("settled"). A bare repository's HEAD
// changed on the destination is settled, so a reduced manifest has no HEAD
// for it, and its refs would read as working-tree files; likewise a
// submodule's index whose HEAD is not in the manifest is not known to be
// an index. So the destination counts, besides m's entries,
//
//   - the entries of the full manifest it saved at manifest-diff
//     (jobs/<id>/manifest.json), when that is this job's; and
//   - every directory below the entry's declared root that is a git
//     directory on its own disk (gitDirOnDisk).
//
// Each only ever adds paths, so neither can make a reduced manifest, a
// missing or stale saved one, or a HEAD deleted on the destination turn
// anything that is part of a git directory into a working-tree file.
func DestGitPaths(m *Manifest, dataDir string) *GitPaths {
	entries := m.Entries
	// A saved manifest that is missing, unreadable or another job's is
	// passed over without a word: manifest-diff rewrites it just before
	// every Install, and the disk is still looked at.
	if job.ValidateID(m.JobID) == nil {
		if full, err := Load(filepath.Join(job.Dir(dataDir, m.JobID), "manifest.json")); err == nil && full.JobID == m.JobID {
			entries = append(append([]Entry(nil), m.Entries...), full.Entries...)
		}
	}
	g := newGitPaths(m.Roots, entries)
	g.onDisk, g.disk = true, map[string]bool{}
	return g
}

func newGitPaths(roots []Root, entries []Entry) *GitPaths {
	g := &GitPaths{roots: roots, heads: map[string]bool{}, bare: map[string]bool{}}
	for _, e := range entries {
		if filepath.Base(e.Dst) == "HEAD" {
			g.heads[filepath.Dir(filepath.Clean(e.Dst))] = true
		}
	}
	if len(g.heads) == 0 {
		return g
	}
	objects, refs := map[string]bool{}, map[string]bool{}
	for _, e := range entries {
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
	c := filepath.Clean(dst)
	// The disk is asked only about directories below the entry's root, as
	// for the ".git" component above: the declared root and what holds it
	// are not part of the transfer. A path under no root is not looked
	// for on disk (the validator refuses such an entry anyway).
	root, onDisk := entryRoot(c, g.roots)
	for p := c; ; {
		parent := filepath.Dir(p)
		if parent == p {
			return false
		}
		if g.bare[parent] {
			return true
		}
		if onDisk && parent == filepath.Clean(root.Path) {
			onDisk = false // at the root: nothing at or above it is asked
		}
		if onDisk && g.gitDirOnDisk(parent) {
			return true
		}
		p = parent
	}
}

// gitDirOnDisk reports, for a GitPaths that looks at the disk, whether dir
// is a git directory here, by the test git itself applies to a candidate
// directory: objects and refs that are directories (or symlinks to
// directories: git follows them), and a HEAD that is either a symbolic ref
// ("ref: refs/…", or a symlink into refs/) or begins with an object id (40
// hex digits or more). A HEAD file with other content does not make one,
// so an ordinary directory that happens to hold files of those names is
// not taken for a repository.
func (g *GitPaths) gitDirOnDisk(dir string) bool {
	if !g.onDisk {
		return false
	}
	if is, ok := g.disk[dir]; ok {
		return is
	}
	is := isDirAt(filepath.Join(dir, "objects")) && isDirAt(filepath.Join(dir, "refs")) && validHEAD(filepath.Join(dir, "HEAD"))
	if is || g.keepNo {
		g.disk[dir] = is
	}
	return is
}

// isDirAt reports whether path is a directory, following a symlink as git
// does for objects and refs (TestObjectsAndRefsMayBeSymlinksToDirectories,
// checked against git 2.47). HEAD is not asked this: validHEAD reads it
// without following.
func isDirAt(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

// validHEAD is git's validate_headref: a symlink to refs/…, or a regular
// file that holds "ref:" followed by refs/…, or begins with an object id.
// Checked against git 2.47's own answer (`git rev-parse --git-dir` in such a
// directory) for each case in TestAGitDirectoryOnDiskNeedsAValidHEAD.
func validHEAD(path string) bool {
	st, err := os.Lstat(path)
	if err != nil {
		return false
	}
	if st.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(path)
		return err == nil && strings.HasPrefix(target, "refs/")
	}
	if !st.Mode().IsRegular() {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 256)
	n, _ := io.ReadFull(f, buf)
	s := string(buf[:n])
	// As git: after "ref:" any of git's whitespace (space, \t, \n, \r — not
	// \v or \f) is skipped; an object id is read from the start of the file
	// and nothing after it is looked at.
	if rest, ok := strings.CutPrefix(s, "ref:"); ok {
		return strings.HasPrefix(strings.TrimLeft(rest, " \t\n\r"), "refs/")
	}
	return len(s) >= 40 && isHex(s[:40])
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
			return false
		}
	}
	return true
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
	if g.heads[filepath.Dir(c)] || g.gitDirOnDisk(filepath.Dir(c)) {
		return true
	}
	isGit := func(i int) bool { return i >= 0 && strings.EqualFold(parts[i], ".git") }
	n := len(parts)
	return isGit(n-2) || (n >= 4 && parts[n-3] == "worktrees" && isGit(n-4))
}
