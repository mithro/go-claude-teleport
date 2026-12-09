package gitx

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// TestOtherWorktreesOfCleanAndDirty: every linked worktree but the
// session's is reported with its branch, and uncommitted changes are
// counted per path — they are what exists only on the source (issue #22).
func TestOtherWorktreesOfCleanAndDirty(t *testing.T) {
	dir := t.TempDir()
	initRepo(t, dir)
	writeFile(t, filepath.Join(dir, "gone.txt"), "x\n")
	commitAllCLI(t, dir, "second")
	addWorktree(t, dir, "feat") // the session's own
	clean := addWorktree(t, dir, "clean")
	dirty := addWorktree(t, dir, "dirty")
	detached := filepath.Join(dir, ".worktrees", "detached")
	gitCLI(t, dir, "worktree", "add", "--detach", detached)
	head := strings.TrimSpace(gitCLI(t, dir, "rev-parse", "HEAD"))

	// One of each kind of uncommitted change, plus a file that is staged
	// AND modified again, which is still one change.
	writeFile(t, filepath.Join(dirty, "README.md"), "modified\n")
	writeFile(t, filepath.Join(dirty, "new.txt"), "untracked\n")
	writeFile(t, filepath.Join(dirty, "staged.txt"), "staged\n")
	gitCLI(t, dirty, "add", "staged.txt")
	writeFile(t, filepath.Join(dirty, "staged.txt"), "staged, then modified\n")
	if err := os.Remove(filepath.Join(dirty, "gone.txt")); err != nil {
		t.Fatal(err)
	}

	got, err := OtherWorktreesOf(filepath.Join(dir, ".git"), "feat")
	if err != nil {
		t.Fatal(err)
	}
	want := []OtherWorktree{
		{Path: clean, Branch: "clean", Head: head},
		{Path: detached, Head: head},
		{Path: dirty, Branch: "dirty", Head: head, Uncommitted: 4},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("other worktrees (-want +got):\n%s", diff)
	}

	// From the main checkout every linked worktree is "other".
	got, err = OtherWorktreesOf(filepath.Join(dir, ".git"), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Errorf("from the main checkout: %d worktrees, want 4: %+v", len(got), got)
	}
}

// TestOtherWorktreesOfReportsStatusErrorAndSkipsMissing: a worktree that
// cannot be inspected is still LISTED, with the reason — the warning must
// not fail the preflight, and must not vanish either. A registration whose
// checkout is gone has nothing to leave behind and is dropped.
func TestOtherWorktreesOfReportsStatusErrorAndSkipsMissing(t *testing.T) {
	dir := t.TempDir()
	initRepo(t, dir)
	broken := addWorktree(t, dir, "broken")
	missing := addWorktree(t, dir, "missing")
	// A HEAD that names nothing go-git can resolve.
	writeFile(t, filepath.Join(dir, ".git", "worktrees", "broken", "HEAD"), "not a ref\n")
	if err := os.RemoveAll(missing); err != nil {
		t.Fatal(err)
	}
	got, err := OtherWorktreesOf(filepath.Join(dir, ".git"), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Path != broken || got[0].StatusError == "" {
		t.Errorf("got %+v, want only %s with a StatusError", got, broken)
	}
}

// TestIgnoredSummaryOf: the summary counts gitignored, UNTRACKED content of
// the main checkout and the session's worktree — what --include-ignored
// would add — and nothing else: not tracked files under an ignored
// directory (they travel), not the other linked worktrees' checkouts (they
// never travel and are reported on their own), not .git.
func TestIgnoredSummaryOf(t *testing.T) {
	dir := t.TempDir()
	initRepo(t, dir)
	writeFile(t, filepath.Join(dir, "tmp", "keep.txt"), "tracked\n")
	commitAllCLI(t, dir, "tracked under tmp/")
	writeFile(t, filepath.Join(dir, ".gitignore"), "tmp/\n.venv/\n.worktrees/\n*.log\n")
	commitAllCLI(t, dir, "ignore rules")
	w := addWorktree(t, dir, "feat")
	other := addWorktree(t, dir, "other")

	writeFile(t, filepath.Join(dir, ".venv", "lib", "a.py"), strings.Repeat("a", 3000))
	writeFile(t, filepath.Join(dir, ".venv", "lib", "b.py"), strings.Repeat("b", 2000))
	if err := os.Symlink("lib", filepath.Join(dir, ".venv", "lib64")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "tmp", "junk.txt"), strings.Repeat("j", 700))
	writeFile(t, filepath.Join(dir, "debug.log"), strings.Repeat("l", 40))
	writeFile(t, filepath.Join(w, ".venv", "c.py"), strings.Repeat("c", 100))
	// Ignored content of the OTHER worktree, and that worktree's tracked
	// files, sit under the ignored .worktrees/ and must not be counted.
	writeFile(t, filepath.Join(other, ".venv", "huge.py"), strings.Repeat("h", 50000))

	got := IgnoredSummaryOf(dir, "feat", IgnoredAll, nil)
	want := &IgnoredSummary{
		Files: 6, Bytes: 5840, Paths: 4,
		Top: []IgnoredPath{
			{Path: ".venv/", Files: 3, Bytes: 5000},
			{Path: "tmp/junk.txt", Files: 1, Bytes: 700},
			{Path: ".worktrees/feat/.venv/", Files: 1, Bytes: 100},
			{Path: "debug.log", Files: 1, Bytes: 40},
		},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("ignored summary (-want +got):\n%s", diff)
	}

	// The summary is exactly what --include-ignored adds to the listing.
	info, err := Inspect(w)
	if err != nil {
		t.Fatal(err)
	}
	p, err := PlanTransfer(info, &DestState{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	without, err := Files(p, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	with, err := Files(p, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, e := range without {
		listed[e.Path()] = true
	}
	var files int
	var bytes int64
	for _, e := range with {
		if !listed[e.Path()] && !e.Mode.IsDir() {
			files++
			bytes += e.Size
		}
	}
	if files != got.Files || bytes != got.Bytes {
		t.Errorf("--include-ignored adds %d file(s), %d bytes; the summary says %d, %d", files, bytes, got.Files, got.Bytes)
	}
}

// TestIgnoredSummaryOfTopIsBounded: Top names the largest few paths,
// largest first; Paths still says how many there are.
func TestIgnoredSummaryOfTopIsBounded(t *testing.T) {
	dir := t.TempDir()
	initRepo(t, dir)
	writeFile(t, filepath.Join(dir, ".gitignore"), "*.log\n")
	commitAllCLI(t, dir, "ignore rules")
	for i := 1; i <= maxIgnoredTop+3; i++ {
		writeFile(t, filepath.Join(dir, string(rune('a'+i))+".log"), strings.Repeat("x", i*10))
	}
	got := IgnoredSummaryOf(dir, "", IgnoredAll, nil)
	if got.Error != "" || got.Files != maxIgnoredTop+3 || got.Paths != maxIgnoredTop+3 || len(got.Top) != maxIgnoredTop {
		t.Fatalf("summary = %+v", got)
	}
	if got.Top[0].Bytes != int64((maxIgnoredTop+3)*10) || got.Top[0].Bytes <= got.Top[len(got.Top)-1].Bytes {
		t.Errorf("Top is not largest first: %+v", got.Top)
	}
}

// TestIgnoredSummaryOfNothingIgnored: a repository with nothing ignored
// yields an empty summary, not an error — the plan then prints nothing.
func TestIgnoredSummaryOfNothingIgnored(t *testing.T) {
	dir := t.TempDir()
	initRepo(t, dir)
	if diff := cmp.Diff(&IgnoredSummary{}, IgnoredSummaryOf(dir, "", IgnoredAll, nil)); diff != "" {
		t.Errorf("(-want +got):\n%s", diff)
	}
}

// TestSourceFactsOfCarriesWhatIsLeftBehind: SourceFactsOf is the one call
// the source host answers, so both facts must come back from it, with the
// session's own worktree (named by indexRel) not among the others.
func TestSourceFactsOfCarriesWhatIsLeftBehind(t *testing.T) {
	dir := t.TempDir()
	initRepo(t, dir)
	writeFile(t, filepath.Join(dir, ".gitignore"), "*.log\n")
	tip := commitAllCLI(t, dir, "ignore rules")
	addWorktree(t, dir, "feat")
	other := addWorktree(t, dir, "other")
	writeFile(t, filepath.Join(other, "wip.txt"), "uncommitted\n")
	writeFile(t, filepath.Join(dir, "debug.log"), "ignored\n")

	f, err := SourceFactsOf(dir, ".git/worktrees/feat/index", tip, "", IgnoredAll, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.OtherWorktrees) != 1 || f.OtherWorktrees[0].Path != other || f.OtherWorktrees[0].Uncommitted != 1 {
		t.Errorf("OtherWorktrees = %+v", f.OtherWorktrees)
	}
	if f.Ignored == nil || f.Ignored.Files != 1 || f.Ignored.Bytes != 8 {
		t.Errorf("Ignored = %+v", f.Ignored)
	}
}

// TestIgnoredSummaryOfScope: the driver says how much to summarise. For a
// repository that already exists on the destination only the session's
// checkout is moved, so only its ignored content is counted; when the
// files travel anyway there is no summary at all.
func TestIgnoredSummaryOfScope(t *testing.T) {
	dir := t.TempDir()
	initRepo(t, dir)
	writeFile(t, filepath.Join(dir, ".gitignore"), "*.log\n.worktrees/\n")
	commitAllCLI(t, dir, "ignore rules")
	w := addWorktree(t, dir, "feat")
	writeFile(t, filepath.Join(dir, "main.log"), strings.Repeat("m", 30))
	writeFile(t, filepath.Join(w, "wt.log"), strings.Repeat("w", 7))

	if got := IgnoredSummaryOf(dir, "feat", IgnoredNone, nil); got != nil {
		t.Errorf("IgnoredNone: %+v, want no summary", got)
	}
	all := IgnoredSummaryOf(dir, "feat", IgnoredAll, nil)
	if all.Files != 2 || all.Bytes != 37 {
		t.Errorf("IgnoredAll: %+v", all)
	}
	want := &IgnoredSummary{Files: 1, Bytes: 7, Paths: 1, Top: []IgnoredPath{{Path: ".worktrees/feat/wt.log", Files: 1, Bytes: 7}}}
	if diff := cmp.Diff(want, IgnoredSummaryOf(dir, "feat", IgnoredSession, nil)); diff != "" {
		t.Errorf("IgnoredSession, linked worktree (-want +got):\n%s", diff)
	}
	// A session in the main checkout: that IS the session's checkout.
	main := IgnoredSummaryOf(dir, "", IgnoredSession, nil)
	if main.Files != 1 || main.Bytes != 30 || main.Top[0].Path != "main.log" {
		t.Errorf("IgnoredSession, main checkout: %+v", main)
	}
}
