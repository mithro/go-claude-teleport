package session

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

const (
	profSID  = "11111111-2222-4333-8444-555555555555"
	profSID2 = "11111111-9999-4333-8444-555555555555"
)

// profileHome builds a home with ~/.claude and the named profiles, each
// marked as used the way claude-profile recognises one.
func profileHome(t *testing.T, names ...string) (home string, base Paths) {
	t.Helper()
	home = t.TempDir()
	mustMkdir(t, filepath.Join(home, ".claude"))
	for _, n := range names {
		mustWrite(t, filepath.Join(home, ".claude-"+n, ".claude.json"), "{}")
	}
	base = NewPaths(home, "", filepath.Join(home, "xdg"), false)
	base.ProcRoot = filepath.Join(home, "proc")
	return home, base
}

// putTranscript files a transcript for id under configDir, as Claude Code
// would for a session started in cwd.
func putTranscript(t *testing.T, configDir, cwd, id string) string {
	t.Helper()
	path := filepath.Join(configDir, "projects", Munge(cwd), id+".jsonl")
	mustWrite(t, path, `{"type":"user","cwd":"`+cwd+`","sessionId":"`+id+`","gitBranch":"main","version":"2.1.0","timestamp":"2026-01-01T00:00:00Z"}`+"\n")
	return path
}

func TestDiscoverProfiles(t *testing.T) {
	home, _ := profileHome(t, "work", "alpha")
	// Look-alikes that are not config dirs: no .claude.json and no
	// .credentials.json, a plain file, and the bare prefix.
	mustMkdir(t, filepath.Join(home, ".claude-tmp"))
	mustWrite(t, filepath.Join(home, ".claude-notadir"), "x")
	mustMkdir(t, filepath.Join(home, ".claude-"))
	// A profile known only by its credentials file. Its content is never
	// read; only its existence counts.
	mustWrite(t, filepath.Join(home, ".claude-creds", ".credentials.json"), "not json")

	got := DiscoverProfiles(home)
	want := []Profile{
		{Name: "default", Dir: filepath.Join(home, ".claude"), Default: true},
		{Name: "alpha", Dir: filepath.Join(home, ".claude-alpha")},
		{Name: "creds", Dir: filepath.Join(home, ".claude-creds")},
		{Name: "work", Dir: filepath.Join(home, ".claude-work")},
	}
	// Real is each directory as the host resolves it (the test's home may
	// itself sit behind a symlink).
	for i := range want {
		want[i].Real = realDir(want[i].Dir)
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("(-want +got):\n%s", diff)
	}
}

func TestDiscoverProfilesListsDefaultEvenWhenAbsent(t *testing.T) {
	home := t.TempDir()
	got := DiscoverProfiles(home)
	if len(got) != 1 || !got[0].Default || got[0].Dir != filepath.Join(home, ".claude") {
		t.Errorf("got %+v", got)
	}
}

func TestProfileName(t *testing.T) {
	for _, tc := range []struct{ dir, want string }{
		{"/home/a/.claude", "default"},
		{"/home/a/.claude/", "default"},
		{"/home/a/.claude-work", "work"},
		{"/home/a/.claude-a@b.c", "a@b.c"},
		{"/home/a/.claude-", ""},
		{"/srv/claude", ""},
		{"/home/b/.claude-work", ""}, // another home's
		{"/home/a/x/.claude-work", ""},
	} {
		if got := ProfileName("/home/a", tc.dir); got != tc.want {
			t.Errorf("ProfileName(%q) = %q, want %q", tc.dir, got, tc.want)
		}
	}
}

// WithConfigDir must give the layout the Claude started for that directory
// will see: $HOME/.claude.json for $HOME/.claude (no CLAUDE_CONFIG_DIR),
// the directory's own .claude.json for anything else (variable set).
func TestWithConfigDir(t *testing.T) {
	base := NewPaths("/home/a", "", "", false)
	base.ProcRoot = "/fixture/proc"

	work := base.WithConfigDir("/home/a/.claude-work")
	if work.ConfigDir != "/home/a/.claude-work" || !work.ConfigDirFromEnv || work.GlobalJSON != "/home/a/.claude-work/.claude.json" {
		t.Errorf("profile layout: %+v", work)
	}
	if work.Home != base.Home || work.DataDir != base.DataDir || work.ProcRoot != base.ProcRoot {
		t.Errorf("host facts must not change: %+v", work)
	}
	if work.ProjectsDir() != "/home/a/.claude-work/projects" || work.SessionsDir() != "/home/a/.claude-work/sessions" {
		t.Errorf("derived dirs: %s %s", work.ProjectsDir(), work.SessionsDir())
	}

	back := work.WithConfigDir("/home/a/.claude")
	if back.ConfigDirFromEnv || back.GlobalJSON != "/home/a/.claude.json" {
		t.Errorf("default layout: %+v", back)
	}

	// The same directory changes nothing — including an explicit
	// CLAUDE_CONFIG_DIR=$HOME/.claude, whose global config is INSIDE it.
	explicit := NewPaths("/home/a", "/home/a/.claude", "", true)
	if got := explicit.WithConfigDir("/home/a/.claude/"); got != explicit {
		t.Errorf("same dir must be a no-op: %+v", got)
	}
}

func TestAllProfilesPutsOwnDirFirst(t *testing.T) {
	home, base := profileHome(t, "work")
	// A config dir named only by the environment, following no convention.
	custom := NewPaths(home, "/srv/claude-cfg", "", true)
	got := custom.AllProfiles()
	if len(got) != 3 || got[0].Dir != "/srv/claude-cfg" || got[0].Name != "" || got[1].Name != "default" || got[2].Name != "work" {
		t.Errorf("got %+v", got)
	}
	if !custom.KnownConfigDir("/srv/claude-cfg") || !custom.KnownConfigDir(filepath.Join(home, ".claude-work")) {
		t.Error("own and discovered dirs must be known")
	}
	if base.KnownConfigDir("/srv/claude-cfg") || base.KnownConfigDir(filepath.Join(home, ".ssh")) || base.KnownConfigDir(filepath.Join(home, ".claude-nope")) {
		t.Error("a directory this host does not have as a config dir must not be known")
	}
	// rooted at a profile: default is still listed, once
	work := base.WithConfigDir(filepath.Join(home, ".claude-work"))
	got = work.AllProfiles()
	if len(got) != 2 || got[0].Name != "work" || got[1].Name != "default" {
		t.Errorf("got %+v", got)
	}
}

func TestLocateSession(t *testing.T) {
	home, base := profileHome(t, "work", "other")
	if got, err := LocateSession(base, profSID); err != nil || len(got) != 0 {
		t.Fatalf("nowhere: %v %v", got, err)
	}
	putTranscript(t, filepath.Join(home, ".claude-work"), "/w/p", profSID)
	got, err := LocateSession(base, profSID)
	if err != nil || len(got) != 1 || got[0].Name != "work" {
		t.Fatalf("one: %+v %v", got, err)
	}
	putTranscript(t, filepath.Join(home, ".claude"), "/w/p", profSID)
	got, err = LocateSession(base, profSID)
	if err != nil || len(got) != 2 || got[0].Name != "default" || got[1].Name != "work" {
		t.Fatalf("two, own first: %+v %v", got, err)
	}
}

// Issue #35: a session in a profile is found without CLAUDE_CONFIG_DIR.
func TestResolveAcrossFindsSessionInAnyProfile(t *testing.T) {
	home, base := profileHome(t, "work", "other")
	putTranscript(t, filepath.Join(home, ".claude-work"), "/w/p", profSID)

	for name, sel := range map[string]Selector{
		"full id": {ID: profSID},
		"prefix":  {Prefix: "11111111-2222"},
	} {
		s, err := ResolveAcross(base, sel, nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if s.ID != profSID || s.Paths.ConfigDir != filepath.Join(home, ".claude-work") {
			t.Errorf("%s: found %s in %s", name, s.ID, s.Paths.ConfigDir)
		}
		if !s.Paths.ConfigDirFromEnv || s.Paths.GlobalJSON != filepath.Join(home, ".claude-work", ".claude.json") {
			t.Errorf("%s: the session's Paths must carry the profile's layout: %+v", name, s.Paths)
		}
	}
}

func TestResolveAcrossNotFoundNamesWhereItLooked(t *testing.T) {
	_, base := profileHome(t, "work")
	_, err := ResolveAcross(base, Selector{ID: profSID}, nil)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	if !strings.Contains(err.Error(), "default, work") {
		t.Errorf("the error should name the config dirs searched: %v", err)
	}
}

func TestResolveAcrossPrefixAmbiguousAcrossProfiles(t *testing.T) {
	home, base := profileHome(t, "work")
	putTranscript(t, filepath.Join(home, ".claude"), "/w/p", profSID)
	putTranscript(t, filepath.Join(home, ".claude-work"), "/w/q", profSID2)
	_, err := ResolveAcross(base, Selector{Prefix: "11111111"}, nil)
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("want an ambiguity error, got %v", err)
	}
	for _, w := range []string{profSID, profSID2, "(default)", "(work)"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error lacks %q: %v", w, err)
		}
	}
}

// One session copied into two config dirs (what issue #37 left behind):
// never pick one silently, unless the environment named one.
func TestResolveAcrossDuplicateSession(t *testing.T) {
	home, base := profileHome(t, "work")
	putTranscript(t, filepath.Join(home, ".claude"), "/w/p", profSID)
	putTranscript(t, filepath.Join(home, ".claude-work"), "/w/p", profSID)

	_, err := ResolveAcross(base, Selector{ID: profSID}, nil)
	if err == nil || !strings.Contains(err.Error(), "exists in 2 config dirs") || !strings.Contains(err.Error(), "--config-dir") {
		t.Fatalf("want a duplicate error naming --config-dir, got %v", err)
	}

	explicit := NewPaths(home, filepath.Join(home, ".claude-work"), "", true)
	explicit.ProcRoot = base.ProcRoot
	s, err := ResolveAcross(explicit, Selector{ID: profSID}, nil)
	if err != nil || s.Paths.ConfigDir != filepath.Join(home, ".claude-work") {
		t.Fatalf("an explicit config dir wins: %v %+v", err, s)
	}
}

// The copy that is running is the session; the other is a stale file.
func TestResolveAcrossDuplicatePrefersTheRunningCopy(t *testing.T) {
	home, base := profileHome(t, "work")
	putTranscript(t, filepath.Join(home, ".claude"), "/w/p", profSID)
	putTranscript(t, filepath.Join(home, ".claude-work"), "/w/p", profSID)
	mustWrite(t, filepath.Join(home, ".claude-work", "sessions", "4242.json"),
		`{"pid":4242,"sessionId":"`+profSID+`","cwd":"/w/p","procStart":"777","status":"idle","name":"n"}`)
	// field 22 of /proc/<pid>/stat is the start time ProcAlive compares.
	mustWrite(t, filepath.Join(base.ProcRoot, "4242", "stat"), "4242 (claude) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 777 0 0\n")

	s, err := ResolveAcross(base, Selector{ID: profSID}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s.State != StateRunning || s.Paths.ConfigDir != filepath.Join(home, ".claude-work") {
		t.Errorf("got state %s in %s", s.State, s.Paths.ConfigDir)
	}
}

func TestResolveAcrossNoSelectionListsEveryProfilesRunningSessions(t *testing.T) {
	home, base := profileHome(t, "work")
	mustWrite(t, filepath.Join(home, ".claude-work", "sessions", "4242.json"),
		`{"pid":4242,"sessionId":"`+profSID+`","cwd":"/w/p","procStart":"777","status":"idle","name":"n"}`)
	mustWrite(t, filepath.Join(base.ProcRoot, "4242", "stat"), "4242 (claude) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 777 0 0\n")
	_, err := ResolveAcross(base, Selector{Current: true}, nil)
	if err == nil || !strings.Contains(err.Error(), profSID) || !strings.Contains(err.Error(), "(work)") {
		t.Fatalf("want the running session of the work profile listed, got %v", err)
	}
}

// A host with one config dir behaves exactly as Resolve always did.
func TestResolveAcrossSingleConfigDirIsResolve(t *testing.T) {
	p := fixturePaths()
	a, errA := Resolve(p, Selector{Prefix: "zzzz-not-there"}, nil)
	b, errB := ResolveAcross(p.WithConfigDir(p.ConfigDir), Selector{Prefix: "zzzz-not-there"}, nil)
	if a != nil || b != nil || errA == nil || errB == nil {
		t.Fatalf("both must fail: %v %v", errA, errB)
	}
}
