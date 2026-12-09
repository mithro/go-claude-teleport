package transfer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mithro/go-claude-teleport/internal/job"
	"github.com/mithro/go-claude-teleport/internal/session"
)

// mkGitDirLike makes dir hold objects/ and refs/ and, unless head is nil,
// a HEAD made by head.
func mkGitDirLike(t *testing.T, dir string, head func(path string)) {
	t.Helper()
	for _, d := range []string{"objects", "refs"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if head != nil {
		head(filepath.Join(dir, "HEAD"))
	}
}

// A directory is a git directory on disk only when its HEAD is one git
// would accept: a symbolic ref or an object id. A HEAD file with other
// content beside empty objects/ and refs/ directories does not make every
// file below it unreplaceable.
func TestAGitDirectoryOnDiskNeedsAValidHEAD(t *testing.T) {
	content := func(s string) func(string) {
		return func(p string) {
			if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, tc := range map[string]struct {
		head func(string)
		want bool
	}{
		"symbolic ref":           {content("ref: refs/heads/main\n"), true},
		"symbolic ref, no space": {content("ref:refs/heads/main"), true},
		// git skips any whitespace after "ref:" (isspace), and reads an
		// object id from the start of the file without looking past it.
		"ref, space and tab":       {content("ref: \trefs/heads/x\n"), true},
		"ref, newline before refs": {content("ref:\nrefs/heads/main\n"), true},
		"ref, CR LF tab space":     {content("ref:\r\n\t refs/heads/main"), true},
		"ref, VT (not git space)":  {content("ref:\vrefs/heads/main"), false},
		"ref, FF (not git space)":  {content("ref:\frefs/heads/main"), false},
		"sha-1 id":                 {content(strings.Repeat("ab", 20) + "\n"), true},
		"sha-1 id, no newline":     {content(strings.Repeat("ab", 20)), true},
		"sha-256 id":               {content(strings.Repeat("0f", 32) + "\n"), true},
		"sha-256 id, no newline":   {content(strings.Repeat("0f", 32)), true},
		"hex id then more":         {content(strings.Repeat("ab", 20) + "x\n"), true},
		"symlink into refs":        {func(p string) { os.Symlink("refs/heads/main", p) }, true},
		"text":                     {content("hello\n"), false},
		"ref outside refs/":        {content("ref: HEAD\n"), false},
		"empty":                    {content(""), false},
		"short hex":                {content("abcdef\n"), false},
		"39 hex":                   {content(strings.Repeat("a", 39) + "\n"), false},
		"space before ref":         {content(" ref: refs/heads/main\n"), false},
		"HEAD is a directory":      {func(p string) { os.MkdirAll(p, 0o755) }, false},
		"symlink outside refs":     {func(p string) { os.Symlink("../elsewhere", p) }, false},
		"no HEAD":                  {nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "fixture")
			mkGitDirLike(t, dir, tc.head)
			g := DestGitPaths(&Manifest{Roots: declRoots(root)}, t.TempDir())
			if got := g.InGitDir(filepath.Join(dir, "data.txt")); got != tc.want {
				t.Errorf("InGitDir = %v, want %v", got, tc.want)
			}
		})
	}
}

// git follows a symlink for objects and refs (it asks access(X_OK) of
// them), so one that leads to a directory counts; one that leads nowhere,
// or to a file, does not. Each case checked against git 2.47.
func TestObjectsAndRefsMayBeSymlinksToDirectories(t *testing.T) {
	for name, tc := range map[string]struct {
		link   string // "objects" or "refs": made a symlink, the other a directory
		target string // "dir", "file" or "missing"
		want   bool
	}{
		"objects -> directory": {"objects", "dir", true},
		"refs -> directory":    {"refs", "dir", true},
		"objects -> nothing":   {"objects", "missing", false},
		"refs -> nothing":      {"refs", "missing", false},
		"objects -> file":      {"objects", "file", false},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "fixture")
			store := filepath.Join(root, "store")
			for _, d := range []string{dir, store} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			writeFile(t, filepath.Join(dir, "HEAD"), "ref: refs/heads/main\n")
			other := map[string]string{"objects": "refs", "refs": "objects"}[tc.link]
			if err := os.Mkdir(filepath.Join(dir, other), 0o755); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(store, tc.link)
			switch tc.target {
			case "dir":
				if err := os.Mkdir(target, 0o755); err != nil {
					t.Fatal(err)
				}
			case "file":
				writeFile(t, target, "not a directory")
			}
			if err := os.Symlink(target, filepath.Join(dir, tc.link)); err != nil {
				t.Fatal(err)
			}
			g := DestGitPaths(&Manifest{Roots: declRoots(root)}, t.TempDir())
			if got := g.InGitDir(filepath.Join(dir, "data.txt")); got != tc.want {
				t.Errorf("InGitDir = %v, want %v", got, tc.want)
			}
		})
	}
}

// Only directories below the entry's declared root are asked about on
// disk: the root itself, and what holds it, are not part of the transfer.
func TestTheDiskIsAskedOnlyBelowTheRoot(t *testing.T) {
	above := t.TempDir()
	root := filepath.Join(above, "proj")
	valid := func(p string) { os.WriteFile(p, []byte("ref: refs/heads/main\n"), 0o644) }
	mkGitDirLike(t, above, valid)
	mkGitDirLike(t, root, valid)
	mkGitDirLike(t, filepath.Join(root, "sub"), valid)
	g := DestGitPaths(&Manifest{Roots: declRoots(root)}, t.TempDir())
	for path, want := range map[string]bool{
		filepath.Join(root, "a.go"):        false,
		filepath.Join(root, "src", "b.go"): false,
		filepath.Join(root, "sub", "x"):    true,
	} {
		if got := g.InGitDir(path); got != want {
			t.Errorf("InGitDir(%s) = %v, want %v", path, got, want)
		}
	}
}

// Diff only reads, so it keeps every answer; Install keeps only a "yes",
// since a directory it is filling may become a git directory meanwhile.
func TestDiffKeepsEveryAnswerInstallOnlyYes(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "r.git")
	file := filepath.Join(dir, "refs", "heads", "main")
	for _, keepNo := range []bool{true, false} {
		os.RemoveAll(dir)
		g := DestGitPaths(&Manifest{Roots: declRoots(root)}, t.TempDir())
		g.keepNo = keepNo
		if g.InGitDir(file) {
			t.Fatal("a missing directory is a git directory")
		}
		mkGitDirLike(t, dir, func(p string) { os.WriteFile(p, []byte("ref: refs/heads/main\n"), 0o644) })
		if got := g.InGitDir(file); got == keepNo {
			t.Errorf("keepNo %v: after the directory became a git directory InGitDir = %v", keepNo, got)
		}
	}
}

// The reviewer's case: fixture/HEAD and fixture/data.txt installed by this
// job, then empty fixture/objects and fixture/refs made on the destination.
// With a HEAD git would not accept, data.txt is still an ordinary file the
// source's newer copy may replace; with one it would, the destination says
// why it keeps it, and Install's refusal says so, not "pass --force".
func TestAFileBesideAHEADIsReplaceableUnlessTheDirectoryIsARepository(t *testing.T) {
	for name, tc := range map[string]struct {
		head string
		want Status
	}{
		"not a repository": {"a fixture, not a ref\n", UpdateCandidate},
		"a repository":     {"ref: refs/heads/main\n", PresentDifferentInGitDir},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			h := &updateHost{p: hostPaths(home), jobID: "99999999-9999-4999-8999-999999999999", root: filepath.Join(home, "github", "proj")}
			h.staging = job.StagingDir(h.p.DataDir, h.jobID)
			dir := filepath.Join(h.root, "fixture")
			mk := func(data string) *Manifest {
				m := &Manifest{Version: 1, JobID: h.jobID, SessionID: sid, Roots: declRoots(h.root), Attempt: "attempt-1"}
				for id, f := range []struct{ name, content string }{{"HEAD", tc.head}, {"data.txt", data}} {
					m.Entries = append(m.Entries, Entry{ID: id, Category: session.CatRepo, Dst: filepath.Join(dir, f.name), Size: int64(len(f.content)), Mode: 0o644, SHA256: sha(f.content)})
				}
				return m
			}
			m := mk("v1")
			writeFile(t, StagedPath(h.staging, 0), tc.head)
			writeFile(t, StagedPath(h.staging, 1), "v1")
			if _, err := Install(context.Background(), m, h.diff(t, m), h.staging, h.p, InstallExtras{}); err != nil {
				t.Fatal(err)
			}
			mkGitDirLike(t, dir, nil)
			m = mk("v2")
			st := h.diff(t, m)
			if st[1] != tc.want {
				t.Fatalf("data.txt status = %s, want %s", st[1], tc.want)
			}
			if tc.want != PresentDifferentInGitDir {
				return
			}
			if b := Blocking(m, st, true); len(b) != 1 || b[0].ID != 1 {
				t.Errorf("Blocking with --force = %v, want data.txt", b)
			}
			_, err := Install(context.Background(), m, st, h.staging, h.p, InstallExtras{Force: true})
			if err == nil || !strings.Contains(err.Error(), "git directory") || strings.Contains(err.Error(), "--force") {
				t.Errorf("Install: %v, want a refusal that names the git directory and not --force", err)
			}
			if got := mustRead(t, filepath.Join(dir, "data.txt")); got != "v1" {
				t.Errorf("data.txt = %q, want it kept", got)
			}
		})
	}
}
