package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mithro/go-claude-teleport/internal/orchestrate"
	"github.com/mithro/go-claude-teleport/internal/remote"
	"github.com/mithro/go-claude-teleport/internal/session"
	"github.com/mithro/go-claude-teleport/test/fakeclaude/harness"
)

const (
	profA = "aaaaaaaa-1111-4222-8333-444444444444"
	profB = "bbbbbbbb-1111-4222-8333-444444444444"
)

// profileDir creates ~/.claude-NAME under home, marked as a used config dir.
func profileDir(t *testing.T, home, name string) string {
	t.Helper()
	dir := filepath.Join(home, ".claude-"+name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".claude.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func writeProfileTranscript(t *testing.T, configDir, cwd, id, ts string) {
	t.Helper()
	proj := filepath.Join(configDir, "projects", session.Munge(cwd))
	if err := os.MkdirAll(proj, 0o700); err != nil {
		t.Fatal(err)
	}
	line := `{"type":"user","cwd":"` + cwd + `","sessionId":"` + id + `","gitBranch":"main","version":"2.1.247","timestamp":"` + ts + `","message":{"role":"user","content":"hi"}}` + "\n"
	if err := os.WriteFile(filepath.Join(proj, id+".jsonl"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
}

// `list` shows the sessions of every config dir on the host and says which
// one each is in; --config-dir asks for one of them only.
func TestListCoversEveryProfile(t *testing.T) {
	home := t.TempDir()
	os.MkdirAll(filepath.Join(home, ".claude"), 0o700)
	work := profileDir(t, home, "work")
	writeProfileTranscript(t, filepath.Join(home, ".claude"), "/w/a", profA, "2026-01-01T00:00:00Z")
	writeProfileTranscript(t, work, "/w/b", profB, "2026-01-02T00:00:00Z")
	env := []string{"HOME=" + home, "TMUX_TMPDIR=" + filepath.Join(home, "no-tmux")}

	code, out, stderr := run(t, env, "list")
	if code != ExitOK {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	header := strings.SplitN(out, "\n", 2)[0]
	if !strings.Contains(header, "PROFILE") {
		t.Errorf("no PROFILE column:\n%s", out)
	}
	for _, w := range []string{"aaaaaaaa  idle   default", "bbbbbbbb  idle   work"} {
		if !strings.Contains(out, w) {
			t.Errorf("list lacks %q:\n%s", w, out)
		}
	}

	code, out, _ = run(t, env, "list", "--json")
	var rows []listRow
	if code != ExitOK || json.Unmarshal([]byte(out), &rows) != nil || len(rows) != 2 {
		t.Fatalf("json: %d %s", code, out)
	}
	byID := map[string]listRow{}
	for _, r := range rows {
		byID[r.ID] = r
	}
	if byID[profB].Profile != "work" || byID[profB].ConfigDir != work || byID[profA].Profile != "default" {
		t.Errorf("rows = %+v", rows)
	}

	code, out, _ = run(t, env, "list", "--config-dir", work)
	if code != ExitOK || strings.Contains(out, "aaaaaaaa") || !strings.Contains(out, "bbbbbbbb") || strings.Contains(out, "PROFILE") {
		t.Errorf("--config-dir must list that config dir alone, in the plain table:\n%s", out)
	}
}

// A host with only ~/.claude keeps the table it always had.
func TestListSingleConfigDirHasNoProfileColumn(t *testing.T) {
	home := t.TempDir()
	writeProfileTranscript(t, filepath.Join(home, ".claude"), "/w/a", profA, "2026-01-01T00:00:00Z")
	code, out, stderr := run(t, []string{"HOME=" + home, "TMUX_TMPDIR=" + filepath.Join(home, "no-tmux")}, "list")
	if code != ExitOK || strings.Contains(out, "PROFILE") || !strings.Contains(out, "aaaaaaaa  idle") {
		t.Fatalf("exit %d\n%s%s", code, out, stderr)
	}
}

// Issue #35: a session in a profile is selected without CLAUDE_CONFIG_DIR.
func TestInspectFindsASessionInAProfile(t *testing.T) {
	home := t.TempDir()
	os.MkdirAll(filepath.Join(home, ".claude"), 0o700)
	work := profileDir(t, home, "work")
	writeProfileTranscript(t, work, "/w/b", profB, "2026-01-02T00:00:00Z")
	env := []string{"HOME=" + home, "TMUX_TMPDIR=" + filepath.Join(home, "no-tmux")}
	for _, sel := range []string{profB, "bbbbbbbb"} {
		code, out, stderr := run(t, env, "inspect", sel)
		if code != ExitOK || !strings.Contains(out, filepath.Join(work, "projects")) {
			t.Errorf("inspect %s: exit %d\n%s%s", sel, code, out, stderr)
		}
	}
	code, _, stderr := run(t, env, "inspect", "cccccccc")
	if code != ExitRefused || !strings.Contains(stderr, "default, work") {
		t.Errorf("not found must say where it looked: exit %d %s", code, stderr)
	}
}

func TestPlaceholderEnv(t *testing.T) {
	env := []string{"HOME=/home/a", "CLAUDE_CONFIG_DIR=/somewhere/else", "PATH=/bin"}
	work := session.NewPaths("/home/a", "/home/a/.claude-work", "", true)
	def := session.NewPaths("/home/a", "/home/a/.claude", "", true)

	if got := placeholderEnv(env, work, false); strings.Join(got, " ") != strings.Join(env, " ") {
		t.Errorf("without --config-dir the pane's environment is passed through: %v", got)
	}
	got := strings.Join(placeholderEnv(env, work, true), " ")
	if got != "HOME=/home/a PATH=/bin CLAUDE_CONFIG_DIR=/home/a/.claude-work" {
		t.Errorf("profile: %s", got)
	}
	// ~/.claude: the variable must be ABSENT, or Claude Code looks for its
	// global config inside the directory.
	got = strings.Join(placeholderEnv(env, def, true), " ")
	if got != "HOME=/home/a PATH=/bin" {
		t.Errorf("default: %s", got)
	}
}

// The placeholder typed into a destination pane names the session's config
// dir; the claude it starts must get it, whatever the pane's shell has.
func TestPlaceholderConfigDirReachesClaude(t *testing.T) {
	home := t.TempDir()
	work := profileDir(t, home, "work")
	cwd := filepath.Join(home, "w")
	os.MkdirAll(cwd, 0o700)
	writeProfileTranscript(t, work, cwd, phSID, "2026-01-02T00:00:00Z")

	oldExec, oldLook, oldChdir, oldIn, oldOut := execveFn, lookPathFn, chdirFn, stdinTTYFn, stdoutTTYFn
	t.Cleanup(func() {
		execveFn, lookPathFn, chdirFn, stdinTTYFn, stdoutTTYFn = oldExec, oldLook, oldChdir, oldIn, oldOut
	})
	var gotEnv, gotArgv []string
	var gotDir string
	execveFn = func(path string, argv []string, env []string) error { gotArgv, gotEnv = argv, env; return nil }
	lookPathFn = func(file string) (string, error) { return "/usr/local/bin/" + file, nil }
	chdirFn = func(dir string) error { gotDir = dir; return nil }
	stdinTTYFn = func() bool { return false }
	stdoutTTYFn = func() bool { return false }
	t.Setenv("CLAUDE_CONFIG_DIR", "/the/panes/own")

	// The pane's own environment points at a different config dir.
	code, _, stderr := run(t, []string{"HOME=" + home, "CLAUDE_CONFIG_DIR=" + filepath.Join(home, ".claude")},
		"placeholder", "--resume", phSID, "--config-dir", work, "--now")
	if code != ExitOK {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if strings.Join(gotArgv, " ") != "claude --resume "+phSID {
		t.Errorf("argv = %v", gotArgv)
	}
	if gotDir != cwd {
		t.Errorf("the launch directory comes from the profile's transcript: chdir %q, want %q", gotDir, cwd)
	}
	n := 0
	for _, kv := range gotEnv {
		if strings.HasPrefix(kv, "CLAUDE_CONFIG_DIR=") {
			n++
			if kv != "CLAUDE_CONFIG_DIR="+work {
				t.Errorf("claude got %s", kv)
			}
		}
	}
	if n != 1 {
		t.Errorf("CLAUDE_CONFIG_DIR appears %d times in claude's environment", n)
	}
}

// The command line with --config-dir is still recognised as a placeholder
// holding the session (procx, `list`, and claude-profile's own pattern all
// key on `claude-teleport placeholder ... --resume <uuid>`).
func TestPlaceholderArgvWithConfigDirIsStillRecognised(t *testing.T) {
	argv := orchestrate.PlaceholderArgv(session.ID(phSID), "/cap.txt", true, "", "", "/home/a/.claude-work")
	want := "claude-teleport placeholder --resume " + phSID + " --config-dir /home/a/.claude-work --saved-output /cap.txt --now"
	if strings.Join(argv, " ") != want {
		t.Errorf("argv = %q", strings.Join(argv, " "))
	}
	if sid, placeholder, ok := session.ArgvSessionID(argv); !ok || !placeholder || sid != phSID {
		t.Errorf("not recognised: %q %v %v", sid, placeholder, ok)
	}
	// claude-resume has no way to be told a config dir.
	if got := orchestrate.SuspendArgv(session.ID(phSID), "", true, "/home/a/.claude-work"); got[0] != "claude-teleport" {
		t.Errorf("a session outside ~/.claude must be suspended with our placeholder: %v", got)
	}
	if got := orchestrate.SuspendArgv(session.ID(phSID), "", true, ""); got[0] != "claude-resume" {
		t.Errorf("~/.claude keeps claude-resume: %v", got)
	}
}

// Issue #36: the start-failure hint must not assert a missing login when
// the error carries the pane's own words.
func TestStartFailureHintPointsAtThePaneExcerpt(t *testing.T) {
	var buf bytes.Buffer
	stepErr := "conflict: destination Claude not confirmed within 1m30s: no live registry entry for the session\nwork:@1.%7 on dest" + remote.PaneTailMarker + "    claude-profile: session is in the reserved default profile"
	startFailureHint(&buf, fixtureSID, stepErr)
	got := buf.String()
	if strings.Contains(got, "log in there (") || !strings.Contains(got, "last lines are shown above") || !strings.Contains(got, "claude-teleport continue "+fixtureSID) {
		t.Errorf("hint:\n%s", got)
	}
}

func TestDestProfileFlags(t *testing.T) {
	env := []string{"HOME=" + t.TempDir()}
	code, _, stderr := run(t, env, "--to", "h.example", "--dest-profile", "a", "--dest-config-dir", "/x")
	if code != ExitUsage || !strings.Contains(stderr, "mutually exclusive") {
		t.Errorf("exit %d %s", code, stderr)
	}
	code, _, stderr = run(t, env, "--to", "h.example", "--dest-config-dir", "rel/dir")
	if code != ExitUsage || !strings.Contains(stderr, "must be absolute") {
		t.Errorf("exit %d %s", code, stderr)
	}

	a := &app{env: map[string]string{"HOME": "/home/a"}}
	o, err := a.teleportOptions(teleportFlags{To: "h", State: "auto", DestProfile: "pcb"}, []string{fixtureSID})
	if err != nil || o.DestProfile != "pcb" || o.DestConfigDir != "" {
		t.Errorf("--dest-profile: %+v %v", o, err)
	}
	// With --from this host is the destination: --config-dir names it.
	a.configDir = "/home/a/.claude-work/"
	o, err = a.teleportOptions(teleportFlags{From: "h", State: "auto"}, []string{fixtureSID})
	if err != nil || o.DestConfigDir != "/home/a/.claude-work" {
		t.Errorf("--from with --config-dir: %+v %v", o, err)
	}
	o, _ = a.teleportOptions(teleportFlags{To: "h", State: "auto"}, []string{fixtureSID})
	if o.DestConfigDir != "" {
		t.Errorf("--to: --config-dir is the SOURCE's, not the destination's: %+v", o)
	}
}

func TestContinueNotesAnIgnoredDestProfile(t *testing.T) {
	stored := orchestrate.Options{DestConfigDir: "/home/b/.claude-pcb"}
	notes, _, changed := continueFlags(stored, orchestrate.Options{DestProfile: "work"}, false)
	if changed || len(notes) != 1 || !strings.Contains(notes[0], "--dest-profile work") || !strings.Contains(notes[0], "/home/b/.claude-pcb") {
		t.Errorf("notes = %v changed = %v", notes, changed)
	}
}

func TestDoctorReportsProfiles(t *testing.T) {
	root := t.TempDir()
	cfg := filepath.Join(root, ".claude")
	os.MkdirAll(cfg, 0o700) // never used: no projects/
	work := profileDir(t, root, "work")
	os.MkdirAll(filepath.Join(work, "projects"), 0o700)
	env := harness.Env(t, root, cfg, "XDG_DATA_HOME="+filepath.Join(root, "data"))
	// harness.Env exports CLAUDE_CONFIG_DIR; drop it so ~/.claude is the
	// default rather than an explicit choice.
	var clean []string
	for _, kv := range env {
		if !strings.HasPrefix(kv, "CLAUDE_CONFIG_DIR=") {
			clean = append(clean, kv)
		}
	}
	code, out, stderr := run(t, clean, "doctor")
	if code != ExitOK {
		t.Fatalf("a host whose sessions are all in profiles is healthy: exit %d\n%s%s", code, out, stderr)
	}
	for _, w := range []string{"ok    profiles", "default, work", "with sessions: work", "other profiles do"} {
		if !strings.Contains(out, w) {
			t.Errorf("doctor lacks %q:\n%s", w, out)
		}
	}
}

// Over real ssh (loopback): the session is in profile "work" here, the
// host has a "work" profile too, and the plan goes there — which exercises
// use-config-dir and locate-session over the wire, and the destination's
// own validation of manifest paths against the profile it was rooted at.
func TestInspectHostPlansIntoTheSameNamedProfile(t *testing.T) {
	claudeDir := harness.Build(t)
	t.Setenv("PATH", claudeDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	noTmux := filepath.Join(t.TempDir(), "no-tmux-here")

	remoteEnv, remoteHome := testEnv(t)
	remoteEnv = append(remoteEnv, "TMUX_TMPDIR="+noTmux)
	remoteWork := profileDir(t, remoteHome, "work")
	target, opts, localHome := remoteHost(t, remoteEnv)
	localEnv := []string{"HOME=" + localHome, "USER=alice", "PATH=" + os.Getenv("PATH"), "TMUX_TMPDIR=" + noTmux}

	localWork := profileDir(t, localHome, "work")
	cwd := filepath.Join(localHome, "proj")
	os.MkdirAll(cwd, 0o755)
	seed := exec.Command("claude", "-p", "--session-id", tsid, "hi")
	seed.Dir = cwd
	seed.Env = append(os.Environ(), "HOME="+localHome, "CLAUDE_CONFIG_DIR="+localWork, "PATH="+os.Getenv("PATH"))
	if out, err := seed.CombinedOutput(); err != nil {
		t.Fatalf("seed: %v\n%s", err, out)
	}

	var out, errOut bytes.Buffer
	code := Main(append([]string{"inspect", tsid, "--host", target}, opts...), strings.NewReader(""), &out, &errOut, localEnv)
	if code != ExitOK {
		t.Fatalf("exit %d\nstdout: %s\nstderr: %s", code, out.String(), errOut.String())
	}
	for _, want := range []string{"Plan against " + target, localWork + " (profile work) -> " + remoteWork + " (profile work)", "same name"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("inspect --host output missing %q:\n%s", want, out.String())
		}
	}

	// A profile the host does not have is refused, listing what it has.
	out.Reset()
	errOut.Reset()
	args := append([]string{"--to", target, "--dry-run", "--dest-profile", "nope", tsid}, opts...)
	code = Main(args, strings.NewReader(""), &out, &errOut, localEnv)
	if code != ExitRefused || !strings.Contains(errOut.String(), `no profile "nope"`) || !strings.Contains(errOut.String(), "default, work") {
		t.Errorf("exit %d\nstdout: %s\nstderr: %s", code, out.String(), errOut.String())
	}
}
