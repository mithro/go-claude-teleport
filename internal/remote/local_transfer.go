package remote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/mithro/go-claude-teleport/internal/gitx"
	"github.com/mithro/go-claude-teleport/internal/procx"
	"github.com/mithro/go-claude-teleport/internal/session"
	"github.com/mithro/go-claude-teleport/internal/tmuxx"
	"github.com/mithro/go-claude-teleport/internal/transfer"
)

// SessionSummary is one row of ListSessions (spec §5 `list`).
type SessionSummary struct {
	ID      session.ID `json:"id"`
	State   string     `json:"state"`
	Cwd     string     `json:"cwd"`
	Branch  string     `json:"branch"`
	Version string     `json:"version"`
	LastTS  string     `json:"last_ts"`
	Name    string     `json:"name"`
	Tmux    string     `json:"tmux"`
	// Profile and ConfigDir say which of the host's config dirs holds the
	// session (session.Profile's Name and Dir). The listing covers all of
	// them.
	Profile   string `json:"profile,omitempty"`
	ConfigDir string `json:"config_dir,omitempty"`
}

// BuildManifest hashes files on this host and saves jobs/<jobID>/manifest.json.
func (l *Local) BuildManifest(ctx context.Context, jobID string, id session.ID, srcHost, dstHost string, files []session.FileEntry, pm session.PathMap) (*transfer.Manifest, error) {
	if err := checkJobID(jobID); err != nil {
		return nil, err
	}
	m, err := transfer.Build(ctx, jobID, id, srcHost, dstHost, files, pm)
	if err != nil {
		return nil, &Error{Code: "internal", Message: fmt.Sprintf("build manifest: %v", err)}
	}
	dir := l.jobDir(jobID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// Any rewrite temp files a Send off this in-memory manifest writes go in
	// the job dir, not /tmp. TmpDir is json:"-", so a manifest reloaded from
	// disk (the streaming Send path) sets it again from its own job dir.
	m.TmpDir = dir
	if err := m.Save(filepath.Join(dir, "manifest.json")); err != nil {
		return nil, err
	}
	return m, nil
}

// SessionExtras collects the merge inputs of spec §7.5 with paths rewritten.
func (l *Local) SessionExtras(ctx context.Context, id session.ID, pm session.PathMap) (*transfer.InstallExtras, error) {
	s, err := session.Load(l.paths, id, l.opts.Probe)
	if err != nil {
		return nil, &Error{Code: "not-found", Message: err.Error()}
	}
	// The project directory the transcript is really in -- see
	// session.ProjectCwd. Using LaunchCwd here filed the index merge
	// and the project entry under a directory that does not exist
	// whenever the session had changed directory.
	ex := &transfer.InstallExtras{ProjectCwd: pm.ApplyPath(s.ProjectCwd())}
	if ie, ok, err := session.ReadIndexEntry(s.ProjectDir, id); err != nil {
		return nil, err
	} else if ok {
		ie.FullPath = pm.ApplyPath(ie.FullPath)
		ie.ProjectPath = pm.ApplyPath(ie.ProjectPath)
		ex.IndexEntry = ie
	}
	lines, err := session.ExtractHistory(l.paths.HistoryFile(), id)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	for _, line := range lines {
		var out bytes.Buffer
		if _, err := session.RewriteJSON(bytes.NewReader(line), &out, pm); err != nil {
			return nil, err
		}
		ex.History = append(ex.History, bytes.TrimSpace(out.Bytes()))
	}
	// The project entry and the trust dialog both belong to the directory
	// the destination relaunches Claude in, which is the project cwd --
	// reading the launch cwd grants trust somewhere the resumed Claude
	// never opens, leaving it at the first-run dialog.
	projectCwd := s.ProjectCwd()
	if pe, ok, err := session.ReadProjectEntry(l.paths.GlobalJSON, projectCwd); err != nil {
		return nil, err
	} else if ok {
		ex.ProjectEntry = pe
	}
	if err := l.findTrust(projectCwd, ex, pm); err != nil {
		return nil, err
	}
	return ex, nil
}

// findTrust locates the project entry that answers Claude Code's
// first-run trust dialog for cwd and records, in the destination's own
// paths, where the destination must grant it (ruling R-P3-TRUST-1 item
// 1).
//
// Verified against real Claude Code 2.1.259: for a session whose cwd is a
// LINKED git worktree the trust flag is stored under the project entry
// keyed by the MAIN repository path, and the worktree cwd has no entry at
// all — which is why the first real teleport carried no trust and the
// destination sat at the dialog. So: the cwd's own entry first, then the
// main repository's when the cwd is a linked worktree. Nothing else is
// consulted, and no entry is invented: an untrusted source stays
// untrusted.
func (l *Local) findTrust(cwd string, ex *transfer.InstallExtras, pm session.PathMap) error {
	ex.TrustCwd = pm.ApplyPath(cwd)
	if session.TrustAccepted(ex.ProjectEntry) {
		ex.SourceTrusted = true
		l.opts.Logf("extras: trust for %s comes from its own project entry", cwd)
		return nil
	}
	gi, err := gitx.Inspect(cwd)
	if err != nil || !gi.IsLinked || gi.MainDir == cwd {
		l.opts.Logf("extras: no accepted trust dialog recorded for %s", cwd)
		return nil
	}
	me, ok, err := session.ReadProjectEntry(l.paths.GlobalJSON, gi.MainDir)
	if err != nil {
		return err
	}
	if !ok || !session.TrustAccepted(me) {
		l.opts.Logf("extras: no accepted trust dialog recorded for %s or its main repository %s", cwd, gi.MainDir)
		return nil
	}
	ex.SourceTrusted, ex.TrustCwd = true, pm.ApplyPath(gi.MainDir)
	l.opts.Logf("extras: %s is a linked worktree; its trust dialog was accepted for the main repository %s (granted on the destination at %s)", cwd, gi.MainDir, ex.TrustCwd)
	return nil
}

// Cleanup removes staging/<jobID> when a job is over: it succeeded (the
// record step) or was abandoned. Both callers mean "this job places nothing
// more", so the destination's record of what the job installed is closed
// here too (transfer.CloseInstalled): the job id is the session id, the
// record outlives the job, and a LATER teleport of the same session must
// not be allowed to replace a file on the strength of it. On a host that
// installed nothing (the source) there is no record and this is a no-op.
func (l *Local) Cleanup(ctx context.Context, jobID string) error {
	if err := checkJobID(jobID); err != nil {
		return err
	}
	if err := transfer.CloseInstalled(l.paths.DataDir, jobID); err != nil {
		return err
	}
	return os.RemoveAll(l.stagingDir(jobID))
}

// RemoveJob removes jobs/<jobID>/ entirely (manifest.json, extras.json,
// job.json, ...) — unlike Cleanup, which only removes staging/<jobID>/.
// jobID must be a valid job id (R-P3-23n) — this method deletes a whole
// directory tree, so an id that could escape the data dir is refused here
// as well as at the wire boundary. The further "inspect-" prefix rule
// (only inspect --host's throwaway jobs are removable by a remote peer)
// stays in the wire dispatch handler (ops_plan03.go): Local is the
// low-level primitive this host's own code uses for any job.
func (l *Local) RemoveJob(ctx context.Context, jobID string) error {
	if err := checkJobID(jobID); err != nil {
		return err
	}
	return os.RemoveAll(l.jobDir(jobID))
}

// DeleteInstalled removes the manifest entries named by ids from this
// host's filesystem — the destination side of `abandon
// --delete-destination-files`. The manifest and ids only ever NARROW what
// goes: the licence to delete anything at all comes from this host's own
// jobs/<id>/installed.json, written by the Install that placed it, and the
// content must still match what was placed (ruling R-P3-B1f N3).
//
// moved is set when the job followed its session files to another config
// dir on this host (transfer.Moved): m then names them where they are now,
// and this endpoint is rooted there. It is the driver's claim, so it is
// checked here before anything is looked at: the directory it says the
// files came from must be one of this host's own config dirs (never a
// repository or any other place a record could exist for) or no longer
// exist at all, and no Claude may be running the session there — the
// caller has only checked the directory this endpoint is rooted at.
// transfer.Moved says what is then matched, and how narrowly. Whatever of
// the job's is still at the old path — a move that left files behind — is
// removed by the ordinary rule: that is where the job wrote them.
func (l *Local) DeleteInstalled(ctx context.Context, m *transfer.Manifest, ids []int, moved *transfer.Moved) ([]string, error) {
	// The job id here names no directory (deletion is bounded by the
	// manifest's own entries), but a manifest that carries one at all
	// must carry a legitimate one: a wire payload whose job id is a
	// traversal is a caller this host should not be serving.
	if m == nil {
		return nil, &Error{Code: "usage", Message: "delete-installed: nil manifest"}
	}
	if m.JobID != "" {
		if err := checkJobID(m.JobID); err != nil {
			return nil, err
		}
	}
	if moved == nil {
		return transfer.UninstallIDs(m, l.paths, ids)
	}
	l.mu.Lock()
	all := l.allPathsLocked()
	own := l.paths
	l.mu.Unlock()
	var old *session.Paths
	for _, p := range all {
		if filepath.Clean(p.ConfigDir) == moved.From {
			q := p
			old = &q
		}
	}
	// A directory this host's claude-profile hides is still one of its
	// config dirs (the gate UseConfigDir applies): a job may have been
	// installed there by name, and moved out since.
	if old == nil && own.KnownConfigDir(moved.From) {
		q := own.WithConfigDir(moved.From)
		old = &q
	}
	if old == nil {
		// Gone altogether (the profile was removed or renamed after the
		// move): that must not stop an abandon. Nothing can be left at
		// From/rel, nothing can be running there, and what may be matched
		// is still bounded by the record (a session record of this job),
		// the session's own paths and the content hash. The repository
		// and worktree files go by the ordinary rule in the same pass.
		if _, lerr := os.Lstat(moved.From); errors.Is(lerr, os.ErrNotExist) {
			return transfer.UninstallIDsMoved(m, l.paths, ids, moved)
		}
		// There, but not a config dir: a claim nobody honest makes.
		return nil, &Error{Code: "refused", Message: fmt.Sprintf("delete-installed: %s is not a Claude config dir on %s (known: %s), so nothing can have been moved out of it; nothing was deleted",
			moved.From, l.Hostname, session.ProfileLabels(l.allProfiles()))}
	}
	if reg, ok, err := procx.RegistryForSession(old.SessionsDir(), session.ID(m.SessionID)); err != nil && !os.IsNotExist(err) {
		return nil, err
	} else if ok {
		procs, err := l.procs()
		if err != nil {
			return nil, err
		}
		if procs.Alive(reg.PID, reg.ProcStart) {
			return nil, &Error{Code: "conflict", Message: fmt.Sprintf("delete-installed: session %s is still running on %s in %s (pid %d); exit it there first. Nothing was deleted",
				session.ID(m.SessionID).Short(), l.Hostname, moved.From, reg.PID)}
		}
	}
	deleted, err := transfer.UninstallIDsMoved(m, l.paths, ids, moved)
	if err != nil {
		return deleted, err
	}
	// The old location, when it is still there: the manifest is put back
	// the way the job installed it, and the plain uninstall runs there.
	if fi, serr := os.Stat(old.ConfigDir); serr != nil || !fi.IsDir() {
		return deleted, nil
	}
	back := *m
	back.Entries = append([]transfer.Entry(nil), m.Entries...)
	swap := session.NewPathMap(session.Mapping{From: moved.To, To: moved.From})
	for i := range back.Entries {
		if back.Entries[i].Category == session.CatSession {
			back.Entries[i].Dst = swap.ApplyPath(back.Entries[i].Dst)
		}
	}
	more, err := transfer.UninstallIDs(&back, *old, ids)
	return append(deleted, more...), err
}

// ListSessions scans the projects tree and the registry (spec §5 `list`).
//
// The three states are registry-alive => running, placeholder pane =>
// suspended, otherwise idle: exactly what the local `list` reports
// (internal/cli.listSessions) and what session.Load/ResolveSession derive
// from the same probe. `list --host` reaches this method over the wire, so
// without the probe consultation below a suspended session on the remote
// host was indistinguishable from an idle one — the one state the whole
// placeholder mechanism exists to make visible.
func (l *Local) ListSessions(ctx context.Context) ([]SessionSummary, error) {
	procs, err := l.procs()
	if err != nil {
		return nil, err
	}
	// Every config dir on the host, not just the one this endpoint is
	// rooted at: a session lives in exactly one profile, and a listing
	// that showed only $HOME/.claude's would hide all the others.
	// They are the directories Hello reports (allPathsLocked).
	l.mu.Lock()
	all := session.DistinctPaths(l.allPathsLocked())
	l.mu.Unlock()
	// running is keyed by config dir as well as session id: a session that
	// was copied between profiles is running in ONE of them, and its other
	// copy is still just a transcript on disk.
	type key struct{ dir, id string }
	running := map[key]session.Registry{}
	runningAnywhere := map[string]bool{}
	for _, p := range all {
		regs, err := session.ReadRegistry(p.SessionsDir())
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		for _, r := range regs {
			if procs.Alive(r.PID, r.ProcStart) {
				running[key{p.ConfigDir, r.SessionID}] = r
				runningAnywhere[r.SessionID] = true
			}
		}
	}
	// A live registry entry always wins: a running Claude whose pane also
	// happens to carry a placeholder argv is running, not suspended (the
	// same precedence session.Load applies by returning before it probes).
	// A nil probe means this host has no reachable tmux server, in which
	// case no session can be suspended at all.
	suspended := map[string]session.PaneInfo{}
	if l.opts.Probe != nil {
		panes, err := l.opts.Probe.ListPanes()
		if err != nil {
			return nil, fmt.Errorf("list tmux panes on %s: %w", l.Hostname, err)
		}
		for _, pi := range panes {
			argv, _, ok := l.opts.Probe.PaneCommand(pi.PaneID)
			if !ok {
				continue
			}
			sid, placeholder, ok := session.ArgvSessionID(argv)
			if !ok || !placeholder || sid == "" {
				continue
			}
			if runningAnywhere[sid] {
				continue
			}
			suspended[sid] = pi
		}
	}
	var out []SessionSummary
	for _, p := range all {
		profile := p.Profile()
		projects, err := os.ReadDir(p.ProjectsDir())
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		for _, proj := range projects {
			if !proj.IsDir() {
				continue
			}
			files, err := os.ReadDir(filepath.Join(p.ProjectsDir(), proj.Name()))
			if err != nil {
				return nil, err
			}
			for _, f := range files {
				name := f.Name()
				if filepath.Ext(name) != ".jsonl" {
					continue
				}
				id, err := session.ParseID(name[:len(name)-len(".jsonl")])
				if err != nil {
					continue
				}
				meta, err := session.ReadMeta(filepath.Join(p.ProjectsDir(), proj.Name(), name))
				if err != nil {
					return nil, err
				}
				sum := SessionSummary{ID: id, State: session.StateIdle.String(), Cwd: meta.LaunchCwd, Branch: meta.Branch, Version: meta.Version, LastTS: meta.LastTS,
					Profile: profile.Name, ConfigDir: profile.Dir}
				if r, ok := running[key{p.ConfigDir, string(id)}]; ok {
					sum.State, sum.Name, sum.Tmux = session.StateRunning.String(), r.Name, r.Tmux
				} else if pi, ok := suspended[string(id)]; ok {
					sum.State = session.StateSuspended.String()
					sum.Tmux = tmuxx.RefString(&session.TmuxRef{Session: pi.Session, WindowID: pi.WindowID, PaneID: pi.PaneID})
				}
				out = append(out, sum)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].LastTS > out[j].LastTS })
	return out, nil
}
