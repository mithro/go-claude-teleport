package transfer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mithro/go-claude-teleport/internal/session"
)

// movedHost is a destination home with ~/.claude and ~/.claude-pcb, the
// uninstall running in the profile.
func movedHost(t *testing.T) (p session.Paths, from, to string) {
	t.Helper()
	p = hostPaths(filepath.Join(t.TempDir(), "home", "bob"))
	from, to = p.ConfigDir, filepath.Join(p.Home, ".claude-pcb")
	for _, d := range []string{from, to, p.DataDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	p.ConfigDir = to
	return p, from, to
}

func putFile(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	sum, _, err := HashFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sum
}

// What a claimed move may match, one condition at a time: each case has a
// file in the new config dir with exactly the bytes some installed record
// names, and differs from the one that IS deleted in a single respect.
func TestUninstallMovedMatchesOnlyAMovedSessionFile(t *testing.T) {
	rel := filepath.Join("projects", "-p", sid+".jsonl")
	for _, tc := range []struct {
		name     string
		rel      string           // path under the config dirs
		recCat   session.Category // category of the record at the old path
		stillOld bool             // a file is still at the old path
		wantGone bool
	}{
		{"moved session file", rel, session.CatSession, false, true},
		{"the old path still holds a file", rel, session.CatSession, true, false},
		{"the path is not the session's", filepath.Join("projects", "-p", "memory", "notes.md"), session.CatSession, false, false},
		{"the record is a repository file's", rel, session.CatRepo, false, false},
		{"the record is a worktree file's", rel, session.CatWorktree, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, from, to := movedHost(t)
			now := filepath.Join(to, tc.rel)
			sum := putFile(t, now, "content\n")
			if tc.stillOld {
				putFile(t, filepath.Join(from, tc.rel), "content\n")
			}
			rec := installedRecord{Dst: filepath.Join(from, tc.rel), SHA256: sum, Category: tc.recCat, Kind: kindFile}
			if err := saveInstalled(p.DataDir, sid, []installedRecord{rec}); err != nil {
				t.Fatal(err)
			}
			m := &Manifest{Version: 1, JobID: sid, SessionID: sid, Entries: []Entry{
				{ID: 1, Category: session.CatSession, Dst: now, Size: 8, Mode: 0o600, SHA256: sum}}}
			removed, err := UninstallIDsMoved(m, p, []int{1}, &Moved{From: from, To: to})
			if err != nil {
				t.Fatal(err)
			}
			_, statErr := os.Lstat(now)
			if gone := os.IsNotExist(statErr); gone != tc.wantGone {
				t.Fatalf("gone = %v, want %v (removed %v)", gone, tc.wantGone, removed)
			}
			// A record that licensed a removal is spent; one that did not
			// is still there.
			left, err := loadInstalled(p.DataDir, sid)
			if err != nil {
				t.Fatal(err)
			}
			if _, kept := left[rec.Dst]; kept == tc.wantGone {
				t.Errorf("record kept = %v after gone = %v", kept, tc.wantGone)
			}
			// So the same bytes turning up again at that path are not the
			// job's any more.
			putFile(t, now, "content\n")
			if again, err := UninstallIDsMoved(m, p, []int{1}, &Moved{From: from, To: to}); err != nil || len(again) != 0 {
				if tc.wantGone {
					t.Errorf("a spent record licensed a second removal: %v %v", again, err)
				}
			}
			if _, err := os.Lstat(now); err != nil {
				t.Errorf("the file put back must survive: %v", err)
			}
		})
	}
}

// The ordinary uninstall spends its records the same way.
func TestUninstallDropsTheRecordOfWhatItRemoved(t *testing.T) {
	p := hostPaths(filepath.Join(t.TempDir(), "home", "bob"))
	for _, d := range []string{p.ConfigDir, p.DataDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(p.ConfigDir, "projects", "-p", sid+".jsonl")
	sum := putFile(t, path, "content\n")
	if err := saveInstalled(p.DataDir, sid, []installedRecord{{Dst: path, SHA256: sum, Category: session.CatSession, Kind: kindFile}}); err != nil {
		t.Fatal(err)
	}
	m := &Manifest{Version: 1, JobID: sid, SessionID: sid, Entries: []Entry{
		{ID: 1, Category: session.CatSession, Dst: path, Size: 8, Mode: 0o600, SHA256: sum}}}
	if removed, err := Uninstall(m, p); err != nil || len(removed) != 1 {
		t.Fatalf("first: %v %v", removed, err)
	}
	putFile(t, path, "content\n")
	if removed, err := Uninstall(m, p); err != nil || len(removed) != 0 {
		t.Errorf("second: %v %v", removed, err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Errorf("a file that appeared after the job's own was removed is not the job's: %v", err)
	}
}

// Exactly what a move between profiles takes along of what a teleport
// installs; see movedWithSession.
func TestMovedWithSession(t *testing.T) {
	other := "0f0e0d0c-0b0a-4908-8706-050403020100"
	for rel, want := range map[string]bool{
		"projects/-p/" + sid + ".jsonl":                   true,
		"projects/-p/" + sid:                              true,
		"projects/-p/" + sid + "/subagents/agent-1.jsonl": true,
		"file-history/" + sid + "/abc@v1":                 true,
		"tasks/" + sid + "/1.json":                        true,
		"session-env/" + sid + "/env":                     true,
		"todos/" + sid + "-agent-" + sid + ".json":        true,
		"todos/" + sid + "-agent-" + other + ".json":      true,

		"todos/" + sid + ".json":                      false, // not moved by migrate
		"todos/" + other + "-agent-" + sid + ".json":  false, // another session's
		"todos/" + sid + "-agent-x.json/deeper":       false,
		"projects/-p/memory/notes.md":                 false,
		"projects/-p/agent-1.jsonl":                   false, // never installed
		"projects/-p/" + other + ".jsonl":             false,
		"projects/-p/" + other + "/" + sid + ".jsonl": false, // the id deeper in another session's dir
		"projects/-p/" + sid + ".jsonl.bak":           false,
		"projects/" + sid + ".jsonl":                  false,
		"uploads/" + sid + "/f":                       false,
		"debug/" + sid + ".txt":                       false,
		"security_warnings_state_" + sid + ".json":    false,
		sid + ".jsonl":                                false,
		"plugins/" + sid + "/x":                       false,
		"projects/-p/../../tasks/" + sid + "/1.json":  true, // cleaned first
	} {
		if got := movedWithSession(filepath.FromSlash(rel), sid); got != want {
			t.Errorf("%s: %v, want %v", rel, got, want)
		}
	}
	if movedWithSession("projects/-p/.jsonl", "") {
		t.Error("an empty session id matches nothing")
	}
}
