package transfer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/mithro/go-claude-teleport/internal/job"
	"github.com/mithro/go-claude-teleport/internal/session"
)

type Status string

const (
	Absent           Status = "absent"
	PresentSame      Status = "present-same"
	StagedSame       Status = "staged-same"
	PresentDifferent Status = "present-different"
	FFCandidate      Status = "ff-candidate"
	StagedMismatch   Status = "staged-mismatch"
	// UpdateCandidate and StagedUpdate (protocol 8; see update.go): Dst
	// holds a repository file that differs from the manifest's but is
	// still exactly what THIS job's Install placed there, so the source's
	// newer copy may replace it. UpdateCandidate has no verified staged
	// copy yet (it is sent); StagedUpdate has one (install places it).
	UpdateCandidate Status = "update-candidate"
	StagedUpdate    Status = "staged-update"
	// PresentDifferentInGitDir (protocol 8) is present-different with its
	// reason: Dst holds a repository file that differs from the manifest's
	// and that the DESTINATION counts as part of a git directory
	// (DestGitPaths, which also looks at its own disk), so it is never
	// replaced, whatever the destination's record says. The driver judges
	// git directories from the manifest alone and may not know this one;
	// the status lets it word the stop as a repository change instead of
	// advising to move the file away, which would install a ref without
	// its objects. Everything else treats it as present-different.
	PresentDifferentInGitDir Status = "present-different-in-git-dir"
)

// Different reports whether s is present-different, with or without the
// reason PresentDifferentInGitDir gives.
func (s Status) Different() bool {
	return s == PresentDifferent || s == PresentDifferentInGitDir
}

// StagedPath is stagingDir/<id>; the in-flight file is StagedPath+".part";
// dirs are recorded as StagedPath+".dir" and symlinks as StagedPath+".symlink".
func StagedPath(stagingDir string, id int) string {
	return filepath.Join(stagingDir, strconv.Itoa(id))
}

// HashFile streams path through sha256.
func HashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// stagedState reports whether a verified staged copy of e exists; it removes
// .part remnants and wrong-size staged files (returning mismatch=true).
func stagedState(stagingDir string, e Entry) (staged bool, mismatch bool, err error) {
	base := StagedPath(stagingDir, e.ID)
	if _, serr := os.Lstat(base + ".part"); serr == nil {
		if err := os.Remove(base + ".part"); err != nil {
			return false, false, fmt.Errorf("remove partial %s: %w", base+".part", err)
		}
		mismatch = true
	}
	switch {
	case e.IsDir():
		_, serr := os.Lstat(base + ".dir")
		if serr == nil {
			return true, mismatch, nil
		}
		if errors.Is(serr, os.ErrNotExist) {
			return false, mismatch, nil
		}
		return false, false, fmt.Errorf("stat staged %s: %w", base+".dir", serr)
	case e.IsSymlink():
		raw, serr := os.ReadFile(base + ".symlink")
		if serr == nil {
			return string(raw) == e.Symlink, mismatch, nil
		}
		if errors.Is(serr, os.ErrNotExist) {
			return false, mismatch, nil
		}
		return false, false, fmt.Errorf("read staged %s: %w", base+".symlink", serr)
	}
	st, serr := os.Lstat(base)
	if errors.Is(serr, os.ErrNotExist) {
		return false, mismatch, nil
	}
	if serr != nil {
		return false, false, fmt.Errorf("stat staged %s: %w", base, serr)
	}
	if st.Size() != e.Size || !st.Mode().IsRegular() {
		if err := os.Remove(base); err != nil {
			return false, false, fmt.Errorf("remove mismatched staged %s: %w", base, err)
		}
		return false, true, nil
	}
	return true, mismatch, nil
}

// ffPrefixCheck runs the authoritative fast-forward check once a staged copy
// exists: JSONL transcripts are compared record-wise (tolerating
// re-encoding, i.e. key order/whitespace changes); everything else is
// compared by exact byte prefix.
//
// A .json document that is not a byte prefix also passes when it is the
// SAME document as the staged one under JSON equality. That is the .json
// counterpart of the record-wise rule, and it is needed for the same
// destinations: session.RewriteJSON used to re-encode every .json file it
// touched (sorted keys, 2-space indentation) and now sends the source's own
// bytes, so an unchanged sidecar a previous teleport installed differs in
// hash from the incoming one without differing in content. Without this
// the re-teleport would stop at preflight on a file that has not changed.
func ffPrefixCheck(dst, staged string) (bool, error) {
	if strings.HasSuffix(dst, ".jsonl") {
		return session.IsRecordPrefix(dst, staged)
	}
	ok, err := session.IsPrefix(dst, staged)
	if err != nil || ok || !strings.HasSuffix(dst, ".json") {
		return ok, err
	}
	return session.IsSameJSON(dst, staged)
}

// deferrableCategory reports whether Entry.Deferred is meaningful for cat.
//
// Deferred is a SOURCE-controlled wire field that tells the destination to
// classify an entry by staging state alone, without ever looking at Dst.
// That is exactly right for the three categories that own their Dst by
// construction — the job's own pane capture (CatCapture, whose Dst is
// <jobID>/capture.txt) and existing-main git-attach's dirty index and
// worktree files (CatRepo/CatWorktree, which git-attach places itself with
// git's own semantics) — and a licence to overwrite anything at all for
// every other category. So the DESTINATION decides, from the category, not
// from the flag: for anything else the flag is ignored and Dst is compared
// as usual, which turns a smuggled ~/.bashrc entry into present-different
// and hence a Blocking collision (spec §7.4).
func deferrableCategory(cat session.Category) bool {
	switch cat {
	case session.CatCapture, session.CatRepo, session.CatWorktree:
		return true
	}
	return false
}

// canonicalCaptureDst is the ONE legitimate Dst a manifest's CatCapture
// entry may ever name: job.Dir(dataDir, jobID)/capture.txt — exactly the
// path internal/orchestrate/steps.go's runCapture builds on the source
// side. jobID is re-validated with job.ValidateID even though callers
// already check it at the dispatch boundary (internal/remote/jobid.go):
// this function itself joins it straight into a filesystem path, so it
// re-derives the safety property rather than trusting it was already
// applied.
func canonicalCaptureDst(dataDir, jobID string) (string, error) {
	if err := job.ValidateID(jobID); err != nil {
		return "", fmt.Errorf("capture entry: %w", err)
	}
	return filepath.Join(job.Dir(dataDir, jobID), "capture.txt"), nil
}

// Diff runs on the destination and classifies every entry.
//
// p is the DESTINATION's own Paths (ruling R-P3-B1e item 5): it is what
// lets this function run the very same validator Install runs, so a
// category/root/symlink refusal is diagnosed HERE — at preflight, naming
// the entry and the reason — instead of being mistaken for an ordinary
// content collision or only surfacing at the moment of the write. A
// manifest carrying even one refused entry is never classified at all:
// Diff returns a *RefusalError listing every refusal it found.
func Diff(ctx context.Context, m *Manifest, stagingDir string, p session.Paths) (map[int]Status, error) {
	out := make(map[int]Status, len(m.Entries))
	v, err := newValidator(m, p, modeDiff)
	if err != nil {
		return nil, err
	}
	var refusals []Refusal
	var placed map[string]installedRecord // installed.json, read when first needed
	var gitPaths *GitPaths                // where git directories are (DestGitPaths), likewise
	for _, e := range m.Entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// The destination's ONE validation of an entry (validate.go): the
		// category allow-list, home/config-dir/forbidden containment, this
		// job's canonical capture path, declared-root membership,
		// real-path containment, symlink targets and root provenance.
		// Install re-runs the identical check as the authoritative gate.
		if verr := v.check(e); verr != nil {
			var re *RefusalError
			if errors.As(verr, &re) {
				refusals = append(refusals, re.Refusals...)
				continue
			}
			return nil, verr
		}
		staged, mismatch, err := stagedState(stagingDir, e)
		if err != nil {
			return nil, err
		}
		stagedStatus := func() Status {
			switch {
			case staged:
				return StagedSame
			case mismatch:
				return StagedMismatch
			default:
				return Absent
			}
		}
		if e.Deferred && deferrableCategory(e.Category) {
			// A deferred entry is never compared against Dst: Dst is
			// whatever the destination's own current checkout already
			// holds there (an existing-main teleport's whole premise), not
			// a prior install of THIS entry, so a "difference" there is
			// meaningless — only "is the source's copy correctly staged
			// for the later step to read" matters.
			out[e.ID] = stagedStatus()
			continue
		}
		st, err := os.Lstat(e.Dst)
		if errors.Is(err, os.ErrNotExist) {
			out[e.ID] = stagedStatus()
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("stat %s: %w", e.Dst, err)
		}
		switch {
		case e.IsDir():
			if st.IsDir() {
				out[e.ID] = PresentSame
			} else {
				out[e.ID] = PresentDifferent
			}
		case e.IsSymlink():
			if st.Mode()&os.ModeSymlink == 0 {
				out[e.ID] = PresentDifferent
				continue
			}
			target, rerr := os.Readlink(e.Dst)
			if rerr != nil {
				return nil, fmt.Errorf("readlink %s: %w", e.Dst, rerr)
			}
			if target == e.Symlink {
				out[e.ID] = PresentSame
			} else {
				out[e.ID] = PresentDifferent
			}
		default:
			if !st.Mode().IsRegular() {
				out[e.ID] = PresentDifferent
				continue
			}
			sum, _, herr := HashFile(e.Dst)
			if herr != nil {
				return nil, fmt.Errorf("hash %s: %w", e.Dst, herr)
			}
			if sum == e.SHA256 {
				out[e.ID] = PresentSame
				continue
			}
			if !e.FFAllowed {
				out[e.ID] = PresentDifferent
				if gitPaths == nil {
					gitPaths = DestGitPaths(m, p.DataDir)
					gitPaths.keepNo = true // Diff only reads
				}
				switch {
				case updatable(e, gitPaths):
					out[e.ID] = updateStatus(&placed, p.DataDir, m, stagingDir, e, sum, st.Mode().Perm(), staged)
				case repoFile(e) && gitPaths.InGitDir(e.Dst):
					out[e.ID] = PresentDifferentInGitDir
				}
				continue
			}
			if !staged {
				// No staged copy to check against yet: classify as a
				// candidate unconditionally (controller ruling 1 — no size
				// heuristic); re-checked authoritatively once staged.
				out[e.ID] = FFCandidate
				continue
			}
			ok, perr := ffPrefixCheck(e.Dst, StagedPath(stagingDir, e.ID))
			if perr != nil {
				return nil, fmt.Errorf("prefix check %s: %w", e.Dst, perr)
			}
			if ok {
				out[e.ID] = FFCandidate
			} else {
				out[e.ID] = PresentDifferent
			}
		}
	}
	if len(refusals) > 0 {
		return nil, &RefusalError{Refusals: refusals}
	}
	return out, nil
}

// Need lists entry ids that must be sent given statuses (manifest order):
// absent, staged-mismatch, ff-candidate, update-candidate, and
// present-different for FFAllowed
// entries (only reachable after Blocking passed with --force). Need has no
// staging-dir parameter, so an ff-candidate that is ALREADY staged is listed
// again; Receive (Task 12) skips an entry whose verified staged copy exists,
// so the re-listing costs bandwidth for that one file only after a crash
// between staging and install.
func Need(m *Manifest, st map[int]Status) []int {
	var ids []int
	for _, e := range m.Entries {
		switch st[e.ID] {
		case Absent, StagedMismatch, FFCandidate, UpdateCandidate:
			ids = append(ids, e.ID)
		case PresentDifferent:
			if e.FFAllowed {
				ids = append(ids, e.ID)
			}
		}
	}
	return ids
}

// Pending lists entry ids with no verified staged (or better) copy yet:
// Absent, StagedMismatch and UpdateCandidate (which, unlike an
// ff-candidate, says so itself: once staged it is StagedUpdate). Unlike Need — deliberately over-inclusive
// so a re-send of an already-staged ff-candidate is never skipped by
// mistake — Pending is the completeness check: an ff-candidate, a
// present-same/staged-same, or a present-different FFAllowed entry (which,
// by Diff's construction, is reachable only once a verified staged copy
// already failed its ff-prefix check) all already have everything the
// later install/git-attach step needs staged; go/claude-teleport's own
// transfer step is done at that point even though Need would still list
// some of them.
//
// Caveat (carry-6): an ff-candidate is assigned that Status unconditionally
// while nothing is staged yet, so before any pump has run Pending cannot
// tell an optimistic ff-candidate from a staged-and-verified one and a
// caller must gate on having attempted the transfer at least once —
// internal/orchestrate/steps.go's verifyTransfer does exactly that with its
// `Step("transfer").Attempts == 0` guard.
func Pending(m *Manifest, st map[int]Status) []int {
	var ids []int
	for _, e := range m.Entries {
		switch st[e.ID] {
		case Absent, StagedMismatch, UpdateCandidate:
			ids = append(ids, e.ID)
		}
	}
	return ids
}

// Blocking lists entries whose status forbids install: present-different,
// unless force is set and the entry belongs to this session (FFAllowed),
// and present-different-in-git-dir always.
//
// Ruling R-P3-B1c: FFAllowed is a SOURCE-computed wire field
// (manifest.go's Build sets it true only for CatSession, but nothing
// stops a hostile or buggy source from also setting it on any other
// entry), so the exemption additionally requires CatSession itself —
// spec §7.3's force-overwrite is a session-transcript feature, and in
// particular a CatCapture entry (already forced present-different above
// by Diff's canonical-Dst check whenever it is not this job's own
// capture.txt) must never be exempted from blocking just because a
// hostile source also set FFAllowed:true on it.
func Blocking(m *Manifest, st map[int]Status, force bool) []Entry {
	var out []Entry
	for _, e := range m.Entries {
		exempt := force && e.FFAllowed && e.Category == session.CatSession
		if st[e.ID] == PresentDifferentInGitDir || (st[e.ID] == PresentDifferent && !exempt) {
			out = append(out, e)
		}
	}
	return out
}
