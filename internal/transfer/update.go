package transfer

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/mithro/go-claude-teleport/internal/session"
)

// This file is the one case in which a repository file that is already on
// the destination with DIFFERENT content may be replaced: the destination's
// copy is still, byte for byte, the file this job's own Install placed
// there, and the source has a newer one (a `continue` after the source was
// thawed and worked on). Replacing it loses nothing — the content being
// replaced came from the source in the first place.
//
// The licence is the destination's own record, jobs/<id>/installed.json
// (ruling R-P3-B1f N3 made it the licence to delete; here it is the licence
// to replace). Nothing the driver or the source says can stand in for it:
// a file with no record, a record of another kind, or content that no
// longer hashes to the recorded value stays present-different, which
// install refuses. So destination content this job did not put there is
// never overwritten.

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

// updatable reports whether e is the kind of entry the replacement above
// applies to at all: a regular repository or worktree file.
//
// Not a session file (FFAllowed, CatSession): those have their own rules —
// fast-forward, --force, destination-owned once its Claude is live — and
// after a followed move the record names their old paths anyway. Not a
// Deferred entry: git-attach places those. And not git's index file: any
// status query rewrites it on either host, so a changed hash on the source
// says nothing, and once installed it is the destination's (orchestrate's
// settled rule).
func updatable(e Entry) bool {
	if !e.IsRegular() || e.FFAllowed || e.Deferred || IsGitIndex(e.Dst) {
		return false
	}
	return e.Category == session.CatRepo || e.Category == session.CatWorktree
}

// stillAsPlaced reports whether the file at e.Dst, whose current content
// hashes to sum, is exactly what this job's Install recorded placing there.
func stillAsPlaced(placed map[string]installedRecord, e Entry, sum string) bool {
	rec, ok := placed[filepath.Clean(e.Dst)]
	return ok && rec.Kind == kindFile && rec.SHA256 != "" && rec.SHA256 == sum
}

// updateStatus is Diff's classification of an updatable entry whose Dst
// holds a regular file with hash sum that is not the manifest's: one of the
// two update statuses when the file is still as this job placed it, else
// present-different. placed is loaded on first use and kept in *cache.
//
// A record that cannot be read licenses nothing (present-different): Diff
// must not fail a whole preflight over it, and Install reads the record
// again itself before it replaces anything.
func updateStatus(cache *map[string]installedRecord, dataDir, jobID, stagingDir string, e Entry, sum string, staged bool) Status {
	if *cache == nil {
		placed, err := loadInstalled(dataDir, jobID)
		if err != nil || placed == nil {
			placed = map[string]installedRecord{}
		}
		*cache = placed
	}
	if !stillAsPlaced(*cache, e, sum) {
		return PresentDifferent
	}
	if !staged {
		return UpdateCandidate
	}
	// stagedState only compares sizes. A staged copy of an EARLIER version
	// of the source's file (it changed twice, to the same length) must be
	// sent again rather than installed or refused.
	base := StagedPath(stagingDir, e.ID)
	if ssum, _, err := HashFile(base); err != nil || ssum != e.SHA256 {
		os.Remove(base)
		return UpdateCandidate
	}
	return StagedUpdate
}

// replacePlaced installs the staged copy of e over the copy this job placed
// earlier. Every condition is established again here, on the destination,
// immediately before the write — the status that led here is not believed.
func (v *validator) replacePlaced(stagingDir string, e Entry) error {
	if !updatable(e) {
		return fmt.Errorf("install %s: status %s — refusing: only a regular repository file is ever replaced by a newer copy", e.Dst, StagedUpdate)
	}
	placed, err := loadInstalled(v.p.DataDir, v.jobID)
	if err != nil {
		return fmt.Errorf("install %s: %w", e.Dst, err)
	}
	st, err := os.Lstat(e.Dst)
	if err != nil {
		return fmt.Errorf("install %s: %w", e.Dst, err)
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("install %s: no longer a regular file; refusing to replace it", e.Dst)
	}
	sum, _, err := HashFile(e.Dst)
	if err != nil {
		return fmt.Errorf("install %s: %w", e.Dst, err)
	}
	if !stillAsPlaced(placed, e, sum) {
		return fmt.Errorf("install %s: the destination's copy is not the one this job installed; refusing to replace it", e.Dst)
	}
	staged := StagedPath(stagingDir, e.ID)
	ssum, _, err := HashFile(staged)
	if err != nil {
		return fmt.Errorf("install %s: newer copy from the source: %w", e.Dst, err)
	}
	if ssum != e.SHA256 {
		return fmt.Errorf("install %s: the staged copy does not match the manifest hash", e.Dst)
	}
	// placeFile renames over Dst, so there is no moment at which the file
	// is missing, and place records the new hash in installed.json.
	return v.place(stagingDir, e, true)
}
