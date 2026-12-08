package remote

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mithro/go-claude-teleport/internal/session"
)

// A host whose login environment names a config dir that follows no
// convention (CLAUDE_CONFIG_DIR=/data/cc): discovery cannot find it again
// once the endpoint has been rooted somewhere else, so the endpoint has to
// remember it — a job that follows a session back there needs it.
func TestTheEnvironmentsConfigDirSurvivesReRooting(t *testing.T) {
	p := testPaths(t)
	work := withProfile(t, p, "work")
	odd := filepath.Join(filepath.Dir(p.Home), "data", "cc")
	proj := filepath.Join(odd, "projects", "-w-p")
	if err := os.MkdirAll(proj, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, sid+".jsonl"), []byte(`{"type":"user","cwd":"/w/p"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := session.NewPaths(p.Home, odd, p.DataDir, true)
	l := NewLocal(base, "x", LocalOptions{})
	ctx := context.Background()

	if err := l.UseConfigDir(ctx, work.ConfigDir); err != nil {
		t.Fatal(err)
	}
	located, err := l.LocateSession(ctx, session.ID(sid))
	if err != nil || len(located) != 1 || located[0].Dir != odd {
		t.Fatalf("located %+v %v, want the environment's config dir", located, err)
	}
	hi, err := l.Hello(ctx)
	if err != nil {
		t.Fatal(err)
	}
	listed := false
	for _, pr := range hi.Profiles {
		listed = listed || pr.Dir == odd
	}
	if !listed {
		t.Errorf("hello must still list %s: %+v", odd, hi.Profiles)
	}
	if err := l.UseConfigDir(ctx, odd); err != nil {
		t.Fatalf("back to the environment's config dir: %v", err)
	}
	if got := l.Paths(); got != base {
		t.Errorf("paths = %+v, want exactly the original %+v", got, base)
	}
}

// One directory under two names holds each session once — and both names
// stay usable: --dest-profile work must not stop working because
// ~/.claude happens to be a symlink to it.
func TestSymlinkedProfileIsOneDirectoryWithTwoNames(t *testing.T) {
	p := testPaths(t)
	if err := os.RemoveAll(p.ConfigDir); err != nil {
		t.Fatal(err)
	}
	work := withProfile(t, p, "work")
	if err := os.Symlink(work.ConfigDir, p.ConfigDir); err != nil {
		t.Fatal(err)
	}
	proj := filepath.Join(work.ProjectsDir(), "-w-p")
	os.MkdirAll(proj, 0o700)
	os.WriteFile(filepath.Join(proj, sid+".jsonl"), []byte(`{"type":"user","cwd":"/w/p"}`+"\n"), 0o600)
	l := NewLocal(p, "x", LocalOptions{ProcRoot: t.TempDir()})
	located, err := l.LocateSession(context.Background(), session.ID(sid))
	if err != nil || len(located) != 1 {
		t.Fatalf("located %+v %v, want one", located, err)
	}
	if _, err := l.ResolveSession(context.Background(), session.Selector{ID: session.ID(sid)}); err != nil {
		t.Errorf("resolve: %v", err)
	}
	rows, err := l.ListSessions(context.Background())
	if err != nil || len(rows) != 1 {
		t.Errorf("listed %d times (%v), want once", len(rows), err)
	}
	hi, err := l.Hello(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(hi.Profiles) != 2 || hi.Profiles[0].Real == "" || hi.Profiles[0].Real != hi.Profiles[1].Real {
		t.Errorf("hello must list both names with the same real directory: %+v", hi.Profiles)
	}
	if _, ok := session.FindProfile(hi.Profiles, "work"); !ok {
		t.Errorf("profile work is not listed: %+v", hi.Profiles)
	}
	if err := l.UseConfigDir(context.Background(), work.ConfigDir); err != nil {
		t.Errorf("the second name must be accepted: %v", err)
	}
}

// --config-dir on the source: only that config dir is searched.
func TestOwnConfigDirOnly(t *testing.T) {
	p := testPaths(t)
	work := withProfile(t, p, "work")
	proj := filepath.Join(work.ProjectsDir(), "-w-p")
	os.MkdirAll(proj, 0o700)
	os.WriteFile(filepath.Join(proj, sid+".jsonl"), []byte(`{"type":"user","cwd":"/w/p"}`+"\n"), 0o600)
	l := NewLocal(p, "x", LocalOptions{ProcRoot: t.TempDir()})
	l.OwnConfigDirOnly = true
	if _, err := l.ResolveSession(context.Background(), session.Selector{ID: session.ID(sid)}); err == nil {
		t.Error("a session of another profile was found although the search is restricted")
	}
	l = NewLocal(work, "x", LocalOptions{ProcRoot: t.TempDir()})
	l.OwnConfigDirOnly = true
	if _, err := l.ResolveSession(context.Background(), session.Selector{ID: session.ID(sid)}); err != nil {
		t.Errorf("in its own config dir: %v", err)
	}
}

// The pane excerpt goes into an error message and a terminal: no escape
// sequences or control characters from the other machine's pane.
func TestPaneTailStripsEscapeSequences(t *testing.T) {
	screen := "\x1b[1;31mclaude-profile:\x1b[0m refusing\x1b]0;title\x07 it\x1b[2K\n" +
		"\x1b]8;;http://x\x1b\\link\x1b]8;;\x1b\\ a\tb\x07\x00\x9b\n" +
		"\x1b[38;5;208m\x1b[0m\n" +
		"\x1b(Bplain \u00e9\u4e16\u754c\n" +
		"\x1b]0;an unterminated title\n" +
		"the line after it\n"
	got := PaneTail(screen, 12)
	want := "    claude-profile: refusing it\n    link a b\n    plain \u00e9\u4e16\u754c\n    the line after it"
	if got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
	if strings.ContainsAny(got, "\x1b\x07\x00") {
		t.Errorf("control characters left: %q", got)
	}
}
