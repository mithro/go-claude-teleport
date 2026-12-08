//go:build tmuxlive

package tmuxx

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mithro/go-claude-teleport/internal/procx"
	"github.com/mithro/go-claude-teleport/internal/testsock"
)

// A $TMPDIR and a test name that are each long enough to push a socket
// under t.TempDir() past what a unix socket path may be: the server must
// start all the same, and be gone, socket and all, when the test ends.
func TestStartTestServerUnderALongTmpdirAndALongTestName(t *testing.T) {
	long := filepath.Join(t.TempDir(), strings.Repeat("long-tmpdir-", 10))
	if err := os.Mkdir(long, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", long)
	t.Setenv("GOTMPDIR", long) // since Go 1.26, what t.TempDir() uses when set

	var sock, dir string
	var server int
	t.Run("a subtest whose own name is long as well/with a slash in it", func(t *testing.T) {
		if own := t.TempDir(); len(own) <= testsock.MaxPath {
			t.Fatalf("t.TempDir() = %s: only %d bytes, this proves nothing", own, len(own))
		}
		sock, dir = StartTestServer(t)
		if len(sock) > testsock.MaxPath || filepath.Dir(sock) != dir {
			t.Fatalf("socket %s (%d bytes) in %s", sock, len(sock), dir)
		}
		// The layout is tmux's own: found through $TMUX_TMPDIR, as -L would.
		if got := SocketDir(os.Getenv("TMUX_TMPDIR"), os.Getuid()); got != dir {
			t.Errorf("SocketDir($TMUX_TMPDIR=%q) = %q, want the private socket directory %q", os.Getenv("TMUX_TMPDIR"), got, dir)
		}
		if os.Getenv("TMUX") != "" || os.Getenv("TMUX_PANE") != "" {
			t.Errorf("TMUX=%q TMUX_PANE=%q during the test", os.Getenv("TMUX"), os.Getenv("TMUX_PANE"))
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		tr, err := DialControl(ctx, sock)
		if err != nil {
			t.Fatal(err)
		}
		defer tr.Close()
		lines, err := tr.Run(ctx, `display-message -p "#{pid}\t#{socket_path}"`)
		if err != nil || len(lines) != 1 {
			t.Fatalf("display-message = %q, %v", lines, err)
		}
		f := strings.SplitN(lines[0], "\t", 2)
		if server, err = strconv.Atoi(f[0]); err != nil || len(f) != 2 || f[1] != sock {
			t.Fatalf("the server answering on %s says it is %q (%v)", sock, lines[0], err)
		}
		// What every pane inherits: nothing of the tmux the tests were
		// started from.
		global, err := tr.Run(ctx, "show-environment -g")
		if err != nil {
			t.Fatal(err)
		}
		for _, kv := range global {
			if strings.HasPrefix(kv, "TMUX=") || strings.HasPrefix(kv, "TMUX_PANE=") {
				t.Errorf("the test server's global environment has %q", kv)
			}
		}
	})
	if t.Failed() || t.Skipped() || server == 0 {
		return
	}

	if st, err := procx.ProcState("/proc", server); err == nil && st != 'Z' {
		t.Errorf("the test tmux server (pid %d) outlived its test", server)
	}
	if _, err := os.Lstat(filepath.Dir(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the socket directory %s outlived its test: %v", dir, err)
	}
	if _, err := DialControl(context.Background(), sock); !errors.Is(err, ErrNoServer) {
		t.Errorf("DialControl after the test = %v, want ErrNoServer", err)
	}
}
