package orchestrate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mithro/go-claude-teleport/internal/job"
	"github.com/mithro/go-claude-teleport/internal/remote"
	"github.com/mithro/go-claude-teleport/internal/session"
)

const pumpJobID = "9c8b7a6f-5e4d-4c3b-a2b1-0f9e8d7c6b5a"

func pumpTestPaths(t *testing.T, user string) session.Paths {
	t.Helper()
	home := filepath.Join(t.TempDir(), "home", user)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	return session.Paths{Home: home, ConfigDir: filepath.Join(home, ".claude"), GlobalJSON: filepath.Join(home, ".claude.json"),
		DataDir: filepath.Join(home, ".local", "share", "claude-teleport")}
}

// TestPumpLeadsWithALocalSourceFailure is teleporting FROM this host: the
// source's stream runs in this process, and one of its files has gone by
// the time it is sent. A local stream reports its failure through Read as
// well as Close, so the pump's copy fails too; the step's error must still
// lead with the source's reason, and give it once, with the destination's
// complaint about the stream that stopped short after it.
func TestPumpLeadsWithALocalSourceFailure(t *testing.T) {
	ctx := context.Background()
	src, dst := pumpTestPaths(t, "alice"), pumpTestPaths(t, "bob")
	cwd := filepath.Join(src.Home, "x")
	rel := "projects/" + session.Munge(cwd) + "/" + pumpJobID
	if err := os.MkdirAll(filepath.Join(src.ConfigDir, rel), 0o700); err != nil {
		t.Fatal(err)
	}
	var files []session.FileEntry
	for i := 0; i < 5; i++ {
		name := fmt.Sprintf("%s/note-%d.txt", rel, i)
		if err := os.WriteFile(filepath.Join(src.ConfigDir, name), []byte(strings.Repeat("some text\n", 100)), 0o600); err != nil {
			t.Fatal(err)
		}
		files = append(files, session.FileEntry{Root: src.ConfigDir, Rel: name, Category: session.CatSession, Mode: 0o600})
	}
	srcEP := remote.NewLocal(src, "x", remote.LocalOptions{Logf: t.Logf})
	dstEP := remote.NewLocal(dst, "x", remote.LocalOptions{Logf: t.Logf})
	pm := session.NewPathMap(session.Mapping{From: src.Home, To: dst.Home})
	m, err := srcEP.BuildManifest(ctx, pumpJobID, session.ID(pumpJobID), "laptop.example", "big-storage.example", files, pm)
	if err != nil {
		t.Fatal(err)
	}
	st, err := dstEP.ManifestDiff(ctx, m, pumpJobID)
	if err != nil {
		t.Fatal(err)
	}
	for _, ep := range []*remote.Local{srcEP, dstEP} {
		j, err := job.New(ep.Paths().DataDir, pumpJobID)
		if err != nil {
			t.Fatal(err)
		}
		j.Plan, _ = json.Marshal(map[string]any{"statuses": st})
		if err := ep.JournalPut(ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	gone := filepath.Join(src.ConfigDir, rel, "note-3.txt")
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}

	r := &runner{p: &Plan{JobID: pumpJobID}, src: srcEP, dst: dstEP, logf: t.Logf}
	err = r.pump(ctx, remote.StreamTar, "1")
	if err == nil {
		t.Fatal("pump = nil, want the source's failure")
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "tar stream: send entry 3") {
		t.Errorf("pump error must lead with the source's failure; got: %s", msg)
	}
	if n := strings.Count(msg, gone); n != 1 {
		t.Errorf("pump error names the missing file %d times, want once: %s", n, msg)
	}
	if !strings.Contains(msg, "no such file or directory") {
		t.Errorf("pump error does not say why: %s", msg)
	}
	if i := strings.Index(msg, "(also: "); i < 0 || !strings.Contains(msg[i:], "receive") {
		t.Errorf("pump error must still give the destination's complaint, after the source's: %s", msg)
	}
}

// brokenLinkStream is a remote source whose link dies part-way: Read fails
// with the link's error and Close reports the same thing its own way.
type brokenLinkStream struct {
	sent    int
	linkErr error
}

func (b *brokenLinkStream) Read(p []byte) (int, error) {
	if b.sent >= 1<<20 {
		return 0, b.linkErr
	}
	b.sent += len(p)
	return len(p), nil
}
func (b *brokenLinkStream) Write(p []byte) (int, error) { return len(p), nil }
func (b *brokenLinkStream) Close() error {
	return fmt.Errorf("stream tar/send:1: wait: %w: ", b.linkErr)
}

// TestPumpLeadsWithALostSourceLink: the ssh link to a remote source is lost
// mid-copy. The destination then fails too, on a stream that stopped short,
// but the link is why, and it leads.
func TestPumpLeadsWithALostSourceLink(t *testing.T) {
	linkErr := errors.New("connection to laptop.example lost: no reply to 3 keepalives")
	src := streamOnly{open: func(string) io.ReadWriteCloser { return &brokenLinkStream{linkErr: linkErr} }}
	dst := streamOnly{open: func(string) io.ReadWriteCloser {
		return remote.PipeStream(func(r io.Reader, _ io.Writer) error {
			io.Copy(io.Discard, r)
			return errors.New("receive: tar header: unexpected EOF")
		})
	}}
	r := &runner{p: &Plan{JobID: pumpJobID}, src: src, dst: dst, logf: t.Logf}
	err := r.pump(context.Background(), remote.StreamTar, "1")
	want := "tar stream: stream tar/send:1: wait: " + linkErr.Error() + ":  (also: receive: tar header: unexpected EOF)"
	if err == nil || err.Error() != want {
		t.Fatalf("pump = %v\nwant %s", err, want)
	}
	if !errors.Is(err, linkErr) {
		t.Errorf("pump error must wrap the link's error")
	}
}
