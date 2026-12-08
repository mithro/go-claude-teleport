package transfer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/mithro/go-claude-teleport/internal/session"
)

// This file is the one case in which a repository file that is already on
// the destination with DIFFERENT content may be replaced: the destination's
// copy is still, byte for byte and mode for mode, the file this job's own
// Install placed there, the job is still in progress, and the source has a
// newer one (a `continue` after the source was thawed and worked on).
// Replacing it loses nothing — the content being replaced came from the
// source in the first place.
//
// The licence is the destination's own record, jobs/<id>/installed.json
// (ruling R-P3-B1f N3 made it the licence to delete; here it is the licence
// to replace). Nothing the driver or the source says can stand in for it:
// a file with no record, a record of another kind or category, a record
// closed because its job ended, or content that no longer hashes to the
// recorded value stays present-different, which install refuses. So
// destination content this job did not put there is never overwritten.
//
// It applies to WORKING-TREE content only. Nothing inside a git directory
// is ever replaced (InGitDir): a repository's files are not independent of
// each other, and `continue` sends the files that were listed when the
// transfer was planned — a ref that moved to a commit made since would
// arrive without the objects it names.

// IsGitIndex reports whether path is a git index file: .git/index of a
// checkout, or .git/worktrees/<name>/index of a linked worktree.
func IsGitIndex(path string) bool {
	if filepath.Base(path) != "index" {
		return false
	}
	dir := filepath.Dir(path)
	if filepath.Base(dir) == ".git" {
		return true
	}
	wts := filepath.Dir(dir)
	return filepath.Base(wts) == "worktrees" && filepath.Base(filepath.Dir(wts)) == ".git"
}

// InGitDir reports whether path is part of a git directory rather than of
// a working tree: it has a ".git" component. That covers everything below
// a checkout's .git (refs, logs, HEAD, config, the index, worktrees/<n>/…,
// modules/<m>/…), a submodule's own git directory, and the ".git" FILE of a
// linked worktree or submodule, which is the last component itself.
//
// The whole path is looked at, not the part below a repository root: a
// directory that merely sits below something named ".git" is then treated
// as repository state too, which only ever means "not replaced".
func InGitDir(path string) bool {
	for _, part := range strings.Split(filepath.ToSlash(filepath.Clean(path)), "/") {
		if part == ".git" {
			return true
		}
	}
	return false
}

// updatable reports whether e is the kind of entry the replacement above
// applies to at all: a regular working-tree file of the repository.
//
// Not a session file (FFAllowed, CatSession): those have their own rules —
// fast-forward, --force, destination-owned once its Claude is live — and
// after a followed move the record names their old paths anyway. Not a
// Deferred entry: git-attach places those. And nothing in a git directory.
func updatable(e Entry) bool {
	if !e.IsRegular() || e.FFAllowed || e.Deferred || InGitDir(e.Dst) {
		return false
	}
	return e.Category == session.CatRepo || e.Category == session.CatWorktree
}

// stillAsPlaced reports whether the file at e.Dst, whose current content
// hashes to sum and whose permission bits are perm, is exactly what this
// job's Install recorded placing there, under the same category, while the
// job is still in progress.
//
// The mode is part of it: a chmod on the destination is a change made
// there, and the replacement would silently undo it (it installs the
// source's mode, as a first install does).
func stillAsPlaced(placed map[string]installedRecord, e Entry, sum string, perm os.FileMode) bool {
	rec, ok := placed[filepath.Clean(e.Dst)]
	return ok && rec.Open && rec.Kind == kindFile && rec.Category == e.Category && rec.holds(sum) && os.FileMode(rec.Mode) == perm
}

// updateStatus is Diff's classification of an updatable entry whose Dst
// holds a regular file (hash sum, permission bits perm) that is not the
// manifest's: one of the two update statuses when the file is still as this
// job placed it, else present-different. placed is loaded on first use and
// kept in *cache.
//
// A record that cannot be read licenses nothing (present-different): Diff
// must not fail a whole preflight over it, and Install reads the record
// again itself before it replaces anything.
func updateStatus(cache *map[string]installedRecord, dataDir, jobID, stagingDir string, e Entry, sum string, perm os.FileMode, staged bool) Status {
	if *cache == nil {
		placed, err := loadInstalled(dataDir, jobID)
		if err != nil || placed == nil {
			placed = map[string]installedRecord{}
		}
		*cache = placed
	}
	if !stillAsPlaced(*cache, e, sum, perm) {
		return PresentDifferent
	}
	if !staged {
		return UpdateCandidate
	}
	// stagedState only compares sizes. A staged copy of an EARLIER version
	// of the source's file (it changed twice, to the same length) is not
	// the update: it is reported as not staged, so that it is sent again —
	// Receive replaces a staged file whose hash is not the entry's. Diff
	// itself removes nothing here; it also runs at preflight.
	if ssum, _, err := HashFile(StagedPath(stagingDir, e.ID)); err != nil || ssum != e.SHA256 {
		return UpdateCandidate
	}
	return StagedUpdate
}

// asideSuffix names the place the destination's copy is moved to while it
// is being replaced.
const asideSuffix = ".claude-teleport.replaced"

// beforeReplace, when set, is called with the destination path just before
// its file is moved aside. Tests use it to change the file at the last
// moment.
var beforeReplace func(dst string)

// replacePlaced installs the staged copy of e over the copy this job placed
// earlier. Every condition is established again here, on the destination —
// the status that led here is not believed.
//
// The destination's copy is moved aside FIRST and judged where nothing can
// reach it by its path any more: hashing it in place and then renaming over
// it would lose a write that landed between the two. If it turns out not to
// be what this job placed, or the placement fails, it is put back; the path
// is not left empty by a failure.
func (v *validator) replacePlaced(stagingDir string, e Entry) error {
	if !updatable(e) {
		return fmt.Errorf("install %s: status %s — refusing: only a regular working-tree file of the repository is ever replaced by a newer copy", e.Dst, StagedUpdate)
	}
	// Read once per Install: with many files to replace, reading the
	// whole record for each made the step quadratic.
	if v.installedRec == nil {
		placed, err := loadInstalled(v.p.DataDir, v.jobID)
		if err != nil {
			return fmt.Errorf("install %s: %w", e.Dst, err)
		}
		v.installedRec = placed
	}
	staged := StagedPath(stagingDir, e.ID)
	ssum, _, err := HashFile(staged)
	if err != nil {
		return fmt.Errorf("install %s: newer copy from the source: %w", e.Dst, err)
	}
	if ssum != e.SHA256 {
		return fmt.Errorf("install %s: the staged copy does not match the manifest hash", e.Dst)
	}
	if err := v.recheckBeforePlacement(e); err != nil {
		return err
	}
	dst := filepath.Clean(e.Dst)
	aside := dst + asideSuffix
	if _, err := os.Lstat(aside); err == nil {
		return fmt.Errorf("install %s: %s is in the way (left by an interrupted earlier attempt?); look at it, then remove it and run continue again", e.Dst, aside)
	}
	if beforeReplace != nil {
		beforeReplace(dst)
	}
	if err := os.Rename(dst, aside); err != nil {
		return fmt.Errorf("install %s: %w", e.Dst, err)
	}
	// putBack restores the destination's copy without ever overwriting
	// something that appeared at the path meanwhile: then both are kept,
	// and the error says where the moved one is.
	putBack := func(why error) error {
		if lerr := os.Link(aside, dst); lerr != nil {
			return fmt.Errorf("%w; the destination's copy could not be put back and is at %s: %v", why, aside, lerr)
		}
		os.Remove(aside)
		return why
	}
	st, err := os.Lstat(aside)
	if err != nil {
		return putBack(fmt.Errorf("install %s: %w", e.Dst, err))
	}
	if !st.Mode().IsRegular() {
		return putBack(fmt.Errorf("install %s: no longer a regular file; refusing to replace it", e.Dst))
	}
	sum, _, err := HashFile(aside)
	if err != nil {
		return putBack(fmt.Errorf("install %s: %w", e.Dst, err))
	}
	if !stillAsPlaced(v.installedRec, e, sum, st.Mode().Perm()) {
		return putBack(fmt.Errorf("install %s: the destination's copy is not the one this job installed; refusing to replace it", e.Dst))
	}
	// Recorded before the new copy is placed, and at once rather than with
	// the rest when Install returns: if this process is killed after the
	// rename, the record must already know the new content, or the file
	// would read as changed on the destination ever after. Until then the
	// old content may still be the one on disk, hence Prev.
	rec := recordOf(e)
	rec.Prev = sum
	if err := appendInstalled(v.p.DataDir, v.jobID, rec); err != nil {
		return putBack(err)
	}
	v.installedRec[dst] = rec
	if err := v.place(stagingDir, e, true); err != nil {
		if _, lerr := os.Lstat(dst); errors.Is(lerr, os.ErrNotExist) {
			return putBack(err)
		}
		return fmt.Errorf("%w; the destination's previous copy is at %s", err, aside)
	}
	if err := os.Remove(aside); err != nil {
		return fmt.Errorf("install %s: remove the replaced copy %s: %w", e.Dst, aside, err)
	}
	return nil
}
