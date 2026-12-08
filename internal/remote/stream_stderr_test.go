package remote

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
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/mithro/go-claude-teleport/internal/sshx"
	"github.com/mithro/go-claude-teleport/internal/sshx/sshtest"
)

// These are the regression tests for issue #34: a transfer of more than
// about 15,000 files hung for ever. The remote helper writes a line to its
// stderr for every file, the driver read that stderr only once the stream
// had finished, and an ssh channel has one flow-control window for stdout
// and stderr together (2 MiB in golang.org/x/crypto/ssh). Once 2 MiB of
// stderr sat unread the window stayed shut and the stream's own data
// stopped with it.
//
// Each fixture below has its remote side write several MiB of stderr, well
// past that window, while a stream larger than the window is in flight.
// Before the fix every one of them stalls until its context expires.

const (
	noisyPayload = 8 << 20 // stream data, each way
	noisyStderr  = 6 << 20 // stderr written while that data is in flight
	noisyChunk   = 32 << 10
	noisyTimeout = 60 * time.Second
	noisyLastErr = "claude-teleport: the far side says why it failed"
)

// noisyLine stands in for the helper's per-file "send <path> (N bytes)".
func noisyLine(i int) string {
	return fmt.Sprintf("send /home/alice/project/some/long/enough/directory/name/file-%07d.txt (4096 bytes)\n", i)
}

// writeNoise writes whole noisyLines to w until at least n bytes have gone.
func writeNoise(w io.Writer, n int, next *int) error {
	var b bytes.Buffer
	for b.Len() < n {
		b.WriteString(noisyLine(*next))
		*next++
	}
	_, err := w.Write(b.Bytes())
	return err
}

// noisyFixture is the far side: `remote serve` is a real Serve, and the
// streams are stand-ins that move noisyPayload bytes one way while writing
// noisyStderr bytes of stderr, interleaved chunk by chunk.
type noisyFixture struct {
	mu       sync.Mutex
	received map[string]int64 // stream id -> bytes the far side read
}

func (f *noisyFixture) exec(t *testing.T) sshtest.ExecFunc {
	dest := NewLocal(testPaths(t), "claude-teleport", LocalOptions{Logf: t.Logf})
	perChunk := noisyStderr / (noisyPayload / noisyChunk)
	return func(cmd string, stdin io.Reader, stdout, stderr io.Writer) int {
		args, ok := remoteSubcommand(cmd)
		switch {
		case ok && len(args) == 2:
			if err := Serve(context.Background(), stdin, stdout, dest); err != nil {
				io.WriteString(stderr, err.Error())
				return 1
			}
			return 0
		case ok && len(args) == 5 && strings.HasPrefix(args[4], "send:"):
			chunk := bytes.Repeat([]byte{'d'}, noisyChunk)
			line := 0
			limit := int64(noisyPayload)
			if args[4] == "send:endless" {
				limit = 1 << 50 // more than anyone will wait for
			}
			for sent := int64(0); sent < limit; sent += noisyChunk {
				_, err := stdout.Write(chunk)
				if err == nil {
					err = writeNoise(stderr, perChunk, &line)
				}
				if err != nil {
					// The driver closed the stream: note how far this got.
					f.mu.Lock()
					f.received[args[4]] = sent
					f.mu.Unlock()
					return 1
				}
			}
			if args[4] == "send:fail" {
				io.WriteString(stderr, noisyLastErr+"\n")
				return 3
			}
			return 0
		case ok && len(args) == 5 && strings.HasPrefix(args[4], "recv:"):
			buf := make([]byte, noisyChunk)
			var got int64
			line := 0
			for {
				n, err := io.ReadFull(stdin, buf)
				got += int64(n)
				if n > 0 {
					if werr := writeNoise(stderr, perChunk*n/noisyChunk, &line); werr != nil {
						return 1
					}
				}
				if err != nil {
					break
				}
			}
			f.mu.Lock()
			f.received[args[4]] = got
			f.mu.Unlock()
			return 0
		}
		io.WriteString(stderr, "unexpected command "+cmd)
		return 127
	}
}

// dialSSHTest connects an sshx.Client to a fresh in-process sshd that runs
// exec for every command.
func dialSSHTest(t *testing.T, exec sshtest.ExecFunc) *sshx.Client {
	t.Helper()
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, signer := sshtest.WriteKeyFile(t, filepath.Join(home, ".ssh"), "id_ed25519", "")
	srv := sshtest.New(t, sshtest.Options{Authorized: []ssh.PublicKey{signer.PublicKey()}, Exec: exec})
	host, portStr, err := net.SplitHostPort(srv.Addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	kh := filepath.Join(home, ".ssh", "known_hosts")
	if err := os.WriteFile(kh, []byte(sshtest.KnownHostsLine("["+host+"]:"+portStr, srv.HostKey)), 0o600); err != nil {
		t.Fatal(err)
	}
	sc, err := sshx.Dial(context.Background(), sshx.Resolved{Target: sshx.Target{User: "bob", Host: host, Port: port}, HostName: host}, nil, nil,
		sshx.Options{KnownHostsFile: kh, Home: home, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sc.Close() })
	return sc
}

func newNoisyClient(t *testing.T, ctx context.Context) (*Client, *noisyFixture) {
	t.Helper()
	f := &noisyFixture{received: map[string]int64{}}
	c, err := NewClient(ctx, dialSSHTest(t, f.exec(t)), "claude-teleport", t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c, f
}

func TestStreamSendSurvivesStderrLargerThanTheChannelWindow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), noisyTimeout)
	defer cancel()
	c, _ := newNoisyClient(t, ctx)
	s, err := c.OpenStream(ctx, StreamTar, sid, "send:1")
	if err != nil {
		t.Fatal(err)
	}
	n, err := io.Copy(io.Discard, s)
	if err != nil || n != noisyPayload {
		s.Close()
		t.Fatalf("read %d of %d stream bytes, err = %v: the remote's unread stderr stalled the stream (issue #34)", n, noisyPayload, err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close = %v", err)
	}
}

func TestStreamRecvSurvivesStderrLargerThanTheChannelWindow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), noisyTimeout)
	defer cancel()
	c, f := newNoisyClient(t, ctx)
	s, err := c.OpenStream(ctx, StreamTar, sid, "recv:1")
	if err != nil {
		t.Fatal(err)
	}
	n, err := io.Copy(s, bytes.NewReader(bytes.Repeat([]byte{'d'}, noisyPayload)))
	if err != nil || n != noisyPayload {
		s.Close()
		t.Fatalf("wrote %d of %d stream bytes, err = %v: the remote's unread stderr stalled the stream (issue #34)", n, noisyPayload, err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close = %v", err)
	}
	f.mu.Lock()
	got := f.received["recv:1"]
	f.mu.Unlock()
	if got != noisyPayload {
		t.Errorf("the far side read %d bytes, want %d", got, noisyPayload)
	}
}

// A failed stream must still say why. The reason is the last thing the
// helper wrote, after megabytes of per-file lines: the error carries it,
// says that the start of the stderr is not shown, and stays small.
func TestStreamFailureReportsTheEndOfALargeStderr(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), noisyTimeout)
	defer cancel()
	c, _ := newNoisyClient(t, ctx)
	s, err := c.OpenStream(ctx, StreamTar, sid, "send:fail")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := io.Copy(io.Discard, s); err != nil || n != noisyPayload {
		s.Close()
		t.Fatalf("read %d of %d stream bytes, err = %v", n, noisyPayload, err)
	}
	err = s.Close()
	if err == nil {
		t.Fatal("Close = nil, want the remote's exit status 3")
	}
	msg := err.Error()
	for _, want := range []string{"stream tar/send:fail", "exited with status 3", noisyLastErr, "bytes of the remote stderr are not shown"} {
		if !strings.Contains(msg, want) {
			t.Errorf("Close error is missing %q; it starts: %.300s", want, msg)
		}
	}
	if !strings.HasSuffix(msg, noisyLastErr) {
		t.Errorf("Close error must end with the last thing the remote wrote; it ends: %s", msg[max(0, len(msg)-200):])
	}
	if len(msg) > maxStreamStderr+1024 {
		t.Errorf("Close error is %d bytes; at most %d of stderr are to be kept", len(msg), maxStreamStderr)
	}
}

// A caller that stops reading a send-direction stream part-way (the pump,
// once the destination has failed) must not have Close read the rest of
// what the remote has to send: here that never ends. Close stops the remote
// and says the stream was abandoned.
func TestStreamCloseAbandonsASendStreamNotReadToItsEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), noisyTimeout)
	defer cancel()
	c, f := newNoisyClient(t, ctx)
	s, err := c.OpenStream(ctx, StreamTar, sid, "send:endless")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(io.Discard, s, 1<<20); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err = s.Close()
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("Close took %v: it read on instead of stopping the remote", took)
	}
	if !errors.Is(err, ErrStreamAbandoned) {
		t.Errorf("Close = %v, want ErrStreamAbandoned", err)
	}
	if ctx.Err() != nil {
		t.Fatal("Close only returned because the test's context expired")
	}
	stopped := func() bool { f.mu.Lock(); defer f.mu.Unlock(); _, ok := f.received["send:endless"]; return ok }
	for !stopped() && ctx.Err() == nil {
		time.Sleep(10 * time.Millisecond)
	}
	if !stopped() {
		t.Error("the remote was still sending after Close")
	}
}

// Read on a recv-direction stream waits for the remote to finish and then
// reports EOF, as Local's stream does: nothing comes back on one.
func TestStreamRecvReadWaitsForTheRemoteThenEOF(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), noisyTimeout)
	defer cancel()
	c, _ := newNoisyClient(t, ctx)
	s, err := c.OpenStream(ctx, StreamTar, sid, "recv:1")
	if err != nil {
		t.Fatal(err)
	}
	read := make(chan error, 1)
	go func() { _, err := s.Read(make([]byte, 1)); read <- err }()
	select {
	case err := <-read:
		t.Fatalf("Read returned %v while the remote was still waiting for input", err)
	case <-time.After(200 * time.Millisecond):
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close = %v", err)
	}
	if err := <-read; err != io.EOF {
		t.Errorf("Read = %v, want io.EOF", err)
	}
}

// The helper connection has the same window: its responses stop once 2 MiB
// of its stderr is unread. Its stderr was read by a bufio.Scanner, which
// gives up for good at a line over 64 KiB, so one such line followed by
// enough ordinary ones hung every later call.
func TestHelperConnectionSurvivesAVeryLongStderrLine(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), noisyTimeout)
	defer cancel()
	dest := NewLocal(testPaths(t), "claude-teleport", LocalOptions{Logf: t.Logf})
	sc := dialSSHTest(t, func(cmd string, stdin io.Reader, stdout, stderr io.Writer) int {
		io.WriteString(stderr, "BEGIN"+strings.Repeat("x", 200<<10)+"\n")
		line := 0
		if err := writeNoise(stderr, 4<<20, &line); err != nil {
			return 1
		}
		io.WriteString(stderr, "after the noise\n")
		if err := Serve(context.Background(), stdin, stdout, dest); err != nil {
			return 1
		}
		return 0
	})
	var mu sync.Mutex
	var long, last string
	logf := func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(msg, "BEGINxxx") {
			long = msg
		}
		if strings.Contains(msg, "after the noise") {
			last = msg
		}
	}
	c, err := NewClient(ctx, sc, "claude-teleport", logf)
	if err != nil {
		t.Fatalf("NewClient = %v: the helper's unread stderr stalled its responses (issue #34)", err)
	}
	defer c.Close()
	if _, err := c.Hello(ctx); err != nil {
		t.Fatalf("Hello = %v", err)
	}
	// The stderr is read alongside the responses, not ahead of them: the
	// last line can arrive a moment after Hello has returned.
	logged := func() bool { mu.Lock(); defer mu.Unlock(); return last != "" }
	for !logged() && ctx.Err() == nil {
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if last == "" {
		t.Error("the stderr line after the noise was never logged")
	}
	if !strings.Contains(long, "[line cut: too long]") || len(long) > maxStderrLine+1024 {
		t.Errorf("the 200 KiB line must be logged cut to %d bytes and marked; got %d bytes ending %q", maxStderrLine, len(long), long[max(0, len(long)-40):])
	}
}
