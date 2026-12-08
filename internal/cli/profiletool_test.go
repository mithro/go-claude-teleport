package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mithro/go-claude-teleport/internal/remote"
	"github.com/mithro/go-claude-teleport/internal/session"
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
	profileSourceFn = func(home string, env []string) *session.ProfileSource {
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
	env = []string{"HOME=" + home, "PATH=/usr/bin:/bin", "TMUX_TMPDIR=" + filepath.Join(home, "no-tmux"), tool}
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
