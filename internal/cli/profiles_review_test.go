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
	"github.com/mithro/go-claude-teleport/internal/transfer"
)

// --config-dir says which config dir: a session that is only in another
// one is not found, rather than quietly taken from there.
func TestConfigDirFlagRestrictsTheSearch(t *testing.T) {
	home := t.TempDir()
	def := filepath.Join(home, ".claude")
	os.MkdirAll(filepath.Join(def, "projects"), 0o700)
	work := profileDir(t, home, "work")
	writeProfileTranscript(t, work, "/w/b", profB, "2026-01-02T00:00:00Z")
	env := []string{"HOME=" + home, "TMUX_TMPDIR=" + filepath.Join(home, "no-tmux")}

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
	env := []string{"HOME=" + home, "TMUX_TMPDIR=" + filepath.Join(home, "no-tmux")}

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
	env := []string{"HOME=" + home, "TMUX_TMPDIR=" + filepath.Join(home, "no-tmux")}
	code, _, stderr := run(t, env, "--from", "h.example", "--config-dir", missing, profB)
	if code != ExitRefused || !strings.Contains(stderr, "not an existing directory") {
		t.Errorf("exit %d: %s", code, stderr)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Errorf("%s was created", missing)
	}
}

// The job's destination profile was removed after the job was planned.
// abandon must still finish: before, the refusal to root the destination
// there stopped it, and the job could be neither continued nor abandoned.
func TestAbandonCompletesWhenTheDestinationProfileIsGone(t *testing.T) {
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

	localDataDir := filepath.Join(localHome, ".local", "share", "claude-teleport")
	j, err := job.New(localDataDir, tsid)
	if err != nil {
		t.Fatal(err)
	}
	j.SessionID, j.Direction = tsid, "to"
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
			Direction: "to", Target: target, SSHOptions: sshOpts,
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
	if !strings.Contains(errOut.String(), "warning") || !strings.Contains(errOut.String(), gone) {
		t.Errorf("the missing config dir must be reported:\n%s", errOut.String())
	}
	got, _, err := job.Open(localDataDir, tsid)
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != "abandoned" || !got.Finished {
		t.Errorf("journal = %+v", got)
	}
}
