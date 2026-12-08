package remote

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mithro/go-claude-teleport/internal/session"
	"github.com/mithro/go-claude-teleport/internal/tmuxx"
)

// withProfile adds ~/.claude-NAME to p's home, marked as a used config dir.
func withProfile(t *testing.T, p session.Paths, name string) session.Paths {
	t.Helper()
	dir := filepath.Join(p.Home, ".claude-"+name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".claude.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p.WithConfigDir(dir)
}

func TestHelloListsProfiles(t *testing.T) {
	p := testPaths(t)
	work := withProfile(t, p, "work")
	l := NewLocal(p, "x", LocalOptions{})
	hi, err := l.Hello(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(hi.Profiles) != 2 || hi.Profiles[0].Name != "default" || hi.Profiles[1].Name != "work" || hi.Profiles[1].Dir != work.ConfigDir {
		t.Errorf("profiles = %+v", hi.Profiles)
	}
}

// UseConfigDir moves everything config-dir-relative, and only to a
// directory the host already has as a config dir.
func TestUseConfigDir(t *testing.T) {
	p := testPaths(t)
	work := withProfile(t, p, "work")
	l := NewLocal(p, "x", LocalOptions{})
	ctx := context.Background()

	for _, bad := range []string{"", "relative/dir", work.ConfigDir + "/", filepath.Join(p.Home, ".ssh"), filepath.Join(p.Home, ".claude-nope"), "/etc"} {
		if err := l.UseConfigDir(ctx, bad); err == nil {
			t.Errorf("UseConfigDir(%q) must be refused", bad)
		}
		if l.Paths().ConfigDir != p.ConfigDir {
			t.Fatalf("a refused dir re-rooted the endpoint: %s", l.Paths().ConfigDir)
		}
	}
	err := l.UseConfigDir(ctx, filepath.Join(p.Home, ".claude-nope"))
	if re, ok := err.(*Error); !ok || re.Code != "refused" || !strings.Contains(re.Message, "default, work") {
		t.Errorf("want a refusal listing the config dirs, got %v", err)
	}

	if err := l.UseConfigDir(ctx, work.ConfigDir); err != nil {
		t.Fatal(err)
	}
	got := l.Paths()
	if got.ConfigDir != work.ConfigDir || got.GlobalJSON != filepath.Join(work.ConfigDir, ".claude.json") || !got.ConfigDirFromEnv || got.DataDir != p.DataDir {
		t.Errorf("paths = %+v", got)
	}
	if hi, _ := l.Hello(ctx); hi.ConfigDir != work.ConfigDir {
		t.Errorf("Hello must report the config dir in use: %s", hi.ConfigDir)
	}
	// and back: the default is always known, even from a profile
	if err := l.UseConfigDir(ctx, p.ConfigDir); err != nil {
		t.Fatal(err)
	}
	if got := l.Paths(); got.ConfigDirFromEnv || got.GlobalJSON != filepath.Join(p.Home, ".claude.json") {
		t.Errorf("default layout: %+v", got)
	}
}

// The registry the start confirmation reads is the profile's, once the
// endpoint is rooted there (issue #36: it used to look in ~/.claude and
// time out with "no live registry entry").
func TestClaudeStatusReadsTheProfilesRegistry(t *testing.T) {
	p := testPaths(t)
	work := withProfile(t, p, "work")
	proc := fakeProcRoot(t, [][4]string{{"5150", "1", "claude", "claude\x00"}})
	l := NewLocal(p, "x", LocalOptions{ProcRoot: proc})
	os.MkdirAll(work.SessionsDir(), 0o700)
	writeRegistry(t, work, 5150, "idle", "")

	if _, ok, err := l.ClaudeStatus(context.Background(), session.ID(sid)); err != nil || ok {
		t.Fatalf("rooted at ~/.claude the profile's session is not visible: %v %v", ok, err)
	}
	if err := l.UseConfigDir(context.Background(), work.ConfigDir); err != nil {
		t.Fatal(err)
	}
	if reg, ok, err := l.ClaudeStatus(context.Background(), session.ID(sid)); err != nil || !ok || reg.PID != 5150 {
		t.Fatalf("rooted at the profile: %+v %v %v", reg, ok, err)
	}
}

func TestProfileOpsOverTheWire(t *testing.T) {
	p := testPaths(t)
	work := withProfile(t, p, "work")
	proj := filepath.Join(work.ProjectsDir(), "-w-p")
	os.MkdirAll(proj, 0o700)
	os.WriteFile(filepath.Join(proj, sid+".jsonl"), []byte(`{"type":"user","cwd":"/w/p"}`+"\n"), 0o600)
	l := NewLocal(p, "x", LocalOptions{})

	var loc locateSessionResult
	if e := callOp(t, l, OpLocateSession, locateSessionArgs{ID: session.ID(sid)}, &loc); e != nil {
		t.Fatal(e)
	}
	if len(loc.Profiles) != 1 || loc.Profiles[0].Name != "work" {
		t.Errorf("located = %+v", loc.Profiles)
	}
	var pr PathsResult
	if e := callOp(t, l, OpUseConfigDir, useConfigDirArgs{Dir: work.ConfigDir}, &pr); e != nil {
		t.Fatal(e)
	}
	if pr.Paths.ConfigDir != work.ConfigDir || !pr.Paths.ConfigDirFromEnv {
		t.Errorf("use-config-dir must answer with the new paths: %+v", pr.Paths)
	}
	if e := callOp(t, l, OpUseConfigDir, useConfigDirArgs{Dir: "/etc"}, nil); e == nil || e.Code != "refused" {
		t.Errorf("want refused, got %v", e)
	}
}

// ResolveSession finds a session in a profile from an endpoint rooted at
// ~/.claude, and says where it found it.
func TestResolveSessionLooksInEveryProfile(t *testing.T) {
	p := testPaths(t)
	work := withProfile(t, p, "work")
	proj := filepath.Join(work.ProjectsDir(), "-w-p")
	os.MkdirAll(proj, 0o700)
	os.WriteFile(filepath.Join(proj, sid+".jsonl"), []byte(`{"type":"user","cwd":"/w/p"}`+"\n"), 0o600)
	l := NewLocal(p, "x", LocalOptions{ProcRoot: t.TempDir()})
	s, err := l.ResolveSession(context.Background(), session.Selector{ID: session.ID(sid)})
	if err != nil {
		t.Fatal(err)
	}
	if s.Paths.ConfigDir != work.ConfigDir {
		t.Errorf("found in %s", s.Paths.ConfigDir)
	}
}

func TestListSessionsCoversEveryProfile(t *testing.T) {
	p := testPaths(t)
	work := withProfile(t, p, "work")
	other := session.ID("1a2b3c4d-5e6f-4a1b-8c2d-3e4f5a6b7c8d")
	write := func(q session.Paths, id session.ID, ts string) {
		proj := q.ProjectDir("/w/p")
		os.MkdirAll(proj, 0o700)
		os.WriteFile(filepath.Join(proj, string(id)+".jsonl"), []byte(fmt.Sprintf(`{"type":"user","cwd":"/w/p","timestamp":%q}`+"\n", ts)), 0o600)
	}
	// The same session id in both config dirs (a stale copy in ~/.claude),
	// running in the profile only.
	write(p, session.ID(sid), "2026-01-01T00:00:00Z")
	write(work, session.ID(sid), "2026-01-03T00:00:00Z")
	write(work, other, "2026-01-02T00:00:00Z")
	proc := fakeProcRoot(t, [][4]string{{"5150", "1", "claude", "claude\x00"}})
	os.MkdirAll(work.SessionsDir(), 0o700)
	writeRegistry(t, work, 5150, "idle", "")

	l := NewLocal(p, "x", LocalOptions{ProcRoot: proc})
	rows, err := l.ListSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range rows {
		got = append(got, fmt.Sprintf("%s/%s/%s", r.ID.Short(), r.Profile, r.State))
	}
	want := "9c8b7a6f/work/running 1a2b3c4d/work/idle 9c8b7a6f/default/idle"
	if strings.Join(got, " ") != want {
		t.Errorf("rows = %v\nwant   %s", got, want)
	}
	if rows[0].ConfigDir != work.ConfigDir {
		t.Errorf("config dir = %q", rows[0].ConfigDir)
	}
}

func TestIsProfileLauncher(t *testing.T) {
	dir := t.TempDir()
	realClaude := filepath.Join(dir, "versions", "2.1.0")
	profile := filepath.Join(dir, "claude-profile")
	os.MkdirAll(filepath.Dir(realClaude), 0o755)
	os.WriteFile(realClaude, []byte("#!/bin/sh\n"), 0o755)
	os.WriteFile(profile, []byte("#!/bin/sh\n"), 0o755)
	launcher := filepath.Join(dir, "bin", "claude")
	plain := filepath.Join(dir, "plain", "claude")
	os.MkdirAll(filepath.Dir(launcher), 0o755)
	os.MkdirAll(filepath.Dir(plain), 0o755)
	if err := os.Symlink(profile, launcher); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realClaude, plain); err != nil {
		t.Fatal(err)
	}
	if !isProfileLauncher(launcher, profile) || !isProfileLauncher(launcher, "") {
		t.Error("a `claude` that is a symlink to claude-profile is its launcher")
	}
	if isProfileLauncher(plain, profile) || isProfileLauncher(realClaude, "") {
		t.Error("Claude Code itself is not the launcher")
	}
	if isProfileLauncher(filepath.Join(dir, "missing"), profile) {
		t.Error("a missing path is not the launcher")
	}
}

func TestPaneTail(t *testing.T) {
	screen := "$ claude-teleport placeholder --resume x   \n\nclaude-profile: refusing\n  to resume in default\n\n\n"
	want := "    $ claude-teleport placeholder --resume x\n    claude-profile: refusing\n      to resume in default"
	if got := PaneTail(screen, 12); got != want {
		t.Errorf("got:\n%s", got)
	}
	if got := PaneTail(screen, 1); got != "      to resume in default" {
		t.Errorf("last line only: %q", got)
	}
	if got := PaneTail("\n \n", 5); got != "" {
		t.Errorf("an empty screen has no tail: %q", got)
	}
}

// Issue #36: when the destination Claude never registers, the error says
// what the pane shows — here a launcher's refusal — instead of leaving the
// reader with "no live registry entry".
func TestConfirmClaudeTimeoutQuotesThePane(t *testing.T) {
	p := testPaths(t)
	proc := fakeProcRoot(t, [][4]string{{"100", "1", "bash", "bash\x00"}})
	refusal := "claude-profile: session is in the default profile, reserved for Claude Desktop"
	f := &tmuxx.Fake{Replies: map[string][]string{
		`capture-pane -epJ -S - -t "%7"`: {"$ claude-teleport placeholder --resume x --now", refusal, "$ "},
		`capture-pane -epJ -t "%7"`:      {"$ claude-teleport placeholder --resume x --now", refusal, "$ "},
	}}
	l := NewLocal(p, "x", LocalOptions{ProcRoot: proc, Tmux: fakeDialer(f), Sleep: func(time.Duration) {}})
	ref := &session.TmuxRef{SocketPath: "/s", Session: "work", WindowID: "@1", PaneID: "%7"}
	_, err := l.ConfirmClaude(context.Background(), ref, session.ID(sid), 200*time.Millisecond, false)
	if err == nil {
		t.Fatal("want a timeout")
	}
	for _, w := range []string{"not confirmed within", "no live registry entry", PaneTailMarker, refusal, "work:@1.%7"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error lacks %q:\n%v", w, err)
		}
	}
}
