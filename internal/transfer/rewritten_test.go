package transfer

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/index"
)

// gitIndex encodes an index file holding the named entries (path -> blob),
// with file times taken from when.
func gitIndex(t *testing.T, when time.Time, entries map[string]string) string {
	t.Helper()
	idx := &index.Index{Version: 2}
	for name, blob := range entries {
		idx.Entries = append(idx.Entries, &index.Entry{
			Name: name, Hash: plumbing.NewHash(blob), Mode: filemode.Regular,
			CreatedAt: when, ModifiedAt: when, Size: uint32(when.Unix() % 1000),
		})
	}
	var buf bytes.Buffer
	if err := index.NewEncoder(&buf).Encode(idx); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

const (
	blobA = "1111111111111111111111111111111111111111"
	blobB = "2222222222222222222222222222222222222222"
)

// The digest is of what the index stages, not of the file times git
// refreshes in it on any status query.
func TestIndexDigestIgnoresWhatGitRefreshes(t *testing.T) {
	dir := t.TempDir()
	put := func(name, content string) string {
		p := filepath.Join(dir, name)
		writeFile(t, p, content)
		return p
	}
	t0, t1 := time.Unix(1700000000, 0), time.Unix(1800000123, 0)
	base := indexDigest(put("base", gitIndex(t, t0, map[string]string{"a.go": blobA, "b.go": blobB})))
	if base == "" {
		t.Fatal("a real index has no digest")
	}
	if got := indexDigest(put("refreshed", gitIndex(t, t1, map[string]string{"a.go": blobA, "b.go": blobB}))); got != base {
		t.Error("refreshed file times changed the digest")
	}
	for name, entries := range map[string]map[string]string{
		"another blob staged": {"a.go": blobB, "b.go": blobB},
		"a file added":        {"a.go": blobA, "b.go": blobB, "c.go": blobA},
		"a file removed":      {"a.go": blobA},
	} {
		if got := indexDigest(put("changed", gitIndex(t, t0, entries))); got == base || got == "" {
			t.Errorf("%s: digest %q, want a different one", name, got)
		}
	}
	if got := indexDigest(put("garbage", "index v1")); got != "" {
		t.Errorf("a file that is not an index has digest %q", got)
	}
	if got := indexDigest(filepath.Join(dir, "missing")); got != "" {
		t.Errorf("a missing file has digest %q", got)
	}
}

// indexHost is a destination on which this job installed a.go and a real
// git index.
func indexHost(t *testing.T) (h *updateHost, m *Manifest, idx string) {
	t.Helper()
	h = newUpdateHost(t)
	content := gitIndex(t, time.Unix(1700000000, 0), map[string]string{"a.go": blobA})
	m = h.manifest("v1 of a", content)
	idx = m.Entries[1].Dst
	if err := os.Remove(idx); err != nil {
		t.Fatal(err)
	}
	writeFile(t, StagedPath(h.staging, 1), content)
	if _, err := Install(context.Background(), m, h.diff(t, m), h.staging, h.p, InstallExtras{}); err != nil {
		t.Fatal(err)
	}
	return h, m, idx
}

// An index that git merely refreshed is still what the job left, and goes
// with the rest; one in which something was staged on the destination is
// the user's work, and stays.
func TestUninstallRemovesARefreshedIndexAndKeepsAStagedOne(t *testing.T) {
	h, m, idx := indexHost(t)
	writeFile(t, idx, gitIndex(t, time.Unix(1800000123, 0), map[string]string{"a.go": blobA}))
	removed, err := Uninstall(m, h.p)
	if err != nil || !contains(removed, idx) {
		t.Errorf("refreshed index: removed %v (%v)", removed, err)
	}
	if exists(h.root) {
		t.Error("the repository root this job created is still there")
	}

	h, m, idx = indexHost(t)
	writeFile(t, idx, gitIndex(t, time.Unix(1700000000, 0), map[string]string{"a.go": blobA, "made-here.txt": blobB}))
	removed, err = Uninstall(m, h.p)
	if err != nil || contains(removed, idx) || !exists(idx) {
		t.Errorf("an index with something staged on the destination was removed: %v (%v)", removed, err)
	}
}

// A refreshed index is deletable, never replaceable: nothing in a git
// directory is.
func TestARefreshedIndexIsStillNotAnUpdateCandidate(t *testing.T) {
	h, m, idx := indexHost(t)
	writeFile(t, idx, gitIndex(t, time.Unix(1800000123, 0), map[string]string{"a.go": blobA}))
	other := gitIndex(t, time.Unix(1700000000, 0), map[string]string{"a.go": blobB})
	m.Entries[1].SHA256, m.Entries[1].Size = sha(other), int64(len(other))
	if st := h.diff(t, m); st[1] != PresentDifferentInGitDir {
		t.Errorf("index status = %s, want %s", st[1], PresentDifferentInGitDir)
	}
}

// What this job's own git-attach wrote into a file it had installed is
// still the job's; a file the job never installed gains nothing from being
// named.
func TestNoteRewrittenKeepsAFileTheJobsOwn(t *testing.T) {
	h := newUpdateHost(t)
	a, stranger := filepath.Join(h.root, "a.go"), filepath.Join(h.root, "users.txt")
	writeFile(t, stranger, "the user's")
	if err := NoteRewritten(h.p.DataDir, h.jobID, map[string]string{a: "rewritten by the job\n", stranger: "the user's"}); err != nil {
		t.Fatal(err)
	}
	all, err := loadInstalled(h.p.DataDir, h.jobID)
	if err != nil || all[a].Rewritten != sha("rewritten by the job\n") {
		t.Fatalf("record of a.go: %+v (%v)", all[a], err)
	}
	if _, ok := all[stranger]; ok {
		t.Error("a file this job never installed got a record")
	}
	m := h.manifest("v1 of a", "index v1")
	// Edited by somebody: neither the installed nor the rewritten content.
	writeFile(t, a, "edited on the destination")
	if removed, err := Uninstall(m, h.p); err != nil || contains(removed, a) {
		t.Errorf("an edited file was removed: %v (%v)", removed, err)
	}
	writeFile(t, a, "rewritten by the job\n")
	if removed, err := Uninstall(m, h.p); err != nil || !contains(removed, a) || contains(removed, stranger) {
		t.Errorf("removed %v (%v), want a.go and not the user's file", removed, err)
	}
	// Rewritten content is no licence to REPLACE the file.
	h = newUpdateHost(t)
	a = filepath.Join(h.root, "a.go")
	if err := NoteRewritten(h.p.DataDir, h.jobID, map[string]string{a: "rewritten by the job\n"}); err != nil {
		t.Fatal(err)
	}
	writeFile(t, a, "rewritten by the job\n")
	if st := h.diff(t, h.manifest(v2, "index v1")); st[0] != PresentDifferent {
		t.Errorf("status of a rewritten file with a newer source copy: %s, want %s", st[0], PresentDifferent)
	}
	// A job that installed nothing here: no error, and nothing is created.
	dataDir := t.TempDir()
	if err := NoteRewritten(dataDir, h.jobID, map[string]string{"/x": "y"}); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(dataDir, "jobs")) {
		t.Error("a jobs directory was created")
	}
}
