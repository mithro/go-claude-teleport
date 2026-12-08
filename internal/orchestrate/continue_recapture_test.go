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

// suspendInPane leaves the session suspended in a pane of h's tmux: a
// placeholder for it in the foreground, as a teleport's source usually is.
func suspendInPane(t *testing.T, h *host, cwd, configDir string) {
	t.Helper()
	ctx := context.Background()
	refLine, err := h.tmux.Run(ctx, `new-session -d -s "work" -n "claude" -c "`+cwd+`" -P -F "#{pane_id}	#{window_id}	#{session_name}"`)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(refLine[0], "\t")
	cmd := ` claude-teleport placeholder --resume ` + sid
	if configDir != "" {
		cmd += ` --config-dir ` + configDir
	}
	if _, err := h.tmux.Run(ctx, `send-keys -t "`+parts[0]+`" "`+cmd+`" Enter`); err != nil {
		t.Fatal(err)
	}
	waitPlaceholderForeground(t, h, &session.TmuxRef{SocketPath: h.tmux.socket, Session: "work", WindowID: parts[1], PaneID: parts[0]})
}

// Issue #37 with the source in a tmux pane, which is the usual case: the
// capture step then runs again on `continue` and rebuilds the manifest
// from the path map. The transcript mentions a file under the config dir
// (tool results, plans and memory all live there), so its content depends
// on which destination config dir it was rewritten for. The copy that was
// moved holds the bytes written for the directory first planned; a
// manifest rebuilt for the new directory would call it diverged and
// install would refuse, which is the very failure the issue reports.
func TestContinueAfterAMoveWhenTheSourcePaneIsCapturedAgain(t *testing.T) {
	src := newHost(t, "laptop.example", "alice", newFakeTmux())
	dst := newHost(t, "big-storage.example", "bob", newFakeTmux())
	srcWork := addProfile(t, src, "work")
	dstPcb := addProfile(t, dst, "pcb")
	cwd := filepath.Join(src.paths.Home, "proj")
	seedSessionIn(t, srcWork, cwd)
	tr := filepath.Join(srcWork.ProjectDir(cwd), sid+".jsonl")
	f, err := os.OpenFile(tr, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	line := `{"type":"user","cwd":"` + cwd + `","sessionId":"` + sid + `","timestamp":"2026-01-02T00:00:00Z","message":{"role":"user","content":"output saved to ` + srcWork.ConfigDir + `/projects/x/tool-results/a.txt"}}` + "\n"
	if _, err := f.WriteString(line); err != nil {
		t.Fatal(err)
	}
	f.Close()
	suspendInPane(t, src, cwd, srcWork.ConfigDir)

	o := baseOptions()
	o.Selector = session.Selector{TmuxSess: "work", TmuxWindow: "claude"}
	o.State = "idle"
	p, j := teleport(t, o, src, dst)
	if j.Outcome != "success" || p.Options.DestConfigDir != dst.paths.ConfigDir {
		t.Fatalf("outcome %q into %q", j.Outcome, p.Options.DestConfigDir)
	}
	// Moved byte for byte, as claude-profile migrate --move does.
	entries, err := os.ReadDir(dst.paths.ConfigDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if err := os.Rename(filepath.Join(dst.paths.ConfigDir, e.Name()), filepath.Join(dstPcb.ConfigDir, e.Name())); err != nil {
			t.Fatal(err)
		}
	}
	moved := transcriptsUnder(t, dstPcb.ConfigDir)
	if len(moved) != 1 {
		t.Fatalf("fixture: moved transcripts %v", moved)
	}
	before, _ := os.ReadFile(moved[0])

	p, j, err = rerun(t, o, src, dst)
	if err != nil || j.Outcome != "success" {
		t.Fatalf("continue: %v (outcome %q, capture: %q, install: %q)", err, j.Outcome, j.Step("capture").Error, j.Step("install").Error)
	}
	if j.Step("capture").Attempts < 2 {
		t.Fatalf("fixture: the capture step did not run again (attempts %d), so this test proves nothing", j.Step("capture").Attempts)
	}
	if got := transcriptsUnder(t, dst.paths.ConfigDir); len(got) != 0 {
		t.Errorf("continue installed a duplicate into ~/.claude: %v", got)
	}
	after, _ := os.ReadFile(moved[0])
	if string(before) != string(after) {
		t.Errorf("the moved transcript was rewritten")
	}
	// Placement followed the session; the content map did not change.
	if p.DestMovedFrom != dst.paths.ConfigDir || p.Options.DestConfigDir != dstPcb.ConfigDir {
		t.Errorf("moved from %q, now %q", p.DestMovedFrom, p.Options.DestConfigDir)
	}
	m, err := transfer.Load(p.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range m.Entries {
		if strings.HasPrefix(e.Dst, dst.paths.ConfigDir+string(filepath.Separator)) {
			t.Errorf("rebuilt manifest entry points into ~/.claude: %s", e.Dst)
		}
	}
}

// The same when no mapping names the config dir at all (the same absolute
// directory on both hosts): there is nothing in the path map to re-point,
// so placement has to be its own step.
func TestPlaceMovedNeedsNoConfigDirMapping(t *testing.T) {
	mp := filepath.Join(t.TempDir(), "manifest.json")
	entry := transfer.Entry{ID: 0, Src: "/home/u/.claude-a/projects/p/x.jsonl", Dst: "/home/u/.claude-a/projects/p/x.jsonl", Category: session.CatSession}
	if err := (&transfer.Manifest{Version: 1, Entries: []transfer.Entry{entry}}).Save(mp); err != nil {
		t.Fatal(err)
	}
	p := &Plan{ManifestPath: mp, PathMap: session.NewPathMap(session.Mapping{From: "/home/u/x", To: "/home/u/y"})}
	p.Options.DestConfigDir = "/home/u/.claude-a"
	if err := p.retargetDest("/home/u/.claude-a", "/home/u/.claude-b"); err != nil {
		t.Fatal(err)
	}
	if len(p.PathMap) != 1 || p.PathMap[0].To != "/home/u/y" {
		t.Errorf("the content path map must not change: %v", p.PathMap)
	}
	saved, _ := transfer.Load(mp)
	if saved.Entries[0].Dst != "/home/u/.claude-b/projects/p/x.jsonl" {
		t.Errorf("stored manifest: %s", saved.Entries[0].Dst)
	}
	// What a re-capture builds: placed by the path map, then moved.
	// A repository that sits INSIDE the old config dir is not session
	// content: the move did not take it, so it stays.
	rebuilt := &transfer.Manifest{Entries: []transfer.Entry{entry, {ID: 1, Dst: "/home/u/.claude-ab/keep"}, {ID: 2, Dst: "/home/u/.claude-a/skills/repo/f", Category: session.CatRepo}}}
	p.placeMoved(rebuilt)
	got := []string{rebuilt.Entries[0].Dst, rebuilt.Entries[1].Dst, rebuilt.Entries[2].Dst}
	want := []string{"/home/u/.claude-b/projects/p/x.jsonl", "/home/u/.claude-ab/keep", "/home/u/.claude-a/skills/repo/f"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("placed %v, want %v", got, want)
	}
	// Moved a second time, then back where it was planned.
	if err := p.retargetDest("/home/u/.claude-b", "/home/u/.claude-c"); err != nil || p.DestMovedFrom != "/home/u/.claude-a" {
		t.Errorf("second move: from %q, %v", p.DestMovedFrom, err)
	}
	if err := p.retargetDest("/home/u/.claude-c", "/home/u/.claude-a"); err != nil || p.DestMovedFrom != "" {
		t.Errorf("moved back: from %q, %v", p.DestMovedFrom, err)
	}
}

// The destination, not the driver, knows that two of its config dirs are
// one directory: a session found in ~/.claude is in ~/.claude-work too
// when the first is a symlink to the second.
func TestHoldsComparesRealDirectories(t *testing.T) {
	known := []session.Profile{
		{Name: "default", Dir: "/h/.claude", Real: "/h/.claude-work"},
		{Name: "work", Dir: "/h/.claude-work", Real: "/h/.claude-work"},
		{Name: "pcb", Dir: "/h/.claude-pcb", Real: "/h/.claude-pcb"},
	}
	located := known[:1]
	if !holds(located, "/h/.claude-work", known) || !holds(located, "/h/.claude/", known) {
		t.Error("the symlinked name and its target are the same directory")
	}
	if holds(located, "/h/.claude-pcb", known) || holds(located, "/h/.claude-unknown", known) {
		t.Error("another directory is not")
	}
	// A host that reports no real paths: names only.
	old := []session.Profile{{Name: "default", Dir: "/h/.claude"}, {Name: "work", Dir: "/h/.claude-work"}}
	if !holds(old[:1], "/h/.claude", old) || holds(old[:1], "/h/.claude-work", old) {
		t.Error("without real paths the directories compare by name")
	}
}

// A repository file this job installed and the SOURCE has changed since
// (it was thawed after a failed start and work went on) is not "settled":
// the destination must never be left holding the old content with the
// install step reported done.
func TestContinueNeverHidesASourceSideChangeAsSettled(t *testing.T) {
	src := newHost(t, "laptop.example", "alice", newFakeTmux())
	dst := newHostEnv(t, "big-storage.example", "bob", newFakeTmux(), "FAKECLAUDE_TRUST_PROMPT=1")
	cwd := filepath.Join(src.paths.Home, "proj")
	makeRepo(t, cwd)
	if err := os.WriteFile(filepath.Join(cwd, "scratch.txt"), []byte("v1 from source\n"), 0o644); err != nil {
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
	dstFile := filepath.Join(dst.paths.Home, "proj", "scratch.txt")
	if got := readFile(t, dstFile); got != "v1 from source\n" {
		t.Fatalf("fixture: destination holds %q after the first attempt", got)
	}
	if err := os.WriteFile(filepath.Join(cwd, "scratch.txt"), []byte("v2 NEWER from source\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	j, _ = runJob(t, src.paths.DataDir, src, dst)
	p2, _ := PlanFromJournal(j)
	if len(p2.SettledIDs) != 0 {
		t.Errorf("a source-side change was settled: %v", p2.SettledIDs)
	}
	st := j.Step("install")
	if got := readFile(t, dstFile); got == "v1 from source\n" && st.Status == job.Done {
		t.Errorf("install is reported done and the destination still has the old content")
	}
	if st.Status != job.Done && !strings.Contains(st.Error, "scratch.txt") {
		t.Errorf("the stop must name the file: %q", st.Error)
	}
}
