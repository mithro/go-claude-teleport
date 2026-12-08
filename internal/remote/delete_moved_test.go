package remote

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mithro/go-claude-teleport/internal/job"
	"github.com/mithro/go-claude-teleport/internal/session"
	"github.com/mithro/go-claude-teleport/internal/transfer"
)

// A job installed session files into ~/.claude; they were then moved into
// a profile and the job followed them (`continue`). The manifest now names
// them in the profile, the record of what the job installed names them in
// ~/.claude. DeleteInstalled with the move removes them where they are —
// and nothing the job did not install, nothing changed since, nothing it
// was not asked for.
func TestLocalDeleteInstalledFollowsAMovedSession(t *testing.T) {
	ctx := context.Background()
	p := testPaths(t)
	l := NewLocal(p, "x", LocalOptions{ProcRoot: "/proc"})
	pcb := filepath.Join(p.Home, ".claude-pcb")
	if err := os.MkdirAll(pcb, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pcb, ".claude.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const proj = "-home-alice-proj"
	oldDir := filepath.Join(p.ConfigDir, "projects", proj)
	newDir := filepath.Join(pcb, "projects", proj)
	sha := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
	names := []string{"moved", "unnamed", "changed", "left"}
	// No directory entry: the directories are made by placing the files,
	// which records them as this job's own.
	var entries []transfer.Entry
	staging := job.StagingDir(p.DataDir, sid)
	if err := os.MkdirAll(staging, 0o700); err != nil {
		t.Fatal(err)
	}
	for i, n := range names {
		content := n + "\n"
		entries = append(entries, transfer.Entry{ID: i + 1, Category: session.CatSession, Dst: filepath.Join(oldDir, n+".jsonl"), Size: int64(len(content)), Mode: 0o600, SHA256: sha(content)})
		if err := os.WriteFile(transfer.StagedPath(staging, i+1), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	m := &transfer.Manifest{Version: 1, JobID: sid, SessionID: sid, Entries: entries}
	if _, err := l.Install(ctx, m, sid); err != nil {
		t.Fatal(err)
	}

	// The move, by hand: three of the four files go to the profile.
	if err := os.MkdirAll(newDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"moved", "unnamed", "changed"} {
		if err := os.Rename(filepath.Join(oldDir, n+".jsonl"), filepath.Join(newDir, n+".jsonl")); err != nil {
			t.Fatal(err)
		}
	}
	// One of them has been written to since.
	if err := os.WriteFile(filepath.Join(newDir, "changed.jsonl"), []byte("changed\nand more\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// And the profile holds a file the job never installed anywhere, which
	// a manifest (it comes from the other host) names all the same.
	stranger := filepath.Join(newDir, "stranger.jsonl")
	if err := os.WriteFile(stranger, []byte("moved\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// What `continue` does to the manifest: session entries are re-pointed.
	swap := session.NewPathMap(session.Mapping{From: p.ConfigDir, To: pcb})
	now := &transfer.Manifest{Version: 1, JobID: sid, SessionID: sid}
	for _, e := range m.Entries {
		e.Dst = swap.ApplyPath(e.Dst)
		now.Entries = append(now.Entries, e)
	}
	now.Entries = append(now.Entries, transfer.Entry{ID: 9, Category: session.CatSession, Dst: stranger, Size: 6, Mode: 0o600, SHA256: sha("moved\n")})
	ids := []int{1, 3, 4, 9} // not 2 ("unnamed")
	moved := &transfer.Moved{From: p.ConfigDir, To: pcb}
	exists := func(path string) bool { _, err := os.Lstat(path); return err == nil }

	// The endpoint is still rooted at ~/.claude: a move to somewhere it is
	// not working in is refused outright.
	if got, err := l.DeleteInstalled(ctx, now, ids, moved); err == nil || !transfer.IsRefusal(err) || len(got) != 0 {
		t.Fatalf("an endpoint rooted elsewhere must refuse: %v %v", got, err)
	}
	if err := l.UseConfigDir(ctx, pcb); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []*transfer.Moved{{From: "rel/dir", To: pcb}, {From: pcb, To: pcb}, {From: p.ConfigDir + "/", To: pcb}, {From: p.ConfigDir, To: filepath.Join(p.Home, ".claude-other")}} {
		if got, err := l.DeleteInstalled(ctx, now, ids, bad); err == nil || !transfer.IsRefusal(err) || len(got) != 0 {
			t.Errorf("%+v must be refused: %v %v", *bad, got, err)
		}
	}
	// Without the move nothing in the profile is this job's to delete.
	if got, err := l.DeleteInstalled(ctx, now, ids, nil); err != nil || len(got) != 0 {
		t.Fatalf("without the move: %v %v", got, err)
	}
	if !exists(filepath.Join(newDir, "moved.jsonl")) || !exists(filepath.Join(oldDir, "left.jsonl")) {
		t.Fatal("the refused and move-less calls must not have removed anything")
	}

	// The real one goes over the wire, as abandon's does: the move is an
	// argument of the delete-installed op.
	deleted, err := pipeClient(t, l).DeleteInstalled(ctx, now, ids, moved)
	if err != nil {
		t.Fatal(err)
	}
	reported := map[string]bool{}
	for _, d := range deleted {
		reported[d] = true
	}
	for path, wantGone := range map[string]bool{
		filepath.Join(newDir, "moved.jsonl"):   true,  // installed, moved, unchanged
		filepath.Join(newDir, "unnamed.jsonl"): false, // not among the ids
		filepath.Join(newDir, "changed.jsonl"): false, // changed since it was installed
		stranger:                               false, // never installed by this job
		filepath.Join(oldDir, "left.jsonl"):    true,  // still where the job wrote it
		oldDir:                                 true,  // made by the job, empty now
		newDir:                                 false, // made by whoever moved the files
		filepath.Join(pcb, ".claude.json"):     false,
	} {
		if exists(path) == wantGone {
			t.Errorf("%s: gone = %v, want %v", path, !exists(path), wantGone)
		}
		if reported[path] != wantGone {
			t.Errorf("%s: reported deleted = %v, want %v\n%s", path, reported[path], wantGone, strings.Join(deleted, "\n"))
		}
	}
	// Idempotent: a second run finds nothing more.
	if again, err := l.DeleteInstalled(ctx, now, ids, moved); err != nil || len(again) != 0 {
		t.Errorf("second run: %v %v", again, err)
	}
}
