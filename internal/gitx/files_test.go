package gitx

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/mithro/go-claude-teleport/internal/session"
)

func rels(entries []session.FileEntry, cat session.Category) []string {
	var out []string
	for _, e := range entries {
		if cat == "" || e.Category == cat {
			out = append(out, e.Rel)
		}
	}
	sort.Strings(out)
	return out
}

func has(entries []session.FileEntry, rel string) bool {
	for _, e := range entries {
		if e.Rel == rel {
			return true
		}
	}
	return false
}

func TestFilesFreshMainLinked(t *testing.T) {
	dir := t.TempDir()
	repo, _ := initRepo(t, dir)
	writeFile(t, filepath.Join(dir, ".gitignore"), "*.log\nbuild/\n")
	commitAll(t, repo, "ignore")
	w := addWorktree(t, dir, "feat")
	addWorktree(t, dir, "other")
	writeFile(t, filepath.Join(w, "src.go"), "package x")
	writeFile(t, filepath.Join(w, "debug.log"), "ignored")
	writeFile(t, filepath.Join(w, "build", "out.bin"), "ignored dir")
	writeFile(t, filepath.Join(w, "secret.pem"), "excluded by glob")
	writeFile(t, filepath.Join(dir, "main.log"), "ignored in main")

	info, err := Inspect(w)
	if err != nil {
		t.Fatal(err)
	}
	p, err := PlanTransfer(info, &DestState{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	files, err := Files(p, []string{"*.pem"}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range files {
		if e.Root != dir && e.Root != w {
			t.Errorf("entry %q has unexpected root %q", e.Rel, e.Root)
		}
	}
	// Main checkout content and git metadata travel as "repo".
	for _, want := range []string{"README.md", ".git/HEAD", ".git/config", ".git/worktrees/feat/HEAD", ".git/worktrees/feat/index", ".git/worktrees/feat/gitdir", ".git/worktrees/feat/commondir"} {
		if !has(files, want) {
			t.Errorf("missing repo entry %q; have %v", want, rels(files, session.CatRepo))
		}
	}
	// Our worktree travels as "worktree", including its .git file and .gitignore.
	if diff := cmp.Diff([]string{"", ".git", ".gitignore", "README.md", "src.go"}, rels(files, session.CatWorktree)); diff != "" {
		t.Errorf("worktree entries (-want +got):\n%s", diff)
	}
	// Excluded: other worktree dir + metadata, ignored files, glob.
	for _, no := range []string{".worktrees/other", ".worktrees/other/README.md", ".git/worktrees/other/HEAD", "main.log", "debug.log", "build", "build/out.bin", "secret.pem"} {
		if has(files, no) {
			t.Errorf("entry %q must not be transferred", no)
		}
	}
	// .gitignore must be present in repo entries (transferred with repository content).
	if !has(files, ".gitignore") {
		t.Errorf("missing .gitignore in repo entries")
	}
	// includeIgnored brings the ignored files back but never other worktrees.
	files, err = Files(p, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if !has(files, "debug.log") || !has(files, "build/out.bin") || has(files, ".worktrees/other/README.md") {
		t.Errorf("includeIgnored: %v", rels(files, ""))
	}
}

func TestFilesEntryMetadata(t *testing.T) {
	dir := t.TempDir()
	initRepo(t, dir)
	if err := os.Symlink("README.md", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "README.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	info, _ := Inspect(dir)
	p, _ := PlanTransfer(info, &DestState{}, nil)
	files, err := Files(p, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range files {
		switch e.Rel {
		case "link":
			if e.Symlink != "README.md" || e.Mode&os.ModeSymlink == 0 {
				t.Errorf("symlink entry = %+v", e)
			}
		case "README.md":
			if e.Mode.Perm() != 0o755 || e.Size != 6 || e.Category != session.CatRepo || e.Rewrite {
				t.Errorf("README entry = %+v", e)
			}
		}
	}
}

func TestFilesExistingMainOnlyDirtyPlusIndex(t *testing.T) {
	dir := t.TempDir()
	repo, _ := initRepo(t, dir)
	writeFile(t, filepath.Join(dir, "gone.txt"), "x")
	commitAll(t, repo, "second")
	w := addWorktree(t, dir, "feat")
	writeFile(t, filepath.Join(w, "README.md"), "modified\n")
	writeFile(t, filepath.Join(w, "new.txt"), "untracked\n")
	writeFile(t, filepath.Join(w, "staged.txt"), "staged\n")
	gitCLI(t, w, "add", "staged.txt")
	if err := os.Remove(filepath.Join(w, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	info, _ := Inspect(w)
	p, err := PlanTransfer(info, &DestState{MainExists: true, RootCommit: info.RootCommit, RefTips: map[string]string{}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	files, err := Files(p, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"README.md", "new.txt", "staged.txt"}, rels(files, session.CatWorktree)); diff != "" {
		t.Errorf("dirty worktree entries (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{".git/worktrees/feat/index"}, rels(files, session.CatRepo)); diff != "" {
		t.Errorf("repo entries (-want +got):\n%s", diff)
	}
	for _, e := range files {
		if e.Category == session.CatWorktree && e.Root != w || e.Category == session.CatRepo && e.Root != dir {
			t.Errorf("bad root for %+v", e)
		}
	}
}

func TestFilesNotRepo(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "notes.txt"), "plain")
	writeFile(t, filepath.Join(dir, "skip.tmp"), "excluded")
	p := &Plan{Mode: ModeNotRepo, SrcWorktree: dir, DstWorktree: dir, PackEntryID: NoEntry, IndexEntryID: NoEntry}
	files, err := Files(p, []string{"*.tmp"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"", "notes.txt"}, rels(files, session.CatWorktree)); diff != "" {
		t.Errorf("(-want +got):\n%s", diff)
	}
}

// TestFilesFreshMainSkipsRelativeGitdirWorktrees: the other-worktree skip
// list is derived from linkedWorktrees, so it works for relatively linked
// worktrees too (and never silently skips a worktree whose links it failed
// to read).
func TestFilesFreshMainSkipsRelativeGitdirWorktrees(t *testing.T) {
	dir := t.TempDir()
	initRepo(t, dir)
	w := addWorktreeRelative(t, dir, "feat")
	addWorktreeRelative(t, dir, "other")
	writeFile(t, filepath.Join(w, "src.go"), "package x")

	info, err := Inspect(w)
	if err != nil {
		t.Fatal(err)
	}
	p, err := PlanTransfer(info, &DestState{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	files, err := Files(p, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, no := range []string{".worktrees/other", ".worktrees/other/README.md", ".git/worktrees/other/HEAD", ".git/worktrees/other/gitdir"} {
		if has(files, no) {
			t.Errorf("entry %q must not be transferred", no)
		}
	}
	for _, want := range []string{".git/worktrees/feat/HEAD", ".git/worktrees/feat/gitdir"} {
		if !has(files, want) {
			t.Errorf("missing repo entry %q", want)
		}
	}
}

// trackedUnderIgnoredFixture fills dir (a checkout: main or linked) with
// the shapes issue #22 is about and commits the tracked ones. The files are
// committed BEFORE the ignore rules exist, the usual way a repository ends
// up with tracked files under an ignored directory.
//
//	tmp/            ignored by the rooted pattern "/tmp/"
//	  keep.txt        tracked
//	  junk.txt        untracked
//	  sub/junk2.txt   untracked, in an untracked directory
//	  sub2/deep/keep2.txt  tracked, two levels down
//	  sub2/junk3.txt  untracked, beside a directory with tracked content
//	nested/deep/    ignored by the slash-containing pattern "nested/deep/"
//	  tracked.txt     tracked
//	  untracked.txt   untracked
//	scratch/x       untracked directory, ignored outright
//	tracked.log     tracked, ignored by "*.log"
//	other.log       untracked, ignored by "*.log"
func trackedUnderIgnoredFixture(t *testing.T, dir string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, "tmp", "keep.txt"), "tracked\n")
	writeFile(t, filepath.Join(dir, "tmp", "sub2", "deep", "keep2.txt"), "tracked\n")
	writeFile(t, filepath.Join(dir, "nested", "deep", "tracked.txt"), "tracked\n")
	writeFile(t, filepath.Join(dir, "tracked.log"), "tracked\n")
	commitAllCLI(t, dir, "files that an ignore rule will cover")
	writeFile(t, filepath.Join(dir, ".gitignore"), "/tmp/\nnested/deep/\nscratch/\n*.log\n")
	commitAllCLI(t, dir, "ignore rules")
	writeFile(t, filepath.Join(dir, "tmp", "junk.txt"), "untracked\n")
	writeFile(t, filepath.Join(dir, "tmp", "sub", "junk2.txt"), "untracked\n")
	writeFile(t, filepath.Join(dir, "tmp", "sub2", "junk3.txt"), "untracked\n")
	writeFile(t, filepath.Join(dir, "nested", "deep", "untracked.txt"), "untracked\n")
	writeFile(t, filepath.Join(dir, "scratch", "x"), "untracked\n")
	writeFile(t, filepath.Join(dir, "other.log"), "untracked\n")
	// The fixture is only meaningful while git agrees nothing is dirty:
	// every untracked file above is ignored, every tracked one unmodified.
	if st := porcelain(t, dir); st != nil {
		t.Fatalf("fixture is not clean: %v", st)
	}
}

var (
	trackedUnderIgnored = []string{"tmp", "tmp/keep.txt", "tmp/sub2", "tmp/sub2/deep", "tmp/sub2/deep/keep2.txt", "nested", "nested/deep", "nested/deep/tracked.txt", "tracked.log"}
	untrackedIgnored    = []string{"tmp/junk.txt", "tmp/sub", "tmp/sub/junk2.txt", "tmp/sub2/junk3.txt", "nested/deep/untracked.txt", "scratch", "scratch/x", "other.log"}
)

// checkTrackedUnderIgnored asserts the issue #22 rule on the entries of one
// category: tracked files always travel, untracked ignored ones only with
// includeIgnored.
func checkTrackedUnderIgnored(t *testing.T, files []session.FileEntry, cat session.Category, includeIgnored bool) {
	t.Helper()
	got := map[string]bool{}
	for _, r := range rels(files, cat) {
		got[r] = true
	}
	for _, want := range trackedUnderIgnored {
		if !got[want] {
			t.Errorf("includeIgnored=%v: tracked path %q is missing; have %v", includeIgnored, want, rels(files, cat))
		}
	}
	for _, r := range untrackedIgnored {
		if got[r] != includeIgnored {
			t.Errorf("includeIgnored=%v: untracked ignored path %q listed=%v", includeIgnored, r, got[r])
		}
	}
}

// TestFilesFreshMainSendsTrackedFilesUnderIgnoredDirs is issue #22: a file
// committed under a directory that .gitignore also lists was skipped, so
// the destination checkout reported it deleted. It also pins that the
// ignored-ness of an entered directory is inherited by its untracked
// content for rooted ("/tmp/") and slash-containing ("nested/deep/")
// patterns alike, which walk does itself rather than trusting the matcher
// with nested paths.
func TestFilesFreshMainSendsTrackedFilesUnderIgnoredDirs(t *testing.T) {
	dir := t.TempDir()
	initRepo(t, dir)
	trackedUnderIgnoredFixture(t, dir)
	info, err := Inspect(dir)
	if err != nil {
		t.Fatal(err)
	}
	p, err := PlanTransfer(info, &DestState{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, includeIgnored := range []bool{false, true} {
		files, err := Files(p, nil, includeIgnored)
		if err != nil {
			t.Fatal(err)
		}
		checkTrackedUnderIgnored(t, files, session.CatRepo, includeIgnored)
	}
}

// TestFilesFreshMainLinkedSendsTrackedFilesUnderIgnoredDirs is the same
// rule for a linked worktree as the session worktree. The files are
// committed on the worktree's branch only, so they are in the WORKTREE's
// index (.git/worktrees/feat/index) and not in the main checkout's: a walk
// that consulted the wrong index would drop them.
func TestFilesFreshMainLinkedSendsTrackedFilesUnderIgnoredDirs(t *testing.T) {
	dir := t.TempDir()
	initRepo(t, dir)
	w := addWorktree(t, dir, "feat")
	trackedUnderIgnoredFixture(t, w)
	info, err := Inspect(w)
	if err != nil {
		t.Fatal(err)
	}
	p, err := PlanTransfer(info, &DestState{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, includeIgnored := range []bool{false, true} {
		files, err := Files(p, nil, includeIgnored)
		if err != nil {
			t.Fatal(err)
		}
		checkTrackedUnderIgnored(t, files, session.CatWorktree, includeIgnored)
		for _, e := range files {
			if e.Category == session.CatRepo && (e.Rel == "tmp" || strings.HasPrefix(e.Rel, "tmp/")) {
				t.Errorf("includeIgnored=%v: %q listed under the main checkout, which has no tmp/", includeIgnored, e.Rel)
			}
		}
	}
}

// TestFilesExcludeStillWinsOverTracked: --exclude is the user's explicit
// instruction and is unchanged by the tracked-files rule — an excluded
// path stays out even when it is tracked.
func TestFilesExcludeStillWinsOverTracked(t *testing.T) {
	dir := t.TempDir()
	initRepo(t, dir)
	trackedUnderIgnoredFixture(t, dir)
	info, err := Inspect(dir)
	if err != nil {
		t.Fatal(err)
	}
	p, err := PlanTransfer(info, &DestState{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	files, err := Files(p, []string{"keep.txt"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if has(files, "tmp/keep.txt") || !has(files, "tmp/sub2/deep/keep2.txt") {
		t.Errorf("--exclude keep.txt: %v", rels(files, session.CatRepo))
	}
}

// TestFilesFreshMainSendsGitlinksUnderIgnoredDirs: a gitlink (submodule
// entry) is tracked too. Under an ignored directory its directory was not
// sent, so the destination reported " D vendor/lib" — while the same
// gitlink outside an ignored directory arrived. Both are uninitialised
// here (empty directories), the state every submodule is in after a plain
// clone; the destination's status must be as clean as the source's.
func TestFilesFreshMainSendsGitlinksUnderIgnoredDirs(t *testing.T) {
	base := t.TempDir()
	srcHome, dstHome := filepath.Join(base, "home", "alice"), filepath.Join(base, "home", "bob")
	src := filepath.Join(srcHome, "x")
	_, root := initRepo(t, src)
	writeFile(t, filepath.Join(src, ".gitignore"), "vendor/\n")
	for _, link := range []string{"vendor/lib", "plain/lib"} {
		if err := os.MkdirAll(filepath.Join(src, filepath.FromSlash(link)), 0o755); err != nil {
			t.Fatal(err)
		}
		gitCLI(t, src, "update-index", "--add", "--cacheinfo", "160000,"+root+","+link)
	}
	gitCLI(t, src, "add", ".gitignore")
	gitCLI(t, src, "commit", "-q", "-m", "gitlinks")
	if st := porcelain(t, src); st != nil {
		t.Fatalf("fixture is not clean: %v", st)
	}

	info, err := Inspect(src)
	if err != nil {
		t.Fatal(err)
	}
	pm := session.NewPathMap(session.Mapping{From: srcHome, To: dstHome})
	p, err := PlanTransfer(info, &DestState{}, pm)
	if err != nil {
		t.Fatal(err)
	}
	files, err := Files(p, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"vendor", "vendor/lib", "plain/lib"} {
		if !has(files, want) {
			t.Errorf("missing %q; have %v", want, rels(files, session.CatRepo))
		}
	}
	replayFiles(t, files, pm)
	if err := Attach(context.Background(), p, "", nil); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(porcelain(t, src), porcelain(t, p.DstMain)); diff != "" {
		t.Errorf("status (-src +dst):\n%s", diff)
	}
}

// TestFilesGitlinkUnderIgnoredDirIsWalkedAsItsOwnCheckout: below a gitlink
// that an ignore rule covers, the working tree travels as a submodule's
// does anywhere else — as plain files, filtered by the ignore rules found
// under the gitlink itself, not hidden wholesale by the outer rule that
// covers it. Untracked neighbours of the gitlink stay skipped, and
// --exclude keeps matching the path within the enclosing checkout.
func TestFilesGitlinkUnderIgnoredDirIsWalkedAsItsOwnCheckout(t *testing.T) {
	dir := t.TempDir()
	_, root := initRepo(t, dir)
	writeFile(t, filepath.Join(dir, ".gitignore"), "vendor/\n")
	writeFile(t, filepath.Join(dir, "vendor", "lib", "src.c"), "int x;\n")
	writeFile(t, filepath.Join(dir, "vendor", "lib", "sub", "deep.c"), "int y;\n")
	writeFile(t, filepath.Join(dir, "vendor", "lib", "obj.o"), "object\n")
	writeFile(t, filepath.Join(dir, "vendor", "lib", ".gitignore"), "*.o\n")
	writeFile(t, filepath.Join(dir, "vendor", "junk.txt"), "untracked\n")
	gitCLI(t, dir, "update-index", "--add", "--cacheinfo", "160000,"+root+",vendor/lib")
	gitCLI(t, dir, "add", ".gitignore")
	gitCLI(t, dir, "commit", "-q", "-m", "gitlink")

	info, err := Inspect(dir)
	if err != nil {
		t.Fatal(err)
	}
	p, err := PlanTransfer(info, &DestState{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	files, err := Files(p, []string{"vendor/lib/sub/*"}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"vendor", "vendor/lib", "vendor/lib/src.c", "vendor/lib/.gitignore", "vendor/lib/sub"} {
		if !has(files, want) {
			t.Errorf("missing %q; have %v", want, rels(files, session.CatRepo))
		}
	}
	for _, no := range []string{"vendor/lib/obj.o", "vendor/junk.txt", "vendor/lib/sub/deep.c"} {
		if has(files, no) {
			t.Errorf("%q must not be listed", no)
		}
	}
	for _, e := range files {
		if e.Root != dir {
			t.Errorf("entry %q is rooted at %q, want the enclosing checkout %q", e.Rel, e.Root, dir)
		}
	}
}

// TestFilesFreshMainSubmodulesArriveClean: two real, initialised
// submodules of the same library — one under a directory the enclosing
// repository ignores, one not. The library tracks a file under a path its
// OWN .gitignore lists, beside an untracked ignored one. Both submodules
// must arrive as they are on the source: the enclosing status, `git
// submodule status` and each submodule's own status all unchanged. (The
// tracked file used to be dropped, in the ignored position because the
// whole submodule was and in the plain one because the library's rule hid
// it; the submodule then reported it deleted.)
func TestFilesFreshMainSubmodulesArriveClean(t *testing.T) {
	base := t.TempDir()
	lib := filepath.Join(base, "lib")
	initRepo(t, lib)
	writeFile(t, filepath.Join(lib, ".gitignore"), "out/\n")
	writeFile(t, filepath.Join(lib, "out", "tracked.txt"), "tracked despite out/\n")
	writeFile(t, filepath.Join(lib, "src.c"), "int x;\n")
	gitCLI(t, lib, "add", "-A")
	gitCLI(t, lib, "add", "-f", "out/tracked.txt")
	gitCLI(t, lib, "commit", "-q", "-m", "library")

	srcHome, dstHome := filepath.Join(base, "home", "alice"), filepath.Join(base, "home", "bob")
	src := filepath.Join(srcHome, "x")
	initRepo(t, src)
	positions := []string{"vendor/lib", "plain/lib"}
	for _, at := range positions {
		gitCLI(t, src, "-c", "protocol.file.allow=always", "submodule", "add", "-q", lib, at)
	}
	writeFile(t, filepath.Join(src, ".gitignore"), "vendor/\n")
	commitAllCLI(t, src, "submodules, one under an ignored directory")
	for _, at := range positions {
		writeFile(t, filepath.Join(src, filepath.FromSlash(at), "out", "junk.o"), "untracked, ignored by the library\n")
	}
	if st := porcelain(t, src); st != nil {
		t.Fatalf("fixture is not clean: %v", st)
	}

	info, err := Inspect(src)
	if err != nil {
		t.Fatal(err)
	}
	pm := session.NewPathMap(session.Mapping{From: srcHome, To: dstHome})
	p, err := PlanTransfer(info, &DestState{}, pm)
	if err != nil {
		t.Fatal(err)
	}
	files, err := Files(p, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range positions {
		if !has(files, at+"/out/tracked.txt") || !has(files, at+"/src.c") {
			t.Errorf("%s: tracked submodule files missing from the listing", at)
		}
		if has(files, at+"/out/junk.o") {
			t.Errorf("%s/out/junk.o is untracked and ignored by the library; it must not be listed", at)
		}
	}
	replayFiles(t, files, pm)
	if err := Attach(context.Background(), p, "", nil); err != nil {
		t.Fatal(err)
	}
	dst := p.DstMain
	if diff := cmp.Diff(porcelain(t, src), porcelain(t, dst)); diff != "" {
		t.Errorf("enclosing status (-src +dst):\n%s", diff)
	}
	if diff := cmp.Diff(gitCLI(t, src, "submodule", "status"), gitCLI(t, dst, "submodule", "status")); diff != "" {
		t.Errorf("git submodule status (-src +dst):\n%s", diff)
	}
	for _, at := range positions {
		if st := porcelain(t, filepath.Join(dst, filepath.FromSlash(at))); st != nil {
			t.Errorf("submodule %s is not clean on the destination: %v", at, st)
		}
	}
}
