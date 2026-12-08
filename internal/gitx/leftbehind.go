package gitx

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/go-git/go-git/v5"
)

// This file answers "what stays on the source?" (issue #22). A teleport
// deliberately leaves two things behind — the other linked worktrees and
// gitignored files — and the plan used to say nothing about either, so the
// first anyone heard of it was after the move. Both are facts only the
// source host can establish, so they are computed there (SourceFactsOf),
// cross the wire in SourceFacts and are copied into the Plan, which is what
// the renderer and a stored job's plan read.
//
// Everything here is a WARNING, never a refusal: a worktree whose status
// cannot be read, or an ignored tree that cannot be sized, is reported as
// such rather than failing a preflight that would otherwise succeed.

// OtherWorktree is a linked worktree of the repository other than the one
// the session runs in. Its branch travels (in fresh-main mode the whole
// object store and every ref does); its checkout does not, so uncommitted
// changes in it exist only on the source — the one thing git cannot
// recover afterwards.
//
// OtherWorktree is nested in SourceFacts and Plan, so it crosses the
// protocol and is persisted in the journal; the tags pin Go-name
// marshaling exactly, as on Plan.
type OtherWorktree struct {
	Path        string `json:"Path"`        // absolute checkout directory on the source
	Branch      string `json:"Branch"`      // "" when detached or unknown
	Head        string `json:"Head"`        // hex commit, "" when unknown
	Uncommitted int    `json:"Uncommitted"` // paths staged, modified, untracked or deleted
	StatusError string `json:"StatusError"` // why Branch/Head/Uncommitted could not be established, "" when they were
}

// IgnoredPath is one ignored, untracked path: a whole directory when the
// directory itself is ignored and holds nothing tracked, else a file.
type IgnoredPath struct {
	Path  string `json:"Path"`  // slash path relative to the main checkout, with a trailing "/" for a directory
	Files int    `json:"Files"` // files and symlinks at or below Path
	Bytes int64  `json:"Bytes"`
}

// IgnoredSummary is what --include-ignored would add to a fresh-main
// transfer: every gitignored, untracked file under the main checkout and
// the session's worktree. The other linked worktrees' checkouts are NOT
// counted — they never travel, with or without the flag, and are reported
// separately (OtherWorktree).
type IgnoredSummary struct {
	Files      int           `json:"Files"`
	Bytes      int64         `json:"Bytes"`
	Top        []IgnoredPath `json:"Top"`        // the largest ignored paths, largest first, at most maxIgnoredTop
	Paths      int           `json:"Paths"`      // how many ignored paths there are in all (Top may be shorter)
	Unreadable int           `json:"Unreadable"` // paths below an ignored directory that could not be read, so are not counted
	Error      string        `json:"Error"`      // why no summary could be made at all, "" when one was
}

// maxIgnoredTop bounds IgnoredSummary.Top: the plan names the few paths
// that account for the bulk (a virtualenv, node_modules, a build tree), not
// every stray *.pyc.
const maxIgnoredTop = 8

// OtherWorktreesOf describes every linked worktree registered under
// commonDir except the one named sessionName ("" when the session runs in
// the main checkout). A registration whose checkout directory is gone (a
// prunable worktree) is left out: there is nothing there to leave behind.
//
// Only a failure to read the worktree list itself is an error; anything
// that goes wrong inside one worktree lands in its StatusError.
func OtherWorktreesOf(commonDir, sessionName string) ([]OtherWorktree, error) {
	all, err := linkedWorktrees(commonDir)
	if err != nil {
		return nil, err
	}
	var out []OtherWorktree
	for name, dir := range all {
		if name == sessionName {
			continue
		}
		if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
			continue
		}
		ow := OtherWorktree{Path: dir}
		if err := ow.inspect(); err != nil {
			ow.StatusError = err.Error()
		}
		out = append(out, ow)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// inspect fills Branch, Head and Uncommitted from the checkout at Path.
// It is a cut-down Inspect: no root commit, no submodules, and an unborn
// HEAD or unreadable status is the caller's StatusError, not a failure.
func (ow *OtherWorktree) inspect() error {
	repo, err := git.PlainOpenWithOptions(ow.Path, &git.PlainOpenOptions{EnableDotGitCommonDir: true})
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	head, err := repo.Head()
	if err != nil {
		return fmt.Errorf("HEAD: %w", err)
	}
	// go-git reads a HEAD it cannot parse as the zero hash rather than
	// failing; a status computed against "no commit" would count every
	// file as a change, so that is reported as unreadable instead.
	if head.Hash().IsZero() {
		return errors.New("HEAD does not name a commit")
	}
	ow.Head = head.Hash().String()
	if head.Name().IsBranch() {
		ow.Branch = head.Name().Short()
	}
	wt, err := repo.Worktree()
	if err != nil {
		return err
	}
	status, err := wt.Status()
	if err != nil {
		return fmt.Errorf("status: %w", err)
	}
	// Counted per path, not per Dirty list: a file that is both staged and
	// modified again is one uncommitted change to the person reading.
	for _, fs := range status {
		if fs.Staging != git.Unmodified || fs.Worktree != git.Unmodified {
			ow.Uncommitted++
		}
	}
	return nil
}

// IgnoredSummaryOf sizes the gitignored, untracked content that a
// fresh-main transfer of mainDir skips. sessionName names the linked
// worktree the session runs in (as under .git/worktrees), "" when it runs
// in the main checkout. It never fails: a problem is reported in the
// summary's Error.
//
// It walks exactly as Files does — same matcher, same tracked-file rule,
// same skipping of the other linked worktrees — so the numbers are what
// --include-ignored would add, with one exception: --exclude patterns are
// not known here, so an ignored path that is also excluded is still
// counted.
func IgnoredSummaryOf(mainDir, sessionName string) *IgnoredSummary {
	s := &IgnoredSummary{}
	if err := s.collect(mainDir, sessionName); err != nil {
		return &IgnoredSummary{Error: err.Error()}
	}
	return s
}

func (s *IgnoredSummary) collect(mainDir, sessionName string) error {
	linked, err := linkedWorktrees(filepath.Join(mainDir, ".git"))
	if err != nil {
		return err
	}
	// No linked worktree's checkout is ever counted from the outside: the
	// others never travel, and the session's own is walked below with its
	// own ignore rules and index, as filesFreshMain does. This matters
	// most for the usual layout, where every worktree sits under one
	// ignored directory (.worktrees/) that would otherwise be sized whole.
	skip := map[string]bool{}
	for _, dir := range linked {
		skip[dir] = true
	}
	var paths []IgnoredPath
	roots := []string{mainDir}
	if dir, ok := linked[sessionName]; ok && sessionName != "" {
		roots = append(roots, dir)
	}
	for _, root := range roots {
		matcher, err := ignoreMatcher(root)
		if err != nil {
			return err
		}
		tracked, err := trackedIn(root)
		if err != nil {
			return err
		}
		// Paths are shown relative to the main checkout, so a path in the
		// session's worktree reads ".worktrees/feat/build/"; a worktree
		// kept outside the main checkout keeps its absolute path.
		prefix := ""
		if root != mainDir {
			prefix = root + "/"
			if rel, err := filepath.Rel(mainDir, root); err == nil && !strings.HasPrefix(rel, "..") {
				prefix = filepath.ToSlash(rel) + "/"
			}
		}
		// The main checkout's .git directory holds nothing an ignore rule
		// applies to, and can hold a very large number of loose objects.
		// (A linked worktree's .git is a FILE, and skipping a file by
		// SkipDir would end the walk of the directory holding it.)
		rootSkip := map[string]bool{filepath.Join(mainDir, ".git"): true}
		for dir := range skip {
			if dir != root {
				rootSkip[dir] = true
			}
		}
		_, err = walk(walkOptions{root: root, skipDirs: rootSkip, matcher: matcher, tracked: tracked,
			onIgnored: func(abs, rel string, isDir bool) error {
				p := IgnoredPath{Path: prefix + rel}
				if isDir {
					p.Path += "/"
				}
				s.Unreadable += p.measure(abs, rootSkip)
				if p.Files > 0 {
					paths = append(paths, p)
				}
				return nil
			}})
		if err != nil {
			return err
		}
	}
	for _, p := range paths {
		s.Files += p.Files
		s.Bytes += p.Bytes
	}
	s.Paths = len(paths)
	sort.SliceStable(paths, func(i, j int) bool {
		if paths[i].Bytes != paths[j].Bytes {
			return paths[i].Bytes > paths[j].Bytes
		}
		return paths[i].Path < paths[j].Path
	})
	if len(paths) > maxIgnoredTop {
		paths = paths[:maxIgnoredTop]
	}
	s.Top = paths
	return nil
}

// measure counts the files and bytes at or below abs, never entering a
// directory in skip, and returns how many paths it could not read. An
// unreadable path is skipped rather than reported as an error: ignored
// trees are where root-owned build output and container volumes live, and
// a transfer that does not send them must not fail for being unable to
// size them.
func (p *IgnoredPath) measure(abs string, skip map[string]bool) (unreadable int) {
	_ = filepath.WalkDir(abs, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			unreadable++
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if skip[path] {
				return filepath.SkipDir
			}
			return nil
		}
		// Sockets, fifos and devices never travel (walk skips them too).
		if d.Type()&(os.ModeSocket|os.ModeNamedPipe|os.ModeDevice|os.ModeCharDevice) != 0 {
			return nil
		}
		p.Files++
		if d.Type().IsRegular() {
			info, err := d.Info()
			if err != nil {
				unreadable++
				return nil
			}
			p.Bytes += info.Size()
		}
		return nil
	})
	return unreadable
}

// sessionWorktreeOf names the linked worktree whose index indexRel is
// (".git/worktrees/<name>/index"), "" for the main checkout's
// ".git/index". SourceFactsOf is handed the index path rather than the
// worktree, and the two determine each other (PlanTransfer builds one from
// the other), so this avoids a second argument that could disagree.
func sessionWorktreeOf(indexRel string) string {
	parts := strings.Split(indexRel, "/")
	if len(parts) == 4 && parts[0] == ".git" && parts[1] == "worktrees" && parts[3] == "index" {
		return parts[2]
	}
	return ""
}
