package cli

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mithro/go-claude-teleport/internal/job"
	"github.com/mithro/go-claude-teleport/internal/remote"
	"github.com/mithro/go-claude-teleport/internal/session"
	"github.com/mithro/go-claude-teleport/internal/testsock"
	"github.com/mithro/go-claude-teleport/internal/transfer"
)

const streamTestJob = "9c8b7a6f-5e4d-4c3b-a2b1-0f9e8d7c6b5a"

// streamSendJob sets up, under a fresh HOME, what `remote stream tar <job>
// send:1` needs on a source host: one transcript of about size bytes that
// is rewritten as it is sent (so the send goes through a rewrite-*.tmp file
// in the job directory), its manifest, and a journal saying the destination
// has none of it. It returns the helper's environment, the transcript's
// path and the job directory.
func streamSendJob(t *testing.T, size int) (env []string, transcript, jobDir string) {
	t.Helper()
	home := filepath.Join(t.TempDir(), "home", "alice")
	env = []string{"HOME=" + home, "PATH=/usr/bin:/bin", "TMUX_TMPDIR=" + testsock.TempDir(t)}
	paths, err := envPaths(env)
	if err != nil {
		t.Fatal(err)
	}
	cwd := filepath.Join(home, "x")
	rel := "projects/" + session.Munge(cwd) + "/" + streamTestJob + ".jsonl"
	transcript = filepath.Join(paths.ConfigDir, rel)
	if err := os.MkdirAll(filepath.Dir(transcript), 0o700); err != nil {
		t.Fatal(err)
	}
	// Random padding: the stream is gzip'd, and the test that closes the
	// helper's stdout needs far more output than a pipe will hold.
	rnd := rand.New(rand.NewSource(34))
	pad := make([]byte, 512)
	var body bytes.Buffer
	for body.Len() < size {
		rnd.Read(pad)
		line, _ := json.Marshal(map[string]string{"cwd": cwd, "pad": hex.EncodeToString(pad)})
		body.Write(line)
		body.WriteByte('\n')
	}
	if err := os.WriteFile(transcript, body.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	local := remote.NewLocal(paths, "claude-teleport", remote.LocalOptions{})
	files := []session.FileEntry{{Root: paths.ConfigDir, Rel: rel, Category: session.CatSession, Mode: 0o600, Rewrite: true}}
	pm := session.NewPathMap(session.Mapping{From: home, To: "/home/bob"})
	m, err := local.BuildManifest(ctx, streamTestJob, session.ID(streamTestJob), "laptop.example", "big-storage.example", files, pm)
	if err != nil {
		t.Fatal(err)
	}
	j, err := job.New(paths.DataDir, streamTestJob)
	if err != nil {
		t.Fatal(err)
	}
	j.Plan, _ = json.Marshal(map[string]any{"statuses": map[int]transfer.Status{m.Entries[0].ID: transfer.Absent}})
	if err := local.JournalPut(ctx, j); err != nil {
		t.Fatal(err)
	}
	return env, transcript, job.Dir(paths.DataDir, streamTestJob)
}

// The helper writes a line for a file it sends only when it is run with
// --verbose: the driving side never passes that, and must get a quiet
// stderr (issue #34).
func TestRemoteStreamLogsALinePerFileOnlyWithVerbose(t *testing.T) {
	env, transcript, _ := streamSendJob(t, 4<<10)
	for _, tc := range []struct {
		name     string
		extra    []string
		wantLine bool
	}{
		{"as the driving side runs it", nil, false},
		{"with --verbose", []string{"--verbose"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			args := append([]string{"remote", "stream", "tar", streamTestJob, "send:1"}, tc.extra...)
			if code := Main(args, strings.NewReader(""), &stdout, &stderr, env); code != 0 {
				t.Fatalf("exit %d: %s", code, stderr.String())
			}
			if stdout.Len() == 0 {
				t.Error("nothing was sent")
			}
			line := "send " + transcript
			if got := strings.Contains(stderr.String(), line); got != tc.wantLine {
				t.Errorf("stderr has the line %q: %v, want %v; stderr: %q", line, got, tc.wantLine, stderr.String())
			}
		})
	}
}

// The driving side stops a send it has no more use for by closing the ssh
// session, which closes the helper's stdout under it. The helper must come
// to an end of its own accord, not be killed by SIGPIPE: only then does it
// remove the rewrite-*.tmp file it was sending from.
func TestRemoteStreamCleansUpWhenItsStdoutIsClosedMidSend(t *testing.T) {
	exe := buildTeleportExe(t)
	env, _, jobDir := streamSendJob(t, 8<<20)
	tmpFiles := func() []string {
		got, err := filepath.Glob(filepath.Join(jobDir, "rewrite-*.tmp"))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	var stderr bytes.Buffer
	cmd := exec.Command(exe, "remote", "stream", "tar", streamTestJob, "send:1")
	cmd.Env, cmd.Stdout, cmd.Stderr = env, pw, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pw.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	// The first byte of output means the body is being sent from the
	// temporary file. Megabytes more are to come and nobody is reading, so
	// the helper is now stuck writing to a full pipe.
	if _, err := pr.Read(make([]byte, 1)); err != nil {
		t.Fatalf("no output from the helper: %v; stderr: %s", err, stderr.String())
	}
	if len(tmpFiles()) != 1 {
		t.Fatalf("want one rewrite-*.tmp in the job directory mid-send, got %v: the fixture is not testing a rewritten send", tmpFiles())
	}
	pr.Close()

	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		cmd.Process.Kill()
		t.Fatal("the helper did not stop after its stdout was closed")
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("helper exit = %v, want a failure exit status; stderr: %s", err, stderr.String())
	}
	if ws := ee.Sys().(syscall.WaitStatus); ws.Signaled() {
		t.Errorf("the helper was killed by %v: nothing it deferred has run", ws.Signal())
	}
	if left := tmpFiles(); len(left) != 0 {
		t.Errorf("left behind in the job directory: %v", left)
	}
	if !strings.Contains(stderr.String(), "broken pipe") {
		t.Errorf("the helper should say its output broke; stderr: %q", stderr.String())
	}
}
