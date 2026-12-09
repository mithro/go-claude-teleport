package remote

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mithro/go-claude-teleport/internal/job"
	"github.com/mithro/go-claude-teleport/internal/session"
	"github.com/mithro/go-claude-teleport/internal/transfer"
)

// TestTarStreamOfManySmallFilesOverSSH is issue #34 as it was reported: a
// plain directory of more than 15,000 small files, sent by the real tar
// stream code (ServeStream, transfer.Send) on the far side of a real ssh
// channel, with that side's log going to the channel's stderr as the
// `remote stream` helper's does.
//
// It runs twice. As the driver starts the helper, the far side must write
// next to nothing on stderr: a new writer of one line per file, anywhere on
// that path, fails this. With the line per file switched on (the helper's
// --verbose), the far side writes more stderr than the ssh channel window
// holds and the transfer must still finish: that is the stall itself.
func TestTarStreamOfManySmallFilesOverSSH(t *testing.T) {
	const files = 16000
	src := testPaths(t)
	// A long directory name, so that one line per file comes to well over
	// the 2 MiB window whatever the length of the temporary directory.
	root := filepath.Join(src.Home, "project", strings.Repeat("long-directory-name-", 8))
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	entries := make([]session.FileEntry, 0, files)
	now := time.Now()
	for i := 0; i < files; i++ {
		rel := fmt.Sprintf("file-%05d.txt", i)
		if err := os.WriteFile(filepath.Join(root, rel), []byte(rel+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		entries = append(entries, session.FileEntry{Root: root, Rel: rel, Category: session.CatRepo, Size: int64(len(rel) + 1), Mode: 0o644, ModTime: now})
	}
	// The source's manifest and journal, as preflight leaves them: every
	// entry is absent on the destination, so every one is sent.
	ctx := context.Background()
	srcEP := NewLocal(src, "x", LocalOptions{})
	pm := session.NewPathMap(session.Mapping{From: src.Home, To: "/home/carol"})
	m, err := srcEP.BuildManifest(ctx, sid, session.ID(sid), "laptop.example", "big-storage.example", entries, pm)
	if err != nil {
		t.Fatal(err)
	}
	statuses := make(map[int]transfer.Status, files)
	for _, e := range m.Entries {
		statuses[e.ID] = transfer.Absent
	}
	j, err := job.New(src.DataDir, sid)
	if err != nil {
		t.Fatal(err)
	}
	j.Plan, _ = json.Marshal(map[string]any{"statuses": statuses})
	if err := srcEP.JournalPut(ctx, j); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name      string
		fileLines bool
	}{
		{"as the driver starts the helper", false},
		{"with a line per file", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(ctx, 2*noisyTimeout)
			defer cancel()
			// The far side, built for each command as the helper builds its
			// own: everything it logs goes to the ssh channel's stderr.
			var stderrBytes atomic.Int64
			sc := dialSSHTest(t, func(cmd string, stdin io.Reader, stdout, stderr io.Writer) int {
				far := NewLocal(src, "x", LocalOptions{StreamFileLines: tc.fileLines, Logf: func(format string, args ...any) {
					n, _ := fmt.Fprintf(stderr, format+"\n", args...)
					stderrBytes.Add(int64(n))
				}})
				args, ok := remoteSubcommand(cmd)
				var err error
				switch {
				case ok && len(args) == 2:
					err = Serve(context.Background(), stdin, stdout, far)
				case ok && len(args) == 5:
					err = ServeStream(context.Background(), StreamKind(args[2]), args[3], args[4], stdin, stdout, far)
				default:
					err = fmt.Errorf("unexpected command %s", cmd)
				}
				if err != nil {
					io.WriteString(stderr, err.Error())
					return 1
				}
				return 0
			})
			c, err := NewClient(ctx, sc, "claude-teleport", t.Logf)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()

			r, err := c.OpenStream(ctx, StreamTar, sid, "send:1")
			if err != nil {
				t.Fatal(err)
			}
			// Receive checks every file's size and hash as it stages it. It
			// stops at the end of the archive, so the stream is then read to
			// its own end, as the pump's copy reads it.
			staging := t.TempDir()
			recvErr := transfer.Receive(ctx, m, r, staging, nil)
			_, drainErr := io.Copy(io.Discard, r)
			if closeErr := r.Close(); recvErr != nil || drainErr != nil || closeErr != nil {
				t.Fatalf("transfer of %d files: receive = %v, read to end = %v, Close = %v (context: %v)", files, recvErr, drainErr, closeErr, ctx.Err())
			}
			staged, err := os.ReadDir(staging)
			if err != nil {
				t.Fatal(err)
			}
			if len(staged) != files {
				t.Errorf("%d of %d files staged", len(staged), files)
			}

			got := stderrBytes.Load()
			if tc.fileLines && got < 3<<20 {
				t.Errorf("the far side wrote %d bytes of stderr: this fixture must write well over the 2 MiB channel window to test anything", got)
			}
			if !tc.fileLines && got > 4<<10 {
				t.Errorf("the far side wrote %d bytes of stderr for %d files: something on the helper's stream path writes for every file", got, files)
			}
		})
	}
}
