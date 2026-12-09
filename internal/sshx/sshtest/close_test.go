package sshtest

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// closeWithin calls s.Close and fails the test if it has not returned
// within d: Close must never hang on a connection.
func closeWithin(t *testing.T, s *Server, d time.Duration) {
	t.Helper()
	done := make(chan struct{})
	go func() { s.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("Close did not return within %v", d)
	}
}

// A handler whose handshake fails logs through Options.Logf (t.Logf by
// default). Close runs from t.Cleanup, so it must not return while a
// handler can still log: otherwise t.Logf runs after the test completed
// (a data race under -race, seen in CI, and a panic in newer Go). Here the
// client connects and never speaks, so the handshake can only end when
// Close closes the connection; the log must land before Close returns,
// and nothing may log after.
func TestCloseWaitsForAFailingHandshake(t *testing.T) {
	var (
		mu       sync.Mutex
		returned bool
		before   []string
		after    []string
	)
	s := New(t, Options{Logf: func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		if returned {
			after = append(after, fmt.Sprintf(format, args...))
		} else {
			before = append(before, fmt.Sprintf(format, args...))
		}
	}})

	raw, err := net.Dial("tcp", s.Addr)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	// The server sends its version line first, so reading it proves the
	// handler is running and blocked in the handshake, waiting for us.
	raw.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := bufio.NewReader(raw).ReadString('\n'); err != nil {
		t.Fatalf("reading server version: %v", err)
	}

	closeWithin(t, s, 10*time.Second)
	mu.Lock()
	returned = true
	mu.Unlock()

	// Give a handler that Close failed to wait for the chance to log late.
	raw.Close()
	time.Sleep(100 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(before) == 0 {
		t.Errorf("Close returned before the handler logged its failed handshake")
	}
	if len(after) != 0 {
		t.Errorf("logged after Close returned: %q", after)
	}
}

// An Exec is test code and may log through the test's t.Logf (callers run
// remote.Serve with LocalOptions{Logf: t.Logf}). Close must wait for it
// too: here Exec drains stdin, which ends only when Close closes the
// connection, then pauses and logs. The log must land before Close
// returns.
func TestCloseWaitsForARunningExec(t *testing.T) {
	var (
		mu       sync.Mutex
		returned bool
		before   int
		after    int
	)
	started := make(chan struct{})
	clientSigner, clientPub := GenKey(t)
	s := New(t, Options{
		Authorized: []ssh.PublicKey{clientPub},
		Exec: func(cmd string, stdin io.Reader, stdout, stderr io.Writer) int {
			close(started)
			io.Copy(io.Discard, stdin)
			time.Sleep(50 * time.Millisecond)
			mu.Lock()
			defer mu.Unlock()
			if returned {
				after++
			} else {
				before++
			}
			return 0
		},
	})
	c, err := ssh.Dial("tcp", s.Addr, &ssh.ClientConfig{
		User:            "alice",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(clientSigner)},
		HostKeyCallback: ssh.FixedHostKey(s.HostKey),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	sess, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	// Hold stdin open (no Stdin would send EOF at once), so only Close
	// can end Exec's drain.
	if _, err := sess.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := sess.Start("drain"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("Exec never started")
	}

	closeWithin(t, s, 10*time.Second)
	mu.Lock()
	returned = true
	mu.Unlock()
	time.Sleep(200 * time.Millisecond) // room for a late log to show up

	mu.Lock()
	defer mu.Unlock()
	if before != 1 || after != 0 {
		t.Errorf("Exec finished %d time(s) before Close returned and %d after; want 1 and 0", before, after)
	}
}

// A client that sends many channel requests (window-changes) while Exec
// runs must not stall the connection: the ssh mux hands requests over
// with blocking sends, so unread ones would wedge it, Exec would never see
// its channel fail, and Close would hang.
func TestCloseWithManyRequestsDuringExec(t *testing.T) {
	started := make(chan struct{})
	clientSigner, clientPub := GenKey(t)
	s := New(t, Options{
		Authorized: []ssh.PublicKey{clientPub},
		Exec: func(cmd string, stdin io.Reader, stdout, stderr io.Writer) int {
			close(started)
			io.Copy(io.Discard, stdin)
			return 0
		},
	})
	c, err := ssh.Dial("tcp", s.Addr, &ssh.ClientConfig{
		User:            "alice",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(clientSigner)},
		HostKeyCallback: ssh.FixedHostKey(s.HostKey),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	sess, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sess.StdinPipe(); err != nil { // hold stdin open
		t.Fatal(err)
	}
	if err := sess.Start("drain"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("Exec never started")
	}
	for i := 0; i < 200; i++ { // far more than the mux's request buffer
		if err := sess.WindowChange(24+i%10, 80); err != nil {
			t.Fatalf("window-change %d: %v", i, err)
		}
	}
	// A request that wants a reply proves the server is still reading.
	replied := make(chan error, 1)
	go func() { _, err := sess.SendRequest("no-such-request", true, nil); replied <- err }()
	select {
	case err := <-replied:
		if err != nil {
			t.Fatalf("request after the flood: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no reply after the flood: the connection is wedged")
	}

	closeWithin(t, s, 10*time.Second)
}

// A direct-tcpip forward copies from its target until the target hangs
// up, which closing the ssh connection never causes: Close must close the
// target connection too.
func TestCloseEndsADirectTCPIPForward(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c // held open, silent, until the test ends
		}
	}()

	clientSigner, clientPub := GenKey(t)
	s := New(t, Options{
		Authorized: []ssh.PublicKey{clientPub},
		Resolver:   map[string]string{"hold.private": ln.Addr().String()},
	})
	c, err := ssh.Dial("tcp", s.Addr, &ssh.ClientConfig{
		User:            "alice",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(clientSigner)},
		HostKeyCallback: ssh.FixedHostKey(s.HostKey),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fc, err := c.Dial("tcp", "hold.private:1")
	if err != nil {
		t.Fatal(err)
	}
	defer fc.Close()
	select {
	case tc := <-accepted:
		defer tc.Close()
	case <-time.After(10 * time.Second):
		t.Fatal("forward never reached the target")
	}

	closeWithin(t, s, 10*time.Second)
}

// errRecorder is a testing.TB whose Errorf is recorded instead of failing
// the test, so a test can check that the server reports a failure.
type errRecorder struct {
	testing.TB
	mu   sync.Mutex
	errs []string
}

func (r *errRecorder) Errorf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errs = append(r.errs, fmt.Sprintf(format, args...))
}

// An Exec that ignores its failed channel must not hang Close (and with
// it the whole test binary until go test's timeout): Close gives up after
// closeTimeout, fails the test, and returns.
func TestCloseGivesUpOnAnExecThatNeverReturns(t *testing.T) {
	old := closeTimeout
	closeTimeout = 200 * time.Millisecond
	t.Cleanup(func() { closeTimeout = old })

	started, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	rec := &errRecorder{TB: t}
	clientSigner, clientPub := GenKey(t)
	s := New(rec, Options{
		Authorized: []ssh.PublicKey{clientPub},
		Exec: func(cmd string, stdin io.Reader, stdout, stderr io.Writer) int {
			close(started)
			<-release // ignores stdin and stdout failing
			return 0
		},
		Logf: func(string, ...any) {},
	})
	c, err := ssh.Dial("tcp", s.Addr, &ssh.ClientConfig{
		User:            "alice",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(clientSigner)},
		HostKeyCallback: ssh.FixedHostKey(s.HostKey),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	sess, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Start("stuck"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("Exec never started")
	}

	closeWithin(t, s, 10*time.Second)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.errs) != 1 || !strings.Contains(rec.errs[0], "Close gave up") {
		t.Errorf("errors reported = %q, want one saying Close gave up", rec.errs)
	}
}

// Close also ends an established, idle connection instead of waiting for
// the client to hang up.
func TestCloseEndsAnEstablishedConnection(t *testing.T) {
	clientSigner, clientPub := GenKey(t)
	s := New(t, Options{Authorized: []ssh.PublicKey{clientPub}})
	c, err := ssh.Dial("tcp", s.Addr, &ssh.ClientConfig{
		User:            "alice",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(clientSigner)},
		HostKeyCallback: ssh.FixedHostKey(s.HostKey),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	closeWithin(t, s, 10*time.Second)

	waited := make(chan struct{})
	go func() { c.Wait(); close(waited) }()
	select {
	case <-waited:
	case <-time.After(10 * time.Second):
		t.Fatal("client connection still open after server Close")
	}
}
