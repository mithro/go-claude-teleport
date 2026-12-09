package remote

import (
	"context"
	"io"
	"time"

	"github.com/mithro/go-claude-teleport/internal/claudecfg"
	"github.com/mithro/go-claude-teleport/internal/gitx"
	"github.com/mithro/go-claude-teleport/internal/job"
	"github.com/mithro/go-claude-teleport/internal/session"
	"github.com/mithro/go-claude-teleport/internal/tmuxx"
	"github.com/mithro/go-claude-teleport/internal/transfer"
)

// Endpoint is every operation the orchestrator performs on a host.
// Local implements it directly; Client implements it over the protocol;
// Server dispatches protocol requests to a Local.
type Endpoint interface {
	Hello(ctx context.Context) (HostInfo, error)
	Paths() session.Paths

	// inventories
	ResolveSession(ctx context.Context, sel session.Selector) (*session.Session, error)
	// UseConfigDir re-roots the endpoint at another of the host's Claude
	// config dirs (profiles); LocateSession lists the ones holding id's
	// transcript. See profiles.go.
	UseConfigDir(ctx context.Context, dir string) error
	LocateSession(ctx context.Context, id session.ID) ([]session.Profile, error)
	InventorySession(ctx context.Context, id session.ID) (*session.Inventory, *session.Usage, error)
	InventoryHost(ctx context.Context, cwd, claudeVersion string) (*claudecfg.Inventory, error)
	InventoryGit(ctx context.Context, cwd string) (*gitx.Info, error)
	GitDestState(ctx context.Context, mainDir, worktreeDir, branch string) (*gitx.DestState, error)
	GitSourceFacts(ctx context.Context, mainDir, indexRel, tip, destTip string, ignored gitx.IgnoredScope, excludes []string) (*gitx.SourceFacts, error)
	InventoryTmux(ctx context.Context, ref *session.TmuxRef, preferredSocket, targetSession string) (*tmuxx.Facts, error)
	TmuxSessions(ctx context.Context, socketPath string) ([]tmuxx.SessionInfo, error)
	ListSessions(ctx context.Context) ([]SessionSummary, error)

	// transfer
	GitFiles(ctx context.Context, plan *gitx.Plan, excludes []string, includeIgnored bool) ([]session.FileEntry, error)
	BuildManifest(ctx context.Context, jobID string, id session.ID, srcHost, dstHost string, files []session.FileEntry, pm session.PathMap) (*transfer.Manifest, error)
	SessionExtras(ctx context.Context, id session.ID, pm session.PathMap) (*transfer.InstallExtras, error)
	ManifestDiff(ctx context.Context, m *transfer.Manifest, jobID string) (map[int]transfer.Status, error)
	PutInstallExtras(ctx context.Context, jobID string, extra transfer.InstallExtras) error
	// OpenStream opens a bulk stream. streamID gives its direction, and a
	// stream goes one way only:
	//
	//   - "send:<n>": this host produces the data. The caller reads it and
	//     never writes. Close reports whether the host finished cleanly, so
	//     read to EOF first: a stream closed before that is stopped
	//     part-way and its Close reports ErrStreamAbandoned.
	//   - "recv:<n>": the caller writes the data and Close reports whether
	//     the host took it all. Nothing comes back: Read only waits for the
	//     host to finish and then returns no data and an error, which is
	//     io.EOF or, from some implementations, the host's failure. Close
	//     is what says how the host did, not Read.
	OpenStream(ctx context.Context, kind StreamKind, jobID, streamID string) (io.ReadWriteCloser, error)
	Install(ctx context.Context, m *transfer.Manifest, jobID string) (*transfer.InstallReport, error)
	GitAttach(ctx context.Context, plan *gitx.Plan, jobID string) error
	Cleanup(ctx context.Context, jobID string) error
	// DeleteInstalled removes the manifest entries named by ids from this
	// host when their current content still matches the manifest hash
	// (spec §7.4/abandon --delete-destination-files); see
	// transfer.UninstallIDs for the containment and hash-check semantics.
	// moved is nil unless the job followed its session to another config
	// dir on this host after installing it (transfer.Moved).
	DeleteInstalled(ctx context.Context, m *transfer.Manifest, ids []int, moved *transfer.Moved) ([]string, error)
	// RemoveJob removes jobs/<jobID>/ (manifest.json, extras.json, ...)
	// entirely — unlike Cleanup, which only removes staging. Ruling
	// R-P3-23i: this exists so inspect --host's throwaway job dir does
	// not linger on the destination forever; the wire dispatch handler
	// (not Local) refuses any jobID not prefixed "inspect-", so a real
	// job's directory can never be removed this way.
	RemoveJob(ctx context.Context, jobID string) error

	// processes and panes
	// Freeze SIGSTOPs pid; ref is the pane it runs in (nil when not in
	// tmux), which the freezer needs to hand the terminal back itself if
	// the caller dies (R-P3-F1).
	Freeze(ctx context.Context, pid int, startTime string, ref *session.TmuxRef) error
	Thaw(ctx context.Context, pid int, ref *session.TmuxRef) error
	Capture(ctx context.Context, ref *session.TmuxRef, jobID string) error
	OpenWindow(ctx context.Context, p *tmuxx.Plan) (*session.TmuxRef, error)
	KillWindow(ctx context.Context, ref *session.TmuxRef) error
	StartClaude(ctx context.Context, ref *session.TmuxRef, id session.ID, jobID string, argv []string) error
	ClaudeStatus(ctx context.Context, id session.ID) (*session.Registry, bool, error)
	// ConfirmClaude waits for the resumed Claude (spec §6.2). trusted is
	// the source session's own answer to Claude Code's first-run trust
	// dialog, which the destination may need in order to get past it
	// (ruling R-P3-TRUST-1 item 2).
	ConfirmClaude(ctx context.Context, ref *session.TmuxRef, id session.ID, timeout time.Duration, trusted bool) (*session.Registry, error)
	ExitClaude(ctx context.Context, ref *session.TmuxRef, pid int, startTime string, timeout time.Duration) error
	TypeCommand(ctx context.Context, ref *session.TmuxRef, argv []string) error
	PaneState(ctx context.Context, ref *session.TmuxRef) (*tmuxx.PaneState, error)
	RunPtyResume(ctx context.Context, id session.ID, cwd string, timeout time.Duration) error

	// journal
	JournalGet(ctx context.Context, jobID string) (*job.Journal, bool, error)
	JournalPut(ctx context.Context, j *job.Journal) error
	Record(ctx context.Context, jobID string, rec job.HistoryRecord) error
}
