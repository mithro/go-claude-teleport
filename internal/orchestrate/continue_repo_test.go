package orchestrate

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mithro/go-claude-teleport/internal/gitx"
	"github.com/mithro/go-claude-teleport/internal/job"
	"github.com/mithro/go-claude-teleport/internal/transfer"
)

// fsck runs git fsck in dir and fails the test when the repository is not
// sound: a ref naming an object the repository lacks is exactly what a
// replaced ref without its objects produces.
func fsck(t *testing.T, dir string) {
	t.Helper()
	cmd := exec.Command("git", "fsck", "--strict")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("git fsck in %s: %v\n%s", dir, err, out)
	}
	gitc(t, dir, "log", "--oneline", "-1")
}

// The source COMMITS between attempts. In a fresh-main transfer the whole
// .git directory travels as files, so the commit rewrites files this job
// installed (the branch ref, the logs) and adds object files it never
// listed. Replacing the ref on the destination would leave it naming an
// object that is not there: `git log` fails with "bad object HEAD". So
// `continue` stops, says that the source's repository changed and what to
// do, and leaves the destination's repository — and its working tree, which
// belongs to the same state — exactly as the job installed them.
func TestContinueStopsWhenTheSourceCommittedSinceInstall(t *testing.T) {
	for name, rel := range map[string]string{"main checkout": "", "linked worktree": filepath.Join(".worktrees", "feat")} {
		t.Run(name, func(t *testing.T) {
			src, dst, srcFile, dstFile := installedThenFailedAtStartIn(t, rel)
			srcRepo, dstRepo := filepath.Dir(srcFile), filepath.Dir(dstFile)
			fsck(t, dstRepo)
			before := gitc(t, dstRepo, "rev-parse", "HEAD")

			write(t, srcFile, "v2 committed on source\n")
			gitc(t, srcRepo, "add", "scratch.txt")
			gitc(t, srcRepo, "commit", "-q", "-m", "second commit on the source")

			for attempt := 1; attempt <= 2; attempt++ {
				_, st := continueOnce(t, src, dst)
				if st.Status == job.Done {
					t.Fatalf("continue %d: install is reported done", attempt)
				}
				for _, want := range []string{"the source's repository changed", "new commits", ".git", "abandon " + sid + " --delete-destination-files", "teleport again"} {
					if !strings.Contains(st.Error, want) {
						t.Errorf("continue %d: the stop lacks %q: %s", attempt, want, st.Error)
					}
				}
				if strings.Contains(st.Error, "changed on the destination") {
					t.Errorf("continue %d: the stop blames the destination: %s", attempt, st.Error)
				}
				fsck(t, dstRepo)
				if got := gitc(t, dstRepo, "rev-parse", "HEAD"); got != before {
					t.Errorf("continue %d: destination HEAD moved from %s to %s", attempt, before, got)
				}
				if got := readFile(t, dstFile); got != "v1 from source\n" {
					t.Errorf("continue %d: the working tree was updated around a repository that could not follow: %q", attempt, got)
				}
			}
		})
	}
}

// A file that was listed when the transfer was planned and has been deleted
// on the source since: the job cannot carry a deletion. It stops (at
// capture, where the manifest is built again) and names the file, instead
// of a bare "no such file".
func TestContinueNamesAFileDeletedOnTheSource(t *testing.T) {
	src, dst, srcFile, dstFile := installedThenFailedAtStart(t)
	if err := os.Remove(srcFile); err != nil {
		t.Fatal(err)
	}
	j, err := runJob(t, src.paths.DataDir, src, dst)
	name, _ := FailedStep(j)
	if err == nil || name != "capture" {
		t.Fatalf("want a stop at capture, got %v at %q", err, name)
	}
	for _, want := range []string{srcFile, "no longer exists on the source", "abandon the job and teleport again"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the stop lacks %q: %v", want, err)
		}
	}
	if got := readFile(t, dstFile); got != "v1 from source\n" {
		t.Errorf("the destination's copy changed: %q", got)
	}
}

// A NEW teleport of the same session is not a `continue`. The job id is the
// session id and the destination's record of what the first job installed
// outlives it, so without the record being closed when a job ends, a second
// teleport would quietly replace a file the first one placed — with no
// collision at preflight and nothing in the plan saying so. It must be the
// collision it is on a host that never saw the first job.
func TestASecondTeleportMeetsAnInstalledFileAsACollision(t *testing.T) {
	src := newHost(t, "laptop.example", "alice", newFakeTmux())
	dst := newHost(t, "big-storage.example", "bob", newFakeTmux())
	cwd := filepath.Join(src.paths.Home, "proj")
	seedSession(t, src, cwd)
	work := filepath.Join(cwd, "work.txt")
	write(t, work, "in progress\n")
	startClaudeInPane(t, src, "main", cwd)
	if _, j := teleport(t, baseOptions(), src, dst); j.Outcome != "success" {
		t.Fatalf("first teleport: outcome %q", j.Outcome)
	}
	dstWork := filepath.Join(dst.paths.Home, "proj", "work.txt")
	if got := readFile(t, dstWork); got != "in progress\n" {
		t.Fatalf("fixture: destination holds %q", got)
	}

	write(t, work, "changed on the source after the teleport finished\n")
	o := baseOptions()
	o.State = "idle"
	_, err := Preflight(context.Background(), o, src.ep, dst.ep, sid)
	var re *RefusedError
	if !errors.As(err, &re) || !strings.Contains(re.Reason, dstWork) {
		t.Fatalf("second preflight: %v, want a collision refusal naming %s", err, dstWork)
	}
	if got := readFile(t, dstWork); got != "in progress\n" {
		t.Errorf("destination content changed: %q", got)
	}
}

// The driver's recorded hash can lag behind the destination (a remote
// Install that fails part-way returns no report). Once the destination's
// copy is seen to BE the source's, the record is brought up to date, so a
// later edit on the destination alone is what it is: left as it is, not a
// change on both hosts.
func TestContinueRefreshesTheRecordedHashWhenTheCopiesAgree(t *testing.T) {
	src, dst, srcFile, dstFile := installedThenFailedAtStart(t)
	write(t, srcFile, "same new content\n")
	write(t, dstFile, "same new content\n")
	p, st := continueOnce(t, src, dst)
	if st.Status != job.Done {
		t.Fatalf("install did not complete: %s", st.Error)
	}
	if rec, now := recordedHash(t, p, dstFile); rec != now {
		t.Fatalf("InstalledHashes has %q, the manifest %q", rec, now)
	}
	write(t, dstFile, "then edited on the destination only\n")
	p, st = continueOnce(t, src, dst)
	if st.Status != job.Done {
		t.Fatalf("a destination-only edit stopped install: %s", st.Error)
	}
	if got := readFile(t, dstFile); got != "then edited on the destination only\n" {
		t.Errorf("destination content was overwritten: %q", got)
	}
	if len(p.SettledIDs) != 1 {
		t.Errorf("settled ids %v, want the edited file alone", p.SettledIDs)
	}
}

// A chmod on the destination is a change made there: the replacement would
// install the source's mode over it. With the source's copy changed too,
// that is a stop like any other change on both hosts.
func TestContinueTreatsADestinationChmodAsAChange(t *testing.T) {
	src, dst, srcFile, dstFile := installedThenFailedAtStart(t)
	if err := os.Chmod(dstFile, 0o600); err != nil {
		t.Fatal(err)
	}
	write(t, srcFile, "v2 NEWER from source\n")
	_, st := continueOnce(t, src, dst)
	if st.Status == job.Done || !strings.Contains(st.Error, dstFile) {
		t.Fatalf("want a stop naming the file, got %v %q", st.Status, st.Error)
	}
	fi, err := os.Stat(dstFile)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 || readFile(t, dstFile) != "v1 from source\n" {
		t.Errorf("destination file changed: mode %v, content %q", fi.Mode().Perm(), readFile(t, dstFile))
	}
}

// "Make the two identical" gets a both-changed file past install, but the
// file is then the destination's own, not one this job placed: a later
// change on the source stops again rather than replacing it.
func TestContinueAfterMakingTheCopiesIdenticalTheFileIsTheDestinations(t *testing.T) {
	src, dst, srcFile, dstFile := installedThenFailedAtStart(t)
	write(t, srcFile, "agreed content\n")
	write(t, dstFile, "agreed content\n")
	if _, st := continueOnce(t, src, dst); st.Status != job.Done {
		t.Fatalf("install did not complete: %s", st.Error)
	}
	write(t, srcFile, "the source moves on\n")
	_, st := continueOnce(t, src, dst)
	if st.Status == job.Done || !strings.Contains(st.Error, dstFile) {
		t.Fatalf("want a stop naming the file, got %v %q", st.Status, st.Error)
	}
	if got := readFile(t, dstFile); got != "agreed content\n" {
		t.Errorf("destination content was overwritten: %q", got)
	}
}

// What the repository stop tells the user to do works: with the job
// abandoned and what it installed removed, a new teleport plans the whole
// repository again, commits included. (Abandoning WITHOUT removing the
// files does not: the next teleport then finds a checkout that still holds
// the first attempt's uncommitted files, and refuses it as not clean.)
func TestAfterARepositoryStopANewTeleportCarriesTheCommits(t *testing.T) {
	src, dst, srcFile, dstFile := installedThenFailedAtStart(t)
	write(t, srcFile, "v2 committed on source\n")
	gitc(t, filepath.Dir(srcFile), "add", "scratch.txt")
	gitc(t, filepath.Dir(srcFile), "commit", "-q", "-m", "second commit on the source")
	p, st := continueOnce(t, src, dst)
	if !strings.Contains(st.Error, "the source's repository changed") {
		t.Fatalf("fixture: no repository stop: %v %q", st.Status, st.Error)
	}
	// abandon --delete-destination-files, as far as the destination goes.
	ctx := context.Background()
	m, err := transfer.Load(p.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := dst.ep.Cleanup(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if _, err := dst.ep.DeleteInstalled(ctx, m, p.InstalledIDs); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dstFile); !os.IsNotExist(err) {
		t.Fatalf("fixture: the installed file is still there (err=%v)", err)
	}
	p, err = Preflight(ctx, baseOptions(), src.ep, dst.ep, sid)
	if err != nil {
		t.Fatalf("a new teleport after abandoning: %v", err)
	}
	if p.Git == nil || p.Git.Mode != gitx.ModeFreshMain {
		t.Errorf("git plan = %+v, want the whole repository again (fresh-main)", p.Git)
	}
}
