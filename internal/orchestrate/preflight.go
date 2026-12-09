// internal/orchestrate/preflight.go
package orchestrate

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/mithro/go-claude-teleport/internal/claudecfg"
	"github.com/mithro/go-claude-teleport/internal/gitx"
	"github.com/mithro/go-claude-teleport/internal/job"
	"github.com/mithro/go-claude-teleport/internal/remote"
	"github.com/mithro/go-claude-teleport/internal/session"
	"github.com/mithro/go-claude-teleport/internal/tmuxx"
	"github.com/mithro/go-claude-teleport/internal/transfer"
)

// isCode reports whether err is a remote.Error with the given code.
func isCode(err error, code string) bool {
	var re *remote.Error
	return errors.As(err, &re) && re.Code == code
}

// Preflight is spec §6 step 1. It touches nothing outside the two hosts'
// job directories.
func Preflight(ctx context.Context, o Options, src, dst remote.Endpoint, jobID string) (*Plan, error) {
	// CaptureEntryID follows gitx.NoEntry's convention (-1 = "no entry"; 0
	// is a real manifest id): the capture step (spec §6 step 3) rebuilds
	// the manifest and re-runs on every pass while the source has a pane,
	// so it must be able to tell "not captured yet" apart from "captured
	// as manifest entry 0" to stay idempotent.
	p := &Plan{Options: o, JobID: jobID, CaptureEntryID: -1}
	stamp := make([]byte, 16)
	if _, err := rand.Read(stamp); err != nil {
		return nil, fmt.Errorf("preflight: %w", err)
	}
	p.Attempt = hex.EncodeToString(stamp)
	var err error
	if p.SourceInfo, err = src.Hello(ctx); err != nil {
		return nil, &UnreachableError{Host: "source", Err: err}
	}
	if p.DestInfo, err = dst.Hello(ctx); err != nil {
		return nil, &UnreachableError{Host: o.Target, Err: err}
	}
	if p.SourceInfo.Version != p.DestInfo.Version {
		return nil, &UnreachableError{Host: o.Target, Err: fmt.Errorf("claude-teleport version mismatch: source %s, destination %s — install the same version on both hosts", p.SourceInfo.Version, p.DestInfo.Version)}
	}
	if !p.DestInfo.HasClaude {
		return nil, refusef("claude is not installed on %s", p.DestInfo.Hostname)
	}

	if err := BindSourceChoice(ctx, o, src); err != nil {
		return nil, err
	}
	if p.Session, err = src.ResolveSession(ctx, o.Selector); err != nil {
		return nil, err
	}
	sess := p.Session
	// The session may live in any of the source's config dirs, and the
	// destination has to be told which of its own to use: root both
	// endpoints before either is asked about the session (configdir.go).
	if err := p.bindSource(ctx, src); err != nil {
		return nil, err
	}
	if err := p.bindDest(ctx, o, dst); err != nil {
		return nil, err
	}
	if o.BangMode && sess.State != session.StateRunning {
		return nil, refusef("!-mode requires the session to be running (it is %s)", sess.State)
	}
	inv, usage, err := src.InventorySession(ctx, sess.ID)
	if err != nil {
		return nil, err
	}

	// Everything below roots at the cwd whose project directory actually
	// holds this session's transcript, NOT at the first cwd the transcript
	// happens to record. A session that changed directory -- claude started
	// in a container directory or a main checkout, the work done in a repo
	// or linked worktree below it -- has the two disagree, and rooting at
	// the launch cwd then transferred the wrong tree entirely: the whole
	// container directory as loose files in the first case, the main
	// checkout without the worktree the session lives in in the second.
	// See session.ProjectCwd.
	projectCwd := sess.ProjectCwd()

	// Path map (spec §7.2), longest prefix first.
	//
	// addMap never adds a second mapping for one source prefix: the user's
	// --map entries go in first and win, and NewPathMap treats a duplicate
	// From as a programming error.
	var maps []session.Mapping
	addMap := func(from, to string) {
		for _, m := range maps {
			if filepath.Clean(m.From) == filepath.Clean(from) {
				return
			}
		}
		maps = append(maps, session.Mapping{From: from, To: to})
	}
	for _, m := range o.Maps {
		addMap(m.From, m.To)
	}
	if o.DestPath != "" {
		addMap(projectCwd, o.DestPath)
	}
	if p.SourceInfo.Home != p.DestInfo.Home {
		addMap(p.SourceInfo.Home, p.DestInfo.Home)
	}
	if p.SourceInfo.DataDir != p.DestInfo.DataDir {
		addMap(p.SourceInfo.DataDir, p.DestInfo.DataDir)
	}
	// The session's files sit under the source's config dir and belong
	// under the destination's. The two differ whenever the profiles do —
	// ~/.claude-work here, ~/.claude there — even on hosts with the same
	// home, and without this mapping every session file kept its source
	// path, which the destination refuses as "not under config dir".
	// Not added when the mappings so far already say it (homes differ and
	// the profile is the same): it would only be noise in the plan.
	if !sameDir(session.NewPathMap(maps...).ApplyPath(p.SourceInfo.ConfigDir), p.DestInfo.ConfigDir) {
		addMap(p.SourceInfo.ConfigDir, p.DestInfo.ConfigDir)
	}
	p.PathMap = session.NewPathMap(maps...)
	p.DestCwd = p.PathMap.ApplyPath(projectCwd)

	// Spec §7.2 ruling R-P3-18a: the mappings above only rewrite a leading
	// path PREFIX, so they cannot reach inside a Munge()'d project-directory
	// path component (Munge flattens a whole cwd into one non-decomposable
	// path segment). Add a dedicated source-project-dir -> dest-project-dir
	// mapping, recomputed from the (already path-mapped) destination cwd via
	// the same session.Paths.ProjectDir helper both hosts use, so it is more
	// specific (longer) than the Home mapping and NewPathMap's longest-
	// prefix-first ordering makes it win for entries whose Root sits under
	// projects/<munged> (CatSession/memory manifest entries, and the
	// rewritten sessions-index fullPath in SessionExtras).
	srcProjectDir := src.Paths().ProjectDir(projectCwd)
	dstProjectDir := dst.Paths().ProjectDir(p.DestCwd)
	if srcProjectDir != dstProjectDir {
		addMap(srcProjectDir, dstProjectDir)
		p.PathMap = session.NewPathMap(maps...)
	}
	p.DestCapture = filepath.Join(job.Dir(p.DestInfo.DataDir, jobID), "capture.txt")

	// Drift (spec §10).
	srcVersion := p.SourceInfo.ClaudeVersion
	if sess.Registry != nil && sess.Registry.Version != "" {
		srcVersion = sess.Registry.Version
	}
	srcCfg, err := src.InventoryHost(ctx, projectCwd, srcVersion)
	if err != nil {
		return nil, err
	}
	dstCfg, err := dst.InventoryHost(ctx, p.DestCwd, p.DestInfo.ClaudeVersion)
	if err != nil {
		return nil, err
	}
	p.Drift = claudecfg.Compare(srcCfg, dstCfg, usage)
	if o.AllowDrift {
		p.Drift = p.Drift.Downgrade()
	}
	if p.Drift.Blocking {
		var buf bytes.Buffer
		p.Drift.Render(&buf)
		return nil, refusef("configuration drift would change the session's behaviour on %s (use --allow-config-drift to proceed):\n%s", p.DestInfo.Hostname, buf.String())
	}

	// Git (spec §8).
	gi, err := src.InventoryGit(ctx, projectCwd)
	switch {
	case isCode(err, "not-found"):
		p.Git = &gitx.Plan{Mode: gitx.ModeNotRepo, SrcWorktree: projectCwd, DstWorktree: p.DestCwd, PackEntryID: gitx.NoEntry, IndexEntryID: gitx.NoEntry}
	case err != nil:
		return nil, err
	default:
		ds, err := dst.GitDestState(ctx, p.PathMap.ApplyPath(gi.MainDir), p.PathMap.ApplyPath(gi.Root), gi.Branch)
		var derr *remote.Error
		if errors.As(err, &derr) && derr.Code == "conflict" {
			return nil, refusef("git: %s", derr.Message)
		}
		if err != nil {
			return nil, err
		}
		indexRel := ".git/index"
		if gi.IsLinked {
			indexRel = ".git/worktrees/" + gi.WorktreeName + "/index"
		}
		// How much gitignored content the source should size depends on
		// what the plan will be able to say about it, which is known
		// here: with the repository already on the destination only the
		// session's checkout is being moved, and a fresh-main transfer
		// with --include-ignored sends the files, leaving nothing to
		// report (and no reason to walk them twice).
		ignored := gitx.IgnoredAll
		switch {
		case ds.MainExists:
			ignored = gitx.IgnoredSession
		case o.IncludeIgnored:
			ignored = gitx.IgnoredNone
		}
		facts, err := src.GitSourceFacts(ctx, gi.MainDir, indexRel, gi.Head, ds.BranchTip, ignored, o.Excludes)
		if err != nil {
			return nil, err
		}
		ds.BranchTipReachable = facts.DestTipReachable
		gp, err := gitx.PlanTransfer(gi, ds, p.PathMap)
		var re *gitx.RefuseError
		if errors.As(err, &re) {
			return nil, refusef("git: %s", re.Reason)
		}
		if err != nil {
			return nil, err
		}
		gp.SetStagedBlobs(facts.StagedBlobs)
		// What stays behind on the source (issue #22): carried in the plan
		// so Render — and a stored job's plan — can say it.
		gp.OtherWorktrees, gp.Ignored = facts.OtherWorktrees, facts.Ignored
		p.Git = gp
	}
	gitFiles, err := src.GitFiles(ctx, p.Git, o.Excludes, o.IncludeIgnored)
	if err != nil {
		return nil, err
	}

	// tmux (spec §9).
	if !o.NoTmux && p.DestInfo.HasTmux {
		if sess.Tmux != nil {
			if p.SourceFacts, err = src.InventoryTmux(ctx, sess.Tmux, "", ""); err != nil {
				return nil, err
			}
		}
		preferred := o.TmuxSocket
		if preferred == "" && sess.Tmux != nil {
			preferred = filepath.Base(sess.Tmux.SocketPath)
		}
		// The session the window will open in is known before discovery —
		// --tmux-session, else the name derived from the source — and
		// telling the destination lets it prefer a server that already
		// holds it over one that merely shares the source's socket name.
		target := o.TmuxSession
		if target == "" && p.SourceFacts != nil {
			if target = p.SourceFacts.Group; target == "" {
				target = p.SourceFacts.SessionName
			}
		}
		dfacts, err := dst.InventoryTmux(ctx, nil, preferred, target)
		switch {
		case isCode(err, "unavailable"):
			p.Tmux = nil
		case err != nil:
			return nil, err
		default:
			tp := &tmuxx.Plan{SocketPath: dfacts.SocketPath, Group: "claude", WindowName: "claude", AutoRename: true, Cwd: p.DestCwd}
			if p.SourceFacts != nil {
				tp.Group, tp.WindowName, tp.AutoRename = p.SourceFacts.Group, p.SourceFacts.WindowName, p.SourceFacts.AutoRename
				if tp.Group == "" {
					tp.Group = p.SourceFacts.SessionName
				}
			}
			sessions, err := dst.TmuxSessions(ctx, dfacts.SocketPath)
			if err != nil {
				return nil, err
			}
			// --tmux-session wins over the name derived from the source:
			// it is the only way to land in a destination session that is
			// not named after the one the session happened to sit in.
			if o.TmuxSession != "" {
				tp.Group = tmuxx.StoredSessionName(sessions, o.TmuxSession)
			}
			_, exists := tmuxx.BaseSession(sessions, tp.Group)
			tp.CreateSession = !exists
			p.Tmux = tp
		}
	}

	// Target state.
	p.TargetState = o.State
	if p.TargetState == "" || p.TargetState == "auto" {
		p.TargetState = sess.State.String()
	}
	if p.Tmux == nil && p.TargetState != "idle" {
		return nil, refusef("no usable tmux server on %s (or --no-tmux): only --state idle is possible, not %q", p.DestInfo.Hostname, p.TargetState)
	}

	// Merge inputs and manifest (spec §7).
	if p.Extras, err = src.SessionExtras(ctx, sess.ID, p.PathMap); err != nil {
		return nil, err
	}
	// Relay the user's --force to the destination: transfer.Install needs
	// it to replace a diverged copy of this session (spec §7.3), the same
	// consent Blocking() applies just below (B12).
	p.Extras.Force = o.Force
	p.Files = append(append(append([]session.FileEntry{}, inv.Files...), inv.Memory...), gitFiles...)
	m, err := src.BuildManifest(ctx, jobID, sess.ID, p.SourceInfo.Hostname, p.DestInfo.Hostname, p.Files, p.PathMap)
	if err != nil {
		return nil, err
	}
	memorySrcs := map[string]bool{}
	for _, e := range inv.Memory {
		memorySrcs[e.Path()] = true
	}
	p.annotateManifest(m, memorySrcs)
	p.ManifestPath = filepath.Join(job.Dir(driverDataDir(src, dst, o), jobID), "manifest.json")
	if err := m.Save(p.ManifestPath); err != nil {
		return nil, err
	}
	if p.Statuses, err = dst.ManifestDiff(ctx, m, jobID); err != nil {
		// R-P3-B1e item 5: the destination refusing an entry outright
		// (unknown category, a Dst outside every declared root, a symlink
		// that would redirect a later write, a root that is not this
		// job's) is a refusal with a reason per entry — exit 3, nothing
		// touched — not an internal failure and not a content collision.
		if msg, ok := refusalMessage(err); ok {
			return nil, refusef("%s will not install part of this manifest:\n  %s", p.DestInfo.Hostname, msg)
		}
		return nil, err
	}
	memory := map[int]bool{}
	for _, e := range p.Extras.Memory {
		memory[e.ID] = true
	}
	// Existing-main's dirty index/worktree entries (deferredEntries) are
	// never installed by the plain file-copy path (steps.go's
	// installManifest already excludes them) — git-attach applies them
	// itself, with git's own semantics for a checked-out working tree, so
	// a raw content mismatch against whatever the destination's OWN
	// checkout happens to hold (e.g. its .git/index) is not a real
	// collision and must not refuse the teleport here.
	deferred := deferredEntries(p)
	for _, e := range transfer.Blocking(m, p.Statuses, o.Force) {
		if !memory[e.ID] && !deferred[e.ID] {
			p.Collisions = append(p.Collisions, e)
		}
	}
	if len(p.Collisions) > 0 {
		var b strings.Builder
		for _, e := range p.Collisions {
			fmt.Fprintf(&b, "  %s (%s)\n", e.Dst, p.Statuses[e.ID])
		}
		return nil, refusef("%d destination file(s) already exist with different content on %s:\n%s", len(p.Collisions), p.DestInfo.Hostname, b.String())
	}
	return p, nil
}

// refusalMessage extracts the destination's per-entry refusal text from
// err — whether it came back over the wire as a remote.Error with code
// "refused" (whose Error() would otherwise repeat the code) or directly as
// a *transfer.RefusalError from a local endpoint.
func refusalMessage(err error) (string, bool) {
	var re *remote.Error
	if errors.As(err, &re) && re.Code == "refused" {
		return re.Message, true
	}
	if transfer.IsRefusal(err) {
		return err.Error(), true
	}
	return "", false
}

// annotateManifest records which manifest entries the git attach step
// applies itself (existing-main) and which are memory files. memorySrcs is
// the set of source paths (session.FileEntry.Path()) the caller considers
// memory files — built from inv.Memory at Preflight time, or (task 20)
// rebuilt from the previously annotated p.Extras.Memory entries when the
// capture step rebuilds the manifest.
func (p *Plan) annotateManifest(m *transfer.Manifest, memorySrcs map[string]bool) {
	p.Extras.Memory = nil
	if p.Git.Mode == gitx.ModeExistingMain {
		p.Git.DirtyEntries = map[string]int{}
	}
	// R-P3-B1d/B1e: the destination re-validates every CatRepo/CatWorktree
	// Dst against these. not-a-repo's single root is the DRIVER's chosen
	// destination cwd, which may legitimately already exist and hold
	// unrelated files, so it travels flagged MayPreExist; a git mode's
	// roots must be absent or this job's own (see transfer.Root).
	m.Roots = transfer.GitRoots(p.Git.DstMain, p.Git.DstWorktree, p.Git.Mode == gitx.ModeNotRepo)
	m.Attempt = p.Attempt
	indexSrc := filepath.Join(p.Git.SrcMain, filepath.FromSlash(p.Git.IndexRel))
	for i := range m.Entries {
		e := &m.Entries[i]
		if memorySrcs[e.Src] {
			p.Extras.Memory = append(p.Extras.Memory, *e)
			continue
		}
		// The pane capture is scratch data private to this job (its path
		// is <jobID>/capture.txt, and jobID == the session id, so any file
		// already there can only be a PRIOR attempt's capture of this
		// SAME session, never another session's) — every attempt writes a
		// fresh, unrelated snapshot with no fast-forward/append
		// relationship to the last one, so it is always safe to overwrite
		// and must never be judged by comparing against whatever the
		// destination happens to hold there already (Deferred routes
		// Diff() to a staging-only comparison instead — see the field's
		// doc comment). Unlike the git-attach entries below, this does
		// NOT go into p.Git.DirtyEntries: capture.txt has no separate
		// "attach" step, so installManifest must still place it normally
		// (Deferred only changes what Diff() compares against, not who
		// installs it).
		if e.Category == session.CatCapture {
			e.Deferred = true
		}
		if p.Git.Mode != gitx.ModeExistingMain {
			continue
		}
		switch {
		case e.Category == session.CatRepo && e.Src == indexSrc:
			p.Git.IndexEntryID = e.ID
			e.Deferred = true
		// B10: a directory is not a dirty FILE. GitAttach reads
		// DirtyEntries as "dst path -> the staged file to place here", so
		// a directory entry in there is a copy that cannot work; the
		// ordinary install path creates the directory instead, which also
		// means it must not be deferred.
		case e.Category == session.CatWorktree && !e.IsDir():
			p.Git.DirtyEntries[e.Dst] = e.ID
			e.Deferred = true
		}
	}
}

// deferredEntries lists manifest ids that git-attach applies itself
// (existing-main's dirty index and dirty worktree files) rather than the
// plain file-install path — shared by Preflight's collision check and
// (*runner).deferred, so the two never drift apart on what "handled
// specially, not a raw collision/install" means.
func deferredEntries(p *Plan) map[int]bool {
	d := map[int]bool{}
	if p.Git != nil && p.Git.Mode == gitx.ModeExistingMain {
		for _, id := range p.Git.DirtyEntries {
			d[id] = true
		}
		// gitx.NoEntry (-1) means "no index entry"; manifest ids are
		// 0-based, so 0 is a real id and must not be treated as absent.
		if p.Git.IndexEntryID >= 0 {
			d[p.Git.IndexEntryID] = true
		}
	}
	return d
}

// driverDataDir is the local data dir: the source's for --to, the
// destination's for --from.
func driverDataDir(src, dst remote.Endpoint, o Options) string {
	if o.Direction == "from" {
		return dst.Paths().DataDir
	}
	return src.Paths().DataDir
}
