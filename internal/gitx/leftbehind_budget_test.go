package gitx

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// setBudgets shrinks the left-behind budgets for one test and restores
// them afterwards. The tests using it must not run in parallel.
func setBudgets(t *testing.T, maxEntries int, maxTime time.Duration) {
	t.Helper()
	entries, dur := ignoredSummaryMaxEntries, ignoredSummaryMaxTime
	ignoredSummaryMaxEntries, ignoredSummaryMaxTime = maxEntries, maxTime
	t.Cleanup(func() { ignoredSummaryMaxEntries, ignoredSummaryMaxTime = entries, dur })
}

// ignoredTreeFixture is a repository with one large ignored directory
// (files files of 10 bytes each) and nothing else ignored.
func ignoredTreeFixture(t *testing.T, files int) string {
	t.Helper()
	dir := t.TempDir()
	initRepo(t, dir)
	writeFile(t, filepath.Join(dir, ".gitignore"), "cache/\n")
	commitAllCLI(t, dir, "ignore rules")
	for i := 0; i < files; i++ {
		writeFile(t, filepath.Join(dir, "cache", fmt.Sprintf("%03d.bin", i)), "0123456789")
	}
	return dir
}

// TestIgnoredSummaryOfStopsAtTheEntryBudget: a tree larger than the budget
// ends the walk with Truncated set and the counts as LOWER BOUNDS — never
// an exact-looking figure that is silently short, and never an error.
func TestIgnoredSummaryOfStopsAtTheEntryBudget(t *testing.T) {
	dir := ignoredTreeFixture(t, 200)
	exact := IgnoredSummaryOf(dir, "", IgnoredAll, nil)
	if exact.Truncated || exact.Error != "" || exact.Files != 200 || exact.Bytes != 2000 {
		t.Fatalf("within budget: %+v", exact)
	}

	setBudgets(t, 50, 0)
	got := IgnoredSummaryOf(dir, "", IgnoredAll, nil)
	if !got.Truncated || got.Error != "" {
		t.Fatalf("over budget: %+v, want Truncated and no Error", got)
	}
	if got.Files == 0 || got.Files >= 50 || got.Bytes != int64(got.Files)*10 {
		t.Errorf("over budget: %d file(s), %d bytes; want a non-zero lower bound under the 50-entry budget", got.Files, got.Bytes)
	}
	// The partly measured directory is still named: it is where the bulk is.
	if len(got.Top) != 1 || got.Top[0].Path != "cache/" || got.Top[0].Files != got.Files {
		t.Errorf("Top = %+v", got.Top)
	}
}

// TestIgnoredSummaryOfStopsAtTheTimeBudget: the same, for the clock. A
// one-nanosecond allowance has passed before the first path is visited, so
// this does not depend on how fast the machine is.
func TestIgnoredSummaryOfStopsAtTheTimeBudget(t *testing.T) {
	dir := ignoredTreeFixture(t, 20)
	setBudgets(t, 1_000_000, time.Nanosecond)
	got := IgnoredSummaryOf(dir, "", IgnoredAll, nil)
	if !got.Truncated || got.Error != "" || got.Files != 0 {
		t.Errorf("got %+v, want Truncated with nothing counted", got)
	}
}

// TestIgnoredSummaryOfKeepsOnlyTheTopPaths: with many more ignored paths
// than Top holds, the totals still cover all of them and Top is exactly the
// largest few, whatever order the walk met them in.
func TestIgnoredSummaryOfKeepsOnlyTheTopPaths(t *testing.T) {
	dir := t.TempDir()
	initRepo(t, dir)
	writeFile(t, filepath.Join(dir, ".gitignore"), "*.log\n")
	commitAllCLI(t, dir, "ignore rules")
	const n = 40
	var total int64
	for i := 1; i <= n; i++ {
		// Sizes deliberately not in name order: 7 is coprime to 41, so
		// i*7%41 visits every size 1..40 once.
		size := i * 7 % (n + 1)
		total += int64(size)
		writeFile(t, filepath.Join(dir, fmt.Sprintf("f%02d.log", i)), strings.Repeat("x", size))
	}
	got := IgnoredSummaryOf(dir, "", IgnoredAll, nil)
	if got.Files != n || got.Paths != n || got.Bytes != total || len(got.Top) != maxIgnoredTop {
		t.Fatalf("summary = %+v", got)
	}
	for i, p := range got.Top {
		if p.Bytes != int64(n-i) {
			t.Errorf("Top[%d] = %+v, want the file of %d bytes", i, p, n-i)
		}
	}
}

// blockInspections replaces inspectOtherWorktree with a stub that, for the
// worktrees block names, waits until the test ends and then returns
// WITHOUT touching the filesystem — the checkout is in a t.TempDir() that
// is being removed by then. Every other worktree is inspected for real.
//
// The returned function must be called with the number of blocked
// inspections that were started; it lets them go and waits for them, so no
// goroutine of this test is still running when the next one starts.
func blockInspections(t *testing.T, block func(path string) bool) (finish func(started int)) {
	t.Helper()
	release, exited := make(chan struct{}), make(chan struct{}, 64)
	orig := inspectOtherWorktree
	inspectOtherWorktree = func(ow *OtherWorktree) error {
		if !block(ow.Path) {
			return orig(ow)
		}
		<-release
		exited <- struct{}{}
		return nil
	}
	return func(started int) {
		close(release)
		for i := 0; i < started; i++ {
			<-exited
		}
		inspectOtherWorktree = orig
	}
}

// TestOtherWorktreesOfTimesOutASlowWorktree: a worktree whose status does
// not come back in time is still LISTED, as one whose status is unknown —
// it neither holds the preflight up nor drops out of the warning — and the
// others are unaffected.
func TestOtherWorktreesOfTimesOutASlowWorktree(t *testing.T) {
	dir := t.TempDir()
	initRepo(t, dir)
	fast := addWorktree(t, dir, "fast")
	slow := addWorktree(t, dir, "slow")
	writeFile(t, filepath.Join(fast, "wip.txt"), "uncommitted\n")

	origTimeout := otherWorktreeTimeout
	otherWorktreeTimeout = 50 * time.Millisecond
	finish := blockInspections(t, func(path string) bool { return path == slow })
	// Two worktrees and four slots: the slow one's inspection always starts.
	defer func() { finish(1); otherWorktreeTimeout = origTimeout }()

	got, err := OtherWorktreesOf(filepath.Join(dir, ".git"), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %+v", got)
	}
	if got[0].Path != fast || got[0].StatusError != "" || got[0].Uncommitted != 1 || got[0].Branch != "fast" {
		t.Errorf("fast worktree = %+v", got[0])
	}
	if got[1].Path != slow || got[1].StatusError != "timed out after 50ms" {
		t.Errorf("slow worktree = %+v, want a timed-out StatusError", got[1])
	}
}

// TestOtherWorktreesOfStopsAtTheOverallBudget: however many worktrees
// there are, the listing as a whole ends at otherWorktreesTimeout. An
// abandoned inspection keeps its slot — it is still reading a checkout —
// so with one slot and every status hanging, exactly one was started and
// the rest never were; all are still listed, each saying which.
func TestOtherWorktreesOfStopsAtTheOverallBudget(t *testing.T) {
	dir := t.TempDir()
	initRepo(t, dir)
	const n = 5
	for i := 0; i < n; i++ {
		addWorktree(t, dir, fmt.Sprintf("w%d", i))
	}
	origParallel, origEach, origAll := otherWorktreeParallel, otherWorktreeTimeout, otherWorktreesTimeout
	otherWorktreeParallel, otherWorktreeTimeout, otherWorktreesTimeout = 1, time.Hour, 100*time.Millisecond
	finish := blockInspections(t, func(string) bool { return true })
	started := 0
	defer func() {
		finish(started)
		otherWorktreeParallel, otherWorktreeTimeout, otherWorktreesTimeout = origParallel, origEach, origAll
	}()

	begin := time.Now()
	got, err := OtherWorktreesOf(filepath.Join(dir, ".git"), "")
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(begin); took > 10*time.Second {
		t.Errorf("listing took %s with a 100ms overall budget", took)
	}
	if len(got) != n {
		t.Fatalf("got %d worktrees, want all %d listed: %+v", len(got), n, got)
	}
	notStarted := 0
	for _, ow := range got {
		switch ow.StatusError {
		case "not finished when the plan's time budget for other worktrees ran out":
			started++
		case "not inspected: the plan's time budget for other worktrees ran out":
			notStarted++
		default:
			t.Errorf("worktree = %+v, want one of the two over-budget reasons", ow)
		}
	}
	// One slot, never freed by the hanging status: at most one started.
	// (None at all is possible only if the budget ran out before any
	// goroutine was scheduled, which 100ms makes vanishingly unlikely but
	// is not wrong.)
	if started > 1 || started+notStarted != n {
		t.Errorf("%d started, %d never started; want at most 1 started of %d", started, notStarted, n)
	}
}

// TestOtherWorktreesOfInspectsAFewAtOnce: the inspections overlap (they
// are not one after another) but never more than otherWorktreeParallel run
// together.
func TestOtherWorktreesOfInspectsAFewAtOnce(t *testing.T) {
	dir := t.TempDir()
	initRepo(t, dir)
	const n = 6
	for i := 0; i < n; i++ {
		addWorktree(t, dir, fmt.Sprintf("w%d", i))
	}
	origInspect, origParallel := inspectOtherWorktree, otherWorktreeParallel
	defer func() { inspectOtherWorktree, otherWorktreeParallel = origInspect, origParallel }()
	otherWorktreeParallel = 2

	// Every inspection waits until two are in flight (or all have started),
	// which can only happen if they really do overlap.
	var running, peak int32
	var mu sync.Mutex
	both := sync.NewCond(&mu)
	started := 0
	inspectOtherWorktree = func(ow *OtherWorktree) error {
		now := atomic.AddInt32(&running, 1)
		for {
			old := atomic.LoadInt32(&peak)
			if now <= old || atomic.CompareAndSwapInt32(&peak, old, now) {
				break
			}
		}
		mu.Lock()
		started++
		both.Broadcast()
		for started < 2 {
			both.Wait()
		}
		mu.Unlock()
		defer atomic.AddInt32(&running, -1)
		return origInspect(ow)
	}
	got, err := OtherWorktreesOf(filepath.Join(dir, ".git"), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != n {
		t.Fatalf("got %d worktrees, want %d", len(got), n)
	}
	for _, ow := range got {
		if ow.StatusError != "" || ow.Branch == "" {
			t.Errorf("worktree = %+v", ow)
		}
	}
	if p := atomic.LoadInt32(&peak); p != 2 {
		t.Errorf("peak concurrent inspections = %d, want exactly the bound of 2", p)
	}
}

// TestOtherWorktreesOfUnbornBranch: a worktree on a branch with no commit
// yet (git checkout --orphan) is a state, not a read failure: the branch
// is named and what is staged there is counted — it exists nowhere else.
func TestOtherWorktreesOfUnbornBranch(t *testing.T) {
	dir := t.TempDir()
	initRepo(t, dir)
	w := addWorktree(t, dir, "feat")
	gitCLI(t, w, "checkout", "-q", "--orphan", "fresh-start")
	writeFile(t, filepath.Join(w, "new.txt"), "untracked\n")

	got, err := OtherWorktreesOf(filepath.Join(dir, ".git"), "")
	if err != nil {
		t.Fatal(err)
	}
	// README.md stays staged by checkout --orphan; new.txt is untracked.
	want := OtherWorktree{Path: w, Branch: "fresh-start", Unborn: true, Uncommitted: 2}
	if len(got) != 1 || got[0] != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

// TestOtherWorktreesOfUnreadableRegistration: a registration whose gitdir
// file is missing degrades to one entry with the reason; the readable
// worktrees beside it are still described.
func TestOtherWorktreesOfUnreadableRegistration(t *testing.T) {
	dir := t.TempDir()
	initRepo(t, dir)
	good := addWorktree(t, dir, "good")
	addWorktree(t, dir, "torn")
	reg := filepath.Join(dir, ".git", "worktrees", "torn")
	if err := os.Remove(filepath.Join(reg, "gitdir")); err != nil {
		t.Fatal(err)
	}
	got, err := OtherWorktreesOf(filepath.Join(dir, ".git"), "")
	if err != nil {
		t.Fatalf("one unreadable registration must not fail the listing: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %+v", got)
	}
	var sawGood, sawTorn bool
	for _, ow := range got {
		switch ow.Path {
		case good:
			sawGood = ow.StatusError == "" && ow.Branch == "good"
		case reg:
			sawTorn = strings.Contains(ow.StatusError, "worktree torn") && strings.Contains(ow.StatusError, "gitdir")
		}
	}
	if !sawGood || !sawTorn {
		t.Errorf("good described=%v, torn reported=%v: %+v", sawGood, sawTorn, got)
	}
	// The strict listing, which decides what is transferred, still refuses.
	if _, err := linkedWorktrees(filepath.Join(dir, ".git")); err == nil {
		t.Error("linkedWorktrees must still fail on an unreadable registration")
	}
}
