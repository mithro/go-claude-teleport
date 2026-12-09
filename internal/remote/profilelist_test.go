package remote

import (
	"context"
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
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
	far := filepath.Join(home, "elsewhere", "far")
	if err := os.MkdirAll(far, 0o700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(doc, []byte(listJSON("default", filepath.Join(home, ".claude"), "far", far, "work", filepath.Join(home, ".claude-work"))), 0o600)
	// The tool records what it was given: its environment and directory.
	tool := fakeProfileTool(t, "{ env; echo \"cwd=$(pwd)\"; } > '"+seen+"'\ncat '"+doc+"'")
	env := []string{"HOME=" + home, "PATH=/usr/bin:/bin", "USER=bob", "XDG_CONFIG_HOME=/srv/xdg",
		"CLAUDE_CONFIG_DIR=/a/session/dir", "CLAUDE_PROFILE=work", "CLAUDECODE=1", "TMUX=/tmp/x,1,0", "SSH_AUTH_SOCK=/agent", "SECRET_TOKEN=hunter2"}

	got := ListProfiles(context.Background(), tool, home, env)
	if !got.FromTool || got.Warning != "" || got.Tool != tool {
		t.Fatalf("listing = %+v", got)
	}
	want := "default=" + filepath.Join(home, ".claude") + " far=" + far + " work=" + filepath.Join(home, ".claude-work")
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
	home := t.TempDir()
	far := filepath.Join(home, "far")
	os.MkdirAll(far, 0o700)
	tool := printing(t, listJSON("rel", "some/dir", "far", far))
	got := ListProfiles(context.Background(), tool, home, nil)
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
	absent := ProfileSource(context.Background(), home, []string{"HOME=" + home})
	if l := absent.Listing(); l.FromTool || l.Warning != "" || l.Tool != "" {
		t.Errorf("no claude-profile must be no listing and no warning: %+v", l)
	}

	calls := filepath.Join(t.TempDir(), "calls")
	doc := filepath.Join(t.TempDir(), "list.json")
	far := filepath.Join(home, "far")
	os.MkdirAll(far, 0o700)
	os.WriteFile(doc, []byte(listJSON("far", far)), 0o600)
	tool := fakeProfileTool(t, "echo call >> '"+calls+"'\ncat '"+doc+"'")
	// Only the fake is on this process's PATH, so Hello below finds no
	// other program either; the tool itself gets a PATH with cat in it.
	t.Setenv("PATH", filepath.Dir(tool))
	src := ProfileSource(context.Background(), home, []string{"HOME=" + home, "PATH=/usr/bin:/bin"})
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
		if pr, ok := session.FindProfile(hi.Profiles, "far"); !ok || pr.Dir != far {
			t.Errorf("hello must list the tool's profile: %+v", hi.Profiles)
		}
	}
	if _, err := l.LocateSession(context.Background(), session.ID(sid)); err != nil {
		t.Fatal(err)
	}
	p.WithConfigDir(far).AllProfiles()
	if raw, _ := os.ReadFile(calls); strings.Count(string(raw), "call") != 1 {
		t.Errorf("the tool was run %d times, want once", strings.Count(string(raw), "call"))
	}

	// A claude-teleport linked with profileToolOff (the ones tests build
	// and spawn) asks nobody, though the tool is right there on PATH.
	profileToolOff = "1"
	t.Cleanup(func() { profileToolOff = "" })
	if l := ProfileSource(context.Background(), home, []string{"HOME=" + home, "PATH=/usr/bin:/bin"}).Listing(); l.FromTool || l.Tool != "" || l.Warning != "" {
		t.Errorf("profileToolOff: %+v", l)
	}
	if raw, _ := os.ReadFile(calls); strings.Count(string(raw), "call") != 1 {
		t.Error("profileToolOff did not keep the tool from being started")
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
	var mu sync.Mutex
	var logged []string
	p.Profiles = session.NewProfileSource(func() session.ProfileListing {
		return ListProfiles(context.Background(), tool, p.Home, nil)
	}).WarnTo(func(w string) {
		mu.Lock()
		defer mu.Unlock()
		logged = append(logged, "warning: "+w)
	})
	l := NewLocal(p, "x", LocalOptions{ProcRoot: t.TempDir()})
	ctx := context.Background()
	// Not only Hello: whatever needs the list first says it. list and
	// inspect never say hello.
	if _, err := l.ListSessions(ctx); err != nil {
		t.Fatal(err)
	}
	if len(logged) != 1 {
		t.Fatalf("listing sessions must already have warned: %q", logged)
	}
	for range 3 {
		hi, err := l.Hello(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got := session.ProfileLabels(hi.Profiles); got != "default, old, work" {
			t.Errorf("profiles = %s, want the naming pattern's", got)
		}
		if !strings.Contains(hi.ProfilesWarning, "exit 2") {
			t.Errorf("hello must carry the warning for the driver's doctor: %q", hi.ProfilesWarning)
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

// procStat is what the process-group tests read of /proc/<pid>/stat.
type procStat struct {
	state byte   // R, S, D, Z, X, ...
	pgrp  int    // process group
	start string // start time, in clock ticks after boot (field 22)
}

// parseProcStat reads "pid (comm) state ppid pgrp … starttime …". comm may
// hold spaces and ')', so the fields are counted from the LAST ')'.
func parseProcStat(raw []byte) (procStat, bool) {
	s := string(raw)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return procStat{}, false
	}
	f := strings.Fields(s[i+1:]) // f[0] is field 3, so field n is f[n-3]
	if len(f) < 20 || len(f[0]) != 1 {
		return procStat{}, false
	}
	pgrp, err := strconv.Atoi(f[2])
	if err != nil {
		return procStat{}, false
	}
	return procStat{state: f[0][0], pgrp: pgrp, start: f[19]}, true
}

// statReader reads /proc/<pid>/stat; procfsStat is the real one, and the
// decisions below are tested with fakes.
type statReader func(pid int) ([]byte, error)

func procfsStat(pid int) ([]byte, error) {
	return os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
}

// toolProc is one process of the tool: its pid and the start time it had
// when it was learned. A pid is reused once its process has been reaped;
// the start time tells the process the test is about from whatever has
// the number now, so the test neither waits on nor kills a stranger.
type toolProc struct {
	pid   int
	start string
}

// learnToolProcs turns the pids a fake tool wrote (the tool itself, which
// leads the group, first) into the processes to watch. The pids are read
// after the tool was killed, so each must still be in the tool's group to
// be believed: one already gone, or whose number already belongs to
// another group, is not watched. A /proc entry that cannot be parsed is an
// error, not a pass.
func learnToolProcs(read statReader, pids []int) ([]toolProc, error) {
	var out []toolProc
	for _, pid := range pids {
		raw, err := read(pid)
		if err != nil {
			continue // already gone
		}
		st, ok := parseProcStat(raw)
		if !ok {
			return nil, fmt.Errorf("process %d: cannot parse %q", pid, raw)
		}
		if st.pgrp != pids[0] {
			continue // gone, and the number is someone else's now
		}
		out = append(out, toolProc{pid: pid, start: st.start})
	}
	return out, nil
}

// What one look at a toolProc finds.
type procLook int

const (
	procRunning procLook = iota // still p, and running: the only one that may be killed
	procGone                    // no /proc entry, another process under the pid, or dead
	procUnknown                 // an entry that cannot be parsed: not gone, and not safe to kill
)

// look is one look at p. A process that has exited stays in /proc until it
// is reaped: as a zombie (Z) while it waits for its parent, then, while the
// parent (or the init or subreaper that adopted it) reaps it, briefly as
// dead (X). Neither runs. A Z that later reads X is the same dead process,
// not one that came back.
func (p toolProc) look(read statReader) procLook {
	raw, err := read(p.pid)
	if err != nil {
		return procGone
	}
	st, ok := parseProcStat(raw)
	switch {
	case !ok:
		return procUnknown
	case st.start != p.start, st.state == 'Z', st.state == 'X':
		return procGone
	}
	return procRunning
}

// When the tool's time is up, what it started goes with it: it runs in a
// process group of its own and the group is killed. A child left behind
// would also hold the output pipe open.
func TestListProfilesTimeoutKillsTheToolsChildren(t *testing.T) {
	old := profileListTimeout
	t.Cleanup(func() { profileListTimeout = old })
	// The test proves something only if the tool has started its child and
	// grandchild before its time is up. On a loaded machine a shell can
	// take longer than 300ms to get that far, so a run cut short is
	// checked (what did start must be gone) and tried again with more time.
	for _, timeout := range []time.Duration{300 * time.Millisecond, time.Second, 3 * time.Second, 10 * time.Second} {
		profileListTimeout = timeout
		pids := filepath.Join(t.TempDir(), "pids")
		// The tool (first: it names the group), a child and a grandchild,
		// both in the tool's group, then wait.
		tool := fakeProfileTool(t, "echo $$ >> '"+pids+"'\nsleep 300 &\necho $! >> '"+pids+"'\nsh -c 'sleep 300 & echo $! >> \""+pids+"\"; wait' &\necho $! >> '"+pids+"'\nwait")

		start := time.Now()
		got := ListProfiles(context.Background(), tool, t.TempDir(), []string{"PATH=/usr/bin:/bin"})
		if got.FromTool || !strings.Contains(got.Warning, fmt.Sprintf("did not finish in %s", timeout)) {
			t.Errorf("listing = %+v", got)
		}
		if d := time.Since(start); d > timeout+5*time.Second {
			t.Errorf("took %s", d)
		}
		raw, err := os.ReadFile(pids)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		fields := strings.Fields(string(raw))
		awaitGone(t, fields)
		if len(fields) == 4 {
			return
		}
		t.Logf("the tool was killed after %s before it had started everything (pids %q); again with more time", timeout, fields)
	}
	t.Fatal("fixture: the tool never started its child and grandchild (want 4 pids: the tool, child, grandchild, its shell)")
}

// claude-profile lists whatever extra_profiles holds. What is not a real,
// separate directory is not believed: it is in the warning, not in the
// list, and the endpoint refuses to be rooted there.
func TestAnEndpointDoesNotBelieveAnUnfitExtraProfile(t *testing.T) {
	p := testPaths(t)
	work := withProfile(t, p, "work").ConfigDir
	far := filepath.Join(p.Home, "elsewhere", "far")
	file := filepath.Join(p.Home, "elsewhere", "a-file")
	sub := filepath.Join(p.ConfigDir, "sub")
	inner := filepath.Join(work, "inner")
	missing := filepath.Join(p.Home, "not", "there")
	for _, d := range []string{far, sub, inner} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(file, []byte("x"), 0o600)
	tool := printing(t, listJSON("default", p.ConfigDir, "a-file", file, "far", far, "gone", missing, "home", p.Home,
		"in-default", sub, "in-work", inner, "root", "/", "work", work))
	p.Profiles = session.NewProfileSource(func() session.ProfileListing {
		return ListProfiles(context.Background(), tool, p.Home, []string{"HOME=" + p.Home, "PATH=/usr/bin:/bin"})
	})
	ctx := context.Background()
	l := NewLocal(p, "x", LocalOptions{ProcRoot: t.TempDir()})
	hi, err := l.Hello(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := session.ProfileLabels(hi.Profiles); got != "default, far, work" {
		t.Errorf("profiles = %s", got)
	}
	for _, w := range []string{`"a-file"`, `"gone"`, `"home"`, `"in-default"`, `"in-work"`, `"root"`, "not used"} {
		if !strings.Contains(hi.ProfilesWarning, w) {
			t.Errorf("the warning must name %s: %s", w, hi.ProfilesWarning)
		}
	}
	for _, dir := range []string{"/", p.Home, file, missing, sub, inner} {
		err := l.UseConfigDir(ctx, dir)
		if e, ok := err.(*Error); !ok || e.Code != "refused" {
			t.Errorf("UseConfigDir(%s) = %v, want refused", dir, err)
		}
	}
	if l.Paths().ConfigDir != p.ConfigDir {
		t.Errorf("a refused directory re-rooted the endpoint: %s", l.Paths().ConfigDir)
	}
	if err := l.UseConfigDir(ctx, far); err != nil {
		t.Errorf("the one fit extra profile: %v", err)
	}
}

// ignore_profiles ["default"] on a host whose endpoint starts at ~/.claude
// because nothing named anything — every remote helper: ~/.claude is not
// reported and not searched. Named by the driver, it is the endpoint's own.
func TestAnEndpointAtAHiddenDefault(t *testing.T) {
	p := testPaths(t)
	work := withProfile(t, p, "work").ConfigDir
	tool := printing(t, listJSON("work", work))
	p.Profiles = session.NewProfileSource(func() session.ProfileListing {
		return ListProfiles(context.Background(), tool, p.Home, []string{"HOME=" + p.Home, "PATH=/usr/bin:/bin"})
	})
	putTranscriptIn(t, p.ConfigDir)
	ctx := context.Background()
	l := NewLocal(p, "x", LocalOptions{ProcRoot: t.TempDir()})
	hi, err := l.Hello(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := session.ProfileLabels(hi.Profiles); got != "work" {
		t.Errorf("hello profiles = %s, want only work: default is hidden", got)
	}
	// The one question that does look there: would a copy elsewhere be a
	// second one? A plain `claude --resume` in ~/.claude finds this one.
	if located, err := l.LocateSession(ctx, session.ID(sid)); err != nil || len(located) != 1 || located[0].Dir != p.ConfigDir {
		t.Errorf("the fork check must see a copy in a hidden default: %+v %v", located, err)
	}
	if rows, err := l.ListSessions(ctx); err != nil || len(rows) != 0 {
		t.Errorf("a hidden default's sessions were listed: %d %v", len(rows), err)
	}
	if _, err := l.ResolveSession(ctx, session.Selector{ID: session.ID(sid)}); err == nil {
		t.Error("a session in a hidden default was resolved unasked")
	}

	// Named: there and back, it is one of the host's config dirs.
	for _, dir := range []string{work, p.ConfigDir} {
		if err := l.UseConfigDir(ctx, dir); err != nil {
			t.Fatalf("UseConfigDir(%s): %v", dir, err)
		}
	}
	hi, _ = l.Hello(ctx)
	if got := session.ProfileLabels(hi.Profiles); got != "default, work" {
		t.Errorf("hello profiles once ~/.claude was named = %s", got)
	}
	// Named, it is the endpoint's own for every op, not only those two.
	if s, err := l.ResolveSession(ctx, session.Selector{ID: session.ID(sid)}); err != nil || s.Paths.ConfigDir != p.ConfigDir {
		t.Errorf("resolve in the named ~/.claude: %v", err)
	}
	if rows, err := l.ListSessions(ctx); err != nil || len(rows) != 1 {
		t.Errorf("sessions of the named ~/.claude: %d rows, %v", len(rows), err)
	}
	if located, err := l.LocateSession(ctx, session.ID(sid)); err != nil || len(located) != 1 || located[0].Dir != p.ConfigDir {
		t.Errorf("located %+v %v, want the named ~/.claude", located, err)
	}
}

// The driver logs every line the helper writes to its stderr, so the
// other machine's "warning: …" about its claude-profile reaches the
// person running the teleport as "remote HOST: warning: …". The helper
// here is a script that says such a line and then becomes the real one.
func TestNewClientRelaysTheHelpersWarning(t *testing.T) {
	built := buildTestRemoteExe(t)
	remoteHome := t.TempDir()
	localBin := filepath.Join(remoteHome, ".local", "bin")
	if err := os.MkdirAll(localBin, 0o755); err != nil {
		t.Fatal(err)
	}
	const line = "warning: /usr/bin/claude-profile list --json failed (exit 2: bad config)"
	wrapper := "#!/bin/sh\necho '" + line + "' >&2\nexec '" + built + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(localBin, "claude-teleport"), []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	remoteEnv := []string{"HOME=" + remoteHome, "PATH=" + t.TempDir(), "TMUX_TMPDIR=" + filepath.Join(t.TempDir(), "no-tmux-here")}
	sc := dialOverRealShellFixture(t, remoteEnv)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var mu sync.Mutex
	var logged []string
	c, err := NewClient(ctx, sc, "claude-teleport", func(f string, a ...any) {
		mu.Lock()
		defer mu.Unlock()
		logged = append(logged, fmt.Sprintf(f, a...))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	relayed := func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, l := range logged {
			if strings.HasPrefix(l, "remote ") && strings.HasSuffix(l, ": "+line) {
				return true
			}
		}
		return false
	}
	for deadline := time.Now().Add(5 * time.Second); !relayed() && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	if !relayed() {
		mu.Lock()
		defer mu.Unlock()
		t.Errorf("the helper's warning was not relayed; logged: %q", logged)
	}
}

// waitGone waits for the processes whose ids are in file (n of them, the
// tool's first) to be gone, as awaitGone does.
func waitGone(t *testing.T, file string, n int) {
	t.Helper()
	var fields []string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		raw, _ := os.ReadFile(file)
		if fields = strings.Fields(string(raw)); len(fields) == n {
			break
		}
	}
	if len(fields) != n {
		t.Fatalf("fixture: want %d pids, got %q", n, fields)
	}
	awaitGone(t, fields)
}

// awaitGone waits for each of the processes pids (the tool first, as the
// fake tools write them) to be gone, and reports any that is still running
// after a generous deadline. Each verdict rests on ONE look: a process seen
// gone stays gone, and looking again only risks reading a /proc entry that
// is half torn down.
func awaitGone(t *testing.T, pids []string) {
	t.Helper()
	var ids []int
	for _, f := range pids {
		pid, err := strconv.Atoi(f)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, pid)
	}
	procs, err := learnToolProcs(procfsStat, ids)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for _, p := range procs {
		for look := p.look(procfsStat); look != procGone; look = p.look(procfsStat) {
			if time.Now().After(deadline) {
				t.Errorf("process %d of the tool is still running", p.pid)
				killToolProc(procfsStat, syscall.Kill, p)
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// killToolProc kills p so that a failure leaves nothing behind, but only
// if a look just before shows the pid is still p: never a process that
// merely has its number now. kill is syscall.Kill but for the tests of
// this decision, which must not signal anything real.
func killToolProc(read statReader, kill func(int, syscall.Signal) error, p toolProc) bool {
	if p.look(read) != procRunning {
		return false
	}
	kill(p.pid, syscall.SIGKILL)
	return true
}

// fakeStat is a /proc/<pid>/stat line; comm has a ") " in it, as a
// process may name itself.
func fakeStat(pid int, state byte, pgrp int, start string) []byte {
	return fmt.Appendf(nil, "%d (a) b) %c 1 %d %d 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 %s 8192 100 0\n", pid, state, pgrp, pgrp, start)
}

// The waits above decide from /proc, where a pid outlives its process
// (zombie, being reaped) and then names another one. They must call such
// a pid gone, and must never kill the process that has the number now.
func TestToolProcDecisions(t *testing.T) {
	if st, ok := parseProcStat(fakeStat(7, 'S', 5, "1234")); !ok || st != (procStat{state: 'S', pgrp: 5, start: "1234"}) {
		t.Fatalf("parse = %+v %v", st, ok)
	}
	if runtime.GOOS == "linux" {
		raw, err := procfsStat(os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		if st, ok := parseProcStat(raw); !ok || st.pgrp != syscall.Getpgrp() || st.start == "" {
			t.Errorf("parse of this process's own stat = %+v %v", st, ok)
		}
	}

	stats := map[int][]byte{}
	read := func(pid int) ([]byte, error) {
		if raw, ok := stats[pid]; ok {
			return raw, nil
		}
		return nil, os.ErrNotExist
	}
	// Learning: the tool (100) leads the group. 101 is running in it, 102
	// is already gone, 103's number already belongs to another group.
	stats[100] = fakeStat(100, 'S', 100, "500")
	stats[101] = fakeStat(101, 'S', 100, "501")
	stats[103] = fakeStat(103, 'S', 900, "999")
	procs, err := learnToolProcs(read, []int{100, 101, 102, 103})
	if err != nil {
		t.Fatal(err)
	}
	if want := []toolProc{{100, "500"}, {101, "501"}}; fmt.Sprint(procs) != fmt.Sprint(want) {
		t.Errorf("learned %v, want %v", procs, want)
	}
	stats[104] = []byte("garbage")
	if _, err := learnToolProcs(read, []int{100, 104}); err == nil {
		t.Error("an unparseable stat must fail the test, not pass it")
	}

	p := toolProc{pid: 101, start: "501"}
	for _, c := range []struct {
		name string
		stat []byte // nil: no /proc entry
		want procLook
		kill bool
	}{
		{"running", fakeStat(101, 'S', 100, "501"), procRunning, true},
		{"in uninterruptible sleep", fakeStat(101, 'D', 100, "501"), procRunning, true},
		{"zombie", fakeStat(101, 'Z', 100, "501"), procGone, false},
		{"being reaped", fakeStat(101, 'X', 100, "501"), procGone, false},
		{"reaped", nil, procGone, false},
		{"pid reused", fakeStat(101, 'S', 101, "777"), procGone, false},
		{"pid reused in the same group number", fakeStat(101, 'R', 100, "778"), procGone, false},
		{"unparseable", []byte("101 (x"), procUnknown, false},
	} {
		if c.stat == nil {
			delete(stats, 101)
		} else {
			stats[101] = c.stat
		}
		if got := p.look(read); got != c.want {
			t.Errorf("%s: look = %d, want %d", c.name, got, c.want)
		}
		var killed []int
		did := killToolProc(read, func(pid int, sig syscall.Signal) error {
			killed = append(killed, pid)
			return nil
		}, p)
		if did != c.kill || (len(killed) == 1) != c.kill {
			t.Errorf("%s: killed = %v (%v), want a kill: %v", c.name, killed, did, c.kill)
		}
	}
}

// A command that is cancelled (Ctrl-C in a teleport that handles the
// signal) does not wait out the tool's ten seconds: the tool and what it
// started are killed at once.
func TestListProfilesStopsWhenTheCommandIsCancelled(t *testing.T) {
	pids := filepath.Join(t.TempDir(), "pids")
	tool := fakeProfileTool(t, "echo $$ >> '"+pids+"'\nsleep 300 &\necho $! >> '"+pids+"'\nwait")
	ctx, cancel := context.WithCancel(context.Background())
	// Cancel once the tool has started its child, not after a fixed time: on
	// a loaded machine the shell may not have got that far in 300ms.
	cancelled := make(chan time.Time, 1)
	go func() {
		defer cancel()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if raw, _ := os.ReadFile(pids); len(strings.Fields(string(raw))) == 2 {
				break
			}
		}
		cancelled <- time.Now()
	}()
	got := ListProfiles(ctx, tool, t.TempDir(), []string{"PATH=/usr/bin:/bin"})
	if d := time.Since(<-cancelled); d > 5*time.Second {
		t.Errorf("a cancelled command waited %s for the tool", d)
	}
	if got.FromTool || !strings.Contains(got.Warning, "was interrupted") {
		t.Errorf("listing = %+v", got)
	}
	waitGone(t, pids, 2)
}

// The tool is in a session of its own, so a signal that ends this process
// does not reach it. The kernel kills it instead (Linux): a hung
// claude-profile does not outlive the claude-teleport that asked it. The
// "claude-teleport" here is this test binary run again, and killed.
func TestListProfilesToolDiesWithTheProcessThatAskedIt(t *testing.T) {
	if tool := os.Getenv("TELEPORT_TEST_HUNG_TOOL"); tool != "" {
		ListProfiles(context.Background(), tool, os.Getenv("HOME"), []string{"PATH=/usr/bin:/bin"})
		return
	}
	if runtime.GOOS != "linux" {
		t.Skip("the parent-death signal is Linux's")
	}
	pids := filepath.Join(t.TempDir(), "pids")
	tool := fakeProfileTool(t, "echo $$ >> '"+pids+"'\nexec sleep 300")
	cmd := osexec.Command(os.Args[0], "-test.run=^TestListProfilesToolDiesWithTheProcessThatAskedIt$")
	cmd.Env = append(os.Environ(), "TELEPORT_TEST_HUNG_TOOL="+tool)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if raw, _ := os.ReadFile(pids); len(strings.Fields(string(raw))) == 1 {
			break
		}
	}
	cmd.Process.Kill()
	cmd.Wait()
	waitGone(t, pids, 1)
}
