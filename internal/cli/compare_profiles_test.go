package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mithro/go-claude-teleport/internal/testsock"
)

// compare-config against a host with several config dirs compares with
// the one a teleport would use, for the same reason, and says both.
func TestCompareConfigRemoteChoosesWhatATeleportWould(t *testing.T) {
	noTmux := testsock.TempDir(t)
	remoteEnv, remoteHome := testEnv(t)
	remoteEnv = append(remoteEnv, "TMUX_TMPDIR="+noTmux)
	remoteWork := profileDir(t, remoteHome, "work")
	remotePcb := profileDir(t, remoteHome, "pcb")
	target, opts, localHome := remoteHost(t, remoteEnv)
	os.MkdirAll(filepath.Join(localHome, ".claude"), 0o700)
	localWork := profileDir(t, localHome, "work")
	cwd := filepath.Join(localHome, "proj")
	writeProfileTranscript(t, localWork, cwd, profB, "2026-01-02T00:00:00Z")
	localEnv := []string{"HOME=" + localHome, "USER=alice", "PWD=" + localHome, "PATH=/usr/bin:/bin", "TMUX_TMPDIR=" + noTmux}

	compare := func(extra ...string) (int, string, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		args := append(append([]string{"compare-config", target}, opts...), extra...)
		code := Main(args, strings.NewReader(""), &out, &errOut, localEnv)
		return code, out.String(), errOut.String()
	}
	// The line that says what was compared is on stderr; stdout is the
	// table alone, as it always was.
	said := func(stderr string) string {
		for _, line := range strings.Split(stderr, "\n") {
			if strings.HasPrefix(line, "comparing ") {
				return line
			}
		}
		return ""
	}

	// No session: this machine's default config dir, the host's default.
	code, out, stderr := compare()
	if code != ExitOK {
		t.Fatalf("exit %d\n%s%s", code, out, stderr)
	}
	want := "comparing " + filepath.Join(localHome, ".claude") + " (profile default) here with " + filepath.Join(remoteHome, ".claude") + " (profile default) on " + target + " (the destination's own default)"
	if said(stderr) != want || strings.Contains(out, "comparing ") {
		t.Errorf("stderr:\n got %s\nwant %s\nstdout:\n%s", said(stderr), want, out)
	}

	// The session is in profile work here and nowhere there: same name.
	code, out, stderr = compare("--session", profB)
	if code != ExitOK {
		t.Fatalf("exit %d\n%s%s", code, out, stderr)
	}
	for _, w := range []string{localWork + " (profile work) here", remoteWork + " (profile work) on " + target, "same name"} {
		if !strings.Contains(said(stderr), w) {
			t.Errorf("stderr lacks %q: %s", w, stderr)
		}
	}

	// The session already exists on the host, in another profile: a
	// teleport would go there, so that is what is compared.
	writeProfileTranscript(t, remotePcb, "/home/bob/proj", profB, "2026-01-02T00:00:00Z")
	code, out, stderr = compare("--session", profB)
	if code != ExitOK {
		t.Fatalf("exit %d\n%s%s", code, out, stderr)
	}
	for _, w := range []string{remotePcb + " (profile pcb) on " + target, "the session already exists there"} {
		if !strings.Contains(said(stderr), w) {
			t.Errorf("stderr lacks %q: %s", w, stderr)
		}
	}
	// Without --session there is no session to look for.
	if _, _, stderr = compare("--config-dir", localWork); !strings.Contains(said(stderr), remoteWork) {
		t.Errorf("no session: the same-named profile, got: %s", stderr)
	}

	// --json: the same.
	code, out, stderr = compare("--session", profB, "--json")
	if code != ExitOK || !strings.HasPrefix(strings.TrimSpace(out), "{") || strings.Contains(out, "comparing") {
		t.Errorf("--json: exit %d stdout %q", code, out)
	}
	if !strings.Contains(stderr, "comparing "+localWork) || !strings.Contains(stderr, remotePcb) {
		t.Errorf("--json: stderr %q", stderr)
	}

	// What a teleport would refuse is refused, in its words.
	code, out, stderr = compare("--session", profB, "--dest-profile", "work")
	if code != ExitRefused || !strings.Contains(stderr, "a teleport to "+target+" would be refused") || !strings.Contains(stderr, "would fork it") || strings.Contains(out, "comparing") {
		t.Errorf("--dest-profile work: exit %d\n%s%s", code, out, stderr)
	}
	code, _, stderr = compare("--dest-profile", "nope")
	if code != ExitRefused || !strings.Contains(stderr, `no profile "nope"`) || !strings.Contains(stderr, "default, pcb, work") {
		t.Errorf("--dest-profile nope: exit %d %s", code, stderr)
	}
	code, _, stderr = compare("--dest-config-dir", "rel/dir")
	if code != ExitUsage || !strings.Contains(stderr, "must be absolute") {
		t.Errorf("--dest-config-dir rel/dir: exit %d %s", code, stderr)
	}
	// Asked for, and where the session is: fine.
	code, out, stderr = compare("--session", profB, "--dest-config-dir", remotePcb)
	if code != ExitOK || !strings.Contains(said(stderr), "asked for with --dest-config-dir") {
		t.Errorf("--dest-config-dir: exit %d\n%s%s", code, out, stderr)
	}

	// In two config dirs there: a teleport asks which, and so does this.
	writeProfileTranscript(t, remoteWork, "/home/bob/proj", profB, "2026-01-02T00:00:00Z")
	code, _, stderr = compare("--session", profB)
	if code != ExitRefused || !strings.Contains(stderr, "exists in 2 config dirs") {
		t.Errorf("two copies: exit %d %s", code, stderr)
	}
}

// compare-config goes by each host's claude-profile list, as a teleport
// does: the name of a local extra profile (outside ~/.claude-NAME, so the
// path does not show it) finds the same-named profile there; a remote
// ~/.claude its claude-profile hides is not fallen back to, and can be
// named.
func TestCompareConfigRemoteGoesByTheProfileLists(t *testing.T) {
	noTmux := testsock.TempDir(t)
	said := func(stderr string) string {
		for _, line := range strings.Split(stderr, "\n") {
			if strings.HasPrefix(line, "comparing ") {
				return line
			}
		}
		return ""
	}

	// Here: the session is in the extra profile far.
	remoteEnv, remoteHome := testEnv(t)
	remoteEnv = append(remoteEnv, "TMUX_TMPDIR="+noTmux)
	remoteFar := profileDir(t, remoteHome, "far")
	target, opts, localHome := remoteHost(t, remoteEnv)
	os.MkdirAll(filepath.Join(localHome, ".claude"), 0o700)
	far := filepath.Join(localHome, "elsewhere", "far")
	os.MkdirAll(far, 0o700)
	os.WriteFile(filepath.Join(far, ".claude.json"), []byte("{}\n"), 0o600)
	writeProfileTranscript(t, far, filepath.Join(localHome, "proj"), profB, "2026-01-02T00:00:00Z")
	tool, _ := profileToolListing(t, "default", filepath.Join(localHome, ".claude"), "far", far)
	localEnv := []string{"HOME=" + localHome, "USER=alice", "PWD=" + localHome, "PATH=/usr/bin:/bin", "TMUX_TMPDIR=" + noTmux, tool}
	var out, errOut bytes.Buffer
	code := Main(append(append([]string{"compare-config", target}, opts...), "--session", profB), strings.NewReader(""), &out, &errOut, localEnv)
	if code != ExitOK {
		t.Fatalf("exit %d\n%s%s", code, out.String(), errOut.String())
	}
	for _, w := range []string{far + " (profile far) here", remoteFar + " (profile far) on " + target, "same name"} {
		if !strings.Contains(said(errOut.String()), w) {
			t.Errorf("stderr lacks %q: %s", w, errOut.String())
		}
	}

	// There: claude-profile lists work only, and ~/.claude exists.
	remoteEnv, remoteHome = testEnv(t)
	remoteWork := profileDir(t, remoteHome, "work")
	hides, _ := profileToolListing(t, "work", remoteWork)
	remoteEnv = append(remoteEnv, "TMUX_TMPDIR="+noTmux, hides)
	target, opts, localHome = remoteHost(t, remoteEnv)
	os.MkdirAll(filepath.Join(localHome, ".claude"), 0o700)
	localEnv = []string{"HOME=" + localHome, "USER=alice", "PWD=" + localHome, "PATH=/usr/bin:/bin", "TMUX_TMPDIR=" + noTmux}
	out.Reset()
	errOut.Reset()
	code = Main(append([]string{"compare-config", target}, opts...), strings.NewReader(""), &out, &errOut, localEnv)
	if code != ExitRefused || !strings.Contains(errOut.String(), "claude-profile hides it there") || !strings.Contains(errOut.String(), "profiles on ") {
		t.Errorf("a hidden remote default must not be compared with unasked: exit %d\n%s%s", code, out.String(), errOut.String())
	}
	out.Reset()
	errOut.Reset()
	remoteDef := filepath.Join(remoteHome, ".claude")
	code = Main(append(append([]string{"compare-config", target}, opts...), "--dest-config-dir", remoteDef), strings.NewReader(""), &out, &errOut, localEnv)
	if line := said(errOut.String()); code != ExitOK || !strings.Contains(line, "with "+remoteDef+" ") || !strings.HasSuffix(line, "on "+target+" (asked for with --dest-config-dir)") {
		t.Errorf("--dest-config-dir on the hidden remote default: exit %d\n%s%s", code, out.String(), errOut.String())
	}
}
