package remote

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mithro/go-claude-teleport/internal/session"
)

// fakeProfileTool writes an executable called claude-profile into a new
// directory and returns its path. body is the shell script after a guard
// that makes it fail for anything but `list --json`, so a test passes only
// if exactly that was asked. No test here runs a real claude-profile.
func fakeProfileTool(t *testing.T, body string) string {
	t.Helper()
	tool := filepath.Join(t.TempDir(), "claude-profile")
	script := "#!/bin/sh\nif [ \"$#\" != 2 ] || [ \"$1\" != list ] || [ \"$2\" != --json ]; then echo \"unexpected arguments: $*\" >&2; exit 64; fi\n" + body + "\n"
	if err := os.WriteFile(tool, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return tool
}

// listJSON is a `claude-profile list --json` document with these profiles
// (pairs of name and directory) and the other keys the real one has.
func listJSON(nameDir ...string) string {
	var ps []string
	for i := 0; i+1 < len(nameDir); i += 2 {
		ps = append(ps, fmt.Sprintf(`{"name": %q, "dir": %q, "default": %v, "reserved": false, "account": "", "logged_in": false, "chromes": []}`,
			nameDir[i], nameDir[i+1], nameDir[i] == "default"))
	}
	return `{"accounts": [], "account_details": [], "profiles": [` + strings.Join(ps, ", ") + `], "configs": [{"name": "default", "from": "default"}], "chromes": []}`
}

// printing is a fake claude-profile that prints doc.
func printing(t *testing.T, doc string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "list.json")
	if err := os.WriteFile(file, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	return fakeProfileTool(t, "cat '"+file+"'")
}

func TestListProfilesReadsTheToolsList(t *testing.T) {
	home := t.TempDir()
	seen := filepath.Join(t.TempDir(), "seen")
	doc := filepath.Join(t.TempDir(), "list.json")
	os.WriteFile(doc, []byte(listJSON("default", filepath.Join(home, ".claude"), "far", "/srv/claude/far", "work", filepath.Join(home, ".claude-work"))), 0o600)
	// The tool records what it was given: its environment and directory.
	tool := fakeProfileTool(t, "{ env; echo \"cwd=$(pwd)\"; } > '"+seen+"'\ncat '"+doc+"'")
	env := []string{"HOME=" + home, "PATH=/usr/bin:/bin", "USER=bob", "XDG_CONFIG_HOME=/srv/xdg",
		"CLAUDE_CONFIG_DIR=/a/session/dir", "CLAUDE_PROFILE=work", "CLAUDECODE=1", "TMUX=/tmp/x,1,0", "SSH_AUTH_SOCK=/agent", "SECRET_TOKEN=hunter2"}

	got := ListProfiles(context.Background(), tool, home, env)
	if !got.FromTool || got.Warning != "" || got.Tool != tool {
		t.Fatalf("listing = %+v", got)
	}
	want := "default=" + filepath.Join(home, ".claude") + " far=/srv/claude/far work=" + filepath.Join(home, ".claude-work")
	var names []string
	for _, p := range got.Profiles {
		names = append(names, p.Name+"="+p.Dir)
	}
	if strings.Join(names, " ") != want || !got.Profiles[0].Default || got.Profiles[1].Default {
		t.Errorf("profiles = %+v", got.Profiles)
	}
	raw, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"HOME=" + home, "XDG_CONFIG_HOME=/srv/xdg", "USER=bob", "cwd=" + home} {
		if !strings.Contains(string(raw), w+"\n") {
			t.Errorf("the tool did not get %q:\n%s", w, raw)
		}
	}
	for _, w := range []string{"CLAUDE_CONFIG_DIR", "CLAUDE_PROFILE", "CLAUDECODE", "TMUX=", "SSH_AUTH_SOCK", "SECRET_TOKEN"} {
		if strings.Contains(string(raw), w) {
			t.Errorf("%s leaked into the tool's environment:\n%s", w, raw)
		}
	}
}

// Every way the tool can be no use gives the same thing: no list (the
// caller falls back to the naming pattern), one line of warning, no error.
func TestListProfilesFallsBackWithAWarning(t *testing.T) {
	oldTimeout, oldMax := profileListTimeout, profileListMaxOutput
	t.Cleanup(func() { profileListTimeout, profileListMaxOutput = oldTimeout, oldMax })
	big := printing(t, listJSON("far", "/srv/"+strings.Repeat("x", 4096)))
	for name, tc := range map[string]struct {
		tool, warn string
		setup      func()
	}{
		// A claude-profile whose own config.json is broken refuses
		// every command like this; one too old for --json does too.
		"failing":       {tool: fakeProfileTool(t, "echo 'claude-profile: /home/a/.config/claude-profile/config.json: profiles: bad' >&2\nexit 2"), warn: "failed (exit 2: claude-profile: /home/a/.config/claude-profile/config.json: profiles: bad)"},
		"failing quiet": {tool: fakeProfileTool(t, "exit 1"), warn: "failed (exit 1: no message)"},
		"garbage":       {tool: printing(t, "default  ~/.claude\nwork  ~/.claude-work\n"), warn: "not the JSON expected"},
		"nothing":       {tool: fakeProfileTool(t, "exit 0"), warn: "not the JSON expected"},
		"other json":    {tool: printing(t, `{"accounts": []}`), warn: `no "profiles" list`},
		"truncated":     {tool: printing(t, `{"profiles": [{"name": "work", "dir": "/x"`), warn: "not the JSON expected"},
		"too much":      {tool: big, warn: "printed more than 1024 bytes", setup: func() { profileListMaxOutput = 1024 }},
		"slow":          {tool: fakeProfileTool(t, "exec sleep 30"), warn: "did not finish in 300ms", setup: func() { profileListTimeout = 300 * time.Millisecond }},
		"slow child":    {tool: fakeProfileTool(t, "sleep 30\necho late"), warn: "did not finish in 300ms", setup: func() { profileListTimeout = 300 * time.Millisecond }},
		"not runnable":  {tool: filepath.Join(t.TempDir(), "claude-profile"), warn: "could not be run"},
	} {
		t.Run(name, func(t *testing.T) {
			profileListTimeout, profileListMaxOutput = oldTimeout, oldMax
			if tc.setup != nil {
				tc.setup()
			}
			start := time.Now()
			got := ListProfiles(context.Background(), tc.tool, t.TempDir(), []string{"PATH=/usr/bin:/bin"})
			if got.FromTool || len(got.Profiles) != 0 {
				t.Errorf("a list was taken from a tool that gave none: %+v", got)
			}
			for _, w := range []string{tc.warn, tc.tool, "~/.claude-NAME"} {
				if !strings.Contains(got.Warning, w) {
					t.Errorf("warning lacks %q: %s", w, got.Warning)
				}
			}
			if strings.Contains(got.Warning, "\n") {
				t.Errorf("the warning must be one line: %q", got.Warning)
			}
			if d := time.Since(start); d > 10*time.Second {
				t.Errorf("took %s: the bound on the tool did not hold", d)
			}
		})
	}
}

// An entry that cannot be used is passed over and said; the rest stands.
func TestListProfilesSkipsARelativeDirectory(t *testing.T) {
	tool := printing(t, listJSON("rel", "some/dir", "far", "/srv/far"))
	got := ListProfiles(context.Background(), tool, t.TempDir(), nil)
	if !got.FromTool || len(got.Profiles) != 1 || got.Profiles[0].Name != "far" {
		t.Errorf("listing = %+v", got)
	}
	if !strings.Contains(got.Warning, "rel") || !strings.Contains(got.Warning, "not absolute") {
		t.Errorf("warning = %q", got.Warning)
	}
}

// ProfileSource finds the tool as Hello does, asks it once however often
// the list is needed, and is silent on a host that has no claude-profile.
func TestProfileSourceFindsTheToolAndAsksOnce(t *testing.T) {
	oldAbs := remoteExeAbsoluteFallbacks
	remoteExeAbsoluteFallbacks = nil // not the claude-profile of the machine running the test
	t.Cleanup(func() { remoteExeAbsoluteFallbacks = oldAbs })
	home := t.TempDir()

	t.Setenv("PATH", t.TempDir())
	absent := ProfileSource(home, []string{"HOME=" + home})
	if l := absent.Listing(); l.FromTool || l.Warning != "" || l.Tool != "" {
		t.Errorf("no claude-profile must be no listing and no warning: %+v", l)
	}

	calls := filepath.Join(t.TempDir(), "calls")
	doc := filepath.Join(t.TempDir(), "list.json")
	os.WriteFile(doc, []byte(listJSON("far", "/srv/far")), 0o600)
	tool := fakeProfileTool(t, "echo call >> '"+calls+"'\ncat '"+doc+"'")
	// Only the fake is on this process's PATH, so Hello below finds no
	// other program either; the tool itself gets a PATH with cat in it.
	t.Setenv("PATH", filepath.Dir(tool))
	src := ProfileSource(home, []string{"HOME=" + home, "PATH=/usr/bin:/bin"})
	if _, err := os.Stat(calls); err == nil {
		t.Fatal("the tool was run before anything needed the list")
	}
	p := session.NewPaths(home, "", "", false)
	p.Profiles = src
	l := NewLocal(p, "x", LocalOptions{})
	for range 2 {
		hi, err := l.Hello(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !hi.HasClaudeProfile {
			t.Error("hello did not find the same claude-profile")
		}
		if pr, ok := session.FindProfile(hi.Profiles, "far"); !ok || pr.Dir != "/srv/far" {
			t.Errorf("hello must list the tool's profile: %+v", hi.Profiles)
		}
	}
	if _, err := l.LocateSession(context.Background(), session.ID(sid)); err != nil {
		t.Fatal(err)
	}
	p.WithConfigDir("/srv/far").AllProfiles()
	if raw, _ := os.ReadFile(calls); strings.Count(string(raw), "call") != 1 {
		t.Errorf("the tool was run %d times, want once", strings.Count(string(raw), "call"))
	}
}

// toolHost is a host whose claude-profile lists default, far (a directory
// outside ~/.claude-NAME) and work, and hides ~/.claude-old.
func toolHost(t *testing.T) (p session.Paths, far, old string) {
	t.Helper()
	p = testPaths(t)
	withProfile(t, p, "work")
	old = withProfile(t, p, "old").ConfigDir
	far = filepath.Join(p.Home, "elsewhere", "far")
	if err := os.MkdirAll(far, 0o700); err != nil {
		t.Fatal(err)
	}
	tool := printing(t, listJSON("default", p.ConfigDir, "far", far, "work", filepath.Join(p.Home, ".claude-work")))
	p.Profiles = session.NewProfileSource(func() session.ProfileListing {
		return ListProfiles(context.Background(), tool, p.Home, []string{"HOME=" + p.Home, "PATH=/usr/bin:/bin"})
	})
	return p, far, old
}

func putTranscriptIn(t *testing.T, configDir string) {
	t.Helper()
	proj := filepath.Join(configDir, "projects", "-w-p")
	if err := os.MkdirAll(proj, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, sid+".jsonl"), []byte(`{"type":"user","cwd":"/w/p"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAnEndpointUsesClaudeProfilesList(t *testing.T) {
	p, far, old := toolHost(t)
	ctx := context.Background()
	l := NewLocal(p, "x", LocalOptions{ProcRoot: t.TempDir()})
	hi, err := l.Hello(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := session.ProfileLabels(hi.Profiles); got != "default, far, work" {
		t.Errorf("hello profiles = %s, want the tool's list: no hidden profile, the extra one by name", got)
	}

	// A session in the extra profile is found, and the endpoint goes there.
	putTranscriptIn(t, far)
	located, err := l.LocateSession(ctx, session.ID(sid))
	if err != nil || len(located) != 1 || located[0].Name != "far" {
		t.Fatalf("located %+v %v", located, err)
	}
	s, err := l.ResolveSession(ctx, session.Selector{ID: session.ID(sid)})
	if err != nil || s.Paths.ConfigDir != far {
		t.Fatalf("resolve: %v %+v", err, s)
	}
	if err := l.UseConfigDir(ctx, far); err != nil {
		t.Fatalf("re-root at the extra profile: %v", err)
	}
	if got := l.Paths(); got.ConfigDir != far || got.GlobalJSON != filepath.Join(far, ".claude.json") || !got.ConfigDirFromEnv {
		t.Errorf("paths = %+v", got)
	}
	rows, err := l.ListSessions(ctx)
	if err != nil || len(rows) != 1 {
		t.Errorf("listed %d (%v), want the one session", len(rows), err)
	}
	// Rooted there, the list still has every profile, and where it began.
	hi, _ = l.Hello(ctx)
	if got := session.ProfileLabels(hi.Profiles); got != "far, default, work" {
		t.Errorf("hello profiles after re-rooting = %s", got)
	}

	// The hidden profile: not searched, not offered, but accepted when
	// its directory is named outright.
	l = NewLocal(p, "x", LocalOptions{ProcRoot: t.TempDir()})
	os.RemoveAll(filepath.Join(far, "projects"))
	putTranscriptIn(t, old)
	if located, err := l.LocateSession(ctx, session.ID(sid)); err != nil || len(located) != 0 {
		t.Errorf("a hidden profile was searched: %+v %v", located, err)
	}
	if rows, err := l.ListSessions(ctx); err != nil || len(rows) != 0 {
		t.Errorf("a hidden profile's sessions were listed: %d %v", len(rows), err)
	}
	if err := l.UseConfigDir(ctx, old); err != nil {
		t.Errorf("a hidden profile named outright must be accepted: %v", err)
	}
	// Anything else is still refused.
	err = l.UseConfigDir(ctx, filepath.Join(p.Home, ".ssh"))
	if e, ok := err.(*Error); !ok || e.Code != "refused" || !strings.Contains(e.Message, "default, far, work") {
		t.Errorf("want a refusal listing the profiles, got %v", err)
	}
}

// The tool is there and broken: the endpoint works from the naming
// pattern, logs ONE warning, and a refusal that the missing list most
// likely caused says so to the other host.
func TestAnEndpointWhoseClaudeProfileFailsFallsBack(t *testing.T) {
	p, far, _ := toolHost(t)
	tool := fakeProfileTool(t, "echo 'claude-profile: config.json: bad' >&2\nexit 2")
	p.Profiles = session.NewProfileSource(func() session.ProfileListing {
		return ListProfiles(context.Background(), tool, p.Home, nil)
	})
	var mu sync.Mutex
	var logged []string
	l := NewLocal(p, "x", LocalOptions{ProcRoot: t.TempDir(), Logf: func(f string, a ...any) {
		mu.Lock()
		defer mu.Unlock()
		logged = append(logged, fmt.Sprintf(f, a...))
	}})
	ctx := context.Background()
	for range 3 {
		hi, err := l.Hello(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got := session.ProfileLabels(hi.Profiles); got != "default, old, work" {
			t.Errorf("profiles = %s, want the naming pattern's", got)
		}
	}
	if len(logged) != 1 || !strings.Contains(logged[0], "warning: ") || !strings.Contains(logged[0], "exit 2") {
		t.Errorf("want exactly one warning, got %q", logged)
	}
	err := l.UseConfigDir(ctx, far)
	if e, ok := err.(*Error); !ok || e.Code != "refused" || !strings.Contains(e.Message, "Note: ") || !strings.Contains(e.Message, "exit 2") {
		t.Errorf("want a refusal carrying the note, got %v", err)
	}
	if err := l.UseConfigDir(ctx, filepath.Join(p.Home, ".claude-work")); err != nil {
		t.Errorf("a profile the naming pattern finds must still work: %v", err)
	}
}
