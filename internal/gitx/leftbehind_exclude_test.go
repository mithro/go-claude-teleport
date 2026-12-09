package gitx

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// includeIgnoredAdds is the ground truth the summary is held to: the files
// and bytes that Files lists with --include-ignored and does not list
// without it, under the same --exclude patterns.
func includeIgnoredAdds(t *testing.T, worktree string, excludes []string) (files int, bytes int64) {
	t.Helper()
	info, err := Inspect(worktree)
	if err != nil {
		t.Fatal(err)
	}
	p, err := PlanTransfer(info, &DestState{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	without, err := Files(p, excludes, false)
	if err != nil {
		t.Fatal(err)
	}
	with, err := Files(p, excludes, true)
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, e := range without {
		listed[e.Path()] = true
	}
	for _, e := range with {
		if !listed[e.Path()] && !e.Mode.IsDir() {
			files++
			bytes += e.Size
		}
	}
	return files, bytes
}

// excludeFixture is a repository with a linked worktree "feat" and ignored
// content of every shape an --exclude pattern can meet: an ignored file, an
// ignored directory, and files at several depths below ignored directories.
func excludeFixture(t *testing.T) (dir, w string) {
	t.Helper()
	dir = t.TempDir()
	initRepo(t, dir)
	writeFile(t, filepath.Join(dir, ".gitignore"), ".venv/\nbuild/\n.worktrees/\n*.log\n")
	commitAllCLI(t, dir, "ignore rules")
	w = addWorktree(t, dir, "feat")
	writeFile(t, filepath.Join(dir, ".venv", "lib", "a.py"), strings.Repeat("a", 3000))
	writeFile(t, filepath.Join(dir, ".venv", "lib", "a.pyc"), strings.Repeat("A", 500))
	writeFile(t, filepath.Join(dir, ".venv", "cache", "deep", "blob.bin"), strings.Repeat("c", 9000))
	writeFile(t, filepath.Join(dir, "build", "out.o"), strings.Repeat("o", 800))
	writeFile(t, filepath.Join(dir, "debug.log"), strings.Repeat("l", 40))
	writeFile(t, filepath.Join(w, "build", "out.o"), strings.Repeat("o", 70))
	writeFile(t, filepath.Join(w, ".venv", "x.pyc"), strings.Repeat("X", 11))
	writeFile(t, filepath.Join(w, ".venv", "y.py"), strings.Repeat("y", 13))
	return dir, w
}

// TestIgnoredSummaryOfHonoursExcludes: the plan's line says "pass
// --include-ignored to send them", so the figure must be what the flag
// would add to THIS transfer. A path --exclude matches is not sent with the
// flag either, and must not be counted — whether the pattern matches an
// ignored path itself, a directory below an ignored one, or files deep
// inside one (by base name or by full path).
func TestIgnoredSummaryOfHonoursExcludes(t *testing.T) {
	dir, w := excludeFixture(t)
	for _, tc := range []struct {
		name     string
		excludes []string
		want     *IgnoredSummary
	}{
		{"an ignored directory itself", []string{"build"}, &IgnoredSummary{
			Files: 6, Bytes: 12564, Paths: 3,
			Top: []IgnoredPath{
				{Path: ".venv/", Files: 3, Bytes: 12500},
				{Path: "debug.log", Files: 1, Bytes: 40},
				{Path: ".worktrees/feat/.venv/", Files: 2, Bytes: 24},
			},
		}},
		{"an ignored file itself", []string{"*.log"}, &IgnoredSummary{
			Files: 7, Bytes: 13394, Paths: 4,
			Top: []IgnoredPath{
				{Path: ".venv/", Files: 3, Bytes: 12500},
				{Path: "build/", Files: 1, Bytes: 800},
				{Path: ".worktrees/feat/build/", Files: 1, Bytes: 70},
				{Path: ".worktrees/feat/.venv/", Files: 2, Bytes: 24},
			},
		}},
		{"files below ignored directories, by base name", []string{"*.pyc"}, &IgnoredSummary{
			Files: 6, Bytes: 12923, Paths: 5,
			Top: []IgnoredPath{
				{Path: ".venv/", Files: 2, Bytes: 12000},
				{Path: "build/", Files: 1, Bytes: 800},
				{Path: ".worktrees/feat/build/", Files: 1, Bytes: 70},
				{Path: "debug.log", Files: 1, Bytes: 40},
				{Path: ".worktrees/feat/.venv/", Files: 1, Bytes: 13},
			},
		}},
		{"a directory below an ignored one, by full path", []string{".venv/cache"}, &IgnoredSummary{
			Files: 7, Bytes: 4434, Paths: 5,
			Top: []IgnoredPath{
				{Path: ".venv/", Files: 2, Bytes: 3500},
				{Path: "build/", Files: 1, Bytes: 800},
				{Path: ".worktrees/feat/build/", Files: 1, Bytes: 70},
				{Path: "debug.log", Files: 1, Bytes: 40},
				{Path: ".worktrees/feat/.venv/", Files: 2, Bytes: 24},
			},
		}},
		// An ignored directory left with nothing to send is not a path
		// the plan should name.
		{"everything below an ignored directory", []string{".venv/*", "out.o", "debug.log"}, &IgnoredSummary{}},
		{"a pattern that matches nothing", []string{"*.nothing"}, &IgnoredSummary{
			Files: 8, Bytes: 13434, Paths: 5,
			Top: []IgnoredPath{
				{Path: ".venv/", Files: 3, Bytes: 12500},
				{Path: "build/", Files: 1, Bytes: 800},
				{Path: ".worktrees/feat/build/", Files: 1, Bytes: 70},
				{Path: "debug.log", Files: 1, Bytes: 40},
				{Path: ".worktrees/feat/.venv/", Files: 2, Bytes: 24},
			},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := IgnoredSummaryOf(dir, "feat", IgnoredAll, tc.excludes)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("ignored summary with --exclude %q (-want +got):\n%s", tc.excludes, diff)
			}
			// Not only the expected numbers: the same thing the real file
			// walk does with the same patterns.
			files, bytes := includeIgnoredAdds(t, w, tc.excludes)
			if files != got.Files || bytes != got.Bytes {
				t.Errorf("--include-ignored --exclude %q adds %d file(s), %d bytes; the summary says %d, %d", tc.excludes, files, bytes, got.Files, got.Bytes)
			}
		})
	}
}

// TestIgnoredSummaryOfExcludesInSessionScope: the patterns apply in the
// session-only scope too, relative to the session's own checkout.
func TestIgnoredSummaryOfExcludesInSessionScope(t *testing.T) {
	dir, _ := excludeFixture(t)
	got := IgnoredSummaryOf(dir, "feat", IgnoredSession, []string{"*.pyc", "build/out.o"})
	want := &IgnoredSummary{Files: 1, Bytes: 13, Paths: 1, Top: []IgnoredPath{{Path: ".worktrees/feat/.venv/", Files: 1, Bytes: 13}}}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("session scope (-want +got):\n%s", diff)
	}
}

// TestIgnoredSummaryOfExcludedPathsStillSpendTheBudget: leaving a path out
// of the count does not make looking at it free, so the "at least" of a
// truncated summary stays honest with patterns in play.
func TestIgnoredSummaryOfExcludedPathsStillSpendTheBudget(t *testing.T) {
	dir := ignoredTreeFixture(t, 200)
	if got := IgnoredSummaryOf(dir, "", IgnoredAll, []string{"*.bin"}); got.Truncated || got.Files != 0 {
		t.Fatalf("within budget: %+v, want nothing counted and not Truncated", got)
	}
	setBudgets(t, 50, 0)
	got := IgnoredSummaryOf(dir, "", IgnoredAll, []string{"*.bin"})
	if !got.Truncated || got.Files != 0 || got.Error != "" {
		t.Errorf("over budget: %+v, want Truncated with nothing counted", got)
	}
}
