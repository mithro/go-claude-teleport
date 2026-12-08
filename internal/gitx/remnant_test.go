package gitx

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A destination whose .git holds only what an abandon left behind is not a
// repository and not an internal error: DestStateOf refuses, naming what is
// there and what to do.
func TestDestStateOfRefusesTheRemnantsOfARepository(t *testing.T) {
	main := filepath.Join(t.TempDir(), "proj")
	index := filepath.Join(main, ".git", "index")
	if err := os.MkdirAll(filepath.Dir(index), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(index, []byte("left behind"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := DestStateOf(main, main, "main")
	var re *RefuseError
	if !errors.As(err, &re) {
		t.Fatalf("err = %v, want a refusal", err)
	}
	for _, want := range []string{main, index, "not a repository", "move the directory away"} {
		if !strings.Contains(re.Reason, want) {
			t.Errorf("the refusal does not say %q: %s", want, re.Reason)
		}
	}

	// Many files: a few are named, the rest counted.
	for i := 0; i < 20; i++ {
		os.WriteFile(filepath.Join(main, ".git", "f"+string(rune('a'+i))), nil, 0o644)
	}
	_, err = DestStateOf(main, main, "main")
	if !errors.As(err, &re) || !strings.Contains(re.Reason, "and 13 more") {
		t.Errorf("err = %v, want 8 names and 13 more", err)
	}

	// Only empty directories.
	empty := filepath.Join(t.TempDir(), "proj")
	os.MkdirAll(filepath.Join(empty, ".git", "objects"), 0o755)
	_, err = DestStateOf(empty, empty, "main")
	if !errors.As(err, &re) || !strings.Contains(re.Reason, "only directories") {
		t.Errorf("err = %v, want a refusal for a .git of empty directories", err)
	}
}

// RepairedFiles is exactly what the repair of a linked worktree writes.
func TestRepairedFilesAreWhatTheRepairWrites(t *testing.T) {
	main := filepath.Join(t.TempDir(), "proj")
	p := &Plan{Mode: ModeFreshMain, Linked: true, WorktreeName: "feat", DstMain: main, DstWorktree: filepath.Join(main, ".worktrees", "feat")}
	files := RepairedFiles(p)
	if len(files) != 2 {
		t.Fatalf("files = %v", files)
	}
	if err := repairLinkedMetadata(p); err != nil {
		t.Fatal(err)
	}
	for path, want := range files {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Errorf("%s holds %q (%v), want %q", path, got, err, want)
		}
	}
	for name, q := range map[string]*Plan{
		"no plan":    nil,
		"not linked": {Mode: ModeFreshMain, DstMain: main, DstWorktree: main},
		"not a repo": {Mode: ModeNotRepo, Linked: true, DstWorktree: main},
	} {
		if got := RepairedFiles(q); got != nil {
			t.Errorf("%s: %v, want nothing", name, got)
		}
	}
}
