package remote

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mithro/go-claude-teleport/internal/job"
	"github.com/mithro/go-claude-teleport/internal/session"
	"github.com/mithro/go-claude-teleport/internal/transfer"
)

const movedProj = "-home-alice-proj"

func sha256Hex(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

func lexists(path string) bool { _, err := os.Lstat(path); return err == nil }

// movedFixture is a destination with ~/.claude and a profile ~/.claude-pcb,
// on which a job installs session files into ~/.claude for real (so the
// host's own jobs/<id>/installed.json records them).
type movedFixture struct {
	t      *testing.T
	p      session.Paths
	l      *Local
	pcb    string
	from   string // the config dir the job installed into
	repo   string // a repository file the job installed too
	oldDir string // ~/.claude/projects/<proj>
	newDir string // ~/.claude-pcb/projects/<proj>
	m      *transfer.Manifest
}

// newMovedFixture installs rels (paths relative to the project directory,
// content = the path itself) into ~/.claude as session entries 1..n.
func newMovedFixture(t *testing.T, opts LocalOptions, rels ...string) *movedFixture {
	t.Helper()
	return newMovedFixtureIn(t, opts, "", rels...)
}

// newMovedFixtureIn installs into the profile ~/.claude-<name> instead
// ("" is ~/.claude), plus one repository file.
func newMovedFixtureIn(t *testing.T, opts LocalOptions, name string, rels ...string) *movedFixture {
	t.Helper()
	p := testPaths(t)
	from := ""
	if name != "" {
		from = filepath.Join(p.Home, ".claude-"+name)
	}
	return newMovedFixtureAt(t, p, opts, from, rels...)
}

// newMovedFixtureAt installs into the config dir from of the host p ("" is
// p's own), which is made a config dir (a .claude.json) if it is not one.
func newMovedFixtureAt(t *testing.T, p session.Paths, opts LocalOptions, from string, rels ...string) *movedFixture {
	t.Helper()
	if opts.ProcRoot == "" {
		opts.ProcRoot = "/proc"
	}
	f := &movedFixture{t: t, p: p, l: NewLocal(p, "x", opts), pcb: filepath.Join(p.Home, ".claude-pcb")}
	f.from = p.ConfigDir
	if from != "" {
		f.from = from
		if err := os.MkdirAll(f.from, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.from, ".claude.json"), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := f.l.UseConfigDir(context.Background(), f.from); err != nil {
			t.Fatal(err)
		}
	}
	f.oldDir = filepath.Join(f.from, "projects", movedProj)
	f.newDir = filepath.Join(f.pcb, "projects", movedProj)
	if err := os.MkdirAll(f.pcb, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.pcb, ".claude.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	staging := job.StagingDir(p.DataDir, sid)
	if err := os.MkdirAll(staging, 0o700); err != nil {
		t.Fatal(err)
	}
	f.m = &transfer.Manifest{Version: 1, JobID: sid, SessionID: sid}
	for i, rel := range rels {
		f.m.Entries = append(f.m.Entries, transfer.Entry{ID: i + 1, Category: session.CatSession, Dst: filepath.Join(f.oldDir, rel), Size: int64(len(rel)), Mode: 0o600, SHA256: sha256Hex(rel)})
		if err := os.WriteFile(transfer.StagedPath(staging, i+1), []byte(rel), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.repo = filepath.Join(p.Home, "proj", "README.md")
	f.m.Roots = []transfer.Root{{Path: filepath.Dir(f.repo), MayPreExist: true}}
	n := len(rels) + 1
	f.m.Entries = append(f.m.Entries, transfer.Entry{ID: n, Category: session.CatRepo, Dst: f.repo, Size: 4, Mode: 0o644, SHA256: sha256Hex("repo")})
	if err := os.WriteFile(transfer.StagedPath(staging, n), []byte("repo"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.l.Install(context.Background(), f.m, sid); err != nil {
		t.Fatal(err)
	}
	return f
}

// move renames rels from ~/.claude to the profile, as a move by hand does.
func (f *movedFixture) move(rels ...string) {
	f.t.Helper()
	for _, rel := range rels {
		to := filepath.Join(f.newDir, rel)
		if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
			f.t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(f.oldDir, rel), to); err != nil {
			f.t.Fatal(err)
		}
	}
}

// followed is the manifest after `continue` followed the session: every
// session entry re-pointed into the profile.
func (f *movedFixture) followed() *transfer.Manifest {
	swap := session.NewPathMap(session.Mapping{From: f.from, To: f.pcb})
	now := &transfer.Manifest{Version: 1, JobID: sid, SessionID: sid, Roots: f.m.Roots}
	for _, e := range f.m.Entries {
		if e.Category == session.CatSession {
			e.Dst = swap.ApplyPath(e.Dst)
		}
		now.Entries = append(now.Entries, e)
	}
	return now
}

func (f *movedFixture) moved() *transfer.Moved {
	return &transfer.Moved{From: f.from, To: f.pcb}
}

func (f *movedFixture) root() {
	f.t.Helper()
	if err := f.l.UseConfigDir(context.Background(), f.pcb); err != nil {
		f.t.Fatal(err)
	}
}

// A job installed session files into ~/.claude; they were then moved into
// a profile and the job followed them (`continue`). The manifest now names
// them in the profile, the record of what the job installed names them in
// ~/.claude. DeleteInstalled with the move removes them where they are —
// and nothing the job did not install, nothing changed since, nothing it
// was not asked for, nothing that is not the session's own.
func TestLocalDeleteInstalledFollowsAMovedSession(t *testing.T) {
	ctx := context.Background()
	transcript := sid + ".jsonl"
	unnamed, changed, left := sid+"/unnamed.txt", sid+"/changed.txt", sid+"/left.txt"
	shared := "memory/notes.md" // in the project, but not this session's
	f := newMovedFixture(t, LocalOptions{}, transcript, unnamed, changed, left, shared)
	f.move(transcript, unnamed, changed, shared)
	// One of them has been written to since.
	if err := os.WriteFile(filepath.Join(f.newDir, changed), []byte("and more\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// And the profile holds a file of the session that the job never
	// installed anywhere, which a manifest (it comes from the other host)
	// names all the same.
	stranger := filepath.Join(f.newDir, sid, "stranger.txt")
	if err := os.WriteFile(stranger, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}
	now := f.followed()
	now.Entries = append(now.Entries, transfer.Entry{ID: 9, Category: session.CatSession, Dst: stranger, Size: int64(len(transcript)), Mode: 0o600, SHA256: sha256Hex(transcript)})
	ids := []int{1, 3, 4, 5, 9} // not 2 (unnamed)
	moved := f.moved()

	// The endpoint is still rooted at ~/.claude: a move to somewhere it is
	// not working in is refused outright.
	if got, err := f.l.DeleteInstalled(ctx, now, ids, moved); err == nil || len(got) != 0 {
		t.Fatalf("an endpoint rooted elsewhere must refuse: %v %v", got, err)
	}
	f.root()
	for _, bad := range []*transfer.Moved{
		{From: "rel/dir", To: f.pcb},
		{From: f.pcb, To: f.pcb},
		{From: f.p.ConfigDir + "/", To: f.pcb},
		{From: f.p.ConfigDir, To: filepath.Join(f.p.Home, ".claude-other")},
		{From: filepath.Join(f.p.Home, "proj"), To: f.pcb}, // there, and not a config dir
	} {
		if got, err := f.l.DeleteInstalled(ctx, now, ids, bad); err == nil || len(got) != 0 {
			t.Errorf("%+v must be refused: %v %v", *bad, got, err)
		}
	}
	// A directory that does not exist is not refused (a vanished profile
	// must not stop an abandon), and licenses nothing: the job recorded
	// no session file under it. Only session ids are asked for here.
	if got, err := f.l.DeleteInstalled(ctx, now, []int{1, 3, 9}, &transfer.Moved{From: filepath.Join(f.p.Home, ".claude-nope"), To: f.pcb}); err != nil || len(got) != 0 {
		t.Fatalf("a From that never existed: %v %v", got, err)
	}
	// Without the move nothing in the profile is this job's to delete.
	if got, err := f.l.DeleteInstalled(ctx, now, ids, nil); err != nil || len(got) != 0 {
		t.Fatalf("without the move: %v %v", got, err)
	}
	if !lexists(filepath.Join(f.newDir, transcript)) || !lexists(filepath.Join(f.oldDir, left)) {
		t.Fatal("the refused and move-less calls must not have removed anything")
	}

	// The real one goes over the wire, as abandon's does: the move is an
	// argument of the delete-installed op.
	deleted, err := pipeClient(t, f.l).DeleteInstalled(ctx, now, ids, moved)
	if err != nil {
		t.Fatal(err)
	}
	reported := map[string]bool{}
	for _, d := range deleted {
		reported[d] = true
	}
	for path, wantGone := range map[string]bool{
		filepath.Join(f.newDir, transcript):  true,  // installed, moved, unchanged
		filepath.Join(f.newDir, unnamed):     false, // not among the ids
		filepath.Join(f.newDir, changed):     false, // changed since it was installed
		filepath.Join(f.newDir, shared):      false, // its path does not carry the session id
		stranger:                             false, // never installed by this job
		filepath.Join(f.oldDir, left):        true,  // still where the job wrote it
		f.newDir:                             false, // made by whoever moved the files
		filepath.Join(f.pcb, ".claude.json"): false,
	} {
		if lexists(path) == wantGone {
			t.Errorf("%s: gone = %v, want %v", path, !lexists(path), wantGone)
		}
		if reported[path] != wantGone {
			t.Errorf("%s: reported deleted = %v, want %v\n%s", path, reported[path], wantGone, strings.Join(deleted, "\n"))
		}
	}
	// Idempotent: a second run finds nothing more.
	if again, err := f.l.DeleteInstalled(ctx, now, ids, moved); err != nil || len(again) != 0 {
		t.Errorf("second run: %v %v", again, err)
	}
}

// PR #43 review: no move ever happened. The profile holds a file of the
// user's own; the job installed the same bytes at the same relative path
// in ~/.claude, where its copy still is. A driver then claims "moved from
// ~/.claude to the profile". One installed record must not license the
// removal of two files: the job's own copy goes, the user's stays — on
// the first call and on every retry.
func TestLocalDeleteInstalledDoesNotBelieveAMoveThatDidNotHappen(t *testing.T) {
	ctx := context.Background()
	for _, rel := range []string{"memory/notes.md", sid + ".jsonl", sid + "/subagents/a.jsonl"} {
		t.Run(rel, func(t *testing.T) {
			f := newMovedFixture(t, LocalOptions{}, rel)
			users, jobs := filepath.Join(f.newDir, rel), filepath.Join(f.oldDir, rel)
			if err := os.MkdirAll(filepath.Dir(users), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(users, []byte(rel), 0o600); err != nil { // the same bytes
				t.Fatal(err)
			}
			f.root()
			for run := 1; run <= 2; run++ {
				deleted, err := f.l.DeleteInstalled(ctx, f.followed(), []int{1}, f.moved())
				if err != nil {
					t.Fatalf("run %d: %v", run, err)
				}
				if !lexists(users) {
					t.Fatalf("run %d: the user's own file in the profile was deleted although the job's copy never moved (deleted %v)", run, deleted)
				}
				if lexists(jobs) {
					t.Errorf("run %d: the job's own copy must be removed from where it was installed", run)
				}
			}
		})
	}
}

// The directory the files are said to have come from must be one of the
// host's config dirs, checked before anything is looked at; and a Claude
// still running the session there stops the whole deletion.
func TestLocalDeleteInstalledChecksWhereTheMoveCameFrom(t *testing.T) {
	ctx := context.Background()
	transcript := sid + ".jsonl"

	f := newMovedFixture(t, LocalOptions{}, transcript)
	f.move(transcript)
	f.root()
	// Not a config dir: a plain directory under home, such as a repository.
	repo := filepath.Join(f.p.Home, "proj")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	got, err := f.l.DeleteInstalled(ctx, f.followed(), []int{1}, &transfer.Moved{From: repo, To: f.pcb})
	var re *Error
	if !errors.As(err, &re) || re.Code != "refused" || !strings.Contains(re.Message, "is not a Claude config dir") || len(got) != 0 {
		t.Fatalf("a From that is not a config dir: %v %v", got, err)
	}
	if !lexists(filepath.Join(f.newDir, transcript)) {
		t.Fatal("a refused call deleted the transcript")
	}

	// A live registry entry for the session in the OLD config dir.
	live := newMovedFixture(t, LocalOptions{ProcRoot: fakeProcRoot(t, [][4]string{{"5150", "1", "claude", "claude\x00"}})}, transcript, sid+"/left.txt")
	live.move(transcript)
	if err := os.MkdirAll(live.p.SessionsDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	writeRegistry(t, live.p, 5150, "idle", "")
	live.root()
	got, err = live.l.DeleteInstalled(ctx, live.followed(), []int{1, 2}, live.moved())
	if !errors.As(err, &re) || re.Code != "conflict" || !strings.Contains(re.Message, "still running") || len(got) != 0 {
		t.Fatalf("a session running in the old config dir: %v %v", got, err)
	}
	if !lexists(filepath.Join(live.newDir, transcript)) || !lexists(filepath.Join(live.oldDir, sid, "left.txt")) {
		t.Error("nothing may be deleted while the session runs in the old config dir")
	}
}

// The config dir the job installed into is gone altogether — the profile
// was removed or renamed after the session was moved out of it. That must
// not stop an abandon: the moved session files and the repository files
// are removed, on the first call (PR #43 second review; on a retry there
// is nothing left). Both for a profile, which is then no longer one of the
// host's config dirs, and for ~/.claude, which always counts as one.
func TestLocalDeleteInstalledWhenTheOldConfigDirIsGone(t *testing.T) {
	ctx := context.Background()
	transcript, todo := sid+".jsonl", filepath.Join("..", "..", "todos", sid+"-agent-"+sid+".json")
	for _, name := range []string{"old", ""} {
		t.Run("profile "+name, func(t *testing.T) {
			f := newMovedFixtureIn(t, LocalOptions{}, name, transcript, sid+"/left.txt", todo)
			f.move(transcript, todo)
			mine := filepath.Join(f.newDir, sid, "mine.txt")
			if err := os.MkdirAll(filepath.Dir(mine), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(mine, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(f.from); err != nil {
				t.Fatal(err)
			}
			f.root()
			deleted, err := f.l.DeleteInstalled(ctx, f.followed(), []int{1, 2, 3, 4}, f.moved())
			if err != nil {
				t.Fatalf("a vanished config dir must not stop the deletion: %v (deleted %v)", err, deleted)
			}
			for _, gone := range []string{filepath.Join(f.newDir, transcript), filepath.Join(f.newDir, todo), f.repo} {
				if lexists(gone) {
					t.Errorf("%s must be deleted (deleted %v)", gone, deleted)
				}
			}
			if !lexists(mine) {
				t.Error("a file the job did not install was deleted")
			}
			if again, err := f.l.DeleteInstalled(ctx, f.followed(), []int{1, 2, 3, 4}, f.moved()); err != nil || len(again) != 0 {
				t.Errorf("retry: %v %v", again, err)
			}
		})
	}
}

// The config dirs a move may come from are the ones the host's
// claude-profile lists, not the ~/.claude-NAME pattern: an extra profile
// outside it counts, and so does a ~/.claude the tool hides (a job may
// have been installed there by name). Both are checked for a live session
// and cleaned up, as any other config dir is.
func TestLocalDeleteInstalledFromAConfigDirOfTheToolsList(t *testing.T) {
	ctx := context.Background()
	transcript, left := sid+".jsonl", sid+"/left.txt"
	// host is a destination whose claude-profile lists pcb and far (a
	// directory outside ~/.claude-NAME) and hides default.
	host := func(t *testing.T) (session.Paths, string) {
		p := testPaths(t)
		far := filepath.Join(p.Home, "elsewhere", "far")
		pcb := filepath.Join(p.Home, ".claude-pcb")
		for _, d := range []string{far, pcb} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		tool := printing(t, listJSON("far", far, "pcb", pcb))
		p.Profiles = session.NewProfileSource(func() session.ProfileListing {
			return ListProfiles(context.Background(), tool, p.Home, []string{"HOME=" + p.Home, "PATH=/usr/bin:/bin"})
		})
		return p, far
	}
	for _, which := range []string{"extra profile", "hidden default"} {
		t.Run(which, func(t *testing.T) {
			from := func(p session.Paths, far string) string {
				if which == "extra profile" {
					return far
				}
				return "" // p's own ~/.claude
			}
			// A Claude still running the session where it was moved out of.
			p, far := host(t)
			live := newMovedFixtureAt(t, p, LocalOptions{ProcRoot: fakeProcRoot(t, [][4]string{{"5150", "1", "claude", "claude\x00"}})}, from(p, far), transcript, left)
			live.move(transcript)
			old := p.WithConfigDir(live.from)
			if err := os.MkdirAll(old.SessionsDir(), 0o700); err != nil {
				t.Fatal(err)
			}
			writeRegistry(t, old, 5150, "idle", "")
			live.root()
			got, err := live.l.DeleteInstalled(ctx, live.followed(), []int{1, 2}, live.moved())
			var re *Error
			if !errors.As(err, &re) || re.Code != "conflict" || !strings.Contains(re.Message, "still running") || len(got) != 0 {
				t.Fatalf("a session running in %s: %v %v", live.from, got, err)
			}

			// Nothing running: the moved file goes where it is now, and the
			// one left behind where the job wrote it.
			p, far = host(t)
			f := newMovedFixtureAt(t, p, LocalOptions{}, from(p, far), transcript, left)
			f.move(transcript)
			f.root()
			deleted, err := f.l.DeleteInstalled(ctx, f.followed(), []int{1, 2}, f.moved())
			if err != nil {
				t.Fatalf("%s must be accepted as the old config dir: %v", f.from, err)
			}
			for _, gone := range []string{filepath.Join(f.newDir, transcript), filepath.Join(f.oldDir, left)} {
				if lexists(gone) {
					t.Errorf("%s must be deleted (deleted %v)", gone, deleted)
				}
			}
		})
	}
}
