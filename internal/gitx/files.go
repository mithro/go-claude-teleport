package gitx

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/gitignore"

	"github.com/mithro/go-claude-teleport/internal/session"
)

// walkOptions controls one directory walk.
type walkOptions struct {
	root     string
	category session.Category
	// entryRoot and prefix are set only for the nested walk of a gitlink
	// directory (walkGitlink): the walk starts at root, but its entries
	// belong to the enclosing checkout, so they are rooted at entryRoot
	// ("" = root) and their paths carry prefix ("vendor/lib/"). Ignore
	// rules and the index are always consulted with the path relative to
	// root; excludes and entries use the prefixed one.
	entryRoot string
	prefix    string
	skipDirs  map[string]bool   // absolute dirs never entered
	excludes  []string          // path.Match patterns on the slash-relative path
	matcher   gitignore.Matcher // nil = no ignore handling
	// tracked is what the index at root tracks. A path the matcher calls
	// ignored still travels when it is tracked (issue #22): git itself
	// only applies ignore rules to UNTRACKED paths, so a file committed
	// under an ignored directory is as much part of the checkout as any
	// other, and leaving it behind shows up as a deletion on the
	// destination. nil = nothing is tracked.
	tracked *trackedSet
	// onIgnored, when set, is called for every path skipped because it is
	// ignored and untracked — once for a skipped directory, not once per
	// file below it. IgnoredSummaryOf uses it to say what is left behind.
	// An error it returns ends the walk.
	onIgnored func(abs, rel string, isDir bool) error
	// onVisit, when set, is called for every path the walk reaches; an
	// error it returns ends the walk (IgnoredSummaryOf's work budget).
	onVisit func() error
	// noEntries makes the walk a traversal only: no FileEntry is built (an
	// lstat each) or kept. For a caller that wants onIgnored and nothing
	// else, on a tree that may hold hundreds of thousands of files.
	noEntries bool
}

// trackedSet is the set of paths one index tracks, plus every directory
// that holds one of them, so walk can tell in O(1) whether an ignored
// directory must still be entered.
type trackedSet struct {
	files    map[string]bool // slash-relative paths of index entries
	dirs     map[string]bool // every ancestor directory of a path in files or gitlinks
	gitlinks map[string]bool // paths of gitlink (submodule) entries: directories on disk
}

func (t *trackedSet) file(rel string) bool    { return t != nil && t.files[rel] }
func (t *trackedSet) dir(rel string) bool     { return t != nil && t.dirs[rel] }
func (t *trackedSet) gitlink(rel string) bool { return t != nil && t.gitlinks[rel] }

// trackedIn reads the index of the checkout at root: the main checkout's
// .git/index, or a linked worktree's own .git/worktrees/<name>/index —
// EnableDotGitCommonDir is what makes go-git pick the right one, exactly as
// Inspect opens the repository.
//
// A gitlink (submodule) entry names a directory, so it is kept apart from
// the files: walk enters it instead of listing it (see walkGitlink).
func trackedIn(root string) (*trackedSet, error) {
	repo, err := git.PlainOpenWithOptions(root, &git.PlainOpenOptions{EnableDotGitCommonDir: true})
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", root, err)
	}
	idx, err := repo.Storer.Index()
	if err != nil {
		return nil, fmt.Errorf("index of %s: %w", root, err)
	}
	t := &trackedSet{files: map[string]bool{}, dirs: map[string]bool{}, gitlinks: map[string]bool{}}
	for _, e := range idx.Entries {
		if e.Mode == filemode.Submodule {
			t.gitlinks[e.Name] = true
		} else {
			t.files[e.Name] = true
		}
		for d := path.Dir(e.Name); d != "." && !t.dirs[d]; d = path.Dir(d) {
			t.dirs[d] = true
		}
	}
	return t, nil
}

// Files lists what to move for the plan (spec §8).
func Files(p *Plan, excludes []string, includeIgnored bool) ([]session.FileEntry, error) {
	switch p.Mode {
	case ModeNotRepo:
		return walk(walkOptions{root: p.SrcWorktree, category: session.CatWorktree, excludes: excludes})
	case ModeFreshMain:
		return filesFreshMain(p, excludes, includeIgnored)
	case ModeExistingMain:
		return filesExistingMain(p, excludes)
	}
	return nil, fmt.Errorf("gitx.Files: unknown mode %q", p.Mode)
}

func filesFreshMain(p *Plan, excludes []string, includeIgnored bool) ([]session.FileEntry, error) {
	info, err := Inspect(p.SrcWorktree)
	if err != nil {
		return nil, err
	}
	// Other linked worktrees do not travel: skip both their checkouts and
	// their .git/worktrees/<name> metadata. The names come straight from
	// the repository's own worktree list, so no second round of link-file
	// parsing (and no way for a missing link file to be swallowed) is
	// needed here.
	others, err := linkedWorktrees(info.CommonDir)
	if err != nil {
		return nil, err
	}
	skip := map[string]bool{}
	for name, dir := range others {
		if name == info.WorktreeName {
			continue
		}
		skip[dir] = true
		skip[filepath.Join(info.CommonDir, "worktrees", name)] = true
	}
	// The tracked set is only needed to overrule the matcher, so neither is
	// read under --include-ignored (everything travels then anyway).
	var mainMatcher gitignore.Matcher
	var mainTracked *trackedSet
	if !includeIgnored {
		if mainMatcher, err = ignoreMatcher(p.SrcMain); err != nil {
			return nil, err
		}
		if mainTracked, err = trackedIn(p.SrcMain); err != nil {
			return nil, err
		}
	}
	entries, err := walk(walkOptions{root: p.SrcMain, category: session.CatRepo, skipDirs: skip, excludes: excludes, matcher: mainMatcher, tracked: mainTracked})
	if err != nil {
		return nil, err
	}
	if !p.Linked {
		return entries, nil
	}
	// A linked worktree usually lives under M/.worktrees/<n> and was just
	// walked as part of M — unless it lives elsewhere. Either way, list it
	// separately as CatWorktree with its own ignore rules, and drop any
	// duplicates from the main walk.
	var wtMatcher gitignore.Matcher
	var wtTracked *trackedSet
	if !includeIgnored {
		if wtMatcher, err = ignoreMatcher(p.SrcWorktree); err != nil {
			return nil, err
		}
		if wtTracked, err = trackedIn(p.SrcWorktree); err != nil {
			return nil, err
		}
	}
	wt, err := walk(walkOptions{root: p.SrcWorktree, category: session.CatWorktree, excludes: excludes, matcher: wtMatcher, tracked: wtTracked})
	if err != nil {
		return nil, err
	}
	var out []session.FileEntry
	for _, e := range entries {
		abs := e.Path()
		if abs == p.SrcWorktree || strings.HasPrefix(abs, p.SrcWorktree+string(filepath.Separator)) {
			continue
		}
		out = append(out, e)
	}
	return append(out, wt...), nil
}

func filesExistingMain(p *Plan, excludes []string) ([]session.FileEntry, error) {
	var rel []string
	rel = append(rel, p.Dirty.Staged...)
	rel = append(rel, p.Dirty.Modified...)
	rel = append(rel, p.Dirty.Untracked...)
	sort.Strings(rel)
	var out []session.FileEntry
	seen := map[string]bool{}
	for _, r := range rel {
		if seen[r] || excluded(r, excludes) {
			continue
		}
		seen[r] = true
		e, err := entryFor(p.SrcWorktree, r, session.CatWorktree)
		if err != nil {
			if os.IsNotExist(err) {
				continue // staged then deleted from disk: nothing to carry
			}
			return nil, err
		}
		out = append(out, e)
	}
	idx, err := entryFor(p.SrcMain, p.IndexRel, session.CatRepo)
	if err != nil {
		return nil, fmt.Errorf("index file: %w", err)
	}
	return append(out, idx), nil
}

// ignoreMatcher reads every .gitignore under root plus .git/info/exclude.
func ignoreMatcher(root string) (gitignore.Matcher, error) {
	fsys := osfs.New(root)
	ps, err := gitignore.ReadPatterns(fsys, nil)
	if err != nil {
		return nil, fmt.Errorf("read .gitignore under %s: %w", root, err)
	}
	return gitignore.NewMatcher(ps), nil
}

func excluded(rel string, globs []string) bool {
	for _, g := range globs {
		if ok, _ := path.Match(g, rel); ok {
			return true
		}
		if ok, _ := path.Match(g, path.Base(rel)); ok {
			return true
		}
	}
	return false
}

func entryFor(root, rel string, cat session.Category) (session.FileEntry, error) {
	abs := filepath.Join(root, filepath.FromSlash(rel))
	st, err := os.Lstat(abs)
	if err != nil {
		return session.FileEntry{}, err
	}
	e := session.FileEntry{Root: root, Rel: rel, Category: cat, Size: st.Size(), Mode: st.Mode(), ModTime: st.ModTime()}
	if st.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(abs)
		if err != nil {
			return session.FileEntry{}, err
		}
		e.Symlink = target
		e.Size = 0
	}
	if st.IsDir() {
		e.Size = 0
	}
	return e, nil
}

// walk lists everything under o.root that travels.
//
// Ignore handling follows git: a rule only ever hides an UNTRACKED path.
// So a path the matcher calls ignored is still listed when the index
// tracks it, and an ignored directory is still entered when a tracked file
// lies somewhere below it. Inside such a directory every untracked path
// stays skipped — the directory's ignored-ness is inherited explicitly
// (ignoredDirs) rather than by asking the matcher about the nested path,
// because whether a pattern like "/tmp/" or "a/b/" also matches "tmp/x" is
// not something the matcher documents. That is also git's own rule: a file
// cannot be re-included once a parent directory is excluded.
//
// A tracked gitlink (submodule) is the one tracked DIRECTORY. Wherever it
// lies, ignored path or not, it is handed to walkGitlink.
func walk(o walkOptions) ([]session.FileEntry, error) {
	var out []session.FileEntry
	entryRoot := o.entryRoot
	if entryRoot == "" {
		entryRoot = o.root
	}
	ignoredDirs := map[string]bool{} // ignored directories entered for their tracked content
	err := filepath.WalkDir(o.root, func(abs string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if o.skipDirs[abs] {
			return filepath.SkipDir
		}
		if o.onVisit != nil {
			if err := o.onVisit(); err != nil {
				return err
			}
		}
		rel, err := filepath.Rel(o.root, abs)
		if err != nil {
			return err
		}
		if rel == "." {
			rel = ""
		}
		rel = filepath.ToSlash(rel)
		// full is the path within the enclosing checkout: rel itself,
		// except in a gitlink's nested walk.
		full := strings.TrimSuffix(o.prefix+rel, "/")
		if rel != "" {
			if excluded(full, o.excludes) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			// Before any ignore rule is consulted: a gitlink is tracked,
			// and what applies below it is the submodule's business.
			if d.IsDir() && o.tracked.gitlink(rel) {
				sub, err := walkGitlink(o, abs, entryRoot, full)
				if err != nil {
					return err
				}
				out = append(out, sub...)
				return filepath.SkipDir
			}
			inGit := rel == ".git" || strings.HasPrefix(rel, ".git/")
			if o.matcher != nil && !inGit && (ignoredDirs[path.Dir(rel)] || o.matcher.Match(strings.Split(rel, "/"), d.IsDir())) {
				switch {
				case d.IsDir() && o.tracked.dir(rel):
					ignoredDirs[rel] = true
				case !d.IsDir() && o.tracked.file(rel):
					// tracked: travels whatever the ignore rules say
				default:
					if o.onIgnored != nil {
						if err := o.onIgnored(abs, full, d.IsDir()); err != nil {
							return err
						}
					}
					if d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
			}
		}
		if o.noEntries {
			return nil
		}
		e, err := entryFor(entryRoot, full, o.category)
		if err != nil {
			return err
		}
		if e.Mode&(os.ModeSocket|os.ModeNamedPipe|os.ModeDevice|os.ModeCharDevice) != 0 {
			return nil // spec §7.1: sockets, fifos, devices are skipped (listed by the manifest builder)
		}
		out = append(out, e)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk %s: %w", o.root, err)
	}
	return out, nil
}

// walkGitlink lists the directory of a tracked gitlink (submodule).
//
// A submodule is a checkout of its own, and is walked as one — the way git
// itself treats it: the ignore rules found under it apply, and its own
// index (when it is initialised) feeds the tracked-files rule, so a file
// the submodule tracks under a path the submodule ignores travels like any
// other tracked file. Without that the destination's submodule reports the
// file deleted and the enclosing checkout reports the submodule modified.
//
// The enclosing checkout's rules stop at the gitlink, in both directions.
// One that covers the gitlink's path (an ignored vendor/) does not hide
// it: the gitlink is tracked, so its directory must exist on the
// destination — a missing one shows as a deleted submodule even when it
// was only ever an empty, uninitialised directory. And one that happens to
// match a name inside the submodule does not reach in.
//
// Every gitlink goes through here, ignored path or not, so the two cannot
// differ. --exclude patterns keep matching the path within the enclosing
// checkout.
func walkGitlink(o walkOptions, abs, entryRoot, full string) ([]session.FileEntry, error) {
	sub := o
	sub.root, sub.entryRoot, sub.prefix = abs, entryRoot, full+"/"
	var err error
	if sub.matcher, err = ignoreMatcher(abs); err != nil {
		return nil, err
	}
	// An uninitialised submodule is not a repository; neither is one whose
	// git directory go-git cannot open. Nothing is tracked there as far as
	// this walk can tell, which only means its own ignore rules apply in
	// full.
	if sub.tracked, err = trackedIn(abs); err != nil {
		sub.tracked = nil
	}
	return walk(sub)
}
