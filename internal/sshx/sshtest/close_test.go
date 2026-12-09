package sshtest

import (
	"bufio"
	"fmt"
	"net"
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
