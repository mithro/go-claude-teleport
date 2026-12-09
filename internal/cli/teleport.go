// internal/cli/teleport.go
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/mithro/go-claude-teleport/internal/job"
	"github.com/mithro/go-claude-teleport/internal/orchestrate"
	"github.com/mithro/go-claude-teleport/internal/procx"
	"github.com/mithro/go-claude-teleport/internal/remote"
	"github.com/mithro/go-claude-teleport/internal/session"
)

// parseMaps parses --map SRC=DST specs. It is a thin name for
// session.ParseMappings — do not duplicate its absolute-path/duplicate-From
// validation here.
func parseMaps(specs []string) ([]session.Mapping, error) { return session.ParseMappings(specs) }

// parseSSHOptions parses -o KEY=VALUE specs into Options.SSHOptions.
func parseSSHOptions(specs []string) (map[string]string, error) {
	out := map[string]string{}
	for _, s := range specs {
		k, v, ok := strings.Cut(s, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("-o %q: want KEY=VALUE", s)
		}
		out[k] = v
	}
	return out, nil
}

// teleportOptions turns flags root.go's tf.validate already checked (exactly
// one of --to/--from, --state, --no-tmux/--state, --map syntax, arg count)
// into orchestrate.Options.
func (a *app) teleportOptions(f teleportFlags, args []string) (orchestrate.Options, error) {
	maps, err := parseMaps(f.Maps)
	if err != nil {
		return orchestrate.Options{}, err
	}
	sshOpts, err := parseSSHOptions(f.SSHOptions)
	if err != nil {
		return orchestrate.Options{}, err
	}
	sel, err := session.ParseSelector(args, a.selectorEnv())
	if err != nil {
		return orchestrate.Options{}, err
	}
	o := orchestrate.Options{
		Direction: "to", Target: f.To, Selector: sel, DestPath: f.DestPath, Maps: maps, State: f.State,
		AllowDrift: f.AllowDrift, Force: f.Force, TmuxSocket: f.TmuxSocket, TmuxSession: f.TmuxSession, NoTmux: f.NoTmux, Excludes: f.Excludes,
		IncludeIgnored: f.IncludeIgnored, ExitTimeout: f.ExitTimeout, StartTimeout: f.StartTimeout, Via: f.Via, SSHOptions: sshOpts,
	}
	if f.From != "" {
		o.Direction, o.Target = "from", f.From
	}
	o.DestProfile = f.DestProfile
	if f.SourceConfigDir != "" {
		o.SourceConfigDir = filepath.Clean(f.SourceConfigDir)
	}
	if f.DestConfigDir != "" {
		o.DestConfigDir = filepath.Clean(f.DestConfigDir)
	}
	// With --from this host is the destination, so --config-dir (the local
	// config dir) says where the session goes, exactly as it says where a
	// session comes from with --to. validate refuses it beside --dest-profile
	// or a different --dest-config-dir, so nothing given is dropped here.
	if o.Direction == "from" && a.configDir != "" && o.DestProfile == "" && o.DestConfigDir == "" {
		o.DestConfigDir = filepath.Clean(a.configDir)
	}
	if f.DestPath != "" && !filepath.IsAbs(f.DestPath) {
		return orchestrate.Options{}, fmt.Errorf("--dest-path %q must be absolute", f.DestPath)
	}
	return o, nil
}

// runTeleport is the root command (spec §5, §6).
func (a *app) runTeleport(ctx context.Context, f teleportFlags, args []string) int {
	if err := a.ensurePaths(); err != nil {
		return a.fail(err)
	}
	o, err := a.teleportOptions(f, args)
	if err != nil {
		fmt.Fprintln(a.stderr, "usage:", err)
		return ExitUsage
	}
	return a.teleport(ctx, o, f.DryRun)
}

// teleport is runTeleport's body once the flags are parsed: endpoints,
// session resolution, !-mode detection, the existing-job branch, preflight,
// the plan render and the dry-run gate, then the detached runner. Tests
// drive it directly for the Options no flag can express (LocalDest) instead
// of duplicating this sequence (finding A16).
func (a *app) teleport(ctx context.Context, o orchestrate.Options, dryRun bool) int {
	// With --from this machine is the destination, and the config dir
	// named for it is taken at the user's word — but it must be there
	// already: a mistyped path would otherwise be created and filled with
	// a session. Checked here, when a teleport starts, and not where the
	// endpoints of a stored job are opened: continue and abandon must
	// still work on a job whose directory has since gone.
	if o.Direction == "from" && o.DestConfigDir != "" {
		if fi, err := os.Stat(o.DestConfigDir); err != nil || !fi.IsDir() {
			return a.fail(Exit(ExitRefused, "destination config dir %s is not an existing directory on this machine; nothing is created for a teleport (start Claude with it once, or create the profile, first)", o.DestConfigDir))
		}
	}
	src, dst, closeFn, err := a.endpoints(ctx, o)
	if err != nil {
		return a.fail(err)
	}
	if err := orchestrate.BindSourceChoice(ctx, o, src); err != nil {
		closeFn()
		return a.fail(err)
	}
	sess, err := src.ResolveSession(ctx, o.Selector)
	if err != nil {
		closeFn()
		return a.fail(err)
	}
	jobID := string(sess.ID)
	if bangMode(a.env, sess.Registry) {
		if o.Direction != "to" {
			closeFn()
			fmt.Fprintln(a.stderr, "usage: running inside the session being moved (!-mode) only works with --to")
			return ExitUsage
		}
		o.BangMode = true
	}
	if j, ok, err := job.Open(a.paths.DataDir, jobID); err != nil {
		closeFn()
		return a.fail(err)
	} else if ok && j.Outcome != "success" && j.Outcome != "abandoned" {
		closeFn()
		// --dry-run is evaluated FIRST here (finding A1): continuing the
		// job spawns a runner that freezes the live Claude and moves it
		// for real, which is exactly what --dry-run promises never to do.
		if dryRun {
			a.renderStoredPlan(j)
			fmt.Fprintf(a.stdout, "job %s already exists (%s at step %s, destination %s); dry run: nothing was moved. Continue it with: claude-teleport continue %s\n",
				sess.ID.Short(), stateWord(j), firstIncompleteName(j), storedDest(j), j.ID)
			return ExitOK
		}
		fmt.Fprintf(a.stdout, "job %s is %s at step %s; continuing it to %s (use `abandon` to start over)\n", sess.ID.Short(), stateWord(j), firstIncompleteName(j), storedDest(j))
		// The same question continueJob asks, asked once here so the
		// flag notes can say whether a runner is already past reading
		// its plan (F-PROOF2-6).
		return a.continueJob(ctx, a.noteContinueFlags(j, o, j.RunnerAlive(a.runnerAlive)), o.BangMode)
	}
	plan, err := orchestrate.Preflight(ctx, o, src, dst, jobID)
	if err != nil {
		closeFn()
		return a.fail(err)
	}
	plan.Render(a.stdout)
	if dryRun {
		closeFn()
		fmt.Fprintln(a.stdout, "dry run: nothing was moved")
		return ExitOK
	}
	j, err := job.New(a.paths.DataDir, jobID)
	if err != nil {
		closeFn()
		return a.fail(err)
	}
	j.SessionID, j.Direction = jobID, o.Direction
	j.SourceHost, j.DestHost = plan.SourceInfo.Hostname, plan.DestInfo.Hostname
	j.CreatedAt, j.UpdatedAt = time.Now(), time.Now()
	if j.Plan, err = plan.ToJSON(); err != nil {
		closeFn()
		return a.fail(err)
	}
	if err := j.Save(); err != nil {
		closeFn()
		return a.fail(err)
	}
	closeFn() // the detached runner re-dials for itself
	return a.spawnAndFollow(ctx, j, o.BangMode)
}

// bangMode reports whether this invocation runs INSIDE the session being
// moved (spec §6.3, Options.BangMode). Only internal/cli reads $CLAUDE_PID,
// and a match requires both the pid AND the session's own live registry
// entry naming it, so a stale or unrelated CLAUDE_PID can never trip it.
func bangMode(env map[string]string, reg *session.Registry) bool {
	pid, err := strconv.Atoi(env["CLAUDE_PID"])
	return err == nil && pid != 0 && reg != nil && reg.PID == pid
}

// continueBang derives !-mode for `continue` exactly as runTeleport does
// (finding A3): the job must have been started in !-mode AND this process
// must again be the session's own Claude. Without it the foreground
// follows to Finished, the source Claude never returns to its prompt and
// step thaw+exit burns the whole exit timeout with both Claudes alive.
func (a *app) continueBang(j *job.Journal) bool {
	p, err := orchestrate.PlanFromJournal(j)
	if err != nil || p.Session == nil || !p.Options.BangMode {
		return false
	}
	return bangMode(a.env, p.Session.Registry)
}

// continueFlags compares the options of a fresh `teleport --to/--from`
// with the ones the job it CONTINUES stored, and says what to do about
// each difference (F-PROOF2-6).
//
// --force and --allow-config-drift are pure user consent: they only ever
// widen what preflight is willing to accept, and no step that already ran
// can be invalidated by granting them late — so a newly given one is
// folded into the stored options and honoured from here on. Everything
// else describes a plan that has already been acted on (the destination
// pane was opened on the stored --tmux-socket, files were staged for the
// stored destination), so it is reported and the job keeps its own.
// Nothing is silently ignored either way.
//
// An omitted flag never retracts consent the job already recorded:
// leaving it off a continue is not a request to withdraw it.
//
// liveRunner says a runner for this job is already in flight. That runner
// decoded its plan once at start (orchestrate.RunJob) and never re-reads
// it, so consent added now is written to the journal but cannot reach the
// steps it is already running — it applies from the next run of the job.
// Saying "honouring it from here on" in that case would be a promise the
// tool cannot keep, so the note says which it is.
func continueFlags(stored, given orchestrate.Options, liveRunner bool) (notes []string, updated orchestrate.Options, changed bool) {
	updated = stored
	when := "honouring it from here on"
	if liveRunner {
		when = "recorded; it applies from the next run of this job (the runner already in flight read its plan at start)"
	}
	if given.Force && !stored.Force {
		updated.Force, changed = true, true
		notes = append(notes, "  --force: this job was planned without it; "+when)
	}
	if given.AllowDrift && !stored.AllowDrift {
		updated.AllowDrift, changed = true, true
		notes = append(notes, "  --allow-config-drift: this job was planned without it; "+when)
	}
	if given.TmuxSession != "" && given.TmuxSession != stored.TmuxSession {
		was := stored.TmuxSession
		if was == "" {
			was = "the source session's name"
		}
		notes = append(notes, fmt.Sprintf("  --tmux-session %s: this job was planned against %s and keeps it (abandon it to start over elsewhere)", given.TmuxSession, was))
	}
	if given.DestProfile != "" && given.DestProfile != stored.DestProfile {
		notes = append(notes, fmt.Sprintf("  --dest-profile %s: this job was planned against %s and keeps it (abandon it to start over elsewhere)", given.DestProfile, storedConfigDir(stored)))
	}
	if given.DestConfigDir != "" && given.DestConfigDir != stored.DestConfigDir {
		notes = append(notes, fmt.Sprintf("  --dest-config-dir %s: this job was planned against %s and keeps it (abandon it to start over elsewhere)", given.DestConfigDir, storedConfigDir(stored)))
	}
	if given.SourceConfigDir != "" && given.SourceConfigDir != stored.SourceConfigDir {
		was := stored.SourceConfigDir
		if was == "" {
			was = "the source's default config dir"
		}
		notes = append(notes, fmt.Sprintf("  --source-config-dir %s: this job was planned against the session in %s and keeps it (abandon it to start over elsewhere)", given.SourceConfigDir, was))
	}
	if given.TmuxSocket != "" && given.TmuxSocket != stored.TmuxSocket {
		was := stored.TmuxSocket
		if was == "" {
			was = "the default socket"
		}
		notes = append(notes, fmt.Sprintf("  --tmux-socket %s: this job was planned against %s and keeps it (abandon it to start over elsewhere)", given.TmuxSocket, was))
	}
	return notes, updated, changed
}

// storedConfigDir names the destination config dir a stored job uses.
func storedConfigDir(stored orchestrate.Options) string {
	if stored.DestConfigDir != "" {
		return stored.DestConfigDir
	}
	return "the destination's default config dir"
}

// noteContinueFlags prints continueFlags' notes and persists the options
// it says to honour, returning the journal to continue with.
//
// Failures here are reported and then let go: they change what a later
// step is allowed to do, never whether the continue may proceed, and
// refusing to continue a half-moved session over a journal write would be
// a far worse answer than continuing under the options already stored.
func (a *app) noteContinueFlags(j *job.Journal, o orchestrate.Options, liveRunner bool) *job.Journal {
	p, err := orchestrate.PlanFromJournal(j)
	if err != nil {
		return j
	}
	notes, updated, changed := continueFlags(p.Options, o, liveRunner)
	if len(notes) > 0 {
		fmt.Fprintln(a.stdout, "flags given now that this job was not planned with:")
		for _, n := range notes {
			fmt.Fprintln(a.stdout, n)
		}
	}
	if !changed {
		return j
	}
	p.Options = updated
	// The install step reads the destination's force consent from the
	// plan's Extras, not from Options (Preflight copies it across, and a
	// continued job never re-runs Preflight), so honouring --force means
	// updating both — otherwise the flag would be recorded and still do
	// nothing on the one step that asks for it.
	if p.Extras != nil {
		p.Extras.Force = updated.Force
	}
	raw, err := p.ToJSON()
	if err != nil {
		fmt.Fprintf(a.stderr, "claude-teleport: could not record the new flags on job %s: %v\n", j.ID, err)
		return j
	}
	// SaveMerged, not a plain Save: a runner for this job may already be
	// live and writing step states into the same file.
	jj, err := job.SaveMerged(a.paths.DataDir, j.ID, func(m *job.Journal) { m.Plan = raw })
	if err != nil {
		fmt.Fprintf(a.stderr, "claude-teleport: could not record the new flags on job %s: %v\n", j.ID, err)
		return j
	}
	return jj
}

func stateWord(j *job.Journal) string {
	if j.Outcome == "failed" {
		return "failed"
	}
	return "in progress"
}

// storedDest names the destination the STORED job moves the session to —
// the only one a continue can use. Re-running the teleport with a different
// --to does not retarget an existing job, so every message about continuing
// one has to say where it actually goes (finding A15).
func storedDest(j *job.Journal) string {
	if j.DestHost != "" {
		return j.DestHost
	}
	if p, err := orchestrate.PlanFromJournal(j); err == nil {
		if p.DestInfo.Hostname != "" {
			return p.DestInfo.Hostname
		}
		if p.Options.Target != "" {
			return p.Options.Target
		}
	}
	return "(unrecorded)"
}

// renderStoredPlan prints the plan a stored job carries, so `--dry-run`
// over an existing job still shows what the continue would do.
func (a *app) renderStoredPlan(j *job.Journal) {
	p, err := orchestrate.PlanFromJournal(j)
	if err != nil || p.Session == nil {
		return
	}
	p.Render(a.stdout)
}

func firstIncompleteName(j *job.Journal) string {
	if n, ok := j.FirstIncomplete(); ok {
		return n
	}
	return "preflight"
}

// fail prints err and maps it to a spec §5 exit code. *ExitError (e.g. from
// dialTarget, ensurePaths) already carries the right code; the orchestrate
// sentinel error types are mapped explicitly; anything else is ExitFailed.
func (a *app) fail(err error) int {
	var ee *ExitError
	if errors.As(err, &ee) {
		fmt.Fprintln(a.stderr, "claude-teleport:", ee.Err)
		return ee.Code
	}
	var re *orchestrate.RefusedError
	var ue *orchestrate.UnreachableError
	switch {
	case errors.As(err, &re):
		fmt.Fprintln(a.stderr, "claude-teleport:", err)
		return ExitRefused
	case errors.As(err, &ue):
		fmt.Fprintln(a.stderr, "claude-teleport:", err)
		return ExitUnreachable
	case errors.Is(err, session.ErrNotFound):
		fmt.Fprintln(a.stderr, "claude-teleport:", err)
		return ExitUsage
	}
	fmt.Fprintln(a.stderr, "claude-teleport:", err)
	return ExitFailed
}

// spawnAndFollow starts the detached runner and follows its log.
func (a *app) spawnAndFollow(ctx context.Context, j *job.Journal, bang bool) int {
	// Snapshot thaw+exit BEFORE the new runner can touch it: in !-mode
	// follow returns as soon as that step starts, and the journal may
	// still carry the REPLACED run's status for it (carry 2). Only a
	// change made by the runner we are about to start counts as evidence.
	base := stepState(j, "thaw+exit")
	// The journal on disk may still say finished/failed from the run this
	// one continues. The new runner clears that itself, but not before
	// follow's first done() check can read it and report the OLD outcome
	// without waiting for anything — seen for real in the Docker
	// integration suite, where `continue` after a network drop exited 1
	// the instant it started, its freshly spawned runner still connecting.
	// Clearing it here, strictly BEFORE the runner is spawned, closes that
	// window without racing the runner's own writes (see below): follow
	// only ever runs after this, and the runner only ever runs after this.
	j.Finished, j.Outcome = false, ""
	if err := j.Save(); err != nil {
		return a.fail(err)
	}
	pid, err := procx.SpawnDetached([]string{a.selfExe, "internal-runner", j.Dir}, "/", j.LogPath(), envSlice(a.env))
	if err != nil {
		return a.fail(fmt.Errorf("start runner: %w", err))
	}
	a.logf("runner pid %d, log %s", pid, j.LogPath())
	// Record RunnerPID via a locked merge (job.SaveMerged), not a plain
	// Open-then-Save: the runner is already live the instant
	// SpawnDetached returns and, under CPU contention, can reach its own
	// first Save (e.g. step thaw+exit going Running) before this goroutine
	// gets scheduled again. A plain Open-then-Save can read the journal
	// BEFORE that save lands and then write it back AFTER, silently
	// clobbering it — follow's !-mode bangDone check would then never
	// observe the runner's progress, hanging until the ctx deadline
	// (reproduced locally under CPU pressure; the likely cause of the
	// TestContinueDerivesBangMode flake on GitHub's 2-CPU release runner).
	// SaveMerged's lock rules that interleaving out.
	jj, err := job.SaveMerged(a.paths.DataDir, j.ID, func(m *job.Journal) { m.RunnerPID = pid })
	if err != nil {
		return a.fail(err)
	}
	return a.follow(ctx, jj, bang, base)
}

// stepState reads a step's recorded state WITHOUT job.Journal.Step's
// side effect of appending a Pending entry for an unknown name.
func stepState(j *job.Journal, name string) job.StepState {
	for _, s := range j.Steps {
		if s.Name == name {
			return s
		}
	}
	return job.StepState{Name: name, Status: job.Pending}
}

// bangDone reports whether the runner we are following has reached the
// thaw+exit step, given how that step stood before it started (base). In
// !-mode the foreground must return the moment the source Claude is
// thawed and asked to exit — it is that Claude's own child — but the
// journal may carry a stale thaw+exit status from the run this one
// replaces, and returning on that would report success while the new
// runner is still dialling (carry 2). A fresh attempt (Attempts beyond
// the baseline) or a transition into Done is evidence from the NEW
// runner; anything unchanged is not.
func bangDone(jj *job.Journal, base job.StepState) bool {
	st := stepState(jj, "thaw+exit")
	return st.Attempts > base.Attempts || (st.Status == job.Done && base.Status != job.Done)
}

// follow streams log.txt until the job finishes (or, in !-mode, until step
// thaw+exit begins — after which the parent Claude must be free to read
// our exit), then maps the journal to an exit code.
func (a *app) follow(ctx context.Context, j *job.Journal, bang bool, base job.StepState) int {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	reload := func() *job.Journal {
		jj, ok, err := job.Open(a.paths.DataDir, j.ID)
		if err != nil || !ok {
			return j
		}
		return jj
	}
	finished := func(jj *job.Journal) bool {
		return jj.Finished || (bang && bangDone(jj, base))
	}
	runnerGone := false
	done := func() bool {
		jj := reload()
		if finished(jj) {
			return true
		}
		// A runner that died before marking the journal (crash, SIGKILL,
		// an early return that never got to save) must not hold the
		// foreground forever (finding A2). The runner's last Save
		// strictly precedes its exit, so re-reading the journal after
		// seeing the process gone can never miss a final state.
		if jj.RunnerPID > 0 && !a.runnerAlive(jj.RunnerPID) {
			if jj = reload(); finished(jj) {
				return true
			}
			runnerGone = true
			return true
		}
		return false
	}
	if bang {
		for !done() {
			select {
			case <-ctx.Done():
				fmt.Fprintf(a.stderr, "interrupted; the runner keeps going: claude-teleport status %s\n", j.ID)
				return ExitInterrupted
			case <-time.After(250 * time.Millisecond):
			}
		}
	} else if err := job.FollowLog(ctx, j.LogPath(), a.stdout, done); err != nil {
		if ctx.Err() != nil {
			fmt.Fprintf(a.stderr, "\ninterrupted; the runner keeps going. Watch it with: claude-teleport status %s\n", j.ID)
			return ExitInterrupted
		}
		return a.fail(err)
	}
	jj := reload()
	if runnerGone {
		fmt.Fprintf(a.stderr, "the teleport runner (pid %d) exited without finishing job %s; its last words are in %s:\n", jj.RunnerPID, session.ID(j.ID).Short(), jj.LogPath())
		for _, l := range tailLog(jj.LogPath(), 20) {
			fmt.Fprintln(a.stderr, l)
		}
		nextHint(a.stderr, j.ID)
		return ExitFailed
	}
	if bang && !jj.Finished {
		p, err := orchestrate.PlanFromJournal(jj)
		if err == nil {
			fmt.Fprintf(a.stdout, "teleported session %s to %s (%s); this Claude will now exit.\n", session.ID(j.ID).Short(), p.DestInfo.Hostname, p.TargetState)
		}
		return ExitOK
	}
	code := orchestrate.ExitCode(jj)
	if code != 0 {
		if name, ok := orchestrate.FailedStep(jj); ok {
			fmt.Fprintf(a.stderr, "teleport failed at step %s: %s\n", name, jj.Step(name).Error)
			if name == "start" {
				startFailureHint(a.stderr, j.ID, jj.Step(name).Error)
			} else {
				nextHint(a.stderr, j.ID)
			}
		}
		if bang {
			for _, l := range tailLog(jj.LogPath(), 20) {
				fmt.Fprintln(a.stderr, l)
			}
		}
	}
	return code
}

// startFailureHint advises on a failed start step.
//
// A Claude waiting at its first-run TRUST dialog did come up, and the
// confirm error already names the host, the pane and the exact continue
// command (ruling R-P3-TRUST-1 item 2), so nothing is added to it.
//
// Otherwise the destination Claude never registered, and there is no one
// reason for that: not logged in, a launcher that refused the session, a
// binary that is not there. The standing "log in there" line guessed the
// first for all of them, and sent a real teleport that had hit the
// second hunting a login problem that did not exist. When the error
// carries the pane's own last lines (remote.PaneTailMarker) those are the
// answer and the hint points at them; a missing login stays the example,
// because it is still the commonest cause, but it is no longer asserted.
func startFailureHint(w io.Writer, jobID, stepErr string) {
	if strings.Contains(stepErr, remote.TrustPromptWaiting) {
		nextHint(w, jobID)
		return
	}
	if strings.Contains(stepErr, remote.PlaceholderRejectedMarker) {
		fmt.Fprintln(w, "the destination Claude was never started — the claude-teleport installed on the destination is older than this one; install the same version there, then run: claude-teleport continue", jobID)
		return
	}
	if strings.Contains(stepErr, remote.PaneTailMarker) {
		fmt.Fprintln(w, "the destination Claude did not resume — the destination pane's last lines are shown above; fix what they report (if it is not logged in there: `claude` then /login), then run: claude-teleport continue", jobID)
		return
	}
	fmt.Fprintln(w, "the destination Claude did not resume — if it is not logged in there, log in (`claude` then /login); then run: claude-teleport continue", jobID)
}

func tailLog(path string, n int) []string {
	lines, err := job.TailLog(path, n)
	if err != nil {
		return nil
	}
	return lines
}

// runnerAlive reports whether pid is a live internal-runner process — the
// pid alone is not enough (pids are reused), so this also requires the
// cmdline to name internal-runner. It reads the process table under
// a.paths.ProcRoot, the one place the proc root is configured (tests point
// it at a fixture); an app whose paths were never resolved falls back to
// /proc. Shared by follow, continueJob and abandon (do not duplicate this
// closure elsewhere).
func (a *app) runnerAlive(pid int) bool {
	procRoot := a.paths.ProcRoot
	if procRoot == "" {
		procRoot = "/proc"
	}
	t, err := procx.Scan(procRoot)
	if err != nil {
		return false
	}
	p, ok := t.Get(pid)
	return ok && strings.Contains(strings.Join(p.Cmdline, " "), "internal-runner")
}

// continueJob attaches to a live runner or respawns a dead one.
func (a *app) continueJob(ctx context.Context, j *job.Journal, bang bool) int {
	if j.RunnerAlive(a.runnerAlive) {
		fmt.Fprintf(a.stdout, "attaching to runner %d\n", j.RunnerPID)
		return a.follow(ctx, j, bang, stepState(j, "thaw+exit"))
	}
	return a.spawnAndFollow(ctx, j, bang)
}

func newContinueCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "continue <sid>",
		Short: "resume an interrupted teleport",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := session.ParseID(args[0])
			if err != nil {
				return usageErr(err)
			}
			if err := a.ensurePaths(); err != nil {
				return err
			}
			j, ok, err := job.Open(a.paths.DataDir, string(id))
			if err != nil {
				return err
			}
			if !ok {
				return usageErr(fmt.Errorf("no job for session %s", id.Short()))
			}
			if j.Outcome == "success" {
				fmt.Fprintf(a.stdout, "job %s already finished successfully\n", id.Short())
				return nil
			}
			if j.Outcome == "abandoned" {
				return usageErr(fmt.Errorf("job %s was abandoned; start a new teleport", id.Short()))
			}
			return exitErr(a.continueJob(cmd.Context(), j, a.continueBang(j)))
		},
	}
}

func newInternalRunnerCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:    "internal-runner <job-dir>",
		Hidden: true,
		Args:   cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return usageErr(fmt.Errorf("internal-runner: exactly one job directory argument is required"))
			}
			jobDir := filepath.Clean(args[0])
			dataDir := filepath.Dir(filepath.Dir(jobDir))
			id := filepath.Base(jobDir)
			if _, ok, err := job.Open(dataDir, id); err != nil {
				return err
			} else if !ok {
				return usageErr(fmt.Errorf("no journal at %s", jobDir))
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGTERM, os.Interrupt)
			defer stop()
			// The signal no longer ends the process by itself: a
			// claude-profile being waited for must not hold the runner up.
			_, stopTool := a.profileToolContext()
			defer context.AfterFunc(ctx, stopTool)()
			logf := func(format string, v ...any) {
				fmt.Fprintf(a.stderr, "%s %s\n", time.Now().UTC().Format(time.RFC3339), fmt.Sprintf(format, v...))
			}
			a.logf = logf
			if err := orchestrate.RunJob(ctx, dataDir, id, a.endpoints, logf); err != nil {
				// internal-runner is detached (procx.SpawnDetached releases
				// it; nothing waits on its exit code in the normal flow —
				// the foreground `follow()` reports spec §5's exit code
				// from the journal instead). Map it via orchestrate.ExitCode
				// too, so a human running it directly for debugging still
				// sees the right code.
				if jj, ok, _ := job.Open(dataDir, id); ok {
					return exitErr(orchestrate.ExitCode(jj))
				}
				return exitErr(ExitFailed)
			}
			return nil
		},
	}
}

// usageErr maps a bad invocation to exit 2 through Plan 01's ExitError.
func usageErr(err error) error { return Exit(ExitUsage, "%v", err) }

// errReported marks an error whose message a command already printed
// itself (a.fail, a.runTeleport's own usage prints): Main prints ee.Err
// only when it is non-empty, so the message is never doubled.
var errReported = errors.New("")

// exitErr turns an already-reported exit code into the error Main maps.
func exitErr(code int) error {
	if code == ExitOK {
		return nil
	}
	return &ExitError{Code: code, Err: errReported}
}
