// Package version holds the build version (set by -ldflags) and the remote
// helper protocol version.
package version

// Version is "dev" for local builds; the Debian packages workflow (deb.yml)
// sets it to the build's suite-independent version, e.g. 0.24.post3, with
// -ldflags "-X github.com/mithro/go-claude-teleport/internal/version.Version=0.24.post3".
var Version = "dev"

// Protocol is the remote helper protocol version (spec §4.3).
//
// Bumped to 2 by Plan 03 Task 13: internal/remote's git/tmux payloads
// stopped being opaque json.RawMessage blobs and gained a concrete shape
// (gitx.Info, gitx.DestState, gitx.Plan, tmuxx.Facts, tmuxx.Plan,
// tmuxx.PaneState) that a mismatched peer can no longer just pass through.
//
// Bumped to 3 by Plan 03's orchestration work (R-P3-28c). Every one of
// these is a shape a protocol-2 peer either cannot produce or would
// silently mis-handle:
//   - claudecfg.Inventory: Hooks (the decoded hook config) became
//     HooksHash (a sha256), for both the top-level settings and each
//     plugin — a 2 peer sends a field a 3 peer no longer reads, and the
//     comparison would report drift on every pair.
//   - two new ops: delete-installed and remove-job (abandon's
//     destination-side cleanup); a 2 peer answers "unknown op".
//   - transfer.InstallReport gained InstalledIDs, which is what
//     abandon --delete-destination-files deletes by; from a 2 peer it
//     arrives empty and nothing is cleaned up.
//   - ThawArgs gained Ref, the pane whose foreground the thaw restores;
//     a 2 peer ignores it and leaves Claude stopped on SIGTTIN.
//   - orchestrate.Plan gained its Plan-03 fields (JobID, CaptureEntryID,
//     InstalledIDs, Git/Tmux sub-plans, Options), which travel in the
//     journal a peer reads back.
//   - transfer.Entry gained Deferred, which changes how the destination
//     classifies an entry; a 2 peer drops it and would refuse the
//     existing-main git entries as collisions.
//
// Bumped to 4 by the multi-server tmux work: InventoryTmuxArgs gained
// TargetSession, the session the destination window will open in. The
// destination uses it to prefer a live tmux server that already holds that
// session over one that merely shares the source's socket name
// (tmuxx.FindServerForSession). A protocol-3 peer never sends the field, so
// it would silently fall back to name-only discovery — refusing with "use
// --tmux-socket NAME" on a host running several servers where the answer
// was discoverable, or opening a second session of that name on the wrong
// server. Both are wrong answers rather than errors, which is exactly the
// kind of mismatch the protocol version exists to prevent.
//
// Bumped to 5 by the profile work: a host can hold several Claude config
// dirs (claude-profile's ~/.claude-NAME), and an endpoint is now told
// which one a teleport is about. Two new ops (use-config-dir,
// locate-session) carry that; a protocol-4 peer answers "unknown op", and
// if it were simply left at its default it would install the session
// into ~/.claude — the wrong profile, silently, which is the whole defect
// this fixes. HostInfo also gained Profiles/HasClaudeProfile/
// ClaudeIsProfileLauncher (the driver picks the destination's config dir
// from them), ResolveSession looks in every config dir, and the
// placeholder command line typed into a pane may carry --config-dir,
// which an older claude-teleport on that host would accept but not act on.
//
// Bumped to 6 by the "what is left behind" work (issue #22):
// gitx.SourceFacts gained OtherWorktrees and Ignored — the linked worktrees
// that do not travel (with their uncommitted-change counts) and a summary
// of the gitignored files that do not travel — and gitx.Plan carries both.
// A protocol-5 source never sends them, so the plan would render no
// warning at all: indistinguishable from "this repository has no other
// worktrees and nothing ignored", which is the silently wrong answer the
// warning exists to replace. The same release changed what a fresh-main
// file listing contains (tracked files under an ignored directory now
// travel), and that listing is made on the source host: a 5 peer would
// still leave those files behind while the driver believes they are sent.
// The git-source-facts op also gained an optional argument, the scope of
// the gitignored summary (gitx.IgnoredScope); a 5 peer ignores it, which
// only costs it work, but it has no summary to scope in the first place.
//
// Bumped to 7 by the profile follow-ups. delete-installed gained an
// optional argument, moved (transfer.Moved): after `continue` followed a
// session that was moved to another config dir on the destination, the
// manifest names the session files where they are now and the
// destination's own record of what the job installed names where they were
// written; the argument is what lets the destination match the two. A
// protocol-6 destination ignores it, deletes nothing of the session, and
// reports "0 file(s) deleted" as if there had been nothing to delete —
// the wrong answer given quietly. The same release always passes
// --config-dir to the placeholder typed into a pane (for ~/.claude too)
// and may add --export-config-dir, which an older claude-teleport on that
// host does not have.
const Protocol = 7
