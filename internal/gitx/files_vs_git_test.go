package gitx

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/mithro/go-claude-teleport/internal/session"
)

// gitListing is what git itself says belongs to the checkout at dir: every
// tracked path that exists on disk (ls-files -c) plus every untracked path
// that no ignore rule hides (ls-files -o --exclude-standard). -z keeps
// names with spaces and non-ASCII bytes exactly as they are.
func gitListing(t *testing.T, dir string) []string {
	t.Helper()
	set := map[string]bool{}
	for _, name := range strings.Split(gitCLI(t, dir, "ls-files", "-c", "-z"), "\x00") {
		if name == "" {
			continue
		}
		// A tracked file deleted from disk has nothing to send.
		if _, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(name))); err == nil {
			set[name] = true
		}
	}
	for _, name := range strings.Split(gitCLI(t, dir, "ls-files", "-o", "--exclude-standard", "-z"), "\x00") {
		if name != "" {
			set[name] = true
		}
	}
	var out []string
	for name := range set {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// gitAgreementFixture fills the checkout at dir with every shape the ignore
// handling has to get right, and commits the tracked ones.
func gitAgreementFixture(t *testing.T, dir string) {
	t.Helper()
	symlink := func(target, rel string) {
		t.Helper()
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
	}
	write := func(rel string) { t.Helper(); writeFile(t, filepath.Join(dir, filepath.FromSlash(rel)), rel+"\n") }

	// Rooted, glob, directory and negated patterns; a pattern with a space;
	// and a nested .gitignore whose rule applies below sub/ only.
	writeFile(t, filepath.Join(dir, ".gitignore"), "/rooted.txt\n*.log\nbuild/\nlogs/*\n!logs/keep.me\ndir with space/ignored *\n")
	writeFile(t, filepath.Join(dir, "sub", ".gitignore"), "*.tmp\n")

	// Tracked the ordinary way, including names with spaces and non-ASCII.
	for _, rel := range []string{"a.txt", "sub/b.txt", "dir with space/file one.txt", "ünï/çödé.txt", "skip.txt", "skipgone.txt", "assume.txt", "deleted.txt"} {
		write(rel)
	}
	symlink("a.txt", "link")
	gitCLI(t, dir, "add", "-A")
	// Tracked DESPITE an ignore rule: force-added, deep under an ignored
	// directory, as a file and as a symlink, and by an ignored glob.
	write("build/a/b/forced.txt")
	symlink("a/b/forced.txt", "build/link")
	write("forced.log")
	gitCLI(t, dir, "add", "-f", "build/a/b/forced.txt", "build/link", "forced.log")
	gitCLI(t, dir, "commit", "-q", "-m", "fixture")

	// Index flags that make git stop looking at the working file. The file
	// is tracked either way and must travel when it is on disk.
	gitCLI(t, dir, "update-index", "--skip-worktree", "skip.txt", "skipgone.txt")
	gitCLI(t, dir, "update-index", "--assume-unchanged", "assume.txt")
	writeFile(t, filepath.Join(dir, "assume.txt"), "changed behind git's back\n")
	for _, rel := range []string{"skipgone.txt", "deleted.txt"} {
		if err := os.Remove(filepath.Join(dir, rel)); err != nil {
			t.Fatal(err)
		}
	}

	// Untracked and NOT ignored: these travel. sub/rooted.txt is not
	// covered by the rooted "/rooted.txt"; logs/keep.me is re-included.
	for _, rel := range []string{"new.txt", "sub/new.txt", "sub/rooted.txt", "ünï/nëw.txt", "logs/keep.me", "t.tmp"} {
		write(rel)
	}
	// Untracked and ignored: these do not, including the ones that sit
	// beside tracked files inside an ignored directory.
	for _, rel := range []string{"rooted.txt", "x.log", "sub/x.log", "sub/t.tmp", "build/out.o", "build/a/b/junk", "logs/a.out", "dir with space/ignored one", "ünï/ïgnored.log"} {
		write(rel)
	}
}

// filesListing is the non-directory entries Files lists for one category,
// without the checkout's own .git (a directory tree for the main checkout,
// a file for a linked worktree): git lists neither.
func filesListing(files []session.FileEntry, cat session.Category) []string {
	var out []string
	for _, e := range files {
		if e.Category != cat || e.Mode.IsDir() || e.Rel == ".git" || strings.HasPrefix(e.Rel, ".git/") {
			continue
		}
		out = append(out, e.Rel)
	}
	sort.Strings(out)
	return out
}

// TestFilesAgreesWithGit pins the whole of the ignore handling against the
// one authority on it: without --include-ignored, a fresh-main listing is
// exactly the files git considers part of the checkout — tracked files
// that exist, plus untracked files no rule hides — for a main checkout and
// for a linked worktree (whose index is a different file).
func TestFilesAgreesWithGit(t *testing.T) {
	for _, linked := range []bool{false, true} {
		name, cat := "main checkout", session.CatRepo
		if linked {
			name, cat = "linked worktree", session.CatWorktree
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			initRepo(t, dir)
			checkout := dir
			if linked {
				checkout = addWorktree(t, dir, "feat")
			}
			gitAgreementFixture(t, checkout)

			info, err := Inspect(checkout)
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
			want := gitListing(t, checkout)
			if len(want) != 19 {
				t.Fatalf("git lists %d paths for the fixture, want 19: %v", len(want), want)
			}
			if diff := cmp.Diff(want, filesListing(files, cat)); diff != "" {
				t.Errorf("Files disagrees with git (-git +Files):\n%s", diff)
			}
			// Spot checks, so a fixture that stopped exercising a case is
			// noticed rather than trivially agreeing.
			for _, must := range []string{"build/a/b/forced.txt", "build/link", "forced.log", "skip.txt", "assume.txt", "logs/keep.me", "ünï/çödé.txt", "dir with space/file one.txt", "sub/rooted.txt", "t.tmp"} {
				if !has(files, must) {
					t.Errorf("%q is not listed", must)
				}
			}
			for _, never := range []string{"build/out.o", "build/a/b/junk", "x.log", "sub/t.tmp", "rooted.txt", "logs/a.out", "deleted.txt", "skipgone.txt", "dir with space/ignored one", "ünï/ïgnored.log"} {
				for _, e := range files {
					if e.Category == cat && e.Rel == never {
						t.Errorf("%q must not be listed", never)
					}
				}
			}
		})
	}
}
