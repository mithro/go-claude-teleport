package orchestrate

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mithro/go-claude-teleport/internal/job"
	"github.com/mithro/go-claude-teleport/internal/session"
	"github.com/mithro/go-claude-teleport/internal/transfer"
)

// Issue #37, first half. The job installed the session into ~/.claude and
// could not start it; the user moved it into a profile by hand
// (claude-profile migrate --move) and ran `continue`. That used to install
// the whole session into ~/.claude a second time. The job must follow the
// session to where it is now.
func TestContinueFollowsASessionMovedToAnotherProfile(t *testing.T) {
	src := newHost(t, "laptop.example", "alice", nil)
	dst := newHost(t, "big-storage.example", "bob", nil)
	dstPcb := addProfile(t, dst, "pcb")
	cwd := filepath.Join(src.paths.Home, "proj")
	seedSession(t, src, cwd)

	o := baseOptions()
	p, j := teleport(t, o, src, dst)
	if j.Outcome != "success" || p.Options.DestConfigDir != dst.paths.ConfigDir {
		t.Fatalf("outcome %q into %q", j.Outcome, p.Options.DestConfigDir)
	}
	// The move: everything the session has under ~/.claude goes to the
	// profile, byte for byte.
	entries, err := os.ReadDir(dst.paths.ConfigDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if err := os.Rename(filepath.Join(dst.paths.ConfigDir, e.Name()), filepath.Join(dstPcb.ConfigDir, e.Name())); err != nil {
			t.Fatal(err)
		}
	}
	if len(transcriptsUnder(t, dst.paths.ConfigDir)) != 0 || len(transcriptsUnder(t, dstPcb.ConfigDir)) != 1 {
		t.Fatal("fixture: the move did not happen")
	}

	p, j, err = rerun(t, o, src, dst)
	if err != nil || j.Outcome != "success" {
		t.Fatalf("continue: %v (outcome %q)", err, j.Outcome)
	}
	if got := transcriptsUnder(t, dst.paths.ConfigDir); len(got) != 0 {
		t.Errorf("continue installed a duplicate into ~/.claude: %v", got)
	}
	if got := transcriptsUnder(t, dstPcb.ConfigDir); len(got) != 1 {
		t.Errorf("the moved copy: %v", got)
	}
	if p.Options.DestConfigDir != dstPcb.ConfigDir {
		t.Errorf("the plan must follow the session: dest config dir %q", p.Options.DestConfigDir)
	}
	m, err := transfer.Load(p.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range m.Entries {
		if strings.HasPrefix(e.Dst, dst.paths.ConfigDir+string(filepath.Separator)) {
			t.Errorf("manifest entry still points into ~/.claude: %s", e.Dst)
		}
	}
	// And a third run changes nothing more.
	if _, j, err = rerun(t, o, src, dst); err != nil || j.Outcome != "success" {
		t.Fatalf("second continue: %v (outcome %q)", err, j.Outcome)
	}
	if got := transcriptsUnder(t, dst.paths.ConfigDir); len(got) != 0 {
		t.Errorf("second continue installed a duplicate: %v", got)
	}
}

// Moved into SEVERAL other config dirs: stop, say where, install nothing.
func TestContinueStopsWhenTheSessionMovedToSeveralProfiles(t *testing.T) {
	src := newHost(t, "laptop.example", "alice", nil)
	dst := newHost(t, "big-storage.example", "bob", nil)
	a, b := addProfile(t, dst, "a"), addProfile(t, dst, "b")
	seedSession(t, src, filepath.Join(src.paths.Home, "proj"))
	o := baseOptions()
	if _, j := teleport(t, o, src, dst); j.Outcome != "success" {
		t.Fatalf("outcome %q", j.Outcome)
	}
	tr := transcriptsUnder(t, dst.paths.ConfigDir)[0]
	raw, _ := os.ReadFile(tr)
	rel, _ := filepath.Rel(dst.paths.ConfigDir, tr)
	for _, p := range []session.Paths{a, b} {
		os.MkdirAll(filepath.Dir(filepath.Join(p.ConfigDir, rel)), 0o700)
		os.WriteFile(filepath.Join(p.ConfigDir, rel), raw, 0o600)
	}
	os.Remove(tr)

	_, j, err := rerun(t, o, src, dst)
	if err == nil || j.Outcome != "failed" {
		t.Fatalf("want a failed continue, got %v (outcome %q)", err, j.Outcome)
	}
	for _, w := range []string{"no longer in", a.ConfigDir, b.ConfigDir, "Nothing was installed again"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error lacks %q: %v", w, err)
		}
	}
	if got := transcriptsUnder(t, dst.paths.ConfigDir); len(got) != 0 {
		t.Errorf("a duplicate was installed anyway: %v", got)
	}
}

// Issue #37, second half. A `git status` on the destination rewrites
// .git/index. The job had installed that file, so on `continue` it read as
// "present-different": install ran again and (rightly) refused to
// overwrite it, and the job could never be finished.
func TestContinueLeavesInstalledRepositoryFilesTheDestinationChanged(t *testing.T) {
	src := newHost(t, "laptop.example", "alice", nil)
	dst := newHost(t, "big-storage.example", "bob", nil)
	cwd := filepath.Join(src.paths.Home, "github", "x")
	makeRepo(t, cwd)
	seedSession(t, src, cwd)
	o := baseOptions()
	if _, j := teleport(t, o, src, dst); j.Outcome != "success" {
		t.Fatalf("outcome %q", j.Outcome)
	}
	dstCwd := filepath.Join(dst.paths.Home, "github", "x")
	index := filepath.Join(dstCwd, ".git", "index")
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	// Staging a new file is the plainest way to make git rewrite its index.
	os.WriteFile(filepath.Join(dstCwd, "made-on-dest.txt"), []byte("hello\n"), 0o644)
	gitc(t, dstCwd, "add", "made-on-dest.txt")
	changed, _ := os.ReadFile(index)
	if string(before) == string(changed) {
		t.Fatal("fixture: the index did not change")
	}

	p, j, err := rerun(t, o, src, dst)
	if err != nil || j.Outcome != "success" {
		t.Fatalf("continue: %v (outcome %q, install: %s)", err, j.Outcome, j.Step("install").Error)
	}
	after, _ := os.ReadFile(index)
	if string(after) != string(changed) {
		t.Error("continue overwrote the destination's own index")
	}
	if len(p.SettledIDs) != 1 {
		t.Errorf("settled ids = %v, want the index alone", p.SettledIDs)
	}
	if st := gitc(t, dstCwd, "status", "--porcelain"); !strings.Contains(st, "A  made-on-dest.txt") {
		t.Errorf("the destination's staged file is gone:\n%s", st)
	}
}

// A file that was ALREADY on the destination with different content is a
// collision, not a settled entry: only what this job placed qualifies.
func TestSettledNeverCoversAFileThisJobDidNotInstall(t *testing.T) {
	m := &transfer.Manifest{Entries: []transfer.Entry{
		{ID: 0, Dst: "/r/a", Category: session.CatRepo, SHA256: "h0"},
		{ID: 1, Dst: "/r/b", Category: session.CatRepo, SHA256: "h1"},
		{ID: 2, Dst: "/c/projects/p/x.jsonl", Category: session.CatSession, SHA256: "h2"},
		{ID: 3, Dst: "/r/w/c", Category: session.CatWorktree, SHA256: "h3"},
		{ID: 4, Dst: "/r/d", Category: session.CatRepo, SHA256: "h4-now"},
		{ID: 5, Dst: "/r/e", Category: session.CatRepo, SHA256: "h5"},
		{ID: 6, Dst: "/r/.git/index", Category: session.CatRepo, SHA256: "h6-now"},
		{ID: 7, Dst: "/r/.git/worktrees/w/index", Category: session.CatRepo, SHA256: "h7-now"},
		{ID: 8, Dst: "/r/.git/modules/m/HEAD", Category: session.CatRepo, SHA256: "h8"},
		{ID: 9, Dst: "/r/.git/modules/m/index", Category: session.CatRepo, SHA256: "h9-now"},
		{ID: 10, Dst: "/r/.git/modules/m/config", Category: session.CatRepo, SHA256: "h10-now"},
	}}
	st := map[int]transfer.Status{3: transfer.PresentSame, 8: transfer.PresentSame}
	for _, id := range []int{0, 1, 2, 4, 5, 6, 7, 9, 10} {
		st[id] = transfer.PresentDifferent
	}
	p := &Plan{
		InstalledIDs:    []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10},
		InstalledHashes: map[int]string{1: "h1", 2: "h2", 3: "h3", 4: "h4-then", 6: "h6-then", 7: "h7-then", 8: "h8", 9: "h9-then", 10: "h10-then"},
		SettledIDs:      []int{1, 6, 7, 9},
	}
	r := &runner{p: p, j: &job.Journal{ID: sid}, logf: t.Logf}
	got, err := r.settled(context.Background(), m, st)
	if err != nil {
		t.Fatal(err)
	}
	// 0 was never installed by this job; 2 is a session file; 3 is
	// unchanged; 4 changed on the SOURCE since it was installed; 5 was
	// installed by a version that recorded no hash. 6, 7 and 9 are git
	// index files — the checkout's, a linked worktree's, a submodule's:
	// settled whatever the source's copy looks like now. 10 is the
	// submodule's configuration, changed on the source: not settled.
	if len(got) != 4 || !got[1] || !got[6] || !got[7] || !got[9] {
		t.Errorf("settled = %v, want ids 1, 6, 7 and 9", got)
	}
	// So a rewritten submodule index alone is no "repository changed" stop;
	// the changed configuration is one, and it is the only file named.
	err = r.changedSinceInstall(m, st, got)
	if err == nil || !strings.Contains(err.Error(), "/r/.git/modules/m/config") || strings.Contains(err.Error(), "index") {
		t.Errorf("changedSinceInstall = %v, want the submodule's config alone", err)
	}
}
