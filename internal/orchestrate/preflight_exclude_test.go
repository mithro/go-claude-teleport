package orchestrate

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPreflightIgnoredSummaryFollowsExcludes: the plan's "gitignored files
// are NOT transferred: N file(s) ...; pass --include-ignored to send them"
// counts what the flag would add to THIS transfer. Preflight hands the
// --exclude patterns to the source, so a gitignored file that is also
// excluded — which the flag would not send — is not in the figure.
func TestPreflightIgnoredSummaryFollowsExcludes(t *testing.T) {
	src := newHost(t, "laptop.example", "alice", nil)
	dst := newHost(t, "big-storage.example", "bob", nil)
	cwd := filepath.Join(src.paths.Home, "github", "x")
	makeRepo(t, cwd)
	if err := os.WriteFile(filepath.Join(cwd, ".gitignore"), []byte("cache/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitc(t, cwd, "add", ".")
	gitc(t, cwd, "commit", "-q", "-m", "ignore rules")
	if err := os.MkdirAll(filepath.Join(cwd, "cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"keep.bin": "12345", "drop.tmp": "123"} {
		if err := os.WriteFile(filepath.Join(cwd, "cache", name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	seedSession(t, src, cwd)

	for _, c := range []struct {
		excludes []string
		want     string
	}{
		{nil, "gitignored files are NOT transferred: 2 file(s), 8 B (cache/ 8 B); pass --include-ignored to send them"},
		{[]string{"*.tmp"}, "gitignored files are NOT transferred: 1 file(s), 5 B (cache/ 5 B); pass --include-ignored to send them"},
	} {
		o := baseOptions()
		o.State = "idle"
		o.Excludes = c.excludes
		p, err := Preflight(context.Background(), o, src.ep, dst.ep, sid)
		if err != nil {
			t.Fatal(err)
		}
		if rendered := renderOf(p); !strings.Contains(rendered, c.want) {
			t.Errorf("--exclude %q: plan lacks %q:\n%s", c.excludes, c.want, rendered)
		}
	}

	// Everything ignored is excluded: the flag would add nothing, and the
	// plan must not suggest it.
	o := baseOptions()
	o.State = "idle"
	o.Excludes = []string{"cache"}
	p, err := Preflight(context.Background(), o, src.ep, dst.ep, sid)
	if err != nil {
		t.Fatal(err)
	}
	if rendered := renderOf(p); strings.Contains(rendered, "gitignored files") {
		t.Errorf("--exclude cache: the plan still reports gitignored files:\n%s", rendered)
	}
}
