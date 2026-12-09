package orchestrate

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mithro/go-claude-teleport/internal/job"
	"github.com/mithro/go-claude-teleport/internal/session"
	"github.com/mithro/go-claude-teleport/internal/transfer"
)

// installedThenFailedAtStart runs a teleport of a repository holding
// scratch.txt ("v1 from source\n") that installs everything and then fails
// at start (the destination's Claude sits at its trust dialog), which is
// where a job is when `continue` meets an already-installed repository. The
// source's Claude is in a tmux pane, so every later run captures it again
// and rebuilds the manifest from the source's files as they are then.
func installedThenFailedAtStart(t *testing.T) (src, dst *host, srcFile, dstFile string) {
	t.Helper()
	return installedThenFailedAtStartIn(t, "")
}

// installedThenFailedAtStartIn is installedThenFailedAtStart with the
// session in the linked worktree at rel (below the main checkout) when rel
// is not "": scratch.txt is then in that worktree.
func installedThenFailedAtStartIn(t *testing.T, rel string) (src, dst *host, srcFile, dstFile string) {
	t.Helper()
	src = newHost(t, "laptop.example", "alice", newFakeTmux())
	dst = newHostEnv(t, "big-storage.example", "bob", newFakeTmux(), "FAKECLAUDE_TRUST_PROMPT=1")
	cwd := filepath.Join(src.paths.Home, "proj")
	makeRepo(t, cwd)
	if rel != "" {
		gitc(t, cwd, "worktree", "add", "-q", "-b", "feat", filepath.Join(cwd, rel))
		cwd = filepath.Join(cwd, rel)
	}
	srcFile = filepath.Join(cwd, "scratch.txt")
	if err := os.WriteFile(srcFile, []byte("v1 from source\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	seedSession(t, src, cwd)
	startClaudeInPane(t, src, "main", cwd)

	o := baseOptions()
	o.StartTimeout = 5 * time.Second
	p, err := Preflight(context.Background(), o, src.ep, dst.ep, sid)
	if err != nil {
		t.Fatalf("preflight: %v", err)
	}
	j, err := job.New(src.paths.DataDir, sid)
	if err != nil {
		t.Fatal(err)
	}
	j.Plan, _ = p.ToJSON()
	if err := j.Save(); err != nil {
		t.Fatal(err)
	}
	j, runErr := runJob(t, src.paths.DataDir, src, dst)
	if name, _ := FailedStep(j); runErr == nil || name != "start" {
		t.Fatalf("attempt 1: want a failure at start, got %v at %q", runErr, name)
	}
	dstFile = filepath.Join(dst.paths.Home, "proj", rel, "scratch.txt")
	if got := readFile(t, dstFile); got != "v1 from source\n" {
		t.Fatalf("fixture: destination holds %q after the first attempt", got)
	}
	return src, dst, srcFile, dstFile
}

// continueOnce is one `continue`. It fails again (at start, in this
// fixture, unless install stops it first); what the tests read is the
// install step and the plan.
func continueOnce(t *testing.T, src, dst *host) (*Plan, job.StepState) {
	t.Helper()
	j, _ := runJob(t, src.paths.DataDir, src, dst)
	p, err := PlanFromJournal(j)
	if err != nil {
		t.Fatal(err)
	}
	return p, *j.Step("install")
}

// recordedHash is Plan.InstalledHashes for the manifest entry placed at
// dst, with the hash the current manifest gives it.
func recordedHash(t *testing.T, p *Plan, dst string) (recorded, manifest string) {
	t.Helper()
	m, err := transfer.Load(p.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range m.Entries {
		if e.Dst == dst {
			return p.InstalledHashes[e.ID], e.SHA256
		}
	}
	t.Fatalf("no manifest entry for %s", dst)
	return "", ""
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Source changed, destination's copy still exactly what the job installed:
// the newer copy is sent and replaces it. Nothing is lost — what is
// replaced came from the source — and the job's record follows the file, so
// the same thing works the next time the source changes.
func TestContinueSendsANewerSourceFileOverAnUntouchedInstalledCopy(t *testing.T) {
	src, dst, srcFile, dstFile := installedThenFailedAtStart(t)
	for _, content := range []string{"v2 NEWER from source\n", "v3, changed once more\n"} {
		write(t, srcFile, content)
		p, st := continueOnce(t, src, dst)
		if st.Status != job.Done {
			t.Fatalf("%q: install did not complete: %s", content, st.Error)
		}
		if got := readFile(t, dstFile); got != content {
			t.Errorf("destination holds %q, want %q", got, content)
		}
		if rec, now := recordedHash(t, p, dstFile); rec == "" || rec != now {
			t.Errorf("%q: InstalledHashes has %q, the manifest %q", content, rec, now)
		}
		if len(p.SettledIDs) != 0 {
			t.Errorf("%q: settled ids %v, want none", content, p.SettledIDs)
		}
	}
}

// Both changed: neither version may be overwritten. Install stops, names
// the file and says that both sides changed; the destination's content is
// untouched. Moving the destination's copy out of the way (what the message
// suggests) lets the next `continue` install the source's.
func TestContinueStopsWhenBothSidesChangedAnInstalledFile(t *testing.T) {
	src, dst, srcFile, dstFile := installedThenFailedAtStart(t)
	write(t, srcFile, "v2 NEWER from source\n")
	write(t, dstFile, "edited on the destination\n")

	p, st := continueOnce(t, src, dst)
	if st.Status == job.Done {
		t.Fatal("install is reported done")
	}
	for _, want := range []string{dstFile, "newer on the source", "changed on the destination too", "neither is overwritten"} {
		if !strings.Contains(st.Error, want) {
			t.Errorf("the stop lacks %q: %s", want, st.Error)
		}
	}
	if got := readFile(t, dstFile); got != "edited on the destination\n" {
		t.Errorf("destination content was overwritten: %q", got)
	}
	if len(p.SettledIDs) != 0 {
		t.Errorf("settled ids %v: a change on both sides is not settled", p.SettledIDs)
	}
	// Again, unchanged: the same stop, and still nothing overwritten.
	if _, st = continueOnce(t, src, dst); st.Status == job.Done || !strings.Contains(st.Error, dstFile) {
		t.Errorf("second continue: %v %q", st.Status, st.Error)
	}
	if got := readFile(t, dstFile); got != "edited on the destination\n" {
		t.Errorf("destination content was overwritten on the second continue: %q", got)
	}

	if err := os.Rename(dstFile, dstFile+".mine"); err != nil {
		t.Fatal(err)
	}
	p, st = continueOnce(t, src, dst)
	if st.Status != job.Done {
		t.Fatalf("after moving the destination's copy aside: %s", st.Error)
	}
	if got := readFile(t, dstFile); got != "v2 NEWER from source\n" {
		t.Errorf("destination holds %q, want the source's version", got)
	}
	if got := readFile(t, dstFile+".mine"); got != "edited on the destination\n" {
		t.Errorf("the copy moved aside changed: %q", got)
	}
	if rec, now := recordedHash(t, p, dstFile); rec == "" || rec != now {
		t.Errorf("InstalledHashes has %q, the manifest %q", rec, now)
	}
}

// Source unchanged, destination changed: the destination's version stands
// (the settled rule), for an ordinary file as for the index.
func TestContinueLeavesADestinationEditWhenTheSourceDidNotChange(t *testing.T) {
	src, dst, _, dstFile := installedThenFailedAtStart(t)
	write(t, dstFile, "edited on the destination\n")
	p, st := continueOnce(t, src, dst)
	if st.Status != job.Done {
		t.Fatalf("install did not complete: %s", st.Error)
	}
	if got := readFile(t, dstFile); got != "edited on the destination\n" {
		t.Errorf("destination content was overwritten: %q", got)
	}
	if len(p.SettledIDs) != 1 {
		t.Errorf("settled ids %v, want the edited file alone", p.SettledIDs)
	}
}

// Source unchanged, destination's copy gone: there is nothing to overwrite,
// so it is installed again.
func TestContinueInstallsAgainAFileRemovedOnTheDestination(t *testing.T) {
	src, dst, _, dstFile := installedThenFailedAtStart(t)
	if err := os.Remove(dstFile); err != nil {
		t.Fatal(err)
	}
	if _, st := continueOnce(t, src, dst); st.Status != job.Done {
		t.Fatalf("install did not complete: %s", st.Error)
	}
	if got := readFile(t, dstFile); got != "v1 from source\n" {
		t.Errorf("destination holds %q", got)
	}
}

// Git's index keeps its own rule. Staging a file on the source rewrites the
// source's index while the destination's is still byte for byte what the
// job installed — the case in which an ordinary file is replaced. The index
// is not: once installed it is the destination's.
func TestContinueNeverReplacesAnInstalledGitIndex(t *testing.T) {
	src, dst, srcFile, _ := installedThenFailedAtStart(t)
	index := filepath.Join(dst.paths.Home, "proj", ".git", "index")
	before := readFile(t, index)
	gitc(t, filepath.Dir(srcFile), "add", "scratch.txt")

	p, st := continueOnce(t, src, dst)
	if st.Status != job.Done {
		t.Fatalf("install did not complete: %s", st.Error)
	}
	if readFile(t, index) != before {
		t.Error("the destination's index was replaced")
	}
	if len(p.SettledIDs) != 1 {
		t.Errorf("settled ids %v, want the index alone", p.SettledIDs)
	}
}

// The driver's record follows an update: the id is this job's (the
// destination only replaces what its own record says the job placed, so it
// is recorded even when an earlier report was lost) and the hash is the new
// one.
func TestFoldInstalledIDsRecordsUpdates(t *testing.T) {
	im := &transfer.Manifest{Entries: []transfer.Entry{{ID: 1, SHA256: "h1-new"}, {ID: 2, SHA256: "h2-new"}, {ID: 3, SHA256: "h3"}}}
	p := &Plan{InstalledIDs: []int{1}, InstalledHashes: map[int]string{1: "h1-old"}}
	r := &runner{p: p}
	r.foldInstalledIDs(&transfer.InstallReport{InstalledIDs: []int{3}, UpdatedIDs: []int{1, 2}}, im)
	if got := p.InstalledIDs; len(got) != 3 || got[0] != 1 || got[1] != 3 || got[2] != 2 {
		t.Errorf("InstalledIDs = %v, want [1 3 2]", got)
	}
	for id, want := range map[int]string{1: "h1-new", 2: "h2-new", 3: "h3"} {
		if p.InstalledHashes[id] != want {
			t.Errorf("InstalledHashes[%d] = %q, want %q", id, p.InstalledHashes[id], want)
		}
	}
}

// The stop names every file, and only files it can say it about: ones
// this job installed, with a recorded hash the manifest no longer has,
// that the destination reports present-different.
func TestChangedSinceInstallNamesOnlyFilesItCanSpeakFor(t *testing.T) {
	m := &transfer.Manifest{Attempt: "attempt-1", Entries: []transfer.Entry{
		{ID: 0, Dst: "/r/never-installed", Category: session.CatRepo, SHA256: "h0-now"},
		{ID: 1, Dst: "/r/both", Category: session.CatRepo, SHA256: "h1-now"},
		{ID: 2, Dst: "/r/w/both", Category: session.CatWorktree, SHA256: "h2-now"},
		{ID: 3, Dst: "/r/dest-only", Category: session.CatRepo, SHA256: "h3"},
		{ID: 4, Dst: "/r/no-hash", Category: session.CatRepo, SHA256: "h4-now"},
		{ID: 5, Dst: "/r/updatable", Category: session.CatRepo, SHA256: "h5-now"},
		{ID: 6, Dst: "/c/projects/p/x.jsonl", Category: session.CatSession, SHA256: "h6-now"},
		{ID: 7, Dst: "/r/.git/index", Category: session.CatRepo, SHA256: "h7-now"},
	}}
	st := map[int]transfer.Status{5: transfer.StagedUpdate}
	for _, id := range []int{0, 1, 2, 3, 4, 6, 7} {
		st[id] = transfer.PresentDifferent
	}
	p := &Plan{
		InstalledIDs:    []int{1, 2, 3, 4, 5, 6, 7},
		InstalledHashes: map[int]string{1: "h1-then", 2: "h2-then", 3: "h3", 5: "h5-then", 6: "h6-then", 7: "h7-then"},
		// Already recorded, so settled has nothing to persist (this
		// runner has no endpoints).
		SettledIDs: []int{3, 7},
	}
	r := &runner{p: p, j: &job.Journal{ID: sid}, logf: t.Logf}
	settled, err := r.settled(context.Background(), m, st)
	if err != nil {
		t.Fatal(err)
	}
	err = r.changedSinceInstall(m, st, settled)
	if err == nil {
		t.Fatal("no stop")
	}
	for _, want := range []string{"2 file(s)", "/r/both, /r/w/both", "newer on the source"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
	for _, not := range []string{"never-installed", "dest-only", "no-hash", "updatable", "x.jsonl", ".git/index", "older claude-teleport"} {
		if strings.Contains(err.Error(), not) {
			t.Errorf("error names %s: %v", not, err)
		}
	}
	st[1], st[2] = transfer.PresentSame, transfer.UpdateCandidate
	if err := r.changedSinceInstall(m, st, settled); err != nil {
		t.Errorf("nothing changed on both hosts, yet: %v", err)
	}
	// A file in a git directory that the source changed is the source's
	// REPOSITORY having changed. That is said instead, and alone.
	m.Entries = append(m.Entries, transfer.Entry{ID: 8, Dst: "/r/.git/refs/heads/main", Category: session.CatRepo, SHA256: "h8-now"})
	p.InstalledIDs, p.InstalledHashes[8] = append(p.InstalledIDs, 8), "h8-then"
	st[1], st[8] = transfer.PresentDifferent, transfer.PresentDifferent
	err = r.changedSinceInstall(m, st, settled)
	if err == nil || !strings.Contains(err.Error(), "repository changed") || !strings.Contains(err.Error(), "/r/.git/refs/heads/main") || !strings.Contains(err.Error(), "abandon "+sid+" --delete-destination-files") {
		t.Errorf("repository change: %v", err)
	}
	if err != nil && (strings.Contains(err.Error(), "/r/both") || strings.Contains(err.Error(), "changed on the destination")) {
		t.Errorf("the repository stop speaks of working-tree files: %v", err)
	}
}

// The driver knows git directories from the manifest only. A ref of a bare
// repository kept in the working tree, whose HEAD is not in the manifest,
// reads to it as a working-tree file; the destination, which sees the
// repository on its disk, answers present-different-in-git-dir. That is a
// repository change: the stop must not advise moving the file away and
// running continue, which would install the ref without its objects.
func TestChangedSinceInstallTakesTheDestinationsWordForAGitDirectory(t *testing.T) {
	ref := "/r/testdata/r.git/refs/heads/main"
	m := &transfer.Manifest{Attempt: "attempt-1", Entries: []transfer.Entry{{ID: 1, Dst: ref, Category: session.CatRepo, SHA256: "h1-now"}}}
	if transfer.NewGitPaths(m).InGitDir(ref) {
		t.Fatal("fixture: the manifest alone already shows the git directory")
	}
	st := map[int]transfer.Status{1: transfer.PresentDifferentInGitDir}
	p := &Plan{InstalledIDs: []int{1}, InstalledHashes: map[int]string{1: "h1-then"}}
	r := &runner{p: p, j: &job.Journal{ID: sid}, logf: t.Logf}
	settled, err := r.settled(context.Background(), m, st)
	if err != nil || len(settled) != 0 {
		t.Fatalf("settled = %v, %v; the source changed it, so it is not settled", settled, err)
	}
	err = r.changedSinceInstall(m, st, settled)
	if err == nil {
		t.Fatal("no stop")
	}
	for _, want := range []string{"repository changed", ref, "abandon " + sid + " --delete-destination-files"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "move the destination's copy") {
		t.Errorf("the stop advises moving a file of a git directory away: %v", err)
	}
	// Unchanged on the source and changed on the destination, it is
	// settled like any present-different file this job installed.
	// (Already recorded, so settled has nothing to persist: this runner
	// has no endpoints.)
	p.InstalledHashes[1], p.SettledIDs = "h1-now", []int{1}
	if settled, err := r.settled(context.Background(), m, st); err != nil || !settled[1] {
		t.Errorf("settled = %v, %v; want the ref settled", settled, err)
	}
}

// A job planned by a claude-teleport from before attempts has a manifest
// without one: no destination record can license a replacement for it, so
// the stop also names that cause, and its remedy.
func TestChangedSinceInstallNamesAnOlderJob(t *testing.T) {
	m := &transfer.Manifest{Entries: []transfer.Entry{{ID: 1, Dst: "/r/both", Category: session.CatRepo, SHA256: "h1-now"}}}
	st := map[int]transfer.Status{1: transfer.PresentDifferent}
	p := &Plan{InstalledIDs: []int{1}, InstalledHashes: map[int]string{1: "h1-then"}}
	r := &runner{p: p, j: &job.Journal{ID: sid}, logf: t.Logf}
	err := r.changedSinceInstall(m, st, map[int]bool{})
	if err == nil {
		t.Fatal("no stop")
	}
	for _, want := range []string{"/r/both", "or the job was started by an older claude-teleport", "abandon " + sid + " --delete-destination-files"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
}
