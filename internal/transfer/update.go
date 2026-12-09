package transfer

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/mithro/go-claude-teleport/internal/session"
)

// This file is the one case in which a repository file that is already on
// the destination with DIFFERENT content may be replaced: the destination's
// copy is still, byte for byte and mode for mode, the file this job's own
// Install placed there, the job is still in progress, and the source has a
// newer one (a `continue` after the source was thawed and worked on).
// The content being replaced came from the source in the first place, so
// replacing it loses none of the destination's work on the file — except a
// write through a descriptor opened before the replacement and made after
// the displaced copy was checked: that lands in the removed copy and is
// lost (a log file, a SQLite database, an mmap). That is inherent in
// replacing a file by name; git checkout does the same.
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
// is ever replaced (GitPaths.InGitDir): a repository's files are not independent of
// each other, and `continue` sends the files that were listed when the
// transfer was planned — a ref that moved to a commit made since would
// arrive without the objects it names.

// updatable reports whether e is the kind of entry the replacement above
// applies to at all: a regular working-tree file of the repository.
//
// Not a session file (FFAllowed, CatSession): those have their own rules —
// fast-forward, --force, destination-owned once its Claude is live — and
// after a followed move the record names their old paths anyway. Not a
// Deferred entry: git-attach places those. And nothing in a git directory.
func updatable(e Entry, g *GitPaths) bool {
	return repoFile(e) && !g.InGitDir(e.Dst)
}

// repoFile reports whether e is a regular file of the repository that is
// neither a session file nor a Deferred entry: what updatable asks before
// it looks for a git directory.
func repoFile(e Entry) bool {
	if !e.IsRegular() || e.FFAllowed || e.Deferred {
		return false
	}
	return e.Category == session.CatRepo || e.Category == session.CatWorktree
}

// stillAsPlaced reports whether the file at e.Dst, whose current content
// hashes to sum and whose permission bits are perm, is exactly what this
// job's Install recorded placing there, under the same category, while the
// job — this attempt of it, see installedRecord.Attempt — is still in
// progress.
//
// The mode is part of it: a chmod on the destination is a change made
// there, and the replacement would silently undo it (it installs the
// source's mode, as a first install does).
func stillAsPlaced(placed map[string]installedRecord, attempt string, e Entry, sum string, perm os.FileMode) bool {
	rec, ok := placed[filepath.Clean(e.Dst)]
	return ok && rec.Open && attempt != "" && rec.Attempt == attempt && rec.Kind == kindFile && rec.Category == e.Category && rec.holds(sum) && os.FileMode(rec.Mode) == perm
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
func updateStatus(cache *map[string]installedRecord, dataDir string, m *Manifest, stagingDir string, e Entry, sum string, perm os.FileMode, staged bool) Status {
	if *cache == nil {
		placed, err := loadInstalled(dataDir, m.JobID)
		if err != nil || placed == nil {
			placed = map[string]installedRecord{}
		}
		*cache = placed
	}
	if !stillAsPlaced(*cache, m.Attempt, e, sum, perm) {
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

// errNoExchange says that two names cannot be exchanged in one step here.
var errNoExchange = errors.New("exchanging two names is not supported")

// renameIfAbsent renames old to new when nothing is at new. Looking first
// and renaming after is not atomic; it is only used where the kernel offers
// nothing better, and only to put back something that is not a regular
// file.
func renameIfAbsent(old, new string) error {
	if _, err := os.Lstat(new); err == nil {
		return &os.LinkError{Op: "rename", Old: old, New: new, Err: os.ErrExist}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Rename(old, new)
}

// The two names a replacement uses next to the file it replaces.
//
// newSuffix holds the newer copy, made ready beside the destination's file
// so that the two can be exchanged in one step; after the exchange it holds
// the copy that was displaced, until that has been verified and removed.
// asideSuffix is used only where the filesystem cannot exchange two names:
// the destination's copy is moved there while it is judged.
const (
	newSuffix   = ".claude-teleport.new"
	asideSuffix = ".claude-teleport.replaced"
)

// replaceHook, when set, is called with the destination path at each step
// of a replacement: "ready" (the newer copy is prepared, nothing has moved
// yet), "exchanged" (the two have been exchanged, the displaced copy is not
// verified yet) and, on the fallback path, "aside" (the destination's copy
// is moved aside and the path is empty). Tests use it to act as the
// destination's user at exactly that moment.
var replaceHook func(step, dst string)

// noExchange makes replacePlaced behave as on a filesystem that cannot
// exchange two names. Tests set it.
var noExchange bool

func hook(step, dst string) {
	if replaceHook != nil {
		replaceHook(step, dst)
	}
}

// replacePlaced installs the staged copy of e over the copy this job placed
// earlier. Every condition is established again here, on the destination —
// the status that led here is not believed.
//
// The file is checked in place first, which refuses the ordinary cases
// without moving anything. That check alone would lose a write that landed
// between it and the replacement, so the replacement itself is an EXCHANGE
// (renameat2 RENAME_EXCHANGE): the newer copy is made ready under a name
// next to the file and the two names are swapped in one step. The path is
// never missing, and whatever was at it at that instant is now under the
// other name, where it is verified: only a regular file with the recorded
// content and mode is removed. Anything else is exchanged back and the
// install stops, naming the file.
//
// Where two names cannot be exchanged (another kernel, some filesystems),
// replaceByMovingAside does the same with a no-replace placement.
func (v *validator) replacePlaced(stagingDir string, e Entry) error {
	if v.gitPaths == nil {
		v.gitPaths = DestGitPaths(v.m, v.p.DataDir)
	}
	if !updatable(e, v.gitPaths) {
		return fmt.Errorf("install %s: status %s — refusing: only a regular working-tree file of the repository is ever replaced by a newer copy", e.Dst, StagedUpdate)
	}
	if err := v.loadRecord(); err != nil {
		return fmt.Errorf("install %s: %w", e.Dst, err)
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
	// Nothing but a regular file is ever displaced: a directory or a
	// symlink at the path is somebody else's, and is refused where it is.
	was, err := regularAt(dst)
	if err != nil {
		return fmt.Errorf("install %s: %w; refusing to replace it", e.Dst, err)
	}
	if !stillAsPlaced(v.installedRec, v.m.Attempt, e, was.sum, was.perm) {
		return fmt.Errorf("install %s: the destination's copy is not the one this job installed; refusing to replace it", e.Dst)
	}
	fresh, aside := dst+newSuffix, dst+asideSuffix
	for _, name := range []string{fresh, aside} {
		if _, err := os.Lstat(name); err == nil {
			return fmt.Errorf("install %s: %s is in the way and is not a copy this job left there; look at it, then move it away and run continue again", e.Dst, name)
		}
	}
	// Recorded before anything moves, and at once rather than with the
	// rest when Install returns: if this process is killed after the
	// exchange, the record must already know the new content, or the file
	// would read as changed on the destination ever after. Until then the
	// old content may still be the one on disk, hence Prev.
	rec := recordOf(e)
	rec.Attempt, rec.Prev = v.m.Attempt, was.sum
	if err := appendInstalled(v.p.DataDir, v.jobID, rec); err != nil {
		return err
	}
	v.installedRec[dst] = rec
	if err := prepareCopy(staged, fresh, e); err != nil {
		return fmt.Errorf("install %s: %w", e.Dst, err)
	}
	hook("ready", dst)
	err = errNoExchange
	if !noExchange {
		err = exchange(fresh, dst)
	}
	switch {
	case errors.Is(err, errNoExchange):
		if err := replaceByMovingAside(e, dst, fresh, aside, was); err != nil {
			return err
		}
	case err != nil:
		os.Remove(fresh)
		return fmt.Errorf("install %s: %w", e.Dst, err)
	default:
		hook("exchanged", dst)
		// fresh now names what the path held at the instant of the swap.
		if got, err := regularAt(fresh); err != nil || got != was {
			return exchangeBack(e, dst, fresh)
		}
		if err := os.Remove(fresh); err != nil {
			return fmt.Errorf("install %s: remove the replaced copy %s: %w", e.Dst, fresh, err)
		}
	}
	os.Remove(staged)
	v.recordPlaced(e, nil)
	return nil
}

// loadRecord reads this job's installed.json into v.installedRec. Once per
// Install: with many files to replace, reading the whole record for each
// made the step quadratic.
func (v *validator) loadRecord() error {
	if v.installedRec != nil {
		return nil
	}
	placed, err := loadInstalled(v.p.DataDir, v.jobID)
	if err != nil {
		return err
	}
	v.installedRec = placed
	return nil
}

// fileState is what a replacement compares: content and permission bits.
type fileState struct {
	sum  string
	perm os.FileMode
}

// regularAt describes the regular file at path, and fails for anything
// else (nothing there, a directory, a symlink, a device).
func regularAt(path string) (fileState, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return fileState{}, err
	}
	if !st.Mode().IsRegular() {
		return fileState{}, fmt.Errorf("%s is not a regular file", path)
	}
	sum, _, err := HashFile(path)
	if err != nil {
		return fileState{}, err
	}
	return fileState{sum: sum, perm: st.Mode().Perm()}, nil
}

// prepareCopy makes the staged newer copy ready at path, next to the file
// it will replace, with the entry's mode and time. path must not exist: it
// is created, never overwritten.
func prepareCopy(staged, path string, e Entry) error {
	if err := placeNoReplace(staged, path); err != nil {
		return err
	}
	if err := os.Chmod(path, os.FileMode(e.Mode).Perm()); err != nil {
		os.Remove(path)
		return err
	}
	if !e.ModTime.IsZero() {
		if err := os.Chtimes(path, e.ModTime, e.ModTime); err != nil {
			os.Remove(path)
			return err
		}
	}
	return nil
}

// placeNoReplace makes dst the regular file src WITHOUT ever replacing
// what is at dst: it fails with an error that Is os.ErrExist when anything
// is there. A hard link does it in one step; across filesystems, or where
// links are not supported, dst is created exclusively and filled.
func placeNoReplace(src, dst string) error {
	err := os.Link(src, dst)
	if err == nil || errors.Is(err, os.ErrExist) {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(dst, st.Mode().Perm())
	}
	if err == nil {
		err = os.Chtimes(dst, st.ModTime(), st.ModTime())
	}
	if err != nil {
		os.Remove(dst)
	}
	return err
}

// exchangeBack undoes an exchange whose displaced copy turned out not to be
// the one this job installed: the destination's file goes back to its path.
// What comes back under the other name is the newer copy this job put at
// the path — unless something was written there in between, which is then
// kept under that name and said.
func exchangeBack(e Entry, dst, fresh string) error {
	if err := exchange(fresh, dst); err != nil {
		return fmt.Errorf("install %s: the destination's copy changed while it was being replaced and could not be put back: it is at %s, and %s holds the newer copy from the source: %w", e.Dst, fresh, dst, err)
	}
	if got, err := regularAt(fresh); err != nil || got.sum != e.SHA256 {
		return fmt.Errorf("install %s: the destination's copy is not the one this job installed (it changed while it was being replaced) and was put back; what was written to the path meanwhile is kept at %s", e.Dst, fresh)
	}
	if err := os.Remove(fresh); err != nil {
		return fmt.Errorf("install %s: remove %s: %w", e.Dst, fresh, err)
	}
	return fmt.Errorf("install %s: the destination's copy is not the one this job installed (it changed while it was being replaced); it was put back and nothing was overwritten", e.Dst)
}

// replaceByMovingAside is the replacement where two names cannot be
// exchanged. The destination's copy is moved aside and judged there; the
// newer copy is then placed with a NO-REPLACE operation, never a rename
// over the path, so anything that appears at the path while it is empty is
// kept: the install stops and says so.
func replaceByMovingAside(e Entry, dst, fresh, aside string, was fileState) error {
	if err := os.Rename(dst, aside); err != nil {
		os.Remove(fresh)
		return fmt.Errorf("install %s: %w", e.Dst, err)
	}
	hook("aside", dst)
	if got, err := regularAt(aside); err != nil || got != was {
		os.Remove(fresh)
		if perr := putBack(aside, dst); perr != nil {
			return fmt.Errorf("install %s: the destination's copy is not the one this job installed (it changed while it was being replaced) and could not be put back; it is at %s: %w", e.Dst, aside, perr)
		}
		return fmt.Errorf("install %s: the destination's copy is not the one this job installed (it changed while it was being replaced); it was put back and nothing was overwritten", e.Dst)
	}
	err := placeNoReplace(fresh, dst)
	os.Remove(fresh)
	if errors.Is(err, os.ErrExist) {
		// aside is verified to be the copy this job installed, whose
		// content came from the source: removing it loses nothing but a
		// write through a descriptor opened earlier (see the top of
		// this file).
		os.Remove(aside)
		return fmt.Errorf("install %s: something appeared at the path while the copy this job installed was being replaced; it was kept, and the newer copy from the source was not installed over it", e.Dst)
	}
	if err != nil {
		if perr := putBack(aside, dst); perr != nil {
			return fmt.Errorf("install %s: %w; the destination's copy could not be put back and is at %s: %v", e.Dst, err, aside, perr)
		}
		return fmt.Errorf("install %s: %w", e.Dst, err)
	}
	if err := os.Remove(aside); err != nil {
		return fmt.Errorf("install %s: remove the replaced copy %s: %w", e.Dst, aside, err)
	}
	return nil
}

// putBack returns what was moved aside to its path without overwriting
// anything that appeared there meanwhile.
func putBack(aside, dst string) error {
	st, err := os.Lstat(aside)
	if err != nil {
		return err
	}
	if st.Mode().IsRegular() {
		if err := placeNoReplace(aside, dst); err != nil {
			return err
		}
		return os.Remove(aside)
	}
	// Not a regular file (the path was swapped for a directory or a
	// symlink at the last moment): it cannot be linked, so it is renamed
	// back, with the kernel's no-replace rename where there is one.
	return renameNoReplace(aside, dst)
}
