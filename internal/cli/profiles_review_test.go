package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mithro/go-claude-teleport/internal/job"
	"github.com/mithro/go-claude-teleport/internal/orchestrate"
	"github.com/mithro/go-claude-teleport/internal/remote"
	"github.com/mithro/go-claude-teleport/internal/session"
	"github.com/mithro/go-claude-teleport/internal/testsock"
	"github.com/mithro/go-claude-teleport/internal/transfer"
	"github.com/mithro/go-claude-teleport/test/fakeclaude/harness"
)

// --config-dir says which config dir: a session that is only in another
// one is not found, rather than quietly taken from there.
func TestConfigDirFlagRestrictsTheSearch(t *testing.T) {
	home := t.TempDir()
	def := filepath.Join(home, ".claude")
	os.MkdirAll(filepath.Join(def, "projects"), 0o700)
	work := profileDir(t, home, "work")
	writeProfileTranscript(t, work, "/w/b", profB, "2026-01-02T00:00:00Z")
	env := []string{"HOME=" + home, "TMUX_TMPDIR=" + testsock.TempDir(t)}

	code, out, stderr := run(t, env, "inspect", profB, "--config-dir", def)
	if code != ExitRefused {
		t.Errorf("--config-dir ~/.claude must not find a session of another profile: exit %d\n%s%s", code, out, stderr)
	}
	code, out, stderr = run(t, env, "inspect", profB, "--config-dir", work)
	if code != ExitOK || !strings.Contains(out, filepath.Join(work, "projects")) {
		t.Errorf("--config-dir of the right profile: exit %d\n%s%s", code, out, stderr)
	}
}

// ~/.claude is a symlink to a profile directory: one directory, one copy
// of each session.
func TestSymlinkedConfigDirIsOneProfile(t *testing.T) {
	home := t.TempDir()
	work := profileDir(t, home, "work")
	if err := os.Symlink(work, filepath.Join(home, ".claude")); err != nil {
		t.Fatal(err)
	}
	writeProfileTranscript(t, work, "/w/b", profB, "2026-01-02T00:00:00Z")
	env := []string{"HOME=" + home, "TMUX_TMPDIR=" + testsock.TempDir(t)}

	code, out, stderr := run(t, env, "inspect", profB)
	if code != ExitOK {
		t.Errorf("inspect: exit %d\n%s%s", code, out, stderr)
	}
	code, out, _ = run(t, env, "list")
	if code != ExitOK || strings.Count(out, "bbbbbbbb") != 1 {
		t.Errorf("the session must be listed once:\n%s", out)
	}
}

// With --from this machine is the destination, and the directory named for
// it must already exist: nothing is created for a teleport.
func TestFromRefusesADestinationConfigDirThatDoesNotExist(t *testing.T) {
	home := t.TempDir()
	os.MkdirAll(filepath.Join(home, ".claude"), 0o700)
	missing := filepath.Join(home, ".claude-typo")
	env := []string{"HOME=" + home, "TMUX_TMPDIR=" + testsock.TempDir(t)}
	code, _, stderr := run(t, env, "--from", "h.example", "--config-dir", missing, profB)
	if code != ExitRefused || !strings.Contains(stderr, "not an existing directory") {
		t.Errorf("exit %d: %s", code, stderr)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Errorf("%s was created", missing)
	}
}

// The same for the teleport itself, where the source endpoint does the
// search: --config-dir ~/.claude must not plan a session that is only in
// another profile.
func TestTeleportConfigDirFlagRestrictsTheSearch(t *testing.T) {
	// The fake claude, first in PATH on both sides: preflight asks each
	// host for its Claude Code version.
	claudeDir := harness.Build(t)
	t.Setenv("PATH", claudeDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	noTmux := testsock.TempDir(t)
	remoteEnv, _ := testEnv(t)
	remoteEnv = append(remoteEnv, "TMUX_TMPDIR="+noTmux)
	target, opts, localHome := remoteHost(t, remoteEnv)
	localEnv := []string{"HOME=" + localHome, "USER=alice", "PATH=" + os.Getenv("PATH"), "TMUX_TMPDIR=" + noTmux}
	def := filepath.Join(localHome, ".claude")
	os.MkdirAll(filepath.Join(def, "projects"), 0o700)
	work := profileDir(t, localHome, "work")
	cwd := filepath.Join(localHome, "proj")
	os.MkdirAll(cwd, 0o755)
	writeProfileTranscript(t, work, cwd, tsid, "2026-01-02T00:00:00Z")

	var out, errOut bytes.Buffer
	args := append([]string{"--to", target, "--dry-run", "--config-dir", def, tsid}, opts...)
	code := Main(args, strings.NewReader(""), &out, &errOut, localEnv)
	if code != ExitUsage || !strings.Contains(errOut.String(), "session not found") || strings.Contains(out.String(), "Plan") {
		t.Errorf("--config-dir ~/.claude planned a session of another profile: exit %d\n%s%s", code, out.String(), errOut.String())
	}
	out.Reset()
	errOut.Reset()
	args = append([]string{"--to", target, "--dry-run", "--config-dir", work, tsid}, opts...)
	if code := Main(args, strings.NewReader(""), &out, &errOut, localEnv); code != ExitOK || !strings.Contains(out.String(), work) {
		t.Errorf("--config-dir of the right profile: exit %d\n%s%s", code, out.String(), errOut.String())
	}
}

// The job's destination profile was removed after the job was planned.
// abandon must still finish: before, the refusal to root the destination
// there stopped it, and the job could be neither continued nor abandoned.
func TestAbandonCompletesWhenTheDestinationProfileIsGone(t *testing.T) {
	for _, direction := range []string{"to", "from"} {
		t.Run(direction, func(t *testing.T) { abandonWithMissingDestProfile(t, direction) })
	}
}

// abandonWithMissingDestProfile: with "to" the destination is the remote
// host, which refuses to root itself at a directory it does not have;
// with "from" it is this machine, where the directory is simply not there.
func abandonWithMissingDestProfile(t *testing.T, direction string) {
	remoteEnv, remoteHome := testEnv(t)
	target, opts, localHome := remoteHost(t, remoteEnv)
	sshOpts := map[string]string{}
	for i := 0; i+1 < len(opts); i += 2 {
		if opts[i] == "-o" {
			k, v, _ := strings.Cut(opts[i+1], "=")
			sshOpts[k] = v
		}
	}
	localEnv := []string{"HOME=" + localHome, "USER=alice", "PATH=/usr/bin:/bin"}
	gone := filepath.Join(remoteHome, ".claude-gone")
	if direction == "from" {
		gone = filepath.Join(localHome, ".claude-gone")
	}

	localDataDir := filepath.Join(localHome, ".local", "share", "claude-teleport")
	j, err := job.New(localDataDir, tsid)
	if err != nil {
		t.Fatal(err)
	}
	j.SessionID, j.Direction = tsid, direction
	j.SourceHost, j.DestHost = "src.example", "dest.example"
	m := &transfer.Manifest{Version: 1, JobID: tsid, SessionID: tsid}
	if err := m.Save(j.ManifestPath()); err != nil {
		t.Fatal(err)
	}
	plan := &orchestrate.Plan{
		JobID:        tsid,
		Session:      &session.Session{ID: session.ID(tsid)},
		DestInfo:     remote.HostInfo{Hostname: "dest.example"},
		ManifestPath: j.ManifestPath(),
		Options: orchestrate.Options{
			Direction: direction, Target: target, SSHOptions: sshOpts,
			Selector: session.Selector{ID: session.ID(tsid)}, State: "auto",
			ExitTimeout: 10 * time.Second, StartTimeout: 10 * time.Second,
			DestConfigDir: gone,
		},
	}
	if j.Plan, err = plan.ToJSON(); err != nil {
		t.Fatal(err)
	}
	if err := j.Save(); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	code := Main([]string{"abandon", tsid}, strings.NewReader(""), &out, &errOut, localEnv)
	if code != ExitOK {
		t.Fatalf("exit %d\n%s%s", code, out.String(), errOut.String())
	}
	// The remote refuses, and says so; locally there is nothing to refuse.
	if direction == "to" && (!strings.Contains(errOut.String(), "warning") || !strings.Contains(errOut.String(), gone)) {
		t.Errorf("the missing config dir must be reported:\n%s", errOut.String())
	}
	if _, err := os.Stat(gone); !os.IsNotExist(err) {
		t.Errorf("abandon created %s", gone)
	}
	got, _, err := job.Open(localDataDir, tsid)
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != "abandoned" || !got.Finished {
		t.Errorf("journal = %+v", got)
	}
}
