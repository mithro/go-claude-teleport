package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mithro/go-claude-teleport/internal/orchestrate"
	"github.com/mithro/go-claude-teleport/internal/remote"
	"github.com/mithro/go-claude-teleport/internal/session"
	"github.com/mithro/go-claude-teleport/internal/testsock"
	"github.com/mithro/go-claude-teleport/internal/version"
	"github.com/mithro/go-claude-teleport/test/fakeclaude/harness"
)

// testProfileTool is the variable a test puts in the environment it hands
// to Main to give that run a claude-profile: the path of a fake one.
const testProfileTool = "TEST_CLAUDE_PROFILE"

// Tests in this package call Main in-process, on machines that may or may
// not have a real claude-profile installed. None of them may start it —
// the result would depend on the machine — so the in-process lookup is
// replaced: a run has a claude-profile only when its environment names a
// fake one, and otherwise has none, like a host where it is not installed.
// What finds the real tool (remote.ProfileSource) is tested in
// internal/remote.
func init() {
	profileSourceFn = func(_ context.Context, home string, env []string) *session.ProfileSource {
		tool := envValue(env, testProfileTool)
		if tool == "" {
			return nil
		}
		return session.NewProfileSource(func() session.ProfileListing {
			return remote.ListProfiles(context.Background(), tool, home, env)
		})
	}
}

// fakeProfileTool writes an executable claude-profile whose `list --json`
// runs body, and returns the environment entry that makes a run use it.
// It appends a line to the returned calls file each time it is started.
func fakeProfileTool(t *testing.T, body string) (envEntry, calls string) {
	t.Helper()
	dir := t.TempDir()
	tool, calls := filepath.Join(dir, "claude-profile"), filepath.Join(dir, "calls")
	script := "#!/bin/sh\necho call >> '" + calls + "'\nif [ \"$*\" != 'list --json' ]; then echo \"unexpected arguments: $*\" >&2; exit 64; fi\n" + body + "\n"
	if err := os.WriteFile(tool, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return testProfileTool + "=" + tool, calls
}

// profileToolListing is a fake claude-profile listing these profiles
// (pairs of name and directory).
func profileToolListing(t *testing.T, nameDir ...string) (envEntry, calls string) {
	t.Helper()
	var ps []string
	for i := 0; i+1 < len(nameDir); i += 2 {
		ps = append(ps, fmt.Sprintf(`{"name": %q, "dir": %q, "default": %v, "reserved": false, "account": "", "logged_in": false, "chromes": []}`,
			nameDir[i], nameDir[i+1], nameDir[i] == "default"))
	}
	doc := filepath.Join(t.TempDir(), "list.json")
	if err := os.WriteFile(doc, []byte(`{"accounts": [], "account_details": [], "profiles": [`+strings.Join(ps, ", ")+`], "configs": [], "chromes": []}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return fakeProfileTool(t, "cat '"+doc+"'")
}

// profileToolHome is a home whose claude-profile lists default, far (a
// config dir outside ~/.claude-NAME) and work, and hides ~/.claude-old.
// Each of far, work and old holds one session.
func profileToolHome(t *testing.T) (home, far, old string, env []string, calls string) {
	t.Helper()
	home = t.TempDir()
	os.MkdirAll(filepath.Join(home, ".claude"), 0o700)
	work := profileDir(t, home, "work")
	old = profileDir(t, home, "old")
	far = filepath.Join(home, "elsewhere", "far")
	os.MkdirAll(far, 0o700)
	os.WriteFile(filepath.Join(far, ".claude.json"), []byte("{}\n"), 0o600)
	writeProfileTranscript(t, far, "/w/a", profA, "2026-01-01T00:00:00Z")
	writeProfileTranscript(t, work, "/w/b", profB, "2026-01-02T00:00:00Z")
	writeProfileTranscript(t, old, "/w/c", profC, "2026-01-03T00:00:00Z")
	tool, calls := profileToolListing(t, "default", filepath.Join(home, ".claude"), "far", far, "work", work)
	env = []string{"HOME=" + home, "PATH=/usr/bin:/bin", "TMUX_TMPDIR=" + testsock.TempDir(t), tool}
	return home, far, old, env, calls
}

const profC = "cccccccc-1111-4222-8333-444444444444"

// list and inspect work from claude-profile's list: the extra profile's
// session is there under the profile's name, the hidden profile's is not,
// and --config-dir still reaches the hidden one.
func TestListAndInspectUseClaudeProfilesList(t *testing.T) {
	_, far, old, env, calls := profileToolHome(t)

	code, out, stderr := run(t, env, "list")
	if code != ExitOK {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	for _, w := range []string{"aaaaaaaa  idle   far", "bbbbbbbb  idle   work"} {
		if !strings.Contains(out, w) {
			t.Errorf("list lacks %q:\n%s", w, out)
		}
	}
	if strings.Contains(out, "cccccccc") {
		t.Errorf("list shows the session of a profile claude-profile hides:\n%s", out)
	}
	if raw, _ := os.ReadFile(calls); strings.Count(string(raw), "call") != 1 {
		t.Errorf("one run started claude-profile %d times, want once", strings.Count(string(raw), "call"))
	}

	code, out, stderr = run(t, env, "inspect", "aaaaaaaa")
	if code != ExitOK || !strings.Contains(out, filepath.Join(far, "projects")) {
		t.Errorf("inspect a session in the extra profile: exit %d\n%s%s", code, out, stderr)
	}
	code, out, stderr = run(t, env, "inspect", "--config-dir", far, "aaaaaaaa")
	if code != ExitOK || !strings.Contains(out, filepath.Join(far, "projects")) {
		t.Errorf("inspect --config-dir FAR: exit %d\n%s%s", code, out, stderr)
	}

	code, _, stderr = run(t, env, "inspect", "cccccccc")
	if code != ExitRefused || !strings.Contains(stderr, "default, far, work") {
		t.Errorf("a hidden profile must not be searched, and the error says where it looked: exit %d %s", code, stderr)
	}
	code, out, stderr = run(t, env, "list", "--config-dir", old)
	if code != ExitOK || !strings.Contains(out, "cccccccc") || strings.Contains(out, "aaaaaaaa") {
		t.Errorf("--config-dir on the hidden profile lists it alone: exit %d\n%s%s", code, out, stderr)
	}
	code, out, stderr = run(t, env, "inspect", "--config-dir", old, "cccccccc")
	if code != ExitOK || !strings.Contains(out, filepath.Join(old, "projects")) {
		t.Errorf("inspect --config-dir on the hidden profile: exit %d\n%s%s", code, out, stderr)
	}
}

// A run that needs no list of profiles does not start claude-profile.
func TestClaudeProfileIsNotAskedWhenNoListIsNeeded(t *testing.T) {
	_, _, _, env, calls := profileToolHome(t)
	if code, _, stderr := run(t, env, "version"); code != ExitOK {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if _, err := os.Stat(calls); err == nil {
		t.Error("`version` started claude-profile")
	}
}

// doctor says where the list came from, and — the one warning — when a
// claude-profile that is installed could not be asked. Neither fails it.
func TestDoctorReportsWhereProfilesComeFrom(t *testing.T) {
	root := t.TempDir()
	cfg := filepath.Join(root, ".claude")
	os.MkdirAll(filepath.Join(cfg, "projects"), 0o700)
	work := profileDir(t, root, "work")
	profileDir(t, root, "old")
	far := filepath.Join(root, "elsewhere", "far")
	os.MkdirAll(filepath.Join(far, "projects"), 0o700)
	var base []string
	for _, kv := range harness.Env(t, root, cfg, "XDG_DATA_HOME="+filepath.Join(root, "data")) {
		if !strings.HasPrefix(kv, "CLAUDE_CONFIG_DIR=") {
			base = append(base, kv)
		}
	}

	good, _ := profileToolListing(t, "default", cfg, "far", far, "work", work)
	code, out, stderr := run(t, append(base[:len(base):len(base)], good), "doctor")
	if code != ExitOK {
		t.Fatalf("exit %d\n%s%s", code, out, stderr)
	}
	for _, w := range []string{"ok    profile source", strings.TrimPrefix(good, testProfileTool+"=") + " list --json", "3 config dirs: default, far, work", "with sessions: default, far"} {
		if !strings.Contains(out, w) {
			t.Errorf("doctor lacks %q:\n%s", w, out)
		}
	}
	if strings.Contains(out, "warn  ") || strings.Contains(stderr, "warning:") {
		t.Errorf("nothing was wrong:\n%s%s", out, stderr)
	}

	for name, body := range map[string]string{
		"failing": "echo 'claude-profile: config.json: profiles: bad' >&2\nexit 2",
		"garbage": "echo 'default  ~/.claude'",
	} {
		t.Run(name, func(t *testing.T) {
			bad, _ := fakeProfileTool(t, body)
			code, out, stderr := run(t, append(base[:len(base):len(base)], bad), "doctor")
			if code != ExitOK {
				t.Fatalf("a claude-profile that cannot be asked must not fail doctor: exit %d\n%s%s", code, out, stderr)
			}
			// A row of its own status: not "ok", and not a failure.
			if strings.Count(out, "\nwarn  ") != 1 || !strings.Contains(out, "warn  profile source     ") || strings.Contains(out, "ok    profile source") {
				t.Errorf("want exactly one warn row, the profile source:\n%s", out)
			}
			// doctor shows it in the row: not a second time on stderr.
			if strings.Contains(stderr, "warning:") {
				t.Errorf("doctor repeated the row on stderr: %s", stderr)
			}
			// The naming pattern: the hidden profile is back, the extra one gone.
			if !strings.Contains(out, "3 config dirs: default, old, work") {
				t.Errorf("doctor must list the naming pattern's profiles:\n%s", out)
			}
		})
	}

	// No claude-profile at all: nothing to say.
	code, out, stderr = run(t, base, "doctor")
	if code != ExitOK || strings.Contains(out, "profile source") || !strings.Contains(out, "3 config dirs: default, old, work") {
		t.Errorf("without claude-profile: exit %d\n%s%s", code, out, stderr)
	}
}

// A claude-profile that is installed and cannot be asked is said once by
// whichever command first needs the list: list and inspect, which never
// say hello to an endpoint, as much as a teleport. The command still
// works, from the naming pattern.
func TestListAndInspectWarnOnceWhenClaudeProfileCannotBeAsked(t *testing.T) {
	_, _, _, env, _ := profileToolHome(t)
	bad, calls := fakeProfileTool(t, "echo 'claude-profile: config.json: profiles: bad' >&2\nexit 2")
	env = append(env[:len(env)-1:len(env)-1], bad)

	for _, args := range [][]string{{"list"}, {"inspect", "cccccccc"}} {
		os.Remove(calls)
		code, out, stderr := run(t, env, args...)
		if code != ExitOK {
			t.Fatalf("%v: exit %d\n%s%s", args, code, out, stderr)
		}
		if n := strings.Count(stderr, "warning: "); n != 1 || !strings.Contains(stderr, "exit 2") || !strings.Contains(stderr, "profiles: bad") {
			t.Errorf("%v: want one warning naming the failure, got %d:\n%s", args, n, stderr)
		}
		// The naming pattern: the profile claude-profile would hide is back.
		if !strings.Contains(out, "cccccccc") {
			t.Errorf("%v: the naming pattern's profiles must be used:\n%s", args, out)
		}
		if raw, _ := os.ReadFile(calls); strings.Count(string(raw), "call") != 1 {
			t.Errorf("%v started claude-profile %d times, want once", args, strings.Count(string(raw), "call"))
		}
	}
	// A command that needs no list says nothing.
	if code, _, stderr := run(t, env, "version"); code != ExitOK || strings.Contains(stderr, "warning") {
		t.Errorf("version: exit %d %s", code, stderr)
	}
}

// The helper on the other machine says the same line on its stderr — the
// driver logs every such line as "remote HOST: …" — and hello carries it,
// so that `doctor HOST` has a row for it.
func TestTheRemoteHelperReportsItsClaudeProfile(t *testing.T) {
	remoteEnv, _ := testEnv(t)
	bad, _ := fakeProfileTool(t, "echo 'claude-profile: config.json: profiles: bad' >&2\nexit 2")
	remoteEnv = append(remoteEnv, bad)

	stdin := strings.NewReader(fmt.Sprintf(`{"id":1,"op":"hello","args":{"version":"dev","protocol":%d}}`, version.Protocol) + "\n")
	var stdout, stderr bytes.Buffer
	if code := Main([]string{"remote", "serve"}, stdin, &stdout, &stderr, remoteEnv); code != ExitOK {
		t.Fatalf("exit %d, stderr %s", code, stderr.String())
	}
	if n := strings.Count(stderr.String(), "warning: "); n != 1 || !strings.Contains(stderr.String(), "exit 2") {
		t.Errorf("the helper's stderr must carry the warning once, got %d: %q", n, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"profiles_warning":"`) {
		t.Errorf("hello must carry the warning: %s", stdout.String())
	}

	claudeDir := harness.Build(t)
	t.Setenv("PATH", claudeDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	target, opts, localHome := remoteHost(t, remoteEnv)
	cfg := filepath.Join(localHome, ".claude")
	os.MkdirAll(filepath.Join(cfg, "projects"), 0o700)
	localEnv := []string{"HOME=" + localHome, "USER=alice", "CLAUDE_CONFIG_DIR=" + cfg, "PATH=" + os.Getenv("PATH"), "SSH_AUTH_SOCK=/nonexistent/agent.sock"}
	code, out, errOut := run(t, localEnv, append([]string{"doctor", target}, opts...)...)
	if code != ExitOK {
		t.Fatalf("a remote claude-profile that cannot be asked must not fail doctor: exit %d\n%s%s", code, out, errOut)
	}
	if !strings.Contains(out, "warn  remote profile source") || !strings.Contains(out, "exit 2") {
		t.Errorf("doctor HOST lacks the remote profile source row:\n%s", out)
	}
	if !strings.Contains(errOut, ": warning: ") || !strings.Contains(errOut, "remote ") {
		t.Errorf("the driver must relay the helper's warning as \"remote HOST: warning: …\":\n%s", errOut)
	}
}

// ignore_profiles ["default"], and a session running in ~/.claude (a plain
// claude, Claude Desktop). Asked from inside that session — the id comes
// from its own environment — the session is found: the process is in its
// own config dir by definition. Asked by id from elsewhere it is not
// searched, and the error says so and how to name it, instead of pointing
// at a directory that was never going to have it.
func TestASessionInAHiddenDefaultIsFoundFromInsideAndExplainedFromOutside(t *testing.T) {
	home := t.TempDir()
	def := filepath.Join(home, ".claude")
	os.MkdirAll(def, 0o700)
	work := profileDir(t, home, "work")
	writeProfileTranscript(t, def, "/w/a", profA, "2026-01-01T00:00:00Z")
	tool, _ := profileToolListing(t, "work", work) // ~/.claude exists and is not listed
	env := []string{"HOME=" + home, "PATH=/usr/bin:/bin", "TMUX_TMPDIR=" + testsock.TempDir(t), tool}

	inside := append(env[:len(env):len(env)], "CLAUDE_CODE_SESSION_ID="+profA)
	code, out, stderr := run(t, inside, "inspect")
	if code != ExitOK || !strings.Contains(out, filepath.Join(def, "projects")) {
		t.Errorf("inspect from inside the session: exit %d\n%s%s", code, out, stderr)
	}

	code, _, stderr = run(t, env, "inspect", "aaaaaaaa")
	if code != ExitRefused {
		t.Fatalf("inspect by id from outside: exit %d %s", code, stderr)
	}
	for _, w := range []string{def + " was not searched", "claude-profile hides it", "--config-dir " + def} {
		if !strings.Contains(stderr, w) {
			t.Errorf("the error lacks %q: %s", w, stderr)
		}
	}
	code, out, stderr = run(t, env, "inspect", "--config-dir", def, "aaaaaaaa")
	if code != ExitOK || !strings.Contains(out, filepath.Join(def, "projects")) {
		t.Errorf("inspect --config-dir on the hidden default: exit %d\n%s%s", code, out, stderr)
	}
	// list does not show it unasked, and does when asked.
	if code, out, _ = run(t, env, "list"); code != ExitOK || strings.Contains(out, "aaaaaaaa") {
		t.Errorf("list shows a hidden default's session: exit %d\n%s", code, out)
	}
	if code, out, _ = run(t, env, "list", "--config-dir", def); code != ExitOK || !strings.Contains(out, "aaaaaaaa") {
		t.Errorf("list --config-dir on the hidden default: exit %d\n%s", code, out)
	}
}

// --source-config-dir names the source's config dir when the source is the
// other machine; with --to that is --config-dir's job.
func TestSourceConfigDirFlag(t *testing.T) {
	f := teleportFlags{To: "host", State: "auto", SourceConfigDir: "/home/bob/.claude"}
	if err := f.validate(nil, false); err == nil || !strings.Contains(err.Error(), "--config-dir") {
		t.Errorf("--to with --source-config-dir must be a usage error pointing at --config-dir: %v", err)
	}
	f = teleportFlags{From: "host", State: "auto", SourceConfigDir: "relative/dir"}
	if err := f.validate(nil, false); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Errorf("a relative --source-config-dir must be a usage error: %v", err)
	}
	f = teleportFlags{From: "host", State: "auto", SourceConfigDir: "/home/bob/.claude/"}
	if err := f.validate(nil, false); err != nil {
		t.Fatal(err)
	}
	a := &app{env: map[string]string{"HOME": "/home/alice"}}
	o, err := a.teleportOptions(f, []string{profA})
	if err != nil || o.Direction != "from" || o.SourceConfigDir != "/home/bob/.claude" || o.DestConfigDir != "" {
		t.Errorf("options = %+v, %v", o, err)
	}
}

// Without claude-profile nothing is hidden, and a session id taken from
// the process's own environment that has a transcript in two config dirs,
// running in neither, is still refused with both named: being asked from
// "inside" does not pick ~/.claude silently.
func TestADuplicatedSessionFromTheOwnEnvironmentIsStillRefused(t *testing.T) {
	home := t.TempDir()
	def := filepath.Join(home, ".claude")
	os.MkdirAll(def, 0o700)
	work := profileDir(t, home, "work")
	writeProfileTranscript(t, def, "/w/a", profA, "2026-01-01T00:00:00Z")
	writeProfileTranscript(t, work, "/w/a", profA, "2026-01-01T00:00:00Z")
	env := []string{"HOME=" + home, "PATH=/usr/bin:/bin", "TMUX_TMPDIR=" + testsock.TempDir(t), "CLAUDE_CODE_SESSION_ID=" + profA}
	code, out, stderr := run(t, env, "inspect")
	if code == ExitOK || !strings.Contains(stderr, "exists in 2 config dirs") || !strings.Contains(stderr, "--config-dir") {
		t.Errorf("exit %d\n%s%s", code, out, stderr)
	}

	// A teleport started from inside the session (endpoints) asks the same.
	remoteEnv, _ := testEnv(t)
	remoteEnv = append(remoteEnv, "TMUX_TMPDIR="+testsock.TempDir(t))
	target, opts, _ := remoteHost(t, remoteEnv)
	code, out, stderr = run(t, env, append([]string{"--to", target, "--no-tmux"}, opts...)...)
	if code == ExitOK || !strings.Contains(stderr, "exists in 2 config dirs") || !strings.Contains(stderr, "--config-dir") {
		t.Errorf("teleport from inside: exit %d\n%s%s", code, out, stderr)
	}
}

// A re-run of a job with another --source-config-dir says the job keeps
// its own, like the destination flags.
func TestContinueFlagsNotesAChangedSourceConfigDir(t *testing.T) {
	stored := orchestrate.Options{Direction: "from", SourceConfigDir: "/home/bob/.claude-work"}
	given := stored
	given.SourceConfigDir = "/home/bob/.claude"
	notes, updated, changed := continueFlags(stored, given, false)
	if changed || updated.SourceConfigDir != stored.SourceConfigDir {
		t.Errorf("the job must keep its source config dir: %+v", updated)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "--source-config-dir /home/bob/.claude:") || !strings.Contains(notes[0], "/home/bob/.claude-work and keeps it") {
		t.Errorf("notes = %q", notes)
	}
	if notes, _, _ := continueFlags(stored, stored, false); len(notes) != 0 {
		t.Errorf("the same directory is nothing to say: %q", notes)
	}
	given.SourceConfigDir = ""
	if notes, _, _ := continueFlags(stored, given, false); len(notes) != 0 {
		t.Errorf("an omitted flag is nothing to say: %q", notes)
	}
}
