package orchestrate

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mithro/go-claude-teleport/internal/job"
	"github.com/mithro/go-claude-teleport/internal/transfer"
)

// A job can end without the destination hearing of it — abandoned while the
// destination was unreachable, or its journal on the driver lost. The
// destination's record of what it installed is then still open, and the
// next teleport of the session has the same job id. It is another attempt:
// the file the first one installed is a collision for it, not something to
// replace, exactly as on a destination whose record was closed.
func TestATeleportNeverInheritsAnOpenRecordOfAnEarlierAttempt(t *testing.T) {
	// A plain directory (not a repository), installed, the job then failing
	// at start: the destination's record is open.
	src := newHost(t, "laptop.example", "alice", newFakeTmux())
	dst := newHostEnv(t, "big-storage.example", "bob", newFakeTmux(), "FAKECLAUDE_TRUST_PROMPT=1")
	cwd := filepath.Join(src.paths.Home, "proj")
	seedSession(t, src, cwd)
	srcFile := filepath.Join(cwd, "work.txt")
	write(t, srcFile, "v1 from source\n")
	startClaudeInPane(t, src, "main", cwd)
	o := baseOptions()
	o.StartTimeout = 5 * time.Second
	first, err := Preflight(context.Background(), o, src.ep, dst.ep, sid)
	if err != nil {
		t.Fatalf("preflight: %v", err)
	}
	j, err := job.New(src.paths.DataDir, sid)
	if err != nil {
		t.Fatal(err)
	}
	j.Plan, _ = first.ToJSON()
	if err := j.Save(); err != nil {
		t.Fatal(err)
	}
	j, runErr := runJob(t, src.paths.DataDir, src, dst)
	if name, _ := FailedStep(j); runErr == nil || name != "start" {
		t.Fatalf("attempt 1: want a failure at start, got %v at %q", runErr, name)
	}
	dstFile := filepath.Join(dst.paths.Home, "proj", "work.txt")
	if got := readFile(t, dstFile); got != "v1 from source\n" {
		t.Fatalf("fixture: destination holds %q", got)
	}
	if first.Attempt == "" {
		t.Fatal("the plan names no attempt")
	}
	if m, err := transfer.Load(first.ManifestPath); err != nil || m.Attempt != first.Attempt {
		t.Fatalf("the manifest does not carry the plan's attempt: %v", err)
	}

	// Nothing tells the destination that the first job is over, and a new
	// teleport of the session is planned.
	write(t, srcFile, "v2 from source\n")
	p, err := Preflight(context.Background(), o, src.ep, dst.ep, sid)
	var re *RefusedError
	if !errors.As(err, &re) || !strings.Contains(re.Reason, dstFile) {
		t.Fatalf("second preflight: plan %+v, err %v; want a collision refusal naming %s", p, err, dstFile)
	}
	if got := readFile(t, dstFile); got != "v1 from source\n" {
		t.Errorf("destination content changed: %q", got)
	}

	// The first attempt itself is unaffected: its `continue` still sends
	// the newer copy over the one it installed.
	cont, st := continueOnce(t, src, dst)
	if st.Error != "" || cont.Attempt != first.Attempt {
		t.Fatalf("continue of the first attempt: %q (attempt kept: %v)", st.Error, cont.Attempt == first.Attempt)
	}
	if got := readFile(t, dstFile); got != "v2 from source\n" {
		t.Errorf("after the first attempt's continue the destination holds %q", got)
	}
}
