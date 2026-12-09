package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/mithro/go-claude-teleport/internal/claudecfg"
	"github.com/mithro/go-claude-teleport/internal/job"
	"github.com/mithro/go-claude-teleport/internal/procx"
	"github.com/mithro/go-claude-teleport/internal/session"
	"github.com/mithro/go-claude-teleport/internal/tmuxx"
	"github.com/mithro/go-claude-teleport/internal/transfer"
	"github.com/mithro/go-claude-teleport/internal/version"
)

type LocalOptions struct {
	// ProcRoot is where /proc is mounted; "" defaults to "/proc". NewLocal
	// wires it into the session.Paths it stores (session.Paths.ProcRoot is
	// what session.Resolve/Load consult; the package no longer has a global
	// default, so Local is the one place that must set it).
	ProcRoot string

	// TmuxSocketDir is reported by Hello verbatim; "" means unknown. Local
	// must not read the environment itself (TMUX_TMPDIR, etc.) — internal/cli
	// resolves it and passes it in here.
	TmuxSocketDir string

	// Sleep is used for every bounded poll (ConfirmClaude, ExitClaude);
	// nil defaults to time.Sleep. Tests inject a no-op / counting stub.
	Sleep func(time.Duration)

	Probe session.PaneProbe
	Tmux  tmuxx.Dialer // nil = tmux unavailable
	Logf  func(string, ...any)

	// StreamFileLines makes a stream served for another host (ServeStream:
	// the `remote stream` helper) log a line for every file it sends or
	// receives. It is off unless someone running the helper by hand asks
	// (--verbose): nothing on the driving side shows those lines, they only
	// ever reach it inside a failed stream's error, and there they push out
	// the reason for the failure. A stream this process runs for itself
	// (OpenStream) always logs them: that is the transfer's progress in the
	// job log.
	StreamFileLines bool
}

// Local is the in-process implementation used on whichever side is local
// and by Server.
type Local struct {
	paths session.Paths
	// base is the Paths this endpoint was created with: the config dir
	// the host's own environment names. It stays one of the host's config
	// dirs after UseConfigDir has moved paths somewhere else, even when it
	// follows no naming convention that discovery would find again.
	base session.Paths

	// OwnConfigDirOnly makes ResolveSession look in this endpoint's own
	// config dir alone instead of every profile on the host: the user
	// named it (--config-dir).
	OwnConfigDirOnly bool
	selfExe          string
	opts             LocalOptions
	Hostname         string

	mu       sync.Mutex
	freezers map[int]*procx.Freezer

	// procs scans the process table (opts.ProcRoot); shared by the tmux
	// and Claude ops so a poll loop's every iteration rescans fresh.
	procs func() (*procx.Table, error)
}

func NewLocal(p session.Paths, selfExe string, opts LocalOptions) *Local {
	if opts.ProcRoot == "" {
		opts.ProcRoot = "/proc"
	}
	p.ProcRoot = opts.ProcRoot
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	if opts.Sleep == nil {
		opts.Sleep = time.Sleep
	}
	host, _ := os.Hostname()
	return &Local{paths: p, base: p, selfExe: selfExe, opts: opts, Hostname: host, freezers: map[int]*procx.Freezer{},
		procs: func() (*procx.Table, error) { return procx.Scan(opts.ProcRoot) }}
}

var _ Endpoint = (*Local)(nil)

func (l *Local) Hello(ctx context.Context) (HostInfo, error) {
	info := HostInfo{
		Version: version.Version, Protocol: version.Protocol, Hostname: l.Hostname,
		OS: runtime.GOOS, Arch: runtime.GOARCH, UID: os.Getuid(),
		Home: l.paths.Home, ConfigDir: l.paths.ConfigDir, DataDir: l.paths.DataDir,
		// Controller ruling: Local must not read the environment. The
		// socket dir is whatever internal/cli resolved and passed in;
		// "" means unknown, reported verbatim.
		TmuxSocketDir: l.opts.TmuxSocketDir,
	}
	_, err := exec.LookPath("tmux")
	info.HasTmux = err == nil
	// claude-resume (go-tmux-saver) ships alongside claude-teleport itself
	// and can land in the same install locations, so it is as exposed to
	// HK-3's stripped-PATH problem as `claude` is; resolve it the same way.
	_, ok := resolveExe("claude-resume", l.paths.Home)
	info.HasClaudeResume = ok
	info.Profiles = l.allProfiles()
	// Why the list above is the naming pattern's although claude-profile
	// is installed, if that is so. The process that owns the source has
	// already said it on its stderr (session.ProfileSource.WarnTo) — a
	// helper's stderr reaches the driver's log too — and this carries it
	// to where the driver can show it next to the list (doctor HOST).
	info.ProfilesWarning = l.base.Profiles.Listing().Warning
	profilePath, hasProfile := resolveExe("claude-profile", l.paths.Home)
	info.HasClaudeProfile = hasProfile
	if claudePath, ok := resolveExe("claude", l.paths.Home); ok {
		info.HasClaude = true
		info.ClaudePath = claudePath
		info.ClaudeIsProfileLauncher = isProfileLauncher(claudePath, profilePath)
		cmd := exec.CommandContext(ctx, claudePath, "--version")
		out, verr := cmd.Output()
		if verr != nil {
			// Controller ruling: `claude --version` is the one allowed
			// subprocess here, and its failure must not be swallowed.
			info.ClaudeVersionErr = verr.Error()
		} else {
			info.ClaudeVersion = firstLine(string(out))
		}
	}
	return info, nil
}

// remoteExeFallbacks lists the well-known locations checked, in order,
// when exec.LookPath does not find a binary on the CURRENT process's PATH:
// two relative to $HOME, then remoteExeAbsoluteFallbacks. HK-3 (real-world
// bug): `doctor ten64` reported "FAIL remote claude" because the remote
// `claude-teleport remote serve` process itself runs with the ssh
// session's non-interactive PATH (HK-2's fix gets claude-teleport ITSELF
// started despite that PATH, but does not change it), and Claude Code's
// native installer places `claude` under $HOME/.local/bin — on PATH for
// interactive shells only in many default zsh/bash configs.
//
// Deliberately separate from client.go's remoteBinFallbacks (HK-2, same
// four locations conceptually): that one is literal shell syntax embedded
// in a script run BY the far side; this one is walked here in Go, on
// whichever side is running Local. ClaudeSearchLocations below renders
// THIS list (the one actually driving resolveExe) for display, so that
// message can never drift from what resolveExe does even though the two
// lists themselves stay separate.
var (
	remoteExeFallbacks         = []string{".local/bin", "bin"} // relative to $HOME
	remoteExeAbsoluteFallbacks = []string{"/usr/local/bin", "/usr/bin"}
)

// resolveExe finds name via exec.LookPath first (the ordinary case), then
// checks $HOME/.local/bin, $HOME/bin, /usr/local/bin and /usr/bin in turn,
// returning the first path that exists and is executable. home is
// l.paths.Home, never the environment's $HOME (Local must not read the
// environment — the same ruling Hello's TmuxSocketDir already follows).
func resolveExe(name, home string) (path string, ok bool) {
	if p, err := exec.LookPath(name); err == nil {
		return p, true
	}
	var candidates []string
	if home != "" {
		for _, dir := range remoteExeFallbacks {
			candidates = append(candidates, filepath.Join(home, dir, name))
		}
	}
	for _, dir := range remoteExeAbsoluteFallbacks {
		candidates = append(candidates, filepath.Join(dir, name))
	}
	for _, cand := range candidates {
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return cand, true
		}
	}
	return "", false
}

// ClaudeSearchLocations renders, for display (doctor's "remote claude"
// row when it's not found at all), every place resolveExe looks after
// exec.LookPath — built from the very lists resolveExe itself walks, so
// the message can never drift out of sync with the actual search order.
func ClaudeSearchLocations() string {
	parts := make([]string, 0, 1+len(remoteExeFallbacks)+len(remoteExeAbsoluteFallbacks))
	parts = append(parts, "PATH")
	for _, dir := range remoteExeFallbacks {
		parts = append(parts, "$HOME/"+dir)
	}
	parts = append(parts, remoteExeAbsoluteFallbacks...)
	return strings.Join(parts, ", ")
}

func firstLine(s string) string {
	for i, c := range s {
		if c == '\n' {
			return s[:i]
		}
	}
	return s
}

func (l *Local) Paths() session.Paths {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.paths
}

// isProfileLauncher reports whether claudePath is claude-profile under
// another name. claude-profile installs its launcher as a symlink called
// `claude` (invoked that way, every argument goes to the Claude it starts
// in the profile it picks), so resolving the link is what tells the two
// apart; the resolved name is checked as well so that a launcher found in
// a different directory from the claude-profile on PATH still counts.
func isProfileLauncher(claudePath, profilePath string) bool {
	real, err := filepath.EvalSymlinks(claudePath)
	if err != nil {
		return false
	}
	if filepath.Base(real) == "claude-profile" {
		return true
	}
	if profilePath == "" {
		return false
	}
	realProfile, err := filepath.EvalSymlinks(profilePath)
	return err == nil && real == realProfile
}

// ResolveSession looks in every config dir on the host, not only the one
// this endpoint is rooted at (session.ResolveAcross): the returned
// Session's Paths name the one it was found in, and the driver re-roots
// the endpoint there with UseConfigDir before asking anything else.
func (l *Local) ResolveSession(ctx context.Context, sel session.Selector) (*session.Session, error) {
	l.mu.Lock()
	own, all := l.paths, session.DistinctPaths(l.allPathsLocked())
	l.mu.Unlock()
	if l.OwnConfigDirOnly {
		return session.Resolve(own, sel, l.opts.Probe)
	}
	// The same directories Hello reports and LocateSession looks in.
	return session.ResolveAcrossIn(own, all, sel, l.opts.Probe)
}

func (l *Local) InventorySession(ctx context.Context, id session.ID) (*session.Inventory, *session.Usage, error) {
	s, err := session.Load(l.paths, id, l.opts.Probe)
	if err != nil {
		return nil, nil, err
	}
	inv, err := session.InventoryFiles(s)
	if err != nil {
		return nil, nil, err
	}
	usage, err := session.ScanUsage(s)
	if err != nil {
		return nil, nil, err
	}
	return inv, usage, nil
}

func (l *Local) InventoryHost(ctx context.Context, cwd, claudeVersion string) (*claudecfg.Inventory, error) {
	return claudecfg.Collect(l.paths, cwd, l.Hostname, claudeVersion)
}

// InventoryGit, GitDestState, GitFiles, GitSourceFacts and GitAttach are
// implemented in local_git.go.

// InventoryTmux, TmuxSessions, OpenWindow, Capture, TypeCommand, PaneState
// and KillWindow are implemented in local_tmux.go. StartClaude,
// ConfirmClaude, ExitClaude and ClaudeStatus are implemented in
// local_claude.go. RunPtyResume is implemented in local_pty.go.

// jobDir/stagingDir/extrasPath join a job id straight into the data dir,
// so every exported method that reaches them checks the id first with
// checkJobID (R-P3-23n) — the wire dispatch validates too, but Local is
// reachable without it.
func (l *Local) jobDir(jobID string) string     { return job.Dir(l.paths.DataDir, jobID) }
func (l *Local) stagingDir(jobID string) string { return job.StagingDir(l.paths.DataDir, jobID) }
func (l *Local) extrasPath(jobID string) string { return filepath.Join(l.jobDir(jobID), "extras.json") }

// ManifestDiff persists the manifest under jobs/<id>/ (the tar stream
// receiver needs it) and classifies every entry.
func (l *Local) ManifestDiff(ctx context.Context, m *transfer.Manifest, jobID string) (map[int]transfer.Status, error) {
	if err := checkJobID(jobID); err != nil {
		return nil, err
	}
	if m == nil {
		return nil, &Error{Code: "usage", Message: "manifest-diff: nil manifest"}
	}
	if m.JobID != jobID {
		return nil, &Error{Code: "usage", Message: fmt.Sprintf("manifest-diff: manifest JobID %q does not match job %q", m.JobID, jobID)}
	}
	if err := os.MkdirAll(l.jobDir(jobID), 0o700); err != nil {
		return nil, err
	}
	if err := m.Save(filepath.Join(l.jobDir(jobID), "manifest.json")); err != nil {
		return nil, err
	}
	st, err := transfer.Diff(ctx, m, l.stagingDir(jobID), l.paths)
	if err != nil {
		return nil, refusalError(err)
	}
	return st, nil
}

// refusalError turns transfer's "the destination may never write this
// entry" verdict into a wire error the driver can tell apart from an I/O
// failure (ruling R-P3-B1e item 5: preflight reports it as a refusal
// naming the entry and the reason, never as a content collision). Anything
// else passes through untouched.
func refusalError(err error) error {
	if transfer.IsRefusal(err) {
		return &Error{Code: "refused", Message: err.Error()}
	}
	return err
}

// PutInstallExtras stores the merge inputs for Install under jobs/<id>/extras.json.
func (l *Local) PutInstallExtras(ctx context.Context, jobID string, extra transfer.InstallExtras) error {
	if err := checkJobID(jobID); err != nil {
		return err
	}
	raw, err := json.Marshal(extra)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(l.jobDir(jobID), 0o700); err != nil {
		return err
	}
	return os.WriteFile(l.extrasPath(jobID), raw, 0o600)
}

// OpenStream is implemented in streams.go (runStream drives all four kinds,
// keyed by the direction streamID carries).

func (l *Local) Install(ctx context.Context, m *transfer.Manifest, jobID string) (*transfer.InstallReport, error) {
	if err := checkJobID(jobID); err != nil {
		return nil, err
	}
	if m == nil {
		return nil, &Error{Code: "usage", Message: "install: nil manifest"}
	}
	if m.JobID != jobID {
		return nil, &Error{Code: "usage", Message: fmt.Sprintf("install: manifest JobID %q does not match job %q", m.JobID, jobID)}
	}
	st, err := transfer.Diff(ctx, m, l.stagingDir(jobID), l.paths)
	if err != nil {
		return nil, refusalError(err)
	}
	var extra transfer.InstallExtras
	raw, err := os.ReadFile(l.extrasPath(jobID))
	if err == nil {
		if err := json.Unmarshal(raw, &extra); err != nil {
			return nil, fmt.Errorf("install %s: extras.json: %w", jobID, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	rep, err := transfer.Install(ctx, m, st, l.stagingDir(jobID), l.paths, extra)
	if err != nil {
		return rep, refusalError(err)
	}
	return rep, nil
}

// Freeze SIGSTOPs pid through a freezer helper that outlives this process.
//
// ref is the pane pid runs in (nil when it is not in tmux): the helper is
// given it so that, if this process dies, its own SIGCONT on pipe EOF can
// be followed by the same foreground restore Thaw would have done —
// otherwise the pane's shell keeps the pty and the resumed Claude re-stops
// on SIGTTIN (ruling R-P3-F1).
func (l *Local) Freeze(ctx context.Context, pid int, startTime string, ref *session.TmuxRef) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.freezers[pid]; ok {
		return nil
	}
	var pane procx.PaneRef
	if ref != nil {
		pane = procx.PaneRef{SocketPath: ref.SocketPath, PaneID: ref.PaneID}
	}
	f, err := procx.Freeze(l.selfExe, pid, startTime, pane)
	if err != nil {
		return err
	}
	l.freezers[pid] = f
	return nil
}

func (l *Local) Thaw(ctx context.Context, pid int, ref *session.TmuxRef) error {
	l.mu.Lock()
	f, ok := l.freezers[pid]
	delete(l.freezers, pid)
	l.mu.Unlock()
	// A Local that never froze this pid is the NORMAL case for a re-dial:
	// the freezer belongs to the process that ran step 4, and a dropped
	// link, a killed runner or a plain `continue` all thaw from a fresh
	// Local whose freezers map is empty. Releasing the SIGSTOP is then
	// somebody else's job (the freezer helper exits with its owner and
	// SIGCONTs on pipe EOF), but handing the terminal back is still ours:
	// skipping restoreForeground here left the pane shell holding the pty,
	// so the resumed Claude re-stopped on SIGTTIN and spec §6.3's "/exit"
	// was typed into the shell instead (B2). restoreForeground's own
	// guards no-op when there is genuinely nothing to restore.
	//
	// ORDER (ruling R-P3-PROOF-5 item 1): the pane's shell is asked to
	// `fg` the job BEFORE anything continues it. bash's `fg` does both —
	// it hands the terminal over and then continues the job — whereas a
	// SIGCONT first gives the still-stopped Claude a chance to re-issue
	// its colour-scheme query, whose answer tmux writes into the pane's
	// input for the shell to read as typed text; the ` 'fg'` typed after
	// that lands on the polluted line and never runs. A real return leg
	// died exactly that way, Claude left stopped in the background.
	rerr := l.restoreForeground(ctx, pid, ref)
	if ok {
		// The explicit SIGCONT, which is now the FALLBACK: it covers the
		// pane that has no job-control shell to ask (restoreForeground
		// no-ops there) and the `fg` that did not take, and it is the
		// only thing that reaps the freezer helper, so it runs either
		// way. Freezer.Thaw is idempotent, and a SIGCONT to a job `fg`
		// already continued is a no-op.
		if err := f.Thaw(); err != nil {
			return err
		}
		// The helper's own notices — "signalling the pid alone" when the
		// process group could not safely be signalled — are only complete
		// once Thaw has waited for it, and used to be rendered solely when
		// the helper ALSO failed. A freeze that covered less than spec
		// §6.1 intends belongs in log.txt on the success path too.
		if w := f.Warnings(); w != "" {
			l.opts.Logf("thaw: the freezer for pid %d reported: %s", pid, w)
		}
	}
	return rerr
}

// restoreForeground gives the frozen job the pty back by asking the pane's
// own shell to `fg` it — which continues it as well, and is why this runs
// before the freezer is released. See tmuxx.RestoreForeground, the single
// implementation of that dance, shared with the freezer helper's
// owner-died path (ruling R-P3-F1). Local's part is the dialling, the
// injected /proc root, sleep and logger, and turning the "never came back"
// case into a remote Error.
func (l *Local) restoreForeground(ctx context.Context, pid int, ref *session.TmuxRef) error {
	if ref == nil || l.opts.Tmux == nil {
		return nil
	}
	// Dialling is the expensive part, so keep the cheap /proc checks that
	// prove there is anything to restore ahead of it.
	pgid, err := procx.ProcGroup(l.opts.ProcRoot, pid)
	if err != nil {
		return nil // the target is gone: nothing to foreground
	}
	fg, err := procx.ForegroundGroup(l.opts.ProcRoot, pid)
	if err != nil || fg <= 0 || fg == pgid {
		return nil
	}
	t, err := l.dial(ctx, ref.SocketPath)
	if err != nil {
		return err
	}
	defer t.Close()
	err = tmuxx.RestoreForeground(ctx, t, ref.PaneID, pid, tmuxx.ForegroundOptions{
		ProcRoot: l.opts.ProcRoot,
		Logf:     func(format string, args ...any) { l.opts.Logf("thaw: "+format, args...) },
		Sleep:    l.opts.Sleep,
	})
	if errors.Is(err, tmuxx.ErrNotRestored) {
		return &Error{Code: "conflict", Message: fmt.Sprintf("thawed claude (pid %d) did not get its terminal back within %s", pid, tmuxx.ForegroundTimeout)}
	}
	return err
}

func (l *Local) JournalGet(ctx context.Context, jobID string) (*job.Journal, bool, error) {
	if err := checkJobID(jobID); err != nil {
		return nil, false, err
	}
	return job.Open(l.paths.DataDir, jobID)
}

func (l *Local) JournalPut(ctx context.Context, j *job.Journal) error {
	if j == nil {
		return &Error{Code: "usage", Message: "journal-put: nil journal"}
	}
	if err := checkJobID(j.ID); err != nil {
		return err
	}
	if err := os.MkdirAll(l.jobDir(j.ID), 0o700); err != nil {
		return err
	}
	j.Dir = l.jobDir(j.ID)
	return j.Save()
}

func (l *Local) Record(ctx context.Context, jobID string, rec job.HistoryRecord) error {
	if err := checkJobID(jobID); err != nil {
		return err
	}
	return job.AppendHistory(l.jobDir(jobID), rec)
}
