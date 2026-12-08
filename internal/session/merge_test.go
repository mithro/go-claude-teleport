package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// copyFixture copies testdata/config/<rel> into a temp dir and returns the copy's path.
func copyFixture(t *testing.T, rel string) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), filepath.Base(rel))
	mustWrite(t, dst, mustRead(t, filepath.Join("testdata/config", rel)))
	return dst
}

func TestReadIndexEntry(t *testing.T) {
	e, ok, err := ReadIndexEntry(fixtureProject, sidA)
	if err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	want := &IndexEntry{SessionID: string(sidA),
		FullPath:  "/home/alice/.claude/projects/-home-alice-github-example-widget/3f9c2b7e-5a14-4d8e-9b21-7c0e5d6a8f13.jsonl",
		FileMtime: 1756289762750, FirstPrompt: "Add a --verbose flag to the widget CLI", Summary: "Add verbose flag to widget CLI",
		MessageCount: 5, Created: "2026-08-27T10:15:30.123Z", Modified: "2026-08-27T10:16:02.750Z", GitBranch: "feature/teleport",
		ProjectPath: "/home/alice/github/example/widget"}
	if diff := cmp.Diff(want, e); diff != "" {
		t.Fatal(diff)
	}
	if _, ok, err := ReadIndexEntry(fixtureProject, ID("00000000-0000-4000-8000-000000000000")); err != nil || ok {
		t.Fatalf("unknown id: %v %v", ok, err)
	}
	if _, ok, err := ReadIndexEntry(t.TempDir(), sidA); err != nil || ok {
		t.Fatalf("missing index: %v %v", ok, err)
	}
}

func TestMergeIndexEntry(t *testing.T) {
	proj := filepath.Dir(copyFixture(t, "projects/-home-alice-github-example-widget/sessions-index.json"))
	e, _, _ := ReadIndexEntry(proj, sidA)
	e.FullPath = "/home/bob/.claude/projects/-home-bob-w/" + string(sidA) + ".jsonl"
	e.FileMtime = 42
	if err := MergeIndexEntry(proj, *e); err != nil {
		t.Fatal(err)
	}
	got, ok, err := ReadIndexEntry(proj, sidA)
	if err != nil || !ok || got.FullPath != e.FullPath || got.FileMtime != 42 {
		t.Fatalf("%+v %v %v", got, ok, err)
	}
	if other, ok, _ := ReadIndexEntry(proj, sidB); !ok || other.FirstPrompt != "Explain the release process" {
		t.Fatalf("other entry damaged: %+v", other)
	}
	raw := mustRead(t, filepath.Join(proj, "sessions-index.json"))
	if !strings.Contains(raw, `"originalPath": "/home/alice/github/example/widget"`) || !strings.Contains(raw, `"version": 1`) {
		t.Fatalf("top-level fields lost:\n%s", raw)
	}
	if strings.Count(raw, string(sidA)) != 2 { // sessionId + fullPath, once each
		t.Fatalf("entry duplicated:\n%s", raw)
	}
	// creates the file when absent
	fresh := t.TempDir()
	if err := MergeIndexEntry(fresh, *e); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := ReadIndexEntry(fresh, sidA); !ok {
		t.Fatal("entry not written to a fresh index")
	}
}

func TestExtractAndAppendHistory(t *testing.T) {
	lines, err := ExtractHistory("testdata/config/history.jsonl", sidA)
	if err != nil || len(lines) != 2 {
		t.Fatalf("%d %v", len(lines), err)
	}
	if none, err := ExtractHistory(filepath.Join(t.TempDir(), "none"), sidA); err != nil || len(none) != 0 {
		t.Fatalf("missing history: %v %v", none, err)
	}
	dest := filepath.Join(t.TempDir(), "history.jsonl")
	mustWrite(t, dest, `{"display":"unrelated","pastedContents":{},"timestamp":1,"project":"/home/bob/p","sessionId":"00000000-0000-4000-8000-000000000000"}`) // no trailing newline
	added, err := AppendHistory(dest, lines)
	if err != nil || added != 2 {
		t.Fatalf("added %d %v", added, err)
	}
	added, err = AppendHistory(dest, lines)
	if err != nil || added != 0 {
		t.Fatalf("second append must dedupe: %d %v", added, err)
	}
	got := strings.Split(strings.TrimRight(mustRead(t, dest), "\n"), "\n")
	if len(got) != 3 || !strings.HasPrefix(got[0], `{"display":"unrelated"`) || !strings.Contains(got[2], "now run the tests") {
		t.Fatalf("%q", got)
	}
	for _, l := range got {
		if !json.Valid([]byte(l)) {
			t.Fatalf("corrupt line %q", l)
		}
	}
	// absent file is created
	fresh := filepath.Join(t.TempDir(), "h.jsonl")
	if added, err := AppendHistory(fresh, lines); err != nil || added != 2 {
		t.Fatalf("%d %v", added, err)
	}
}

func TestReadProjectEntry(t *testing.T) {
	e, ok, err := ReadProjectEntry("testdata/config/.claude.json", "/home/alice/github/example/widget")
	if err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	if e["hasTrustDialogAccepted"] != true || len(e["allowedTools"].([]any)) != 2 {
		t.Fatalf("%+v", e)
	}
	if _, ok, err := ReadProjectEntry("testdata/config/.claude.json", "/nope"); err != nil || ok {
		t.Fatalf("unknown cwd: %v %v", ok, err)
	}
	if _, ok, err := ReadProjectEntry(filepath.Join(t.TempDir(), "none.json"), "/x"); err != nil || ok {
		t.Fatalf("missing file: %v %v", ok, err)
	}
	if _, _, err := ReadProjectEntry("testdata/config/history.jsonl", "/x"); err == nil {
		t.Fatal("malformed global json must be an error")
	}
}

func TestAddProjectEntry(t *testing.T) {
	g := copyFixture(t, ".claude.json")
	e, _, _ := ReadProjectEntry(g, "/home/alice/github/example/widget")
	added, err := AddProjectEntry(g, "/home/bob/w", e)
	if err != nil || !added {
		t.Fatalf("%v %v", added, err)
	}
	if _, err := os.Stat(g + ".claude-teleport.bak"); err != nil {
		t.Fatal("backup missing")
	}
	added, err = AddProjectEntry(g, "/home/bob/w", e)
	if err != nil || added {
		t.Fatalf("present entry must be a no-op: %v %v", added, err)
	}
	raw := mustRead(t, g)
	for _, w := range []string{`"/home/bob/w"`, `"/home/alice/github/example/widget"`, `"emailAddress": "alice@example.com"`, `"numStartups": 12`, `"lastCost": 0.42`} {
		if !strings.Contains(raw, w) {
			t.Errorf("missing %s in\n%s", w, raw)
		}
	}
	// absent global file: created with just the projects map
	fresh := filepath.Join(t.TempDir(), ".claude.json")
	if added, err := AddProjectEntry(fresh, "/home/bob/w", e); err != nil || !added {
		t.Fatalf("%v %v", added, err)
	}
	if _, err := os.Stat(fresh + ".claude-teleport.bak"); err == nil {
		t.Fatal("no backup should be made when the file did not exist")
	}
}

// TestMergesRefuseDocumentWithTrailingJunk pins a consequence of decodeOne
// being strict about what one JSON document is. A sessions-index.json or
// .claude.json that is a complete object followed by junk starting with
// "}" or "]" used to be read as that object, and the merge then rewrote the
// file without the junk — silently changing a file it did not understand.
// It is now a parse error naming the file, and the file is left exactly as
// it was: no rewrite, no backup, no temp file beside it.
func TestMergesRefuseDocumentWithTrailingJunk(t *testing.T) {
	for _, junk := range []string{"}", "]", "} garbage\n"} {
		// sessions-index.json
		proj := t.TempDir()
		index := filepath.Join(proj, "sessions-index.json")
		indexRaw := `{"version":1,"entries":[],"originalPath":"/home/bob/w"}` + junk
		mustWrite(t, index, indexRaw)
		err := MergeIndexEntry(proj, IndexEntry{SessionID: string(sidA), FullPath: "/home/bob/x.jsonl", ProjectPath: "/home/bob/w"})
		if err == nil || !strings.Contains(err.Error(), index) {
			t.Errorf("MergeIndexEntry with %q after the document: err = %v, want a parse error naming the file", junk, err)
		}
		if _, _, err := ReadIndexEntry(proj, sidA); err == nil {
			t.Errorf("ReadIndexEntry with %q after the document: want an error", junk)
		}
		assertOnlyFile(t, index, indexRaw)

		// .claude.json
		dir := t.TempDir()
		global := filepath.Join(dir, ".claude.json")
		globalRaw := `{"projects":{"/home/bob/other":{"hasTrustDialogAccepted":false}},"numStartups":12}` + junk
		mustWrite(t, global, globalRaw)
		added, err := AddProjectEntry(global, "/home/bob/w", ProjectEntry{"allowedTools": []any{}})
		if err == nil || added || !strings.Contains(err.Error(), global) {
			t.Errorf("AddProjectEntry with %q after the document: added=%v err=%v, want a parse error naming the file", junk, added, err)
		}
		assertOnlyFile(t, global, globalRaw)
		granted, err := GrantProjectTrust(global, "/home/bob/other")
		if err == nil || granted || !strings.Contains(err.Error(), global) {
			t.Errorf("GrantProjectTrust with %q after the document: granted=%v err=%v, want a parse error naming the file", junk, granted, err)
		}
		assertOnlyFile(t, global, globalRaw)
	}
}

// assertOnlyFile checks that path still holds exactly want and that nothing
// else (a backup, a temp file) appeared in its directory.
func assertOnlyFile(t *testing.T, path, want string) {
	t.Helper()
	if got := mustRead(t, path); got != want {
		t.Errorf("%s was modified:\n got  %q\n want %q", path, got, want)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("%s: directory now holds %v, want only the file itself", path, names)
	}
}

// TestTrustAcceptedReadsTheFlag pins the one field of a project entry the
// teleport reads rather than copies: real Claude Code 2.1.259 records the
// first-run trust dialog as projects.<cwd>.hasTrustDialogAccepted.
func TestTrustAcceptedReadsTheFlag(t *testing.T) {
	cases := []struct {
		e    ProjectEntry
		want bool
	}{
		{nil, false},
		{ProjectEntry{}, false},
		{ProjectEntry{"hasTrustDialogAccepted": false}, false},
		{ProjectEntry{"hasTrustDialogAccepted": "true"}, false},
		{ProjectEntry{"hasTrustDialogAccepted": true}, true},
	}
	for _, c := range cases {
		if got := TrustAccepted(c.e); got != c.want {
			t.Errorf("TrustAccepted(%v) = %v, want %v", c.e, got, c.want)
		}
	}
}

// TestGrantProjectTrust is ruling R-P3-TRUST-1 item 1: the destination has
// to be able to grant the trust dialog for a cwd whose project entry it
// may or may not already have — without touching anything else in the
// file, and idempotently (a second call changes nothing).
func TestGrantProjectTrust(t *testing.T) {
	g := copyFixture(t, ".claude.json")
	// absent entry: created carrying nothing but the trust flag
	granted, err := GrantProjectTrust(g, "/home/bob/w")
	if err != nil || !granted {
		t.Fatalf("absent cwd: %v %v", granted, err)
	}
	e, ok, err := ReadProjectEntry(g, "/home/bob/w")
	if err != nil || !ok || !TrustAccepted(e) || len(e) != 1 {
		t.Fatalf("entry = %+v (%v %v)", e, ok, err)
	}
	// already granted: no-op
	if granted, err := GrantProjectTrust(g, "/home/bob/w"); err != nil || granted {
		t.Fatalf("second call: %v %v", granted, err)
	}
	// present but not trusted: only the flag changes, the rest survives
	before := mustRead(t, g)
	if _, err := os.Stat(g + ".claude-teleport.bak"); err != nil {
		t.Fatal("backup missing")
	}
	untrusted := filepath.Join(t.TempDir(), ".claude.json")
	if err := os.WriteFile(untrusted, []byte(`{"projects":{"/home/bob/w":{"hasTrustDialogAccepted":false,"allowedTools":["Bash"]}},"numStartups":12}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if granted, err := GrantProjectTrust(untrusted, "/home/bob/w"); err != nil || !granted {
		t.Fatalf("untrusted cwd: %v %v", granted, err)
	}
	e, _, err = ReadProjectEntry(untrusted, "/home/bob/w")
	if err != nil || !TrustAccepted(e) || len(e["allowedTools"].([]any)) != 1 {
		t.Fatalf("entry = %+v (%v)", e, err)
	}
	if raw := mustRead(t, untrusted); !strings.Contains(raw, `"numStartups": 12`) {
		t.Errorf("the rest of the file must survive:\n%s", raw)
	}
	if before == "" {
		t.Fatal("fixture read back empty")
	}
}
