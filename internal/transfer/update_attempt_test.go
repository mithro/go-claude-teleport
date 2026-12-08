package transfer

import (
	"context"
	"path/filepath"
	"testing"
)

// The job id is the session id, so the record of what a job installed is
// found again by every later teleport of the session — and it is still
// open when the job that wrote it ended without this host hearing of it.
// Only the attempt that placed a file may replace it.
func TestAnOpenRecordOfAnotherAttemptLicensesNothing(t *testing.T) {
	h := newUpdateHost(t) // installed by "attempt-1", record open
	dst := filepath.Join(h.root, "a.go")
	for name, attempt := range map[string]string{"another attempt": "attempt-2", "a driver that names none": ""} {
		m := h.manifest(v2, "index v1")
		m.Attempt = attempt
		st := h.diff(t, m)
		if st[0] != PresentDifferent || len(Blocking(m, st, false)) != 1 {
			t.Errorf("%s: %s, blocking %v; want a collision", name, st[0], Blocking(m, st, false))
		}
		writeFile(t, StagedPath(h.staging, 0), v2)
		if _, err := Install(context.Background(), m, map[int]Status{0: StagedUpdate, 1: PresentSame}, h.staging, h.p, InstallExtras{}); err == nil {
			t.Errorf("%s: Install replaced a file another attempt placed", name)
		}
		if got := mustRead(t, dst); got != "v1 of a" {
			t.Errorf("%s: destination content was overwritten: %q", name, got)
		}
	}
	// The attempt that placed it still may, and the record keeps its name
	// through the replacement.
	m := h.manifest(v2, "index v1")
	writeFile(t, StagedPath(h.staging, 0), v2)
	if _, err := Install(context.Background(), m, h.diff(t, m), h.staging, h.p, InstallExtras{}); err != nil {
		t.Fatal(err)
	}
	all, err := loadInstalled(h.p.DataDir, h.jobID)
	if err != nil || all[dst].Attempt != "attempt-1" || all[dst].Prev != "" {
		t.Errorf("record after the replacement: %+v (%v)", all[dst], err)
	}
	if st := h.diff(t, h.manifest("v3", "index v1")); st[0] != UpdateCandidate {
		t.Errorf("a later change, same attempt: %s", st[0])
	}
}
