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
//
// Bumped to 8 by the plan-accuracy work. The git-source-facts op gained a
// second optional argument, the transfer's --exclude patterns: the
// gitignored summary now leaves out what they match, so that "N file(s);
// pass --include-ignored to send them" is what the flag would really add.
// An older source ignores the argument and counts the excluded files
// too, while the driver renders its figure under the new meaning — a
// number that looks exact and is silently too high. Left out (nil), the
// argument means "nothing is excluded", which is the older behaviour.
//
// The same bump carries `continue`'s re-send of a repository file the
// source changed after this job installed it. manifest-diff can answer
// with two new statuses, update-candidate and staged-update (the
// destination's copy is still exactly what this job's install placed, per
// the destination's own installed.json, so the newer copy may replace it);
// the source's tar stream sends an update-candidate; install places a
// staged-update and reports it in InstallReport.UpdatedIDs. A third status,
// present-different-in-git-dir, is present-different with its reason (the
// destination counts the file as part of a git directory, so it is never
// replaced); an older driver would not know it. An older
// destination never produces the statuses (the file stays
// present-different and install stops, as before); an older source would not
// send an update-candidate, leaving the transfer step waiting for a file
// that never comes.
//
// The manifest also gained Attempt, the name of the one teleport it
// belongs to (the job id is the session id, the same for every teleport of
// a session). The destination stores it with each record of what it
// placed and replaces an installed file only for the attempt that
// installed it; from a driver that does not send it nothing is replaced.
const Protocol = 8
