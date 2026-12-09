// internal/orchestrate/steps.go
package orchestrate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mithro/go-claude-teleport/internal/gitx"
	"github.com/mithro/go-claude-teleport/internal/job"
	"github.com/mithro/go-claude-teleport/internal/procx"
	"github.com/mithro/go-claude-teleport/internal/remote"
	"github.com/mithro/go-claude-teleport/internal/session"
	"github.com/mithro/go-claude-teleport/internal/tmuxx"
	"github.com/mithro/go-claude-teleport/internal/transfer"
)

// StepNames is the spec §6 order.
var StepNames = []string{"preflight", "freeze", "capture", "transfer", "install", "git-attach", "start", "shape", "thaw+exit", "record"}

type runner struct {
	p        *Plan
	j        *job.Journal
	src, dst remote.Endpoint
	logf     func(string, ...any)
}

// Steps builds the job.Step list for the plan (spec §6 table).
func Steps(p *Plan, j *job.Journal, src, dst remote.Endpoint, logf func(string, ...any)) []job.Step {
	r := &runner{p: p, j: j, src: src, dst: dst, logf: logf}
	return []job.Step{
		{Name: "preflight", Verify: r.verifyPreflight, Run: r.runPreflight},
		{Name: "freeze", Verify: r.verifyFreeze, Run: r.runFreeze},
		{Name: "capture", Verify: r.verifyCapture, Run: r.runCapture},
		{Name: "transfer", Verify: r.verifyTransfer, Run: r.runTransfer},
		{Name: "install", Verify: r.verifyInstall, Run: r.runInstall},
		{Name: "git-attach", Verify: r.verifyGitAttach, Run: r.runGitAttach},
		{Name: "start", Verify: r.verifyStart, Run: r.runStart},
		{Name: "shape", Verify: r.verifyShape, Run: r.runShape},
		{Name: "thaw+exit", Verify: r.verifyThawExit, Run: r.runThawExit},
		{Name: "record", Verify: r.verifyRecord, Run: r.runRecord},
	}
}

// persist saves the plan into the journal here and on both hosts.
func (r *runner) persist(ctx context.Context) error {
	raw, err := r.p.ToJSON()
	if err != nil {
		return err
	}
	r.j.Plan = raw
	r.j.UpdatedAt = time.Now()
	if r.j.Dir != "" {
		if err := r.j.Save(); err != nil {
			return err
		}
	}
	if err := r.src.JournalPut(ctx, r.j); err != nil {
		return fmt.Errorf("journal put (source): %w", err)
	}
	if err := r.dst.JournalPut(ctx, r.j); err != nil {
		return fmt.Errorf("journal put (destination): %w", err)
	}
	return nil
}

func (r *runner) manifest() (*transfer.Manifest, error) { return transfer.Load(r.p.ManifestPath) }

func (r *runner) id() session.ID { return r.p.Session.ID }

func (r *runner) attempt(step string) string { return strconv.Itoa(r.j.Step(step).Attempts) }

// ---- 1 preflight --------------------------------------------------------

func (r *runner) verifyPreflight(ctx context.Context) (bool, error) {
	_, okS, err := r.src.JournalGet(ctx, r.p.JobID)
	if err != nil {
		return false, err
	}
	_, okD, err := r.dst.JournalGet(ctx, r.p.JobID)
	if err != nil {
		return false, err
	}
	return okS && okD, nil
}

func (r *runner) runPreflight(ctx context.Context) error { return r.persist(ctx) }

// ---- 2 freeze -----------------------------------------------------------

func (r *runner) verifyFreeze(ctx context.Context) (bool, error) {
	return r.p.sourceState() != session.StateRunning, nil
}

func (r *runner) runFreeze(ctx context.Context) error {
	reg := r.p.Session.Registry
	if _, ok, err := r.src.ClaudeStatus(ctx, r.id()); err != nil {
		return err
	} else if !ok {
		r.logf("freeze: source claude (pid %d) is no longer running; nothing to stop", reg.PID)
		return nil
	}
	r.logf("freeze: SIGSTOP pid %d", reg.PID)
	// The pane goes with the freeze: if this runner is killed, the
	// freezer helper must be able to hand the terminal back itself
	// (R-P3-F1).
	return r.src.Freeze(ctx, reg.PID, reg.ProcStart, r.p.Session.Tmux)
}

// ---- destination-owned session files -------------------------------------

// destOwnsSession reports whether the destination's Claude is alive in
// THIS job's own pane (ruling R-P3-TRUST-1 item 3).
//
// It can only be true on a re-run: the start step already typed `claude
// --resume` there and that Claude has been appending to the destination's
// copy of the transcript ever since. From that moment the session files
// on the destination are DESTINATION-OWNED — the source's copy is the
// stale one — so capture, transfer and install must leave them alone and
// the job goes straight on to confirming, shaping and releasing the
// source. Re-sending the source's transcript over a live one is exactly
// what dead-ended the first real teleport: install (rightly) refused the
// divergence, and no amount of `continue` could ever get past it.
func (r *runner) destOwnsSession(ctx context.Context) (bool, error) {
	if r.p.DestRef == nil {
		return false, nil
	}
	reg, ok, err := r.dst.ClaudeStatus(ctx, r.id())
	if err != nil || !ok {
		return false, err
	}
	return reg.Tmux == tmuxx.RefString(r.p.DestRef), nil
}

// destOwnedIDs lists the manifest ids the destination now owns: the
// session files (spec §7.1's CatSession — transcript, session-env, todos,
// tasks, file-history) once destOwnsSession holds, and nothing at all
// otherwise. Both the transfer step (what to send and what to wait for)
// and the install step (what to place) subtract it.
func (r *runner) destOwnedIDs(ctx context.Context) ([]int, error) {
	owned, err := r.destOwnsSession(ctx)
	if err != nil || !owned {
		return nil, err
	}
	m, err := r.manifest()
	if err != nil {
		return nil, err
	}
	var ids []int
	for _, e := range m.Entries {
		if e.Category == session.CatSession {
			ids = append(ids, e.ID)
		}
	}
	return ids, nil
}

// noteDestOwned records the destination-owned ids on the plan (so the
// SOURCE's tar stream stops offering them, see remote.Local.runStream) and
// returns them as a set. It persists only when the set changed.
func (r *runner) noteDestOwned(ctx context.Context) (map[int]bool, error) {
	ids, err := r.destOwnedIDs(ctx)
	if err != nil {
		return nil, err
	}
	set := make(map[int]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	// Ownership is a fact about right now, never a latch (PR #11 review):
	// once the destination Claude has exited, those files are nobody's
	// live copy again and the ordinary transfer/install must resume — a
	// stale record here would keep the SOURCE's tar stream refusing to
	// offer them (runStream subtracts it), dead-ending the transfer.
	if !sameIDs(ids, r.p.DestOwnedIDs) {
		if len(ids) > 0 {
			r.logf("the destination Claude is live in %s: its %d session file(s) are destination-owned and will not be captured, transferred or installed again", tmuxx.RefString(r.p.DestRef), len(ids))
		} else {
			r.logf("the destination Claude is no longer live in %s: its %d session file(s) are the source's to transfer again", tmuxx.RefString(r.p.DestRef), len(r.p.DestOwnedIDs))
		}
		r.p.DestOwnedIDs = ids
		if err := r.persist(ctx); err != nil {
			return nil, err
		}
	}
	return set, nil
}

// ---- 3 capture ----------------------------------------------------------

func (r *runner) verifyCapture(ctx context.Context) (bool, error) {
	if r.p.Session.Tmux == nil {
		return true, nil
	}
	// A fresh capture would rebuild the manifest around a transcript the
	// destination's live Claude has already moved past (R-P3-TRUST-1 item
	// 3), so there is nothing left for this step to do.
	owned, err := r.destOwnsSession(ctx)
	if err != nil {
		return false, err
	}
	if owned {
		r.logf("capture: the destination Claude is live in %s; the session files are destination-owned, so the source pane is not re-captured", tmuxx.RefString(r.p.DestRef))
	}
	return owned, nil
}

func (r *runner) runCapture(ctx context.Context) error {
	if err := r.src.Capture(ctx, r.p.Session.Tmux, r.p.JobID); err != nil {
		return err
	}
	files := append([]session.FileEntry{}, r.p.Files...)
	capture := session.FileEntry{Root: job.Dir(r.p.SourceInfo.DataDir, r.p.JobID), Rel: "capture.txt", Category: session.CatCapture, Mode: 0o600}
	// CaptureEntryID < 0 (gitx.NoEntry's convention: -1 = "no entry yet", 0
	// is a real manifest id) means the capture entry has never been added;
	// this step re-runs on every pass while the source has a pane (Verify
	// is never done, spec §6 table), so only append once or a resumed job
	// would grow Files with a duplicate capture.txt entry each time.
	if r.p.CaptureEntryID < 0 {
		files = append(files, capture)
		r.p.Files = files
	}
	m, err := r.src.BuildManifest(ctx, r.p.JobID, r.id(), r.p.SourceInfo.Hostname, r.p.DestInfo.Hostname, files, r.p.PathMap)
	if err != nil {
		return err
	}
	r.p.placeMoved(m)
	memorySrcs := map[string]bool{}
	for _, e := range r.p.Extras.Memory {
		memorySrcs[e.Src] = true
	}
	r.p.annotateManifest(m, memorySrcs)
	for _, e := range m.Entries {
		if e.Category == session.CatCapture {
			r.p.CaptureEntryID = e.ID
			r.p.DestCapture = e.Dst
		}
	}
	if err := m.Save(r.p.ManifestPath); err != nil {
		return err
	}
	if r.p.Statuses, err = r.dst.ManifestDiff(ctx, m, r.p.JobID); err != nil {
		return err
	}
	return r.persist(ctx)
}

// ---- 4 transfer ---------------------------------------------------------

func (r *runner) verifyTransfer(ctx context.Context) (bool, error) {
	m, err := r.manifest()
	if err != nil {
		return false, err
	}
	if r.p.Statuses, err = r.dst.ManifestDiff(ctx, m, r.p.JobID); err != nil {
		return false, err
	}
	if err := r.persist(ctx); err != nil {
		return false, err
	}
	// transfer/diff.go's ff-candidate is ambiguous by design (controller
	// ruling 1): with no staged copy to check against yet it is assigned
	// unconditionally, as an OPTIMISTIC placeholder pending the real
	// prefix check once something is actually staged — the exact same
	// Status a genuinely staged-and-verified fast-forward gets once
	// runTransfer has pumped it. Pending can't tell those two apart from
	// Status alone, so before this job has ever actually attempted the
	// pump (Attempts == 0, the journal's own record of that), an
	// ff-candidate must NOT be trusted as "nothing to do" — that would
	// skip the step's Run entirely and leave staging empty for install to
	// fail on. Once Attempts > 0 (this pass or an earlier one), an
	// ff-candidate genuinely does have a staged, prefix-verified copy
	// (Diff() only reaches that unconditional branch when unstaged), so
	// Pending is trustworthy again — and runTransfer's own post-pump
	// check (immediately after Attempts becomes 1) already exercises the
	// same Pending call this Verify would repeat next time.
	if r.j.Step("transfer").Attempts == 0 {
		return false, nil
	}
	// Pending, not Need: an ff-candidate (an already-staged fast-forward,
	// e.g. a re-teleport where the destination already holds an older copy
	// of this session's own transcript) has nothing left for THIS step to
	// do — install/git-attach apply it — but Need deliberately keeps
	// listing it (so a resend after a crash is never skipped), which would
	// make this step never converge for exactly the fast-forward case.
	owned, err := r.noteDestOwned(ctx)
	if err != nil {
		return false, err
	}
	pending := notOwned(transfer.Pending(m, r.p.Statuses), owned)
	r.logf("transfer: %d of %d entries still pending", len(pending), len(m.Entries))
	return len(pending) == 0, nil
}

// sameIDs compares two id lists element-wise (both are built in manifest
// order, so no sorting is needed).
func sameIDs(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// notOwned drops the destination-owned ids from a list of manifest ids.
func notOwned(ids []int, owned map[int]bool) []int {
	if len(owned) == 0 {
		return ids
	}
	out := ids[:0:0]
	for _, id := range ids {
		if !owned[id] {
			out = append(out, id)
		}
	}
	return out
}

func (r *runner) pump(ctx context.Context, kind remote.StreamKind, n string) error {
	rd, err := r.src.OpenStream(ctx, kind, r.p.JobID, "send:"+n)
	if err != nil {
		return fmt.Errorf("open %s stream on source: %w", kind, err)
	}
	wr, err := r.dst.OpenStream(ctx, kind, r.p.JobID, "recv:"+n)
	if err != nil {
		rd.Close()
		return fmt.Errorf("open %s stream on destination: %w", kind, err)
	}
	// Both streams are always Closed: pack/tar stream integrity comes from
	// the stream's exit status surfaced by Close (task 20 point D), so a
	// Close error must never be swallowed just because io.Copy succeeded.
	//
	// The copy goes through sideReader and sideWriter so that pumpError
	// knows which side stopped it: io.Copy returns one error for both.
	sr, sw := &sideReader{r: rd}, &sideWriter{w: wr}
	io.Copy(sw, sr)
	srcErr := rd.Close()
	dstErr := wr.Close()
	if err := pumpError(sr.err, sw.err, srcErr, dstErr); err != nil {
		return fmt.Errorf("%s stream: %w", kind, err)
	}
	return nil
}

// sideReader and sideWriter keep the error that ended a copy on their side
// of it. Being plain structs they also hide any ReadFrom or WriteTo of the
// stream underneath, so io.Copy has to come through Read and Write.
type sideReader struct {
	r   io.Reader
	err error // the first read error other than io.EOF
}

func (s *sideReader) Read(b []byte) (int, error) {
	n, err := s.r.Read(b)
	if err != nil && err != io.EOF && s.err == nil {
		s.err = err
	}
	return n, err
}

type sideWriter struct {
	w   io.Writer
	err error // the first write error
}

func (s *sideWriter) Write(b []byte) (int, error) {
	n, err := s.w.Write(b)
	if err != nil && s.err == nil {
		s.err = err
	}
	return n, err
}

// pumpError makes one error of a pump's four: the error that stopped the
// copy on the reading side, the one that stopped it on the writing side,
// and the two Close errors. The side that failed first leads and the rest
// follow as "(also: ...)", so that nothing that says anything is lost.
//
//   - The write failed: the destination went first. Its Close error leads
//     (for a remote destination that is its exit status and what it wrote
//     to stderr; the write itself only sees a bare EOF), then the write
//     error, then the source's.
//   - The read failed: the source went first, whether its own send failed
//     (a local source reports that through Read) or the link to it was
//     lost. Its Close error leads, then the read error, then the
//     destination's, which is only a complaint that the stream was short.
//   - Neither failed: the copy ran to the end of the source. A remote source
//     that fails part-way just ends its output, so the source's Close error
//     still leads and the destination's follows.
//
// Left out when anything else is there to report: an error that is exactly
// io.EOF, the source's "you stopped reading" (remote.ErrStreamAbandoned),
// which is this pump's own doing once the write has failed, and the error
// that stopped one side's half of the copy when that side's Close error is
// the same failure again (sameFailure). A local stream reports one failure
// both ways. Errors from different sides are never taken for one another,
// however alike they read: both ends can fail with "unexpected EOF".
func pumpError(readErr, writeErr, srcErr, dstErr error) error {
	// Each side's Close error, then the error its half of the copy saw.
	src, dst := [2]error{srcErr, readErr}, [2]error{dstErr, writeErr}
	sides := [][2]error{src, dst}
	if writeErr != nil {
		sides = [][2]error{dst, src}
	}
	var all, kept []error
	for _, side := range sides {
		for i, e := range side {
			if e == nil {
				continue
			}
			all = append(all, e)
			if e == io.EOF || errors.Is(e, remote.ErrStreamAbandoned) {
				continue
			}
			if i == 1 && side[0] != nil && sameFailure(side[0], e) {
				continue
			}
			kept = append(kept, e)
		}
	}
	if len(kept) == 0 {
		// Nothing says why: report what there is, whole.
		kept = all
	}
	switch len(kept) {
	case 0:
		return nil
	case 1:
		return kept[0]
	}
	rest := make([]string, 0, len(kept)-1)
	for _, e := range kept[1:] {
		rest = append(rest, e.Error())
	}
	return fmt.Errorf("%w (also: %s)", kept[0], strings.Join(rest, "; "))
}

// sameFailure reports whether a stream's Close error is the error its Read
// or Write gave, over again: the same error, a wrapping of it, or its text
// with a prefix in front ("stream tar/send:1: " + the rest).
func sameFailure(closeErr, copyErr error) bool {
	c, e := closeErr.Error(), copyErr.Error()
	return errors.Is(closeErr, copyErr) || c == e || strings.HasSuffix(c, ": "+e)
}

func (r *runner) runTransfer(ctx context.Context) error {
	// Before the pump, not after: the ids recorded here are what the
	// SOURCE's tar stream will refuse to offer (remote.Local.runStream
	// subtracts Plan.DestOwnedIDs from Need), so a transcript the
	// destination's Claude is writing is never even read, let alone sent.
	owned, err := r.noteDestOwned(ctx)
	if err != nil {
		return err
	}
	if err := r.pump(ctx, remote.StreamTar, r.attempt("transfer")); err != nil {
		return err
	}
	m, err := r.manifest()
	if err != nil {
		return err
	}
	if r.p.Statuses, err = r.dst.ManifestDiff(ctx, m, r.p.JobID); err != nil {
		return err
	}
	// Pending (see verifyTransfer): a real "still missing" failure, not an
	// ff-candidate that is correctly staged and simply awaiting install.
	if pending := notOwned(transfer.Pending(m, r.p.Statuses), owned); len(pending) > 0 {
		return fmt.Errorf("%d entries still missing on the destination after the transfer (first: %s)", len(pending), mustEntry(m, pending[0]).Dst)
	}
	return r.persist(ctx)
}

func mustEntry(m *transfer.Manifest, id int) transfer.Entry {
	e, _ := m.ByID(id)
	return e
}

// ---- 5 install ----------------------------------------------------------

// deferred lists manifest ids that git-attach applies itself.
func (r *runner) deferred() map[int]bool { return deferredEntries(r.p) }

// destPaneConfig is what a command typed into the destination pane is told
// about the session's config dir; sourcePaneConfig the same for the source
// pane (the "teleported to" placeholder left there).
func (r *runner) destPaneConfig() PaneConfig {
	return paneConfig(r.p.DestInfo.Home, r.p.DestInfo.ConfigDir, endpointPaths(r.dst))
}

func (r *runner) sourcePaneConfig() PaneConfig {
	return paneConfig(r.p.SourceInfo.Home, r.p.SourceInfo.ConfigDir, endpointPaths(r.src))
}

func endpointPaths(ep remote.Endpoint) session.Paths {
	if ep == nil {
		return session.Paths{}
	}
	return ep.Paths()
}

// settled lists, as a set, the repository files this job installed that
// the destination has CHANGED since — and records them on the plan.
//
// Once a file is in place it is the destination's: a status query rewrites
// the repository's index file, an editor saves over a source file, and a
// Claude that resumed there before a later step failed may have rewritten
// anything. Reading that as "not installed yet" made `continue` run
// install again, which then (rightly) refused to overwrite the changed
// file — so the job could never get past a step it had already completed.
// Such an entry is settled: install has nothing more to do with it, and
// never touches it.
//
// Only what THIS job placed qualifies (Plan.InstalledIDs — a file that
// was already there with different content is still a collision), and
// only repository content: the session's own files have their own rule
// (destination-owned, see destOwnsSession).
//
// And only when the SOURCE has not changed it: "present-different" is
// measured against the current manifest, which is built again from the
// source whenever its pane is re-captured, and a source that was thawed
// after a failed start keeps working. So the entry must still have the
// hash it had when this job installed it (Plan.InstalledHashes). If the
// manifest's hash has moved on, the difference is (also) the source's, and
// calling it settled would leave the old content in place without a word.
// That case is not settled; what happens to it depends on the destination's
// copy, which only the destination can judge (transfer/update.go). For a
// working-tree file:
//
//	source     destination's copy            status              outcome
//	unchanged  as installed                  present-same        nothing to do
//	unchanged  changed                       present-different   settled: left as it is
//	unchanged  gone                          absent              sent and installed again
//	changed    as installed                  update-candidate,   the newer copy is sent and
//	                                         then staged-update  replaces it (see update.go for
//	                                                             a write through an open file)
//	changed    changed                       present-different   install stops and names the
//	                                                             file (changedSinceInstall)
//	changed    gone                          absent              the newer copy is installed
//	changed    already the source's new one  present-same        nothing to do; the recorded
//	                                                             hash becomes the new one
//
// A file inside a git directory is never replaced: when the source changed
// one (it committed), install stops and says so (changedSinceInstall).
//
// "Unchanged" needs the recorded hash to be right, and a remote Install
// that replaced a file and then failed on a later entry returns no report,
// so the record can lag behind what the destination holds. Whenever an
// installed entry reads present-same — the destination's copy IS the
// manifest's at this moment — the recorded hash is therefore set to the
// manifest's. Without that, a later edit on the destination alone would
// read as a change on both hosts.
//
// An entry installed by a version that did not record hashes is not settled
// either: nothing says whose change it is.
//
// The one exception is a git index file — the checkout's, a linked
// worktree's or a submodule's (transfer.GitPaths.IsIndex). Any status query rewrites it, on
// either host, without anything having been staged, so its bytes differ
// between two working copies as a matter of course and a changed hash on
// the source says nothing. Once installed it is the destination's.
func (r *runner) settled(ctx context.Context, m *transfer.Manifest, st map[int]transfer.Status) (map[int]bool, error) {
	installed := make(map[int]bool, len(r.p.InstalledIDs))
	for _, id := range r.p.InstalledIDs {
		installed[id] = true
	}
	set := map[int]bool{}
	var ids []int
	refreshed := false
	git := transfer.NewGitPaths(m)
	for _, e := range m.Entries {
		if !installed[e.ID] || (e.Category != session.CatRepo && e.Category != session.CatWorktree) {
			continue
		}
		if st[e.ID] == transfer.PresentSame && e.IsRegular() && r.p.InstalledHashes[e.ID] != e.SHA256 {
			if r.p.InstalledHashes == nil {
				r.p.InstalledHashes = map[int]string{}
			}
			r.p.InstalledHashes[e.ID] = e.SHA256
			refreshed = true
		}
		if !st[e.ID].Different() {
			continue
		}
		if was, ok := r.p.InstalledHashes[e.ID]; (!ok || was != e.SHA256) && !git.IsIndex(e.Dst) {
			continue
		}
		set[e.ID] = true
		ids = append(ids, e.ID)
	}
	changed := !sameIDs(ids, r.p.SettledIDs)
	if changed {
		for _, id := range ids {
			r.logf("install: %s was installed by this job and has changed on the destination since; leaving it as it is", mustEntry(m, id).Dst)
		}
		r.p.SettledIDs = ids
	}
	if changed || refreshed {
		if err := r.persist(ctx); err != nil {
			return nil, err
		}
	}
	return set, nil
}

// changedSinceInstall is the stop for repository files this job installed
// whose content on the source is no longer what was installed (the
// manifest's hash is not the recorded one) and which the destination will
// not replace. Install does not start: nothing may be overwritten without a
// word, and nothing is placed around a file that cannot follow. Every such
// file is named, since the user has to decide each one. There are two
// kinds, with different things to say.
//
// A file inside a git directory (transfer.GitPaths.InGitDir) means the source's
// REPOSITORY changed: it committed, or moved a ref, or changed its
// configuration. The driver knows git directories from the manifest only;
// the destination also looks at its own disk, and says so with the status
// present-different-in-git-dir, which counts here the same way. (Without
// it, a ref of a bare repository whose HEAD is not in the manifest would
// read as a working-tree file, and the advice to move it away and run
// continue would install it without its objects.) `continue` sends the content of the files listed when the
// transfer was planned, so the objects a new commit created are not among
// them, and a ref installed without them would leave the destination
// repository broken. That is reported first, alone: it is the reason, and
// it ends this job. (The index is the exception it always was: once
// installed it is the destination's, see settled.)
//
// A working-tree file that reads present-different is one the destination
// does not regard as the copy this job placed (one it does reads
// update-candidate or staged-update, and is replaced). Usually that is an
// edit made on the destination, so both hosts changed it — but the driver
// cannot tell that from the destination having no usable record of the
// install, and the message does not claim to. One cause it can tell: a
// manifest without an Attempt was planned by a claude-teleport from before
// attempts, and no record licenses a replacement for it.
//
// Left to the destination, either would end in the same place — Install
// refuses a present-different entry — but with a message about --force and
// diverged session copies, which says nothing true about these cases.
func (r *runner) changedSinceInstall(m *transfer.Manifest, st map[int]transfer.Status, settled map[int]bool) error {
	installed := make(map[int]bool, len(r.p.InstalledIDs))
	for _, id := range r.p.InstalledIDs {
		installed[id] = true
	}
	var repo, files []string
	git := transfer.NewGitPaths(m)
	for _, e := range m.Entries {
		if !installed[e.ID] || settled[e.ID] || st[e.ID] == transfer.PresentSame {
			continue
		}
		if e.Category != session.CatRepo && e.Category != session.CatWorktree {
			continue
		}
		if was, ok := r.p.InstalledHashes[e.ID]; !ok || was == e.SHA256 {
			continue
		}
		switch {
		case git.InGitDir(e.Dst), st[e.ID] == transfer.PresentDifferentInGitDir:
			repo = append(repo, e.Dst)
		case st[e.ID] == transfer.PresentDifferent:
			files = append(files, e.Dst)
		}
	}
	if len(repo) > 0 {
		return fmt.Errorf("install: the source's repository changed after this job installed it on %s (new commits, or changed refs or configuration: %s). `continue` sends the content of the files that were listed when the transfer was planned and cannot carry repository history, so nothing was installed again and the destination's repository is as this job left it. Abandon this job together with what it installed (claude-teleport abandon %s --delete-destination-files) and teleport again. The abandon deletes only what is still as this job left it: whatever was changed or added on the destination since is kept, and has to be moved away by hand before the next teleport",
			r.p.DestInfo.Hostname, someOf(repo, 5), r.j.ID)
	}
	if len(files) > 0 && m.Attempt == "" {
		// Planned by a claude-teleport from before attempts: no record
		// licenses a replacement for it, so every such file stops here.
		return fmt.Errorf("install: %d file(s) this job installed are newer on the source, and the destination's copy is not the one this job is recorded as having installed there (it was changed on the destination too, or the destination has no usable record of installing it, or the job was started by an older claude-teleport), so neither is overwritten: %s. To take the source's version, move the destination's copy out of the way and run continue again; if the job was started by an older claude-teleport, abandon it together with what it installed (claude-teleport abandon %s --delete-destination-files) and teleport again",
			len(files), someOf(files, 10), r.j.ID)
	}
	if len(files) > 0 {
		return fmt.Errorf("install: %d file(s) this job installed are newer on the source, and the destination's copy is not the one this job is recorded as having installed there (it was changed on the destination too, or the destination has no usable record of installing it), so neither is overwritten: %s. To take the source's version, move the destination's copy out of the way and run continue again",
			len(files), someOf(files, 10))
	}
	return nil
}

// replacedWarning is the one line install prints when a `continue`
// replaced files with newer copies from the source. Those copies arrived;
// what the source CREATED since the transfer was planned did not, because
// `continue` works from the file list made then. A replaced file that now
// refers to a new one (a source file including a header added since)
// leaves the destination's tree inconsistent, and nothing else says so.
func replacedWarning(replaced int, host string) string {
	if replaced == 0 {
		return ""
	}
	return fmt.Sprintf("install: warning: %d file(s) on %s were replaced with newer copies from the source, but files CREATED on the source after the transfer was planned are not sent by `continue`: the tree on %s may be inconsistent (a replaced file can refer to one that did not arrive). To carry everything, abandon with --delete-destination-files and teleport again", replaced, host, host)
}

// someOf joins the first show names, and says how many more there are.
func someOf(names []string, show int) string {
	list := strings.Join(names[:min(len(names), show)], ", ")
	if len(names) > show {
		list += fmt.Sprintf(" and %d more", len(names)-show)
	}
	return list
}

// foldInstalledIDs unions rep's fresh placements into Plan.InstalledIDs —
// immutably (an id already present is never removed) and never
// recomputed from Statuses (R-P3-23a). rep.InstalledIDs (StagedSame:
// genuinely new at Dst) is always folded in. rep.FastForwardedIDs
// (FFCandidate: Dst already held SOME content before this call — by
// definition, since Diff only classifies ff-candidate when a prefix is
// already there) is folded in ONLY when the id is already recorded: that
// is this job's own earlier, partial placement being extended on a
// retry. An id not already recorded is a destination file this job is
// meeting for the first time — possibly a stale leftover from an
// earlier, unrelated teleport of the same session, or from Claude
// itself running there — and must never be treated as something this
// job installed (ruling R-P3-23h; Uninstall's hash check can no longer
// tell the two apart once install has extended it to match).
//
// For each id it also records the content hash the manifest (im, the one
// just installed) gave the entry: that is what settled() later compares a
// rebuilt manifest against, to tell a destination-side change from a
// source-side one.
//
// rep.UpdatedIDs — repository files replaced by a newer copy from the
// source — are recorded the same way, with the new hash. The destination
// only ever replaces a file its own record says this job placed, so such an
// id is this job's even when it is not in InstalledIDs yet (a remote
// Install that failed part-way returns no report, so an earlier placement
// can be missing here).
func (r *runner) foldInstalledIDs(rep *transfer.InstallReport, im *transfer.Manifest) {
	seen := make(map[int]bool, len(r.p.InstalledIDs))
	for _, id := range r.p.InstalledIDs {
		seen[id] = true
	}
	hashes := map[int]string{}
	if im != nil {
		for _, e := range im.Entries {
			hashes[e.ID] = e.SHA256
		}
	}
	for _, id := range append(append([]int(nil), rep.InstalledIDs...), rep.UpdatedIDs...) {
		if !seen[id] {
			r.p.InstalledIDs = append(r.p.InstalledIDs, id)
			seen[id] = true
		}
		if h, ok := hashes[id]; ok {
			if r.p.InstalledHashes == nil {
				r.p.InstalledHashes = map[int]string{}
			}
			r.p.InstalledHashes[id] = h
		}
	}
	// rep.FastForwardedIDs is deliberately not folded in here: an id
	// already in `seen` needs no action (it is already recorded), and one
	// that isn't must never be added — see the doc comment above.
}

// installManifest is the manifest the install step actually places: the
// full one minus git-attach's own entries (deferred) and minus anything
// the destination now owns (R-P3-TRUST-1 item 3).
func (r *runner) installManifest(ctx context.Context) (*transfer.Manifest, error) {
	m, err := r.manifest()
	if err != nil {
		return nil, err
	}
	owned, err := r.noteDestOwned(ctx)
	if err != nil {
		return nil, err
	}
	st, err := r.dst.ManifestDiff(ctx, m, r.p.JobID)
	if err != nil {
		return nil, err
	}
	settled, err := r.settled(ctx, m, st)
	if err != nil {
		return nil, err
	}
	if err := r.changedSinceInstall(m, st, settled); err != nil {
		return nil, err
	}
	d := r.deferred()
	im := *m
	im.Entries = nil
	for _, e := range m.Entries {
		if !d[e.ID] && !owned[e.ID] && !settled[e.ID] {
			im.Entries = append(im.Entries, e)
		}
	}
	return &im, nil
}

func (r *runner) verifyInstall(ctx context.Context) (bool, error) {
	m, err := r.manifest()
	if err != nil {
		return false, err
	}
	// R-P3-20c: diff and persist the FULL manifest here, not the reduced
	// installManifest() — jobs/<jobID>/manifest.json on the destination
	// must stay complete at all times, because remote.Local.GitAttach
	// (task 20 point C) reads each dirty/index entry's Mode off that same
	// file, and a diff scoped to only the non-deferred entries would
	// overwrite it with a copy missing exactly the entries git-attach
	// needs. Filter deferred() (git-attach's own entries) and memory
	// entries out IN MEMORY instead, when deciding done.
	st, err := r.dst.ManifestDiff(ctx, m, r.p.JobID)
	if err != nil {
		return false, err
	}
	d := r.deferred()
	owned, err := r.noteDestOwned(ctx)
	if err != nil {
		return false, err
	}
	settled, err := r.settled(ctx, m, st)
	if err != nil {
		return false, err
	}
	memory := map[int]bool{}
	for _, e := range r.p.Extras.Memory {
		memory[e.ID] = true
	}
	for _, e := range m.Entries {
		// A destination-owned entry is the destination's own, live file:
		// it will never match the source's hash again, and must not. So is
		// one this job installed and the destination has changed since.
		if owned[e.ID] || settled[e.ID] {
			continue
		}
		// A Deferred entry (the pane capture, and existing-main's dirty
		// index/worktree files) is classified by staging state alone and
		// can never read back PresentSame — demanding it re-ran install,
		// and with it the transfer, on every continue (finding A7).
		if d[e.ID] || memory[e.ID] || e.Deferred {
			continue
		}
		if st[e.ID] != transfer.PresentSame {
			return false, nil
		}
	}
	// R-P3-20b: file placement alone is not "installed" (spec §7.5) — the
	// merges (sessions-index entry, ~/.claude.json project entry, history
	// lines) must also have reached the destination, or a crash between
	// PutInstallExtras/Install's file-placement pass and its merge pass
	// would otherwise be reported done. dst.SessionExtras reads back the
	// destination's OWN current merge state for this session id; calling
	// it here is safe (every non-deferred, non-memory entry — including
	// the transcript itself — is already confirmed PresentSame by the
	// loop above) and needs no path rewriting (an empty PathMap): we are
	// reading dest-native state, not producing something to send.
	if r.p.Extras != nil && (r.p.Extras.IndexEntry != nil || len(r.p.Extras.ProjectEntry) > 0 || len(r.p.Extras.History) > 0 || r.p.Extras.SourceTrusted) {
		de, err := r.dst.SessionExtras(ctx, r.id(), session.PathMap{})
		if err != nil {
			return false, err
		}
		if r.p.Extras.IndexEntry != nil && de.IndexEntry == nil {
			return false, nil
		}
		if len(r.p.Extras.ProjectEntry) > 0 && len(de.ProjectEntry) == 0 {
			return false, nil
		}
		// R-P3-TRUST-1 item 1: the trust the source carried must have
		// reached the destination's own global config before start types
		// `claude --resume` — de is the DESTINATION's own reading of it
		// (its cwd's entry, or its main repository's for a linked
		// worktree), so this is reality, not a journal claim.
		if r.p.Extras.SourceTrusted && !de.SourceTrusted {
			return false, nil
		}
		// history.jsonl: session.AppendHistory dedups by timestamp+
		// sessionId, so a count comparison is a cheap, idempotent presence
		// predicate — content-comparing every line is not needed, and
		// repeated checks (or the eventual re-Run) can only push the
		// destination's count up toward this, never regress it.
		if len(de.History) < len(r.p.Extras.History) {
			return false, nil
		}
	}
	return true, nil
}

func (r *runner) runInstall(ctx context.Context) error {
	im, err := r.installManifest(ctx)
	if err != nil {
		return err
	}
	if r.p.Extras != nil {
		if err := r.dst.PutInstallExtras(ctx, r.p.JobID, *r.p.Extras); err != nil {
			return fmt.Errorf("install: put extras: %w", err)
		}
	}
	rep, err := r.dst.Install(ctx, im, r.p.JobID)
	// R-P3-23j: fold whatever rep DOES carry — even a partial one from a
	// call that then failed on a later entry (transfer.Install returns
	// its accumulated rep alongside the error at every failure point) —
	// into Plan.InstalledIDs and persist BEFORE returning the error, so a
	// partially-succeeded install's placements are not silently lost:
	// abandon must still be able to delete what actually landed even
	// though this attempt overall failed. (Over the wire, a remote
	// Install error carries no partial result — the protocol's Response
	// is Result XOR Error — so rep is nil there; guarded below.)
	if rep != nil {
		r.foldInstalledIDs(rep, im)
		if perr := r.persist(ctx); perr != nil {
			if err == nil {
				err = perr
			} else {
				r.logf("install: also failed to persist partial InstalledIDs: %v", perr)
			}
		}
	}
	if err != nil {
		return err
	}
	for _, id := range rep.UpdatedIDs {
		r.logf("install: %s was installed by this job, is unchanged on the destination and is newer on the source; replaced with the source's copy", mustEntry(im, id).Dst)
	}
	if w := replacedWarning(len(rep.UpdatedIDs), r.p.DestInfo.Hostname); w != "" {
		r.logf("%s", w)
	}
	r.logf("install: %d installed, %d already present, %d fast-forwarded, index merged %d, history +%d, project entry added %v, trust granted %v, memory copied %d (differs %d)",
		rep.Installed, rep.SkippedSame, rep.FastForwarded, rep.IndexMerged, rep.HistoryAdded, rep.ProjectEntryAdded, rep.TrustGranted, len(rep.MemoryCopied), len(rep.MemoryDiffers))
	if r.p.Extras != nil && r.p.Extras.SourceTrusted {
		r.logf("install: the source's accepted trust dialog now covers %s on %s", r.p.Extras.TrustCwd, r.p.DestInfo.Hostname)
	}
	for _, m := range rep.MemoryDiffers {
		r.logf("install: memory file differs on the destination and was left alone: %s", m)
	}
	for _, m := range rep.MemoryIndexMerged {
		r.logf("install: memory index merged (destination entries kept, the source's added): %s", m)
	}
	return nil
}

// ---- 6 git-attach -------------------------------------------------------

// r.p.Git guard convention: nil is treated the same as gitx.ModeNotRepo
// (nothing to verify or do) everywhere in this file — deferred(), here, and
// runGitAttach all agree, even though Preflight always sets it (the guard
// exists for callers, like tests, that build a *runner directly).
func (r *runner) verifyGitAttach(ctx context.Context) (bool, error) {
	if r.p.Git == nil {
		return true, nil
	}
	switch r.p.Git.Mode {
	case gitx.ModeNotRepo:
		return true, nil
	case gitx.ModeFreshMain:
		// R-P3-20a (overrides the brief's table): fresh-main's only work
		// is repairLinkedMetadata, which gitx.Attach calls for a LINKED
		// worktree and skips entirely for an unlinked one (W == M has
		// nothing to repair) — so an unlinked fresh-main is always done.
		// A linked one must never be reported done from GitDestState:
		// WorktreeExists/MainExists there are satisfied by the FILES
		// install already placed (the linked worktree's directory tree
		// *is* what install just wrote), not by repairLinkedMetadata
		// having run — most visibly wrong for a detached HEAD, where
		// nothing else in DestState even reflects that the two
		// absolute-path metadata files (.git and .git/worktrees/<n>/gitdir)
		// still point at the SOURCE's paths. repairLinkedMetadata is
		// idempotent and cheap (two writeIfDifferent calls), so it is
		// simply always re-run for a linked worktree; this also drops the
		// GitDestState round-trip entirely for fresh-main.
		return !r.p.Git.Linked, nil
	}
	return false, nil
}

func (r *runner) runGitAttach(ctx context.Context) error {
	if r.p.Git == nil {
		return nil
	}
	if r.p.Git.NeedPack {
		if err := r.pump(ctx, remote.StreamPack, r.attempt("git-attach")); err != nil {
			return err
		}
	}
	// jobs/<jobID>/manifest.json on the destination is kept complete by
	// verifyInstall's own full-manifest diff (R-P3-20c), so — unlike an
	// earlier version of this step — nothing needs restoring here before
	// remote.Local.GitAttach reads entry modes off it (task 20 point C).
	return r.dst.GitAttach(ctx, r.p.Git, r.p.JobID)
}

// ---- 7 start ------------------------------------------------------------

func (r *runner) captureOnDest() string {
	// CaptureEntryID < 0 (gitx.NoEntry's convention) means the capture
	// step never ran (no source pane): 0 is a real manifest id.
	if r.p.CaptureEntryID < 0 {
		return ""
	}
	return r.p.DestCapture
}

func (r *runner) verifyStart(ctx context.Context) (bool, error) {
	if r.p.Tmux == nil {
		return r.p.DestRegistry != nil, nil
	}
	if r.p.DestRef == nil {
		return false, nil
	}
	reg, ok, err := r.dst.ClaudeStatus(ctx, r.id())
	if err != nil {
		return false, err
	}
	if !ok || reg.Tmux != tmuxx.RefString(r.p.DestRef) {
		return false, nil
	}
	r.logf("start: session already alive in %s; confirming only", reg.Tmux)
	if r.p.DestRegistry, err = r.dst.ConfirmClaude(ctx, r.p.DestRef, r.id(), r.p.Options.StartTimeout, r.p.sourceTrusted()); err != nil {
		return false, err
	}
	return true, r.persist(ctx)
}

func (r *runner) runStart(ctx context.Context) error {
	if r.p.Tmux == nil {
		r.logf("start: no tmux on the destination; resuming under a pty in %s", r.p.DestCwd)
		if err := r.dst.RunPtyResume(ctx, r.id(), r.p.DestCwd, r.p.Options.StartTimeout); err != nil {
			return err
		}
		r.p.DestRegistry = &session.Registry{SessionID: string(r.id()), Status: "exited"}
		return r.persist(ctx)
	}
	// atTrustPrompt: the pane this job opened is already running the
	// resumed Claude, stopped at its first-run trust dialog (ruling
	// R-P3-TRUST-1 item 2). Nothing may be typed over it either way — but
	// with the source's trust this is not a dead end: ConfirmClaude below
	// answers the dialog, so start confirms instead of starting again.
	atTrustPrompt := false
	if r.p.DestRef != nil {
		st, err := r.dst.PaneState(ctx, r.p.DestRef)
		switch {
		case isCode(err, "not-found"):
			r.p.DestRef = nil
		case err != nil:
			return err
		case !tmuxx.IsShell(st.Command):
			if _, waiting := remote.HasTrustPrompt(strings.Join(st.Content, "\n")); waiting {
				if !r.p.sourceTrusted() {
					return fmt.Errorf("%s on %s pane %s; accept it there, then run claude-teleport continue %s",
						remote.TrustPromptWaiting, r.p.DestInfo.Hostname, tmuxx.RefString(r.p.DestRef), r.p.JobID)
				}
				r.logf("start: %s is already at Claude's trust prompt; confirming (which answers it) rather than typing over it", tmuxx.RefString(r.p.DestRef))
				atTrustPrompt = true
				break
			}
			return fmt.Errorf("destination pane %s we opened earlier now runs %q; refusing to type over it — wait for that command to finish (or close the pane) and re-run `claude-teleport continue %s`", r.p.DestRef.PaneID, st.Command, r.p.JobID)
		}
	}
	if r.p.DestRef == nil {
		sessions, err := r.dst.TmuxSessions(ctx, r.p.Tmux.SocketPath)
		if err != nil {
			return err
		}
		_, exists := tmuxx.BaseSession(sessions, r.p.Tmux.Group)
		ref, err := r.dst.OpenWindow(ctx, r.p.Tmux)
		if err != nil {
			return err
		}
		r.p.DestRef, r.p.CreatedWindow, r.p.CreatedSession = ref, true, !exists
		r.logf("start: opened %s (new session: %v)", tmuxx.RefString(ref), !exists)
		if err := r.persist(ctx); err != nil {
			return err
		}
	}
	if !atTrustPrompt {
		argv := PlaceholderArgv(r.id(), r.captureOnDest(), true, "", "", r.destPaneConfig())
		if err := r.dst.StartClaude(ctx, r.p.DestRef, r.id(), r.p.JobID, argv); err != nil {
			return err
		}
	}
	reg, err := r.dst.ConfirmClaude(ctx, r.p.DestRef, r.id(), r.p.Options.StartTimeout, r.p.sourceTrusted())
	if err != nil {
		return err
	}
	r.logf("start: confirmed pid %d (claude %s) in %s", reg.PID, reg.Version, reg.Tmux)
	r.p.DestRegistry = reg
	r.p.StartedAt = time.Now()
	return r.persist(ctx)
}

// ---- 8 shape ------------------------------------------------------------

func (r *runner) verifyShape(ctx context.Context) (bool, error) {
	switch r.p.TargetState {
	case "running":
		return true, nil
	case "suspended":
		if r.p.DestRef == nil {
			return false, nil
		}
		st, err := r.dst.PaneState(ctx, r.p.DestRef)
		if err != nil {
			return false, err
		}
		_, ok := procx.IsPlaceholderArgv(st.Argv)
		return ok, nil
	case "idle":
		if r.p.Tmux == nil {
			return true, nil
		}
		// Symmetric with the "suspended" case above: DestRef can still be
		// nil here (e.g. re-verifying before start ever opened a window),
		// and PaneState on a nil ref is a caller bug, not a "not-found".
		if r.p.DestRef == nil {
			return false, nil
		}
		st, err := r.dst.PaneState(ctx, r.p.DestRef)
		if isCode(err, "not-found") {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		return !r.p.CreatedWindow && tmuxx.IsShell(st.Command), nil
	}
	return false, fmt.Errorf("unknown target state %q", r.p.TargetState)
}

func (r *runner) runShape(ctx context.Context) error {
	// Use the registry ClaudeStatus just returned, not the plan's DestRegistry
	// snapshot from the start step — that can be stale by the time shape
	// runs (e.g. resumed later, or the destination claude re-registered).
	if reg, ok, err := r.dst.ClaudeStatus(ctx, r.id()); err != nil {
		return err
	} else if ok {
		r.logf("shape: /exit on the destination (pid %d)", reg.PID)
		if err := r.dst.ExitClaude(ctx, r.p.DestRef, reg.PID, reg.ProcStart, r.p.Options.ExitTimeout); err != nil {
			return err
		}
	}
	switch r.p.TargetState {
	case "suspended":
		argv := SuspendArgv(r.id(), r.captureOnDest(), r.p.DestInfo.HasClaudeResume, r.destPaneConfig())
		r.logf("shape: typing %v", argv)
		return r.dst.TypeCommand(ctx, r.p.DestRef, argv)
	case "idle":
		if !r.p.CreatedWindow {
			return nil
		}
		st, err := r.dst.PaneState(ctx, r.p.DestRef)
		if err != nil {
			return err
		}
		if !tmuxx.IsShell(st.Command) {
			r.logf("shape: window %s still runs %q; leaving it", r.p.DestRef.WindowID, st.Command)
			return nil
		}
		r.logf("shape: killing window %s we created", r.p.DestRef.WindowID)
		return r.dst.KillWindow(ctx, r.p.DestRef)
	}
	return nil
}

// ---- 9 thaw+exit --------------------------------------------------------

func (r *runner) sourceAlive(ctx context.Context) (bool, error) {
	reg, ok, err := r.src.ClaudeStatus(ctx, r.id())
	if err != nil || !ok {
		return false, err
	}
	return reg.PID == r.p.Session.Registry.PID, nil
}

// sourcePaneGone reports whether err is a code a source pane can
// legitimately end in once its Claude has been confirmed exited (ruling
// R-P3-PROOF-1, fix-proof2): a source Claude that IS the pane's own command
// (`exec claude`, or a pane opened with `tmux new-window claude`) takes the
// pane down with it when it exits — not-found — and, being the tmux
// server's last session, can take the window, session and server down with
// it too — unavailable (tmuxx.ErrNoServer, mapped in local_tmux.go). Both
// mean "the pane left with Claude", not a failure. Callers must only
// consult this once the source is confirmed exited (sourceAlive == false)
// — a wrong socket path must still fail loudly while Claude lives.
func sourcePaneGone(err error) bool {
	return isCode(err, "not-found") || isCode(err, "unavailable")
}

// isForegroundRestoreFailure reports whether err is Thaw's signal that the
// source pid is alive but its pane's foreground could not be handed back:
// on a heavily-loaded source tmux server the `fg` typed to restore the
// terminal loses the DSR race (claude's colour query is answered into the
// shell's input, so the shell runs the polluted line instead of `fg`), and
// RestoreForeground times out. remote.Local.Thaw maps that
// tmuxx.ErrNotRestored to a "conflict"-coded remote.Error, and it is Thaw's
// ONLY conflict-coded error — so the code alone identifies it (fix-fr2,
// ruling R-P3-PROOF-8). It is deliberately distinct from sourcePaneGone's
// not-found/unavailable (there the pane or server is gone); here the source
// is still running and must be signal-exited.
func isForegroundRestoreFailure(err error) bool {
	return isCode(err, "conflict")
}

func (r *runner) verifyThawExit(ctx context.Context) (bool, error) {
	if r.p.sourceState() != session.StateRunning {
		return true, nil
	}
	alive, err := r.sourceAlive(ctx)
	if err != nil || alive {
		return false, err
	}
	if r.p.Session.Tmux == nil {
		return true, nil
	}
	st, err := r.src.PaneState(ctx, r.p.Session.Tmux)
	if sourcePaneGone(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	// The source claude is confirmed exited (checked above). The pane now
	// holds either the placeholder this step typed (the graceful path) or
	// the bare shell it was left at when its foreground could not be
	// restored for a graceful quit (fix-fr2, ruling R-P3-PROOF-8 item 4):
	// both are acceptable end states for a source that is gone.
	if _, ok := procx.IsPlaceholderArgv(st.Argv); ok {
		return true, nil
	}
	return tmuxx.IsShell(st.Command), nil
}

func (r *runner) runThawExit(ctx context.Context) error {
	reg := r.p.Session.Registry
	alive, err := r.sourceAlive(ctx)
	if err != nil {
		return err
	}
	// foregroundRestoreFailed records that Thaw could not hand the source
	// pane's terminal back for a graceful quit (fix-fr2, ruling
	// R-P3-PROOF-8): the source is still alive and must be exited, but by
	// SIGNAL — a /exit typed into a pane we could not foreground would not
	// be read.
	foregroundRestoreFailed := false
	if alive {
		switch err := r.src.Thaw(ctx, reg.PID, r.p.Session.Tmux); {
		case err == nil, isCode(err, "not-found"):
			r.logf("thaw: SIGCONT pid %d", reg.PID)
		case isForegroundRestoreFailure(err):
			foregroundRestoreFailed = true
			r.logf("thaw: could not restore the source pane's foreground (%v); exiting the source by signal instead", err)
		default:
			return err
		}
		// !-mode's waitSourceIdle watches the restored foreground record the
		// command's result; when the foreground could not be restored we are
		// killing the source outright rather than letting it record, so skip
		// the wait and go straight to the signal exit.
		if r.p.Options.BangMode && !foregroundRestoreFailed {
			if err := r.waitSourceIdle(ctx); err != nil {
				return err
			}
		}
		if foregroundRestoreFailed {
			// A nil ref selects ExitClaude's no-pane signal escalation
			// (SIGTERM → grace → SIGKILL → grace, each Alive-guarded): the
			// source was SIGCONT'd before RestoreForeground failed, so it is
			// running and takes SIGTERM, with SIGKILL the guaranteed stop.
			r.logf("exit: signal-exiting the source claude (pid %d); its pane could not be foregrounded", reg.PID)
			if err := r.src.ExitClaude(ctx, nil, reg.PID, reg.ProcStart, r.p.Options.ExitTimeout); err != nil {
				return err
			}
		} else {
			r.logf("exit: asking the source claude (pid %d) to exit", reg.PID)
			if err := r.src.ExitClaude(ctx, r.p.Session.Tmux, reg.PID, reg.ProcStart, r.p.Options.ExitTimeout); err != nil {
				return err
			}
		}
	}
	if r.p.Session.Tmux == nil {
		return nil
	}
	if foregroundRestoreFailed {
		// The pane is a shell whose input may still hold the DSR answer that
		// lost us the `fg` race; typing the placeholder there is unreliable,
		// so leave the pane at its shell — an acceptable end state (fix-fr2,
		// ruling R-P3-PROOF-8 item 4; the same class as R-P3-PROOF-1's "pane
		// left with claude"). verifyThawExit accepts it.
		r.logf("exit: source pane could not be restored; leaving it at its shell (placeholder skipped)")
		return nil
	}
	st, err := r.src.PaneState(ctx, r.p.Session.Tmux)
	if sourcePaneGone(err) {
		r.logf("exit: source pane is gone (%v), nothing to place the placeholder in", err)
		return nil
	}
	if err != nil {
		return err
	}
	if _, ok := procx.IsPlaceholderArgv(st.Argv); ok {
		return nil
	}
	if !tmuxx.IsShell(st.Command) {
		r.logf("exit: source pane runs %q, not typing the placeholder", st.Command)
		return nil
	}
	capture := ""
	if r.p.CaptureEntryID >= 0 {
		capture = filepath.Join(job.Dir(r.p.SourceInfo.DataDir, r.p.JobID), "capture.txt")
	}
	argv := PlaceholderArgv(r.id(), capture, false, r.p.DestInfo.Hostname, time.Now().UTC().Format(time.RFC3339), r.sourcePaneConfig())
	return r.src.TypeCommand(ctx, r.p.Session.Tmux, argv)
}

// waitSourceIdle (!-mode): the foreground exits once this step starts,
// Claude records the command's result and returns to the prompt.
func (r *runner) waitSourceIdle(ctx context.Context) error {
	deadline := time.Now().Add(r.p.Options.ExitTimeout)
	for {
		reg, ok, err := r.src.ClaudeStatus(ctx, r.id())
		if err != nil {
			return err
		}
		if !ok || reg.Status == "idle" {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("source claude did not return to the prompt within %s (status %q)", r.p.Options.ExitTimeout, reg.Status)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// ---- 10 record ----------------------------------------------------------

func (r *runner) verifyRecord(ctx context.Context) (bool, error) {
	return r.j.Step("record").Status == job.Done, nil
}

func (r *runner) runRecord(ctx context.Context) error {
	rec := job.HistoryRecord{At: time.Now().UTC(), SessionID: string(r.id()), Direction: r.p.Options.Direction,
		From: r.p.SourceInfo.Hostname, To: r.p.DestInfo.Hostname, Outcome: "success", Note: "end state " + r.p.TargetState}
	// A history row is appended, never merged, so each side is recorded
	// at most once per job (the R-P3-23l pattern abandon already uses):
	// this step re-runs whenever anything after the Record calls fails —
	// its own Cleanup, or the runner dying between them — and each pass
	// used to add another "success" row (finding A8).
	if !r.p.RecordedSrc {
		if err := r.src.Record(ctx, r.p.JobID, rec); err != nil {
			return err
		}
		r.p.RecordedSrc = true
		if err := r.persist(ctx); err != nil {
			return err
		}
	}
	if !r.p.RecordedDst {
		if err := r.dst.Record(ctx, r.p.JobID, rec); err != nil {
			return err
		}
		r.p.RecordedDst = true
		if err := r.persist(ctx); err != nil {
			return err
		}
	}
	if err := r.dst.Cleanup(ctx, r.p.JobID); err != nil {
		return err
	}
	return r.src.Cleanup(ctx, r.p.JobID)
}
