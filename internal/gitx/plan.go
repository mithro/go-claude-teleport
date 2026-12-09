// internal/gitx/plan.go
package gitx

import (
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/mithro/go-claude-teleport/internal/session"
)

type Mode string

const (
	ModeNotRepo      Mode = "not-repo"
	ModeFreshMain    Mode = "fresh-main"    // M absent: transfer everything
	ModeExistingMain Mode = "existing-main" // M present: pack + attach
)

// NoEntry is the "no such manifest entry" sentinel for PackEntryID and
// IndexEntryID. It is -1, not 0, because manifest ids are 0-BASED
// (transfer.Build assigns them by slice index): with a 0 sentinel an index
// file that legitimately landed as entry 0 was silently not restored and
// gitx.Attach attached a worktree with a stale index, reporting no error.
// Every Plan must set both fields; guards test >= 0.
const NoEntry = -1

// Plan crosses the protocol AND is persisted in the journal's opaque plan
// blob, which planView re-decodes on resume. The json tags below reproduce
// Go-name marshaling EXACTLY (field F -> "F"), so adding them changed no
// wire byte; they exist so a future field rename cannot silently break a
// live protocol and every stored journal at once.
type Plan struct {
	Mode         Mode     `json:"Mode"`
	SrcMain      string   `json:"SrcMain"`
	SrcWorktree  string   `json:"SrcWorktree"`
	DstMain      string   `json:"DstMain"`
	DstWorktree  string   `json:"DstWorktree"`
	Linked       bool     `json:"Linked"`
	WorktreeName string   `json:"WorktreeName"`
	Branch       string   `json:"Branch"`
	Tip          string   `json:"Tip"`
	Detached     bool     `json:"Detached"`
	NeedPack     bool     `json:"NeedPack"`
	HaveTips     []string `json:"HaveTips"`    // destination tips to exclude from the pack
	FastForward  bool     `json:"FastForward"` // branch exists on dest and is an ancestor of Tip
	Dirty        Dirty    `json:"Dirty"`

	// Additions (Plan 03):
	IndexRel     string         `json:"IndexRel"`     // ".git/index" or ".git/worktrees/<n>/index", relative to SrcMain/DstMain
	StagedBlobs  []string       `json:"StagedBlobs"`  // blob hashes referenced by the index but not by Tip; set with SetStagedBlobs, never directly
	PackEntryID  int            `json:"PackEntryID"`  // manifest entry id of the pack, NoEntry = none (existing-main only)
	IndexEntryID int            `json:"IndexEntryID"` // manifest entry id of the index file, NoEntry = none (existing-main only)
	DirtyEntries map[string]int `json:"DirtyEntries"` // dst path -> manifest entry id of dirty worktree files (existing-main only)

	// What the transfer leaves behind on the source (issue #22). Neither
	// changes what is transferred; they exist so the plan can SAY so. Both
	// are source-side facts (SourceFacts) copied in by Preflight, and are
	// empty in a plan stored before they existed.
	OtherWorktrees []OtherWorktree `json:"OtherWorktrees"` // linked worktrees that do not travel
	Ignored        *IgnoredSummary `json:"Ignored"`        // gitignored, untracked files that do not travel without --include-ignored
}

// SetStagedBlobs records the blob hashes the transferred index references
// that Tip does not carry (StagedBlobsOf computes them). Callers MUST use
// this rather than assigning StagedBlobs: staged blobs force a pack even
// when the destination branch already sits at Tip, otherwise the index
// would land referencing objects the destination never received.
func (p *Plan) SetStagedBlobs(blobs []string) {
	p.StagedBlobs = blobs
	p.NeedPack = p.NeedPack || len(blobs) > 0
}

type RefuseError struct{ Reason string }

func (e *RefuseError) Error() string { return "refused: " + e.Reason }

func refuse(format string, a ...any) error { return &RefuseError{Reason: fmt.Sprintf(format, a...)} }

// PlanTransfer decides the mode or returns a *RefuseError (spec §8).
// src == nil means the session cwd is not a repository; the caller fills
// SrcWorktree/DstWorktree from the session cwd in that case.
func PlanTransfer(src *Info, dst *DestState, pm session.PathMap) (*Plan, error) {
	if src == nil {
		return &Plan{Mode: ModeNotRepo, PackEntryID: NoEntry, IndexEntryID: NoEntry}, nil
	}
	if len(src.DirtySubmodules) > 0 {
		return nil, refuse("submodule(s) with uncommitted changes: %s", strings.Join(src.DirtySubmodules, ", "))
	}
	p := &Plan{
		SrcMain: src.MainDir, SrcWorktree: src.Root,
		DstMain: pm.ApplyPath(src.MainDir), DstWorktree: pm.ApplyPath(src.Root),
		Linked: src.IsLinked, WorktreeName: src.WorktreeName,
		Branch: src.Branch, Tip: src.Head, Detached: src.Detached, Dirty: src.Dirty,
		IndexRel:    ".git/index",
		PackEntryID: NoEntry, IndexEntryID: NoEntry,
	}
	if src.IsLinked {
		p.IndexRel = path.Join(".git/worktrees", src.WorktreeName, "index")
	}
	if !dst.MainExists {
		if dst.WorktreeExists {
			return nil, refuse("destination worktree directory %s already exists, and there is no repository at %s for it to belong to; if it holds what an abandoned teleport left there, move it away (or delete it) and teleport again", p.DstWorktree, p.DstMain)
		}
		p.Mode = ModeFreshMain
		return p, nil
	}
	p.Mode = ModeExistingMain
	if dst.RootCommit == "" {
		return nil, refuse("%s on the destination is an empty repository (no commits); populate it first, e.g. git fetch", p.DstMain)
	}
	if dst.RootCommit != src.RootCommit {
		return nil, refuse("%s on the destination is a different repository (root commit %s, source %s)", p.DstMain, short(dst.RootCommit), short(src.RootCommit))
	}
	seen := map[string]bool{}
	for _, h := range dst.RefTips {
		if !seen[h] {
			seen[h] = true
			p.HaveTips = append(p.HaveTips, h)
		}
	}
	sort.Strings(p.HaveTips)
	switch {
	case src.Detached:
		p.NeedPack = !seen[src.Head]
	case dst.BranchTip == "":
		p.NeedPack = true
	case dst.BranchTip == src.Head:
		p.NeedPack = false
	case dst.BranchTipReachable:
		p.FastForward, p.NeedPack = true, true
	default:
		return nil, refuse("branch %s on the destination (%s) is not a fast-forward of the source (%s)", src.Branch, short(dst.BranchTip), short(src.Head))
	}
	if src.IsLinked {
		if dst.WorktreeExists {
			return nil, refuse("destination worktree directory %s already exists", p.DstWorktree)
		}
		if dst.BranchCheckedOutElsewhere != "" {
			return nil, refuse("branch %s is already checked out on the destination at %s", src.Branch, dst.BranchCheckedOutElsewhere)
		}
		return p, nil
	}
	// W == M
	if !dst.WorktreeExists {
		return nil, refuse("destination main checkout %s has no working tree", p.DstMain)
	}
	switch {
	case src.Detached && dst.WorktreeDetached:
		// Neither side is on a branch, so there is nothing to match: the
		// plan carries no branch, Attach skips ensureBranch and moves the
		// detached HEAD to Tip.
	case src.Detached:
		return nil, refuse("destination checkout %s has branch %q checked out, the session is on a detached HEAD (%s)", p.DstMain, dst.WorktreeBranch, short(src.Head))
	case dst.WorktreeBranch == "":
		return nil, refuse("destination checkout %s has no branch checked out (detached HEAD, or not a checkout of this repository), session branch is %q", p.DstMain, src.Branch)
	case dst.WorktreeBranch != src.Branch:
		return nil, refuse("destination checkout %s has branch %q checked out, session branch is %q", p.DstMain, dst.WorktreeBranch, src.Branch)
	}
	if !dst.Clean {
		return nil, refuse("destination checkout %s is not clean", p.DstMain)
	}
	return p, nil
}

func short(h string) string {
	if len(h) > 7 {
		return h[:7]
	}
	return h
}
