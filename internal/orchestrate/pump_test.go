package orchestrate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/mithro/go-claude-teleport/internal/remote"
	"github.com/mithro/go-claude-teleport/internal/session"
	"github.com/mithro/go-claude-teleport/internal/sshx"
	"github.com/mithro/go-claude-teleport/internal/sshx/sshtest"
)

func TestPumpError(t *testing.T) {
	reason := errors.New("stream tar/recv:1: Process exited with status 1: no space left on device")
	srcFailed := errors.New("stream tar/send:1: Process exited with status 1: permission denied")
	short := errors.New("stream tar/recv:1: Process exited with status 1: unexpected EOF")
	abandoned := fmt.Errorf("stream tar/send:1: %w", remote.ErrStreamAbandoned)
	link := errors.New("write: connection lost: keepalive timed out")
	srcLink := errors.New("connection to laptop.example lost: keepalive timed out")
	srcLinkClose := fmt.Errorf("stream tar/send:1: wait: %w: ", srcLink)
	localSend := errors.New("send entry 750: open /home/alice/x/gone.txt: no such file or directory")
	localRecv := errors.New("receive entry 746 (/home/bob/x/a.txt): unexpected EOF")
	localFull := errors.New("receive entry 12: write /home/bob/staging/12.part: no space left on device")
	for _, tc := range []struct {
		name              string
		read, write       error
		src, dst          error
		want              string
		wantIs, wantIsNot error
	}{
		{name: "nothing failed"},
		{name: "a remote destination died: its reason, not the write's bare EOF nor our own abandoning of the source",
			write: io.EOF, src: abandoned, dst: reason, want: reason.Error(), wantIs: reason, wantIsNot: remote.ErrStreamAbandoned},
		{name: "a remote source failed part-way: its reason leads, the destination's short stream follows",
			src: srcFailed, dst: short, want: srcFailed.Error() + " (also: " + short.Error() + ")", wantIs: srcFailed},
		{name: "a local source failed: it says so through Read and again from Close; it leads, once",
			read: localSend, src: localSend, dst: localRecv, want: localSend.Error() + " (also: " + localRecv.Error() + ")", wantIs: localSend},
		{name: "a local destination failed: it says so through Write and again from Close; once",
			write: localFull, src: abandoned, dst: localFull, want: localFull.Error(), wantIs: localFull},
		{name: "the link to a remote source was lost: that leads, ahead of the destination's short stream",
			read: srcLink, src: srcLinkClose, dst: short,
			want: srcLinkClose.Error() + " (also: " + short.Error() + ")", wantIs: srcLink},
		{name: "only the destination's Close failed", dst: reason, want: reason.Error(), wantIs: reason},
		{name: "a write error that says something is kept",
			write: link, src: abandoned, dst: reason, want: reason.Error() + " (also: " + link.Error() + ")", wantIs: reason},
		{name: "two sides that fail alike are two failures: the destination's is not the tail of the source's",
			src: errors.New("stream tar/send:1: exit 1: read /x: unexpected EOF"), dst: errors.New("unexpected EOF"),
			want: "stream tar/send:1: exit 1: read /x: unexpected EOF (also: unexpected EOF)"},
		{name: "nor is a write error the destination's own, when the source's Close happens to end the same way",
			write: errors.New("unexpected EOF"), src: errors.New("stream tar/send:1: exit 1: read /x: unexpected EOF"), dst: reason,
			want: reason.Error() + " (also: unexpected EOF; stream tar/send:1: exit 1: read /x: unexpected EOF)"},
		{name: "nor is the destination's bare io.ErrUnexpectedEOF the one the source's Close wraps",
			src: fmt.Errorf("stream tar/send:1: read /x: %w", io.ErrUnexpectedEOF), dst: io.ErrUnexpectedEOF,
			want: "stream tar/send:1: read /x: unexpected EOF (also: unexpected EOF)"},
		{name: "one side's Close that is its copy error behind a prefix is one failure",
			read: errors.New("read /x: input/output error"), src: errors.New("stream tar/send:1: read /x: input/output error"), dst: short,
			want: "stream tar/send:1: read /x: input/output error (also: " + short.Error() + ")"},
		{name: "one side's copy error that is only somewhere inside its Close error is kept",
			read: errors.New("input/output error"), src: errors.New("stream tar/send:1: input/output error on /x, exit 1"),
			want: "stream tar/send:1: input/output error on /x, exit 1 (also: input/output error)"},
		{name: "one side's Close with the same text as its copy error, not the same value, is one failure",
			read: errors.New("read /x: input/output error"), src: errors.New("read /x: input/output error"),
			want: "read /x: input/output error"},
		{name: "a bare EOF is still reported when it is all there is", write: io.EOF, want: "EOF", wantIs: io.EOF},
		{name: "our own abandoning of the source is still reported when it is all there is",
			src: abandoned, want: abandoned.Error(), wantIs: remote.ErrStreamAbandoned},
		{name: "abandoned is still reported when it is all there is besides the EOF",
			write: io.EOF, src: abandoned, want: "EOF (also: " + abandoned.Error() + ")", wantIs: io.EOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := pumpError(tc.read, tc.write, tc.src, tc.dst)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("pumpError = %v, want nil", err)
				}
				return
			}
			if err == nil || err.Error() != tc.want {
				t.Fatalf("pumpError = %v\nwant %s", err, tc.want)
			}
			if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
				t.Errorf("pumpError = %v, want it to wrap %v", err, tc.wantIs)
			}
			if tc.wantIsNot != nil && errors.Is(err, tc.wantIsNot) {
				t.Errorf("pumpError = %v, want it not to wrap %v", err, tc.wantIsNot)
			}
		})
	}
}

// streamOnly is an Endpoint that only opens streams.
type streamOnly struct {
	remote.Endpoint
	open func(streamID string) io.ReadWriteCloser
}

func (s streamOnly) OpenStream(ctx context.Context, kind remote.StreamKind, jobID, streamID string) (io.ReadWriteCloser, error) {
	return s.open(streamID), nil
}

// TestPumpReportsWhyARemoteDestinationDied is the transfer step with a
// remote destination whose helper dies part-way: megabytes of stderr, then
// the reason, then exit 1. The pump's copy only sees its write fail with a
// bare EOF; the error the step reports must be the reason. The source here
// never runs out of data, so the pump must also stop it instead of reading
// it to an end that does not come.
func TestPumpReportsWhyARemoteDestinationDied(t *testing.T) {
	const reason = "claude-teleport: receive entry 123: write /home/bob/staging/123.part: no space left on device"
	home := filepath.Join(t.TempDir(), "home", "bob")
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	far := remote.NewLocal(session.Paths{Home: home, ConfigDir: filepath.Join(home, ".claude"), GlobalJSON: filepath.Join(home, ".claude.json"),
		DataDir: filepath.Join(home, ".local", "share", "claude-teleport")}, "claude-teleport", remote.LocalOptions{})
	exec := func(cmd string, stdin io.Reader, stdout, stderr io.Writer) int {
		if strings.Contains(cmd, "remote serve") {
			if err := remote.Serve(context.Background(), stdin, stdout, far); err != nil {
				return 1
			}
			return 0
		}
		// `remote stream tar <job> recv:<n>`: take 1 MiB, complaining all
		// the way, then die saying why.
		buf := make([]byte, 32<<10)
		noise := bytes.Repeat([]byte("recv /home/bob/project/some/long/enough/directory/name/file.txt (4096 bytes)\n"), 1700) // about 128 KiB
		for got := 0; got < 1<<20; {
			n, err := stdin.Read(buf)
			if err != nil {
				return 1
			}
			got += n
			if _, err := stderr.Write(noise); err != nil {
				return 1
			}
		}
		io.WriteString(stderr, reason+"\n")
		return 1
	}

	sshDir := filepath.Join(t.TempDir(), ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	_, signer := sshtest.WriteKeyFile(t, sshDir, "id_ed25519", "")
	srv := sshtest.New(t, sshtest.Options{Authorized: []ssh.PublicKey{signer.PublicKey()}, Exec: exec})
	host, portStr, err := net.SplitHostPort(srv.Addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	kh := filepath.Join(sshDir, "known_hosts")
	if err := os.WriteFile(kh, []byte(sshtest.KnownHostsLine("["+host+"]:"+portStr, srv.HostKey)), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	sc, err := sshx.Dial(ctx, sshx.Resolved{Target: sshx.Target{User: "bob", Host: host, Port: port}, HostName: host}, nil, nil,
		sshx.Options{KnownHostsFile: kh, Home: filepath.Dir(sshDir), Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()
	dst, err := remote.NewClient(ctx, sc, "claude-teleport", t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()

	// A local source with no end to its data.
	srcStopped := make(chan error, 1)
	src := streamOnly{open: func(string) io.ReadWriteCloser {
		return remote.PipeStream(func(_ io.Reader, w io.Writer) error {
			chunk := make([]byte, 32<<10)
			for {
				if _, err := w.Write(chunk); err != nil {
					srcStopped <- err
					return fmt.Errorf("send entry 7: body: %w", err)
				}
			}
		})
	}}

	r := &runner{p: &Plan{JobID: "9c8b7a6f-5e4d-4c3b-a2b1-0f9e8d7c6b5a"}, src: src, dst: dst, logf: t.Logf}
	err = r.pump(ctx, remote.StreamTar, "1")
	if ctx.Err() != nil {
		t.Fatalf("pump only returned because the test's context expired: %v", err)
	}
	if err == nil {
		t.Fatal("pump = nil, want the destination's failure")
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "tar stream: stream tar/recv:1: ") || !strings.HasSuffix(msg, reason) {
		t.Errorf("pump error must be the destination's, ending with the reason it gave; got %d bytes: %.200s ... %s", len(msg), msg, msg[max(0, len(msg)-200):])
	}
	for _, noise := range []string{"EOF", remote.ErrStreamAbandoned.Error(), "send entry 7"} {
		if strings.Contains(msg, noise) {
			t.Errorf("pump error carries %q, which says nothing about why", noise)
		}
	}
	if len(msg) > 4<<10 {
		t.Errorf("pump error is %d bytes", len(msg))
	}
	select {
	case err := <-srcStopped:
		if !errors.Is(err, remote.ErrStreamAbandoned) {
			t.Errorf("the source was stopped with %v, want ErrStreamAbandoned", err)
		}
	default:
		t.Error("the source is still sending after the pump returned")
	}
}
