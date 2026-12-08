package gitx

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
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
//
// It is also BOUNDED. These facts are gathered on every preflight, for
// repositories whose ignored trees (virtualenvs, node_modules, build
// output) and worktree counts are not known in advance, so each has a work
// budget and reports honestly when it ran out: "at least N files", "its
// status timed out". A warning that makes every teleport of a large
// repository slow would be turned off, which helps nobody.

// The budgets. Variables, not constants, only so the tests can shrink them
// and exercise the over-budget paths quickly and deterministically.
var (
	// ignoredSummaryMaxEntries and ignoredSummaryMaxTime bound one
	// IgnoredSummaryOf: the paths it may visit (every file of the checkout
	// plus every file below an ignored directory) and how long it may
	// take. Either running out ends the walk with Truncated set. Sizing a
	// file is an lstat, so the entry cap is roughly a cap on lstats.
	ignoredSummaryMaxEntries = 500_000
	ignoredSummaryMaxTime    = 2 * time.Second

	// otherWorktreeParallel worktrees are inspected at once, and each is
	// given otherWorktreeTimeout: go-git's status reads the whole checkout
	// and cannot be cancelled, so a slow one is abandoned (reported as
	// timed out) rather than waited for. An abandoned status keeps its
	// place among the otherWorktreeParallel until it really finishes, so
	// no more than that many ever run; otherWorktreesTimeout is what then
	// bounds the whole listing, however many worktrees there are. The
	// consequence: once otherWorktreeParallel statuses hang, they hold
	// every slot, and the worktrees queued behind them are never started —
	// they are reported "not inspected" when the overall budget ends.
	otherWorktreeParallel = 4
	otherWorktreeTimeout  = 10 * time.Second
	otherWorktreesTimeout = 30 * time.Second

	// inspectOtherWorktree is (*OtherWorktree).inspect; a test replaces it
	// with one that blocks.
	inspectOtherWorktree = (*OtherWorktree).inspect
)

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
	Path   string `json:"Path"`   // absolute checkout directory on the source (the registration under .git/worktrees when even that is unknown)
	Branch string `json:"Branch"` // "" when detached or unknown
	Head   string `json:"Head"`   // hex commit; "" when unknown or Unborn
	Unborn bool   `json:"Unborn"` // Branch has no commit yet (git checkout --orphan)
	// Uncommitted counts PATHS: every file that is staged, modified,
	// untracked or deleted. git status prints an untracked directory as
	// one line; here each file in it counts.
	Uncommitted int    `json:"Uncommitted"`
	StatusError string `json:"StatusError"` // why the fields above could not be established, "" when they were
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
// the session's worktree that the transfer's --exclude patterns do not
// match. The other linked worktrees' checkouts are NOT counted — they
// never travel, with or without the flag, and are reported separately
// (OtherWorktree).
type IgnoredSummary struct {
	Files      int           `json:"Files"`
	Bytes      int64         `json:"Bytes"`
	Top        []IgnoredPath `json:"Top"`        // the largest ignored paths, largest first, at most maxIgnoredTop
	Paths      int           `json:"Paths"`      // how many ignored paths were found in all (Top may be shorter)
	Unreadable int           `json:"Unreadable"` // paths below an ignored directory that could not be read, so are not counted
	Truncated  bool          `json:"Truncated"`  // the work budget ran out: Files, Bytes and Paths are lower bounds
	Error      string        `json:"Error"`      // why no summary could be made at all, "" when one was
}

// IgnoredScope says which checkouts an IgnoredSummary covers. The driver
// chooses it once it knows what the plan can show, so the source does not
// size a tree nobody will be told about — or one that is not part of the
// transfer at all.
type IgnoredScope string

const (
	// IgnoredAll: the main checkout and the session's worktree — what
	// --include-ignored would add to a fresh-main transfer.
	IgnoredAll IgnoredScope = ""
	// IgnoredSession: only the checkout the session runs in. For a
	// transfer into a repository that already exists on the destination,
	// which moves that checkout and nothing else.
	IgnoredSession IgnoredScope = "session"
	// IgnoredNone: no summary (SourceFacts.Ignored stays nil). For a
	// fresh-main transfer with --include-ignored, where the files travel.
	IgnoredNone IgnoredScope = "none"
)

// maxIgnoredTop bounds IgnoredSummary.Top: the plan names the few paths
// that account for the bulk (a virtualenv, node_modules, a build tree), not
// every stray *.pyc.
const maxIgnoredTop = 8

// OtherWorktreesOf describes every linked worktree registered under
// commonDir except the one named sessionName ("" when the session runs in
// the main checkout). A registration whose checkout directory is gone (a
// prunable worktree) is left out: there is nothing there to leave behind.
//
// Only a failure to read the worktree list itself is an error. Anything
// that goes wrong for one worktree — an unreadable registration, a status
// that fails or does not finish in otherWorktreeTimeout — lands in that
// entry's StatusError.
func OtherWorktreesOf(commonDir, sessionName string) ([]OtherWorktree, error) {
	dirs, unreadable, err := readLinkedWorktrees(commonDir)
	if err != nil {
		return nil, err
	}
	var out []OtherWorktree
	for name, why := range unreadable {
		if name != sessionName {
			out = append(out, OtherWorktree{Path: filepath.Join(commonDir, "worktrees", name), StatusError: why.Error()})
		}
	}
	for name, dir := range dirs {
		if name == sessionName {
			continue
		}
		if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
			continue
		}
		out = append(out, OtherWorktree{Path: dir})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })

	// Each status reads a whole checkout, so they run side by side — but
	// only a few at once: they compete for the same disk, and each holds
	// its checkout's file list in memory.
	overall := make(chan struct{})
	stop := time.AfterFunc(otherWorktreesTimeout, func() { close(overall) })
	defer stop.Stop()
	slots := make(chan struct{}, otherWorktreeParallel)
	// Read once, here: the goroutines below may outlive this call.
	inspect, timeout := inspectOtherWorktree, otherWorktreeTimeout
	var wg sync.WaitGroup
	for i := range out {
		if out[i].StatusError != "" {
			continue
		}
		wg.Add(1)
		go func(ow *OtherWorktree) {
			defer wg.Done()
			select {
			case slots <- struct{}{}:
				*ow = inspectWithin(*ow, inspect, timeout, overall, func() { <-slots })
			case <-overall:
				ow.StatusError = "not inspected: the plan's time budget for other worktrees ran out"
			}
		}(&out[i])
	}
	wg.Wait()
	return out, nil
}

// inspectWithin is inspect with two deadlines: its own timeout, and the
// overall one for the whole listing. go-git cannot be interrupted, so when
// either passes the status is left running and its result is dropped — it
// only reads, so nothing is harmed by letting it finish — and the worktree
// is reported as one whose status is not known. release is called when the
// status has REALLY finished, not when it was given up on: an abandoned
// one is still reading a checkout, and must keep counting against the
// number allowed to run at once.
func inspectWithin(ow OtherWorktree, inspect func(*OtherWorktree) error, timeout time.Duration, overall <-chan struct{}, release func()) OtherWorktree {
	done := make(chan OtherWorktree, 1)
	// The worktree is passed by value: the goroutine must not share ow
	// with the timeout branches below, which write to it.
	go func(w OtherWorktree) {
		defer release()
		if err := inspect(&w); err != nil {
			w.StatusError = err.Error()
		}
		done <- w
	}(ow)
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case w := <-done:
		return w
	case <-timer.C:
		ow.StatusError = fmt.Sprintf("timed out after %s", timeout)
	case <-overall:
		ow.StatusError = "not finished when the plan's time budget for other worktrees ran out"
	}
	return ow
}

// inspect fills Branch, Head, Unborn and Uncommitted from the checkout at
// Path. It is a cut-down Inspect: no root commit, no submodules, and an
// unreadable status is the caller's StatusError, not a failure.
func (ow *OtherWorktree) inspect() error {
	repo, err := git.PlainOpenWithOptions(ow.Path, &git.PlainOpenOptions{EnableDotGitCommonDir: true})
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	head, err := repo.Head()
	switch {
	case errors.Is(err, plumbing.ErrReferenceNotFound):
		// HEAD names a branch that has no commit yet (git checkout
		// --orphan, or a worktree added with --orphan). That is a state,
		// not a read failure: the branch is known, and everything staged
		// or lying in the checkout is uncommitted work like any other.
		ref, rerr := repo.Storer.Reference(plumbing.HEAD)
		if rerr != nil || ref.Type() != plumbing.SymbolicReference || !ref.Target().IsBranch() {
			return fmt.Errorf("HEAD: %w", err)
		}
		ow.Branch, ow.Unborn = ref.Target().Short(), true
	case err != nil:
		return fmt.Errorf("HEAD: %w", err)
	// go-git reads a HEAD it cannot parse as the zero hash rather than
	// failing; a status computed against "no commit" would count every
	// file as a change, so that is reported as unreadable instead.
	case head.Hash().IsZero():
		return errors.New("HEAD does not name a commit")
	default:
		ow.Head = head.Hash().String()
		if head.Name().IsBranch() {
			ow.Branch = head.Name().Short()
		}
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
	// modified again is one uncommitted path to the person reading.
	for _, fs := range status {
		if fs.Staging != git.Unmodified || fs.Worktree != git.Unmodified {
			ow.Uncommitted++
		}
	}
	return nil
}

// errBudgetSpent ends an IgnoredSummaryOf walk that has used its budget.
var errBudgetSpent = errors.New("work budget spent")

// walkBudget is the allowance of one IgnoredSummaryOf: so many paths
// visited, by such a time.
type walkBudget struct {
	left     int       // paths that may still be visited
	deadline time.Time // zero = no time limit
	visited  int
}

func newWalkBudget() *walkBudget {
	b := &walkBudget{left: ignoredSummaryMaxEntries}
	if ignoredSummaryMaxTime > 0 {
		b.deadline = time.Now().Add(ignoredSummaryMaxTime)
	}
	return b
}

// spend accounts for one visited path. The clock is read only every 64th
// path: reading it is cheap, but not free half a million times over.
func (b *walkBudget) spend() error {
	if b.left <= 0 {
		return errBudgetSpent
	}
	b.left--
	if b.visited%64 == 0 && !b.deadline.IsZero() && !time.Now().Before(b.deadline) {
		return errBudgetSpent
	}
	b.visited++
	return nil
}

// IgnoredSummaryOf sizes the gitignored, untracked content that a
// transfer of mainDir skips, over the checkouts scope names (nil for
// IgnoredNone). sessionName names the linked worktree the session runs in
// (as under .git/worktrees), "" when it runs in the main checkout. It
// never fails: a problem is reported in the summary's Error, and a tree
// too large for the budget in its Truncated.
//
// It walks exactly as Files does — same matcher, same tracked-file rule,
// same skipping of the other linked worktrees, same --exclude matching
// (excluded, on the path relative to the checkout being walked) — so the
// numbers are what --include-ignored would add to THIS transfer: a path
// that excludes matches is not counted, whether it is an ignored path
// itself or lies somewhere below an ignored directory, because
// --include-ignored would not send it either. A path the walk does not
// count still costs its place in the work budget.
func IgnoredSummaryOf(mainDir, sessionName string, scope IgnoredScope, excludes []string) *IgnoredSummary {
	if scope == IgnoredNone {
		return nil
	}
	s := &IgnoredSummary{}
	if err := s.collect(mainDir, sessionName, scope, excludes); err != nil {
		return &IgnoredSummary{Error: err.Error()}
	}
	return s
}

func (s *IgnoredSummary) collect(mainDir, sessionName string, scope IgnoredScope, excludes []string) error {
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
	roots := []string{mainDir}
	if dir, ok := linked[sessionName]; ok && sessionName != "" {
		if scope == IgnoredSession {
			roots = nil // the main checkout is not the session's
		}
		roots = append(roots, dir)
	}
	budget := newWalkBudget()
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
		// A traversal only: nothing is built or kept for the files that
		// are NOT ignored, which are most of them.
		// An excluded path never reaches onIgnored: walk drops it first,
		// as it does for the real file listing.
		_, err = walk(walkOptions{root: root, skipDirs: rootSkip, excludes: excludes, matcher: matcher, tracked: tracked,
			noEntries: true, onVisit: budget.spend,
			onIgnored: func(abs, rel string, isDir bool) error {
				p := IgnoredPath{Path: prefix + rel}
				if isDir {
					p.Path += "/"
				}
				unreadable, err := p.measure(abs, rel, rootSkip, excludes, budget)
				s.Unreadable += unreadable
				// Added even when the budget ran out part-way through it:
				// what was counted is a true lower bound.
				s.add(p)
				return err
			}})
		if errors.Is(err, errBudgetSpent) {
			s.Truncated = true
			return nil
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// add accounts for one ignored path and keeps Top the largest
// maxIgnoredTop seen so far, largest first (ties by path, so the result
// does not depend on walk order). Only those few are ever held: a tree
// with a hundred thousand stray ignored files costs a counter, not a list.
func (s *IgnoredSummary) add(p IgnoredPath) {
	if p.Files == 0 {
		return // an empty ignored directory: nothing would be sent
	}
	s.Files += p.Files
	s.Bytes += p.Bytes
	s.Paths++
	at := sort.Search(len(s.Top), func(i int) bool {
		t := s.Top[i]
		return t.Bytes < p.Bytes || t.Bytes == p.Bytes && t.Path > p.Path
	})
	if at >= maxIgnoredTop {
		return
	}
	s.Top = append(s.Top, IgnoredPath{})
	copy(s.Top[at+1:], s.Top[at:])
	s.Top[at] = p
	if len(s.Top) > maxIgnoredTop {
		s.Top = s.Top[:maxIgnoredTop]
	}
}

// measure counts the files and bytes at or below abs, never entering a
// directory in skip, and returns how many paths it could not read. rel is
// abs as the walk that found it names it (the slash path within the
// checkout): what lies below is matched against excludes by the path
// built on it, with the function walk itself uses, because that is the
// path the --include-ignored walk would test — an excluded file is not
// counted and an excluded directory is not entered. An
// unreadable path is skipped rather than reported as an error: ignored
// trees are where root-owned build output and container volumes live, and
// a transfer that does not send them must not fail for being unable to
// size them. The only error it returns is errBudgetSpent, with what it
// had counted until then left in p.
func (p *IgnoredPath) measure(abs, rel string, skip map[string]bool, excludes []string, budget *walkBudget) (unreadable int, err error) {
	err = filepath.WalkDir(abs, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			unreadable++
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if err := budget.spend(); err != nil {
			return err
		}
		// abs itself was tested by walk before it got here.
		if len(excludes) > 0 && path != abs {
			below := strings.TrimPrefix(path, abs+string(filepath.Separator))
			if excluded(rel+"/"+filepath.ToSlash(below), excludes) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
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
	return unreadable, err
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
