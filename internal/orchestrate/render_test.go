// internal/orchestrate/render_test.go
package orchestrate

import (
	"bytes"
	"strings"
	"testing"

	"github.com/mithro/go-claude-teleport/internal/claudecfg"
	"github.com/mithro/go-claude-teleport/internal/gitx"
	"github.com/mithro/go-claude-teleport/internal/remote"
	"github.com/mithro/go-claude-teleport/internal/session"
	"github.com/mithro/go-claude-teleport/internal/tmuxx"
	"github.com/mithro/go-claude-teleport/internal/transfer"
)

func TestRenderMentionsEveryDecision(t *testing.T) {
	p := &Plan{
		Options:     Options{Direction: "to", Target: "bob@big-storage.example", Via: []string{"jump.example"}},
		Session:     &session.Session{ID: session.ID(sid), LaunchCwd: "/home/alice/github/x/.worktrees/feat", Branch: "feat", State: session.StateRunning},
		SourceInfo:  remote.HostInfo{Hostname: "laptop.example", Home: "/home/alice", ClaudeVersion: "2.1.247"},
		DestInfo:    remote.HostInfo{Hostname: "big-storage.example", Home: "/home/bob", ClaudeVersion: "2.1.250"},
		PathMap:     session.NewPathMap(session.Mapping{From: "/home/alice", To: "/home/bob"}),
		Git:         &gitx.Plan{Mode: gitx.ModeExistingMain, DstMain: "/home/bob/github/x", DstWorktree: "/home/bob/github/x/.worktrees/feat", Branch: "feat", Tip: "cccccccccccccccccccccccccccccccccccccccc", NeedPack: true, FastForward: true, Dirty: gitx.Dirty{Modified: []string{"a.go"}, Untracked: []string{"b.go"}}},
		Tmux:        &tmuxx.Plan{SocketPath: "/tmp/tmux-1001/default", Group: "work", WindowName: "claude", CreateSession: true},
		TargetState: "running",
		Drift:       claudecfg.Report{Diffs: []claudecfg.Difference{{Class: claudecfg.Warn, Key: "claude.version", Source: "2.1.247", Dest: "2.1.250"}}},
		Statuses:    map[int]transfer.Status{1: transfer.Absent, 2: transfer.PresentSame, 3: transfer.FFCandidate},
	}
	var buf bytes.Buffer
	p.Render(&buf)
	out := buf.String()
	for _, want := range []string{"3f2a9c1e", "laptop.example", "big-storage.example", "via jump.example", "/home/alice -> /home/bob", "existing-main", "fast-forward", "packfile", "a.go", "b.go", "new session \"work\"", "window \"claude\"", "running", "claude.version", "2 to send", "1 already present", "1 fast-forward"} {
		if !strings.Contains(out, want) {
			t.Errorf("render lacks %q:\n%s", want, out)
		}
	}
}

// basePlan returns a minimal renderable Plan for the caveat-condition tests
// below (sanitised identities; not-repo git plan by default).
func basePlan() *Plan {
	return &Plan{
		Options:     Options{Direction: "to"},
		Session:     &session.Session{ID: session.ID(sid), LaunchCwd: "/home/alice/x", State: session.StateIdle},
		SourceInfo:  remote.HostInfo{Hostname: "laptop.example"},
		DestInfo:    remote.HostInfo{Hostname: "dest.private"},
		Git:         &gitx.Plan{Mode: gitx.ModeNotRepo, SrcWorktree: "/home/alice/x", DstWorktree: "/home/bob/x"},
		TargetState: "idle",
	}
}

// TestRenderCaveatsNotRepo: no git repo at all -> no git caveats section,
// since the caveats concern git-specific limitations.
func TestRenderCaveatsNotRepo(t *testing.T) {
	p := basePlan()
	var buf bytes.Buffer
	p.Render(&buf)
	out := buf.String()
	for _, unwanted := range []string{"submodule", "relativeworktrees", "staged deletions", "include-ignored"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("not-repo render should not mention %q:\n%s", unwanted, out)
		}
	}
}

// TestRenderCaveatsRepoPlanAlways: the two unconditional repo-plan notes
// (submodule gitlinks stale, relativeworktrees unsupported) appear for
// EVERY repo plan (fresh-main and existing-main), regardless of other
// state — gitx.Plan carries no Submodules field to gate on, so the
// controller ruling says render unconditionally for repo plans.
func TestRenderCaveatsRepoPlanAlways(t *testing.T) {
	for _, mode := range []gitx.Mode{gitx.ModeFreshMain, gitx.ModeExistingMain} {
		p := basePlan()
		p.Git = &gitx.Plan{Mode: mode, DstMain: "/home/bob/x", DstWorktree: "/home/bob/x"}
		var buf bytes.Buffer
		p.Render(&buf)
		out := buf.String()
		for _, want := range []string{"submodule", "relativeworktrees", ".git/info/exclude"} {
			if !strings.Contains(out, want) {
				t.Errorf("mode %s: render lacks %q:\n%s", mode, want, out)
			}
		}
		// The submodule note says what is true of the mode: "not synced"
		// only where the repository already exists on the destination. In
		// fresh-main the working trees travel as files and arrive clean.
		stale := strings.Contains(out, "submodule gitlinks transfer stale in existing-main mode: the gitlink moves, submodule working trees are not synced")
		asFiles := strings.Contains(out, "submodules travel as files with the rest of the repository and arrive as they are on the source")
		if stale != (mode == gitx.ModeExistingMain) || asFiles != (mode == gitx.ModeFreshMain) {
			t.Errorf("mode %s: submodule note stale=%v asFiles=%v:\n%s", mode, stale, asFiles, out)
		}
	}
}

// TestRenderCaveatsStagedDeletionsGated: the "staged deletions do not
// travel" note appears only for existing-main WITH dirty/staged state
// carried, not for a clean existing-main plan and not for fresh-main.
func TestRenderCaveatsStagedDeletionsGated(t *testing.T) {
	cases := []struct {
		name string
		git  *gitx.Plan
		want bool
	}{
		{"existing-main dirty", &gitx.Plan{Mode: gitx.ModeExistingMain, DstMain: "/home/bob/x", DstWorktree: "/home/bob/x", Dirty: gitx.Dirty{Staged: []string{"a.go"}}}, true},
		{"existing-main clean", &gitx.Plan{Mode: gitx.ModeExistingMain, DstMain: "/home/bob/x", DstWorktree: "/home/bob/x"}, false},
		{"fresh-main dirty", &gitx.Plan{Mode: gitx.ModeFreshMain, DstMain: "/home/bob/x", DstWorktree: "/home/bob/x", Dirty: gitx.Dirty{Staged: []string{"a.go"}}}, false},
	}
	for _, c := range cases {
		p := basePlan()
		p.Git = c.git
		var buf bytes.Buffer
		p.Render(&buf)
		got := strings.Contains(buf.String(), "staged deletions")
		if got != c.want {
			t.Errorf("%s: staged-deletions note present=%v, want %v:\n%s", c.name, got, c.want, buf.String())
		}
	}
}

// TestRenderCaveatsIncludeIgnoredGated: the "--include-ignored is inert"
// note appears only when the flag is set AND the git plan is existing-main.
func TestRenderCaveatsIncludeIgnoredGated(t *testing.T) {
	cases := []struct {
		name           string
		includeIgnored bool
		mode           gitx.Mode
		want           bool
	}{
		{"existing-main, flag set", true, gitx.ModeExistingMain, true},
		{"existing-main, flag unset", false, gitx.ModeExistingMain, false},
		{"fresh-main, flag set", true, gitx.ModeFreshMain, false},
	}
	for _, c := range cases {
		p := basePlan()
		p.Options.IncludeIgnored = c.includeIgnored
		p.Git = &gitx.Plan{Mode: c.mode, DstMain: "/home/bob/x", DstWorktree: "/home/bob/x"}
		var buf bytes.Buffer
		p.Render(&buf)
		got := strings.Contains(buf.String(), "include-ignored")
		if got != c.want {
			t.Errorf("%s: include-ignored note present=%v, want %v:\n%s", c.name, got, c.want, buf.String())
		}
	}
}

// leftBehindPlan is a repo plan carrying the issue #22 facts: other linked
// worktrees (clean, dirty, detached, unreadable and unborn between them)
// and an ignored-content summary whose Top is shorter than its Paths.
func leftBehindPlan(mode gitx.Mode) *Plan {
	p := basePlan()
	p.Git = &gitx.Plan{
		Mode: mode, DstMain: "/home/bob/x", DstWorktree: "/home/bob/x",
		OtherWorktrees: []gitx.OtherWorktree{
			{Path: "/home/alice/x/.worktrees/a", Branch: "feature/a", Head: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
			{Path: "/home/alice/x/.worktrees/b", Branch: "feature/b", Head: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Uncommitted: 2},
			{Path: "/home/alice/x/.worktrees/c", Head: "cccccccccccccccccccccccccccccccccccccccc"},
			{Path: "/home/alice/x/.worktrees/d", StatusError: "timed out after 10s"},
			{Path: "/home/alice/x/.worktrees/e", Branch: "fresh-start", Unborn: true, Uncommitted: 3},
			{Path: "/home/alice/x/.worktrees/f", Head: "ffffffffffffffffffffffffffffffffffffffff", Uncommitted: 1},
		},
		Ignored: &gitx.IgnoredSummary{
			Files: 1234, Bytes: 17*1024*1024 + 512*1024, Paths: 5,
			Top: []gitx.IgnoredPath{
				{Path: ".venv/", Files: 1200, Bytes: 17 * 1024 * 1024},
				{Path: "tmp/scratch.bin", Files: 1, Bytes: 500 * 1024},
				{Path: "debug.log", Files: 1, Bytes: 900},
			},
		},
	}
	return p
}

func renderOf(p *Plan) string {
	var buf bytes.Buffer
	p.Render(&buf)
	return buf.String()
}

// TestRenderOtherWorktreesLeftBehind is issue #22: the plan names every
// linked worktree that stays on the source and flags the ones whose
// uncommitted changes (or unreadable status) mean something exists ONLY
// there. The lines sit in the Git section, before Caveats.
func TestRenderOtherWorktreesLeftBehind(t *testing.T) {
	out := renderOf(leftBehindPlan(gitx.ModeFreshMain))
	for _, want := range []string{
		"  6 other linked worktree(s) are NOT transferred (their branches are):\n",
		"    /home/alice/x/.worktrees/a [feature/a]\n",
		"    /home/alice/x/.worktrees/b [feature/b] — 2 uncommitted path(s) exist ONLY on the source\n",
		// A detached worktree has no branch for "their branches are" to
		// cover, so its entry says what becomes of its commits.
		"    /home/alice/x/.worktrees/c [detached at ccccccc] — no branch: commits reachable only from this HEAD arrive unreferenced\n",
		"    /home/alice/x/.worktrees/d [unknown branch] — its status could not be read (timed out after 10s); any uncommitted change there exists ONLY on the source\n",
		// An unborn branch is a state, not a read failure.
		"    /home/alice/x/.worktrees/e [fresh-start] (no commits yet) — 3 uncommitted path(s) exist ONLY on the source\n",
		"    /home/alice/x/.worktrees/f [detached at fffffff] — no branch: commits reachable only from this HEAD arrive unreferenced; 1 uncommitted path(s) exist ONLY on the source\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("render lacks %q:\n%s", want, out)
		}
	}
	git, caveats := strings.Index(out, "Git\n"), strings.Index(out, "  Caveats\n")
	if at := strings.Index(out, "other linked worktree(s)"); at < git || at > caveats {
		t.Errorf("worktree lines are not between Git and Caveats:\n%s", out)
	}
	// Existing-main sends one packfile for the session's tip, so the other
	// worktrees' branches do NOT travel there and the line must not say so.
	out = renderOf(leftBehindPlan(gitx.ModeExistingMain))
	if !strings.Contains(out, "6 other linked worktree(s) are NOT transferred (nor are their branches: only the session's own commits travel):") || strings.Contains(out, "their branches are)") {
		t.Errorf("existing-main worktree line:\n%s", out)
	}
	// ... and a detached worktree's commits do not arrive at all there, so
	// the "arrive unreferenced" note would be false.
	if strings.Contains(out, "arrive unreferenced") || !strings.Contains(out, "    /home/alice/x/.worktrees/c [detached at ccccccc]\n") {
		t.Errorf("existing-main detached worktree entry:\n%s", out)
	}
}

// TestRenderIgnoredLeftBehind: the gitignored summary shows the count, a
// human-readable size and the largest paths, and ends with what the mode
// allows — the flag in fresh-main, "inert" in existing-main (the same word
// the existing --include-ignored caveat uses). With the flag set in
// fresh-main the files travel, so there is nothing to say.
func TestRenderIgnoredLeftBehind(t *testing.T) {
	const summary = "  gitignored files are NOT transferred: 1234 file(s), 17.5 MB (.venv/ 17.0 MB, tmp/scratch.bin 500.0 KB, debug.log 900 B, and 2 smaller path(s)); "
	cases := []struct {
		name           string
		mode           gitx.Mode
		includeIgnored bool
		want           string // "" = no gitignored line at all
	}{
		{"fresh-main", gitx.ModeFreshMain, false, summary + "pass --include-ignored to send them\n"},
		{"fresh-main --include-ignored", gitx.ModeFreshMain, true, ""},
		{"existing-main", gitx.ModeExistingMain, false, summary + "--include-ignored is inert in existing-main mode\n"},
		{"existing-main --include-ignored", gitx.ModeExistingMain, true, summary + "--include-ignored is inert in existing-main mode\n"},
	}
	for _, c := range cases {
		p := leftBehindPlan(c.mode)
		p.Options.IncludeIgnored = c.includeIgnored
		out := renderOf(p)
		switch {
		case c.want == "" && strings.Contains(out, "gitignored files are NOT transferred"):
			t.Errorf("%s: unexpected gitignored line:\n%s", c.name, out)
		case c.want != "" && !strings.Contains(out, c.want):
			t.Errorf("%s: render lacks %q:\n%s", c.name, c.want, out)
		}
	}
}

// TestRenderIgnoredSummaryProblems: a summary that could not be made, or
// that met unreadable paths, still says the files are not transferred —
// the warning degrades, it does not disappear.
func TestRenderIgnoredSummaryProblems(t *testing.T) {
	p := leftBehindPlan(gitx.ModeFreshMain)
	p.Git.Ignored = &gitx.IgnoredSummary{Error: "read .gitignore under /home/alice/x: permission denied"}
	if out := renderOf(p); !strings.Contains(out, "  gitignored files are NOT transferred (they could not be summarised: read .gitignore under /home/alice/x: permission denied); pass --include-ignored to send them\n") {
		t.Errorf("error summary:\n%s", out)
	}
	p.Git.Ignored = &gitx.IgnoredSummary{Files: 2, Bytes: 3 * 1024 * 1024 * 1024, Paths: 1, Unreadable: 3, Top: []gitx.IgnoredPath{{Path: "data/", Files: 2, Bytes: 3 * 1024 * 1024 * 1024}}}
	if out := renderOf(p); !strings.Contains(out, "  gitignored files are NOT transferred: 2 file(s), 3.0 GB (data/ 3.0 GB), plus 3 unreadable path(s) that are not counted; pass --include-ignored to send them\n") {
		t.Errorf("unreadable summary:\n%s", out)
	}
}

// TestRenderIgnoredSummaryTruncated: a summary that ran out of budget is a
// lower bound and must read as one — "at least", and that there are more —
// including when the budget ran out before anything was counted, which
// must not pass for "nothing is ignored".
func TestRenderIgnoredSummaryTruncated(t *testing.T) {
	p := leftBehindPlan(gitx.ModeFreshMain)
	p.Git.Ignored = &gitx.IgnoredSummary{Files: 49, Bytes: 490, Paths: 1, Truncated: true, Top: []gitx.IgnoredPath{{Path: "cache/", Files: 49, Bytes: 490}}}
	if out := renderOf(p); !strings.Contains(out, "  gitignored files are NOT transferred: at least 49 file(s), 490 B (cache/ 490 B) — counting stopped at the plan's work budget, there are more; pass --include-ignored to send them\n") {
		t.Errorf("truncated summary:\n%s", out)
	}
	p.Git.Ignored = &gitx.IgnoredSummary{Truncated: true}
	if out := renderOf(p); !strings.Contains(out, "  gitignored files are NOT transferred (too many files to look through within the plan's work budget, so they were not counted); pass --include-ignored to send them\n") {
		t.Errorf("truncated before anything was counted:\n%s", out)
	}
}

// TestRenderIgnoredExistingMainLinkedNamesItsScope: an existing-main
// transfer of a linked worktree moves that worktree only, and the summary
// Preflight asks for covers only it; the line says so, so the figure is
// not read as the whole repository's.
func TestRenderIgnoredExistingMainLinkedNamesItsScope(t *testing.T) {
	p := leftBehindPlan(gitx.ModeExistingMain)
	p.Git.Linked = true
	out := renderOf(p)
	if !strings.Contains(out, "  gitignored files in the session's worktree are NOT transferred: 1234 file(s), 17.5 MB") {
		t.Errorf("existing-main linked:\n%s", out)
	}
	p = leftBehindPlan(gitx.ModeFreshMain)
	p.Git.Linked = true
	if out := renderOf(p); !strings.Contains(out, "  gitignored files are NOT transferred: 1234 file(s)") {
		t.Errorf("fresh-main linked (the main checkout is counted too, and travels with the flag):\n%s", out)
	}
}

// TestRenderNothingLeftBehind: a repository with no other worktree and
// nothing ignored prints neither line — and neither does a plan stored
// before these facts existed (nil Ignored), nor a not-a-repository plan,
// whatever it carries.
func TestRenderNothingLeftBehind(t *testing.T) {
	for _, mode := range []gitx.Mode{gitx.ModeFreshMain, gitx.ModeExistingMain} {
		for name, ignored := range map[string]*gitx.IgnoredSummary{"empty summary": {}, "no summary": nil} {
			p := basePlan()
			p.Git = &gitx.Plan{Mode: mode, DstMain: "/home/bob/x", DstWorktree: "/home/bob/x", Ignored: ignored}
			out := renderOf(p)
			for _, unwanted := range []string{"NOT transferred", "linked worktree(s)", "gitignored files"} {
				if strings.Contains(out, unwanted) {
					t.Errorf("%s, %s: nothing is left behind, yet the plan mentions %q:\n%s", mode, name, unwanted, out)
				}
			}
		}
	}
	p := leftBehindPlan(gitx.ModeNotRepo)
	p.Git.SrcWorktree = "/home/alice/x"
	if out := renderOf(p); strings.Contains(out, "NOT transferred") {
		t.Errorf("not-a-repository plan mentions left-behind git content:\n%s", out)
	}
}

func TestHumanSize(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1024: "1.0 KB", 1536: "1.5 KB", 106 * 1024 * 1024: "106.0 MB", 5 * 1024 * 1024 * 1024: "5.0 GB", 4096 * 1024 * 1024 * 1024: "4.0 TB", 3000 * 1024 * 1024 * 1024 * 1024: "3000.0 TB"} {
		if got := humanSize(n); got != want {
			t.Errorf("humanSize(%d) = %q, want %q", n, got, want)
		}
	}
}

// TestRenderCountsForceReplacedFiles pins the file-summary half of the
// task-19 carry: PresentDifferent was the one status the summary dropped
// on the floor, so a --force plan (the only way one reaches Render — a
// collision refuses preflight otherwise) showed the diverged destination
// file in no count at all.
func TestRenderCountsForceReplacedFiles(t *testing.T) {
	p := basePlan()
	p.Options.Force = true
	p.Statuses = map[int]transfer.Status{
		1: transfer.Absent,
		2: transfer.PresentSame,
		3: transfer.PresentDifferent,
		4: transfer.PresentDifferent,
	}
	var buf bytes.Buffer
	p.Render(&buf)
	out := buf.String()
	for _, want := range []string{"3 to send", "1 already present", "2 destination file(s) diverged and are REPLACED (--force)"} {
		if !strings.Contains(out, want) {
			t.Errorf("render lacks %q:\n%s", want, out)
		}
	}
}

// A file the destination counts as part of a git directory is never
// replaced, --force or not (preflight refuses on it, so a plan normally
// never renders one). Should one reach the summary it is said as such:
// not sent, not counted as REPLACED, and not dropped from every count.
func TestRenderSaysAFileInAGitDirectoryIsKept(t *testing.T) {
	p := basePlan()
	p.Options.Force = true
	p.Statuses = map[int]transfer.Status{
		1: transfer.Absent,
		2: transfer.PresentDifferentInGitDir,
		3: transfer.PresentDifferent,
	}
	var buf bytes.Buffer
	p.Render(&buf)
	out := buf.String()
	for _, want := range []string{"2 to send", "1 destination file(s) diverged and are REPLACED (--force)", "1 destination file(s) differ inside a git directory and are KEPT"} {
		if !strings.Contains(out, want) {
			t.Errorf("render lacks %q:\n%s", want, out)
		}
	}
}

// TestRenderFreezeCaveat: a running source inside tmux gets the
// SIGCONT-by-tmux warning (a Claude that is the pane's own command may not
// stay frozen); an idle source, or one with no pane, does not.
func TestRenderFreezeCaveat(t *testing.T) {
	const note = "tmux may SIGCONT it"
	running := basePlan()
	running.Session.State = session.StateRunning
	running.Session.Tmux = &session.TmuxRef{Session: "main", WindowID: "@1", PaneID: "%1"}
	var buf bytes.Buffer
	running.Render(&buf)
	if !strings.Contains(buf.String(), note) {
		t.Errorf("a frozen-in-tmux source must carry the freeze caveat:\n%s", buf.String())
	}
	idle := basePlan()
	buf.Reset()
	idle.Render(&buf)
	if strings.Contains(buf.String(), note) {
		t.Errorf("an idle source has nothing to freeze:\n%s", buf.String())
	}
}
