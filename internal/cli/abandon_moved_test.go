package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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

const abandonMovedSID = "7a6b5c4d-3e2f-4a1b-9c8d-0e1f2a3b4c5d"

// A real teleport installs the session into the destination's ~/.claude;
// the session is then moved into a profile by hand and `continue` follows
// it there. `abandon --delete-destination-files` must remove the session
// files from the profile — they are what this job installed — and nothing
// else that is in the profile.
func TestAbandonDeletesSessionFilesWhereTheyWereMovedTo(t *testing.T) {
	exe := buildTeleportExe(t)
	claudeDir := harness.Build(t)
	oldPath := os.Getenv("PATH")
	t.Setenv("PATH", claudeDir+string(os.PathListSeparator)+oldPath)

	root := t.TempDir()
	srcHome := filepath.Join(root, "src", "home", "alice")
	dstHome := filepath.Join(root, "dst", "home", "bob")
	srcCfg, dstCfg := filepath.Join(srcHome, ".claude"), filepath.Join(dstHome, ".claude")
	dstPaths := session.Paths{Home: dstHome, ConfigDir: dstCfg, GlobalJSON: filepath.Join(dstHome, ".claude.json"), DataDir: filepath.Join(dstHome, ".local", "share", "claude-teleport"), ProcRoot: "/proc"}
	for _, d := range []string{srcCfg, dstCfg} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	dstPcb := profileDir(t, dstHome, "pcb")

	cwd := filepath.Join(srcHome, "x")
	os.MkdirAll(cwd, 0o755)
	seed := exec.Command("claude", "-p", "--session-id", abandonMovedSID, "remember the word pineapple")
	seed.Dir = cwd
	seed.Env = append(os.Environ(), "HOME="+srcHome, "CLAUDE_CONFIG_DIR="+srcCfg)
	if out, err := seed.CombinedOutput(); err != nil {
		t.Fatalf("seed: %v\n%s", err, out)
	}

	env := []string{"HOME=" + srcHome, "PATH=" + claudeDir + string(os.PathListSeparator) + oldPath, "TMUX_TMPDIR=" + testsock.TempDir(t)}
	a := &app{env: parseEnv(env), selfExe: exe, logf: t.Logf}
	if err := a.ensurePaths(); err != nil {
		t.Fatal(err)
	}
	o := orchestrate.Options{
		Direction: "to", Selector: session.Selector{ID: session.ID(abandonMovedSID)}, State: "idle",
		ExitTimeout: 10 * time.Second, StartTimeout: 20 * time.Second, LocalDest: &dstPaths,
	}
	ctx := context.Background()
	src, dst, closeFn, err := a.endpoints(ctx, o)
	if err != nil {
		t.Fatalf("endpoints: %v", err)
	}
	plan, err := orchestrate.Preflight(ctx, o, src, dst, abandonMovedSID)
	if err != nil {
		closeFn()
		t.Fatalf("Preflight: %v", err)
	}
	j, err := job.New(a.paths.DataDir, abandonMovedSID)
	if err != nil {
		closeFn()
		t.Fatal(err)
	}
	j.SessionID, j.Direction = abandonMovedSID, o.Direction
	j.SourceHost, j.DestHost = plan.SourceInfo.Hostname, plan.DestInfo.Hostname
	j.CreatedAt, j.UpdatedAt = time.Now(), time.Now()
	if j.Plan, err = plan.ToJSON(); err != nil {
		closeFn()
		t.Fatal(err)
	}
	if err := j.Save(); err != nil {
		closeFn()
		t.Fatal(err)
	}
	closeFn()
	var out bytes.Buffer
	a.stdout, a.stderr = &out, &out
	if code := a.spawnAndFollow(ctx, j, false); code != ExitOK {
		t.Fatalf("spawnAndFollow = %d, log:\n%s", code, out.String())
	}
	if plan.Options.DestConfigDir != dstCfg {
		t.Fatalf("fixture: installed into %q, want %q", plan.Options.DestConfigDir, dstCfg)
	}

	// The move (claude-profile migrate --move): everything under ~/.claude
	// goes into the profile, byte for byte.
	entries, err := os.ReadDir(dstCfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if err := os.Rename(filepath.Join(dstCfg, e.Name()), filepath.Join(dstPcb, e.Name())); err != nil {
			t.Fatal(err)
		}
	}
	// `continue`, as the detached runner does it.
	if err := orchestrate.RunJob(ctx, a.paths.DataDir, abandonMovedSID, a.endpoints, t.Logf); err != nil {
		t.Fatalf("continue: %v", err)
	}
	j2, ok, err := job.Open(a.paths.DataDir, abandonMovedSID)
	if err != nil || !ok {
		t.Fatalf("journal: ok=%v err=%v", ok, err)
	}
	followed, err := orchestrate.PlanFromJournal(j2)
	if err != nil {
		t.Fatal(err)
	}
	if followed.DestMovedFrom != dstCfg || followed.Options.DestConfigDir != dstPcb {
		t.Fatalf("continue did not follow the move: from %q, now %q", followed.DestMovedFrom, followed.Options.DestConfigDir)
	}
	m, err := transfer.Load(followed.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var transcript string
	for _, id := range followed.InstalledIDs {
		if e, _ := m.ByID(id); e.Category == session.CatSession && strings.HasSuffix(e.Dst, abandonMovedSID+".jsonl") {
			transcript = e.Dst
		}
	}
	if !strings.HasPrefix(transcript, dstPcb+string(filepath.Separator)) {
		t.Fatalf("the manifest must name the transcript in the profile, got %q", transcript)
	}
	if _, err := os.Stat(transcript); err != nil {
		t.Fatalf("fixture: the moved transcript: %v", err)
	}
	// Another session's transcript in the same project directory of the
	// profile: not this job's.
	bystander := filepath.Join(filepath.Dir(transcript), profA+".jsonl")
	if err := os.WriteFile(bystander, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr := run(t, env, "abandon", abandonMovedSID, "--delete-destination-files")
	if code != ExitOK {
		t.Fatalf("abandon: exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	if _, err := os.Stat(transcript); !os.IsNotExist(err) {
		t.Errorf("the moved transcript must be deleted: %v\n%s", err, stdout)
	}
	for _, w := range []string{"deleted " + transcript, "was moved from " + dstCfg + " to " + dstPcb} {
		if !strings.Contains(stdout, w) {
			t.Errorf("abandon output lacks %q:\n%s", w, stdout)
		}
	}
	for _, keep := range []string{bystander, filepath.Dir(transcript), filepath.Join(dstPcb, ".claude.json")} {
		if _, err := os.Stat(keep); err != nil {
			t.Errorf("%s must survive: %v", keep, err)
		}
	}
	for _, line := range strings.Split(stdout, "\n") {
		if path, ok := strings.CutPrefix(line, "deleted "); ok && !strings.HasPrefix(path, dstHome+string(filepath.Separator)) {
			t.Errorf("deleted outside the destination home: %s", path)
		}
	}
}

// The session was moved out of ~/.claude into a profile, and a Claude is
// still running it in ~/.claude. The files of the job's that are still
// there would be deleted too, so abandon refuses — at the same early point
// as for the adopted config dir: before staging is removed and before the
// job is marked abandoned.
func TestAbandonDeleteRefusesEarlyWhileLiveInTheOldConfigDir(t *testing.T) {
	env, home := testEnv(t)
	dataDir := filepath.Join(home, ".local", "share", "claude-teleport")

	dstHome := filepath.Join(t.TempDir(), "home", "bob")
	dstPaths := session.Paths{Home: dstHome, ConfigDir: filepath.Join(dstHome, ".claude"), GlobalJSON: filepath.Join(dstHome, ".claude.json"), DataDir: filepath.Join(dstHome, ".local", "share", "claude-teleport"), ProcRoot: "/proc"}
	staging := job.StagingDir(dstPaths.DataDir, tsid)
	for _, d := range []string{dstPaths.SessionsDir(), staging} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	dstPcb := profileDir(t, dstHome, "pcb")

	pid := startFakeRunner(t)
	start, err := session.ProcStartTime("/proc", pid)
	if err != nil {
		t.Fatal(err)
	}
	reg, _ := json.Marshal(map[string]any{
		"pid": pid, "sessionId": tsid, "cwd": "/home/bob/work", "procStart": start,
		"version": "2.1.247", "status": "busy", "tmux": "", "updatedAt": time.Now().UnixMilli(),
	})
	if err := os.WriteFile(filepath.Join(dstPaths.SessionsDir(), strconv.Itoa(pid)+".json"), reg, 0o600); err != nil {
		t.Fatal(err)
	}

	j, err := job.New(dataDir, tsid)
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
		JobID: tsid, Session: &session.Session{ID: session.ID(tsid)},
		DestInfo: remote.HostInfo{Hostname: "dest.example"}, ManifestPath: j.ManifestPath(),
		DestMovedFrom: dstPaths.ConfigDir,
		Options: orchestrate.Options{
			Direction: "to", Selector: session.Selector{ID: session.ID(tsid)}, State: "auto",
			LocalDest: &dstPaths, DestConfigDir: dstPcb, ExitTimeout: 10 * time.Second, StartTimeout: 10 * time.Second,
		},
	}
	if j.Plan, err = plan.ToJSON(); err != nil {
		t.Fatal(err)
	}
	if err := j.Save(); err != nil {
		t.Fatal(err)
	}

	code, out, stderr := run(t, env, "abandon", tsid, "--delete-destination-files")
	if code != ExitRefused {
		t.Fatalf("exit %d, want ExitRefused; stdout %s stderr %s", code, out, stderr)
	}
	for _, want := range []string{"still running", "in " + dstPaths.ConfigDir, "before it was moved", "/exit"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want it to mention %q", stderr, want)
		}
	}
	if _, err := os.Stat(staging); err != nil {
		t.Errorf("staging must not have been removed yet: %v", err)
	}
	got, _, err := job.Open(dataDir, tsid)
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome == "abandoned" || got.Finished {
		t.Errorf("the job must not be marked abandoned: outcome %q finished %v", got.Outcome, got.Finished)
	}
}
