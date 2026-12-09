package sshtest

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// ExecFunc handles one exec request and returns the exit status.
type ExecFunc func(cmd string, stdin io.Reader, stdout, stderr io.Writer) int

// Options configures a test server.
type Options struct {
	Authorized []ssh.PublicKey // keys accepted for any user
	// Exec runs each exec request; nil = every exec exits 127 with "exec
	// not configured". Close waits for it, so it must return once reads
	// of stdin or writes to stdout/stderr fail: Close closes the
	// connection, which fails both. One that does not makes Close give up
	// after closeTimeout and fail the test.
	Exec     ExecFunc
	Resolver map[string]string // name -> "127.0.0.1:port" for direct-tcpip; nil = refuse all
	// HostKeys, when set, replaces the single generated ed25519 host key
	// with this list — e.g. an ed25519 signer plus GenECDSAKey's ecdsa
	// signer, so a client's negotiated host-key algorithm can be observed
	// (HK-1: known_hosts host-key-algorithm preference). nil (the default)
	// keeps the original single-key behaviour.
	HostKeys []ssh.Signer
	// SilentGlobalRequests reads global requests (keepalives) and never
	// answers them: a server that is up but has stopped responding.
	SilentGlobalRequests bool
	// GlobalRequestDelay, when set, is consulted for each global request
	// in arrival order (n starts at 1) and the server waits that long
	// before answering it: a host that hiccups and then recovers, as
	// opposed to SilentGlobalRequests' host that never comes back.
	GlobalRequestDelay func(n int) time.Duration
	// Logf receives the server's own messages; nil = the test's t.Logf.
	// It runs on handler goroutines that Close waits for, so it must not
	// call Close (that would deadlock until closeTimeout).
	Logf func(string, ...any)
}

// closeTimeout bounds how long Close waits for handlers. Closing the
// connections makes every well-behaved handler return at once; this only
// catches an Exec (or GlobalRequestDelay) that ignores its failed channel.
// A variable so a test can shorten it.
var closeTimeout = 30 * time.Second

// Server is a running in-process ssh server bound to 127.0.0.1.
type Server struct {
	Addr    string
	HostKey ssh.PublicKey // first host key (back-compat: every existing test has exactly one)

	// HostKeys lists every host key the server offers, same order as
	// Options.HostKeys (or a single generated ed25519 key when unset).
	HostKeys []ssh.PublicKey

	t      testing.TB // for Close to report handlers it gave up on
	ln     net.Listener
	config *ssh.ServerConfig
	opts   Options
	mu     sync.Mutex
	fwd    []string
	execs  []string
	users  []string
	conns  map[net.Conn]struct{} // live ssh and direct-tcpip target connections, closed by Close; guarded by mu
	closed bool                  // set by Close; guarded by mu
	wg     sync.WaitGroup        // acceptLoop and every goroutine it starts, directly or not
}

// New starts a server; it is closed by t.Cleanup.
func New(t testing.TB, o Options) *Server {
	t.Helper()
	signers := o.HostKeys
	if len(signers) == 0 {
		hostSigner, _ := GenKey(t)
		signers = []ssh.Signer{hostSigner}
	}
	if o.Logf == nil {
		o.Logf = t.Logf
	}
	s := &Server{t: t, opts: o, conns: map[net.Conn]struct{}{}}
	s.config = &ssh.ServerConfig{
		PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			for _, k := range o.Authorized {
				if bytes.Equal(k.Marshal(), key.Marshal()) {
					s.mu.Lock()
					s.users = append(s.users, conn.User())
					s.mu.Unlock()
					return &ssh.Permissions{}, nil
				}
			}
			return nil, fmt.Errorf("sshtest: key not authorized for %q", conn.User())
		},
	}
	for _, signer := range signers {
		s.config.AddHostKey(signer)
		s.HostKeys = append(s.HostKeys, signer.PublicKey())
	}
	s.HostKey = s.HostKeys[0]
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.ln = ln
	s.Addr = ln.Addr().String()
	s.wg.Add(1)
	go s.acceptLoop()
	t.Cleanup(s.Close)
	return s
}

// Close stops accepting, closes every live connection and waits for every
// goroutine the server started to return. It is safe to call more than
// once.
//
// It must wait: handlers run test code — Options.Logf (t.Logf by default),
// Exec (which callers have log through t.Logf), GlobalRequestDelay — and
// Close runs from t.Cleanup. A handler left running (e.g. one whose
// handshake fails only after the client has given up and the test has
// returned) would call t.Logf after the test completed: a data race under
// -race, and a panic in newer Go.
//
// Closing each net.Conn first is what bounds the wait: it ends a
// handshake blocked on a client that never speaks; it makes the ssh mux
// close every channel, so a session's Exec sees its stdin and stdout fail
// and returns; and closing a direct-tcpip target ends that copy too. If
// something still has not returned after closeTimeout (an Exec that ignores
// its failed channel), Close fails the test rather than hang it, and
// returns.
func (s *Server) Close() {
	s.mu.Lock()
	s.closed = true
	conns := make([]net.Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	s.ln.Close()
	for _, c := range conns {
		c.Close()
	}
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(closeTimeout):
		s.t.Errorf("sshtest: Close gave up after %v waiting for handlers (is an Exec not returning once its channel fails?)", closeTimeout)
	}
}

// track registers a connection for Close to close; it reports false (and
// the caller must close c itself) once Close has started.
func (s *Server) track(c net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.conns[c] = struct{}{}
	return true
}

func (s *Server) untrack(c net.Conn) {
	s.mu.Lock()
	delete(s.conns, c)
	s.mu.Unlock()
}

// spawn runs f on a goroutine Close waits for. Only call it from a
// goroutine that is itself counted in wg, so the counter is above zero and
// the Add cannot race with Close's Wait reaching zero.
func (s *Server) spawn(f func()) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		f()
	}()
}

// Forwarded lists "host:port" strings requested via direct-tcpip.
func (s *Server) Forwarded() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.fwd...)
}

// Execs lists the exec command lines received.
func (s *Server) Execs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.execs...)
}

// Users lists the ssh usernames (conn.User()) that authenticated
// successfully, in order (may contain duplicates: the client library
// probes a key before signing with it, so one handshake can record the
// same user twice).
func (s *Server) Users() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.users...)
}

func (s *Server) acceptLoop() {
	defer s.wg.Done()
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		// Close either sees this connection (and closes it) or has
		// already started (and we close it here).
		if !s.track(c) {
			c.Close()
			return
		}
		s.spawn(func() { s.handleConn(c) })
	}
}

func (s *Server) handleConn(c net.Conn) {
	defer s.untrack(c)
	sc, chans, reqs, err := ssh.NewServerConn(c, s.config)
	if err != nil {
		s.opts.Logf("sshtest: handshake: %v", err)
		c.Close()
		return
	}
	defer sc.Close()
	// Every goroutine below is counted in wg (handleConn is, so the
	// counter is above zero for spawn's Add): they run test code (Exec,
	// GlobalRequestDelay) that may log through t.Logf.
	if s.opts.SilentGlobalRequests {
		s.spawn(func() {
			for range reqs { // read and drop: never Reply
			}
		})
	} else if s.opts.GlobalRequestDelay != nil {
		// While this sleeps it reads no global requests, so a flood of
		// them can back up the mux (its sends are blocking); Close then
		// waits for the queued delays to elapse before the mux sees the
		// closed connection. Bounded by the delays the test chose.
		s.spawn(func() {
			n := 0
			for req := range reqs {
				n++
				if d := s.opts.GlobalRequestDelay(n); d > 0 {
					time.Sleep(d)
				}
				if req.WantReply {
					// false is what OpenSSH answers an unknown global
					// request with; the point is that it answers at all.
					req.Reply(false, nil)
				}
			}
		})
	} else {
		s.spawn(func() { ssh.DiscardRequests(reqs) })
	}
	for nc := range chans {
		switch nc.ChannelType() {
		case "session":
			ch, creqs, err := nc.Accept()
			if err != nil {
				continue
			}
			s.spawn(func() { s.handleSession(ch, creqs) })
		case "direct-tcpip":
			s.spawn(func() { s.handleDirectTCPIP(nc) })
		default:
			nc.Reject(ssh.UnknownChannelType, "sshtest: unsupported channel "+nc.ChannelType())
		}
	}
}

type execPayload struct{ Command string }

func (s *Server) handleSession(ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer ch.Close()
	for req := range reqs {
		cmd, ok := sessionCommand(req)
		if !ok {
			continue
		}
		// Keep reading this channel's requests while Exec runs: the ssh
		// mux delivers them with blocking sends, so leaving them unread
		// (a client sending window-changes or signals) would stall the
		// whole connection, and Close with it. Ends when the channel
		// closes.
		s.spawn(func() {
			for req := range reqs {
				if req.Type == "exec" || req.Type == "shell" {
					req.Reply(false, nil) // one command per session
					continue
				}
				sessionCommand(req)
			}
		})
		s.mu.Lock()
		s.execs = append(s.execs, cmd)
		s.mu.Unlock()
		status := 127
		if s.opts.Exec != nil {
			status = s.opts.Exec(cmd, ch, ch, ch.Stderr())
		} else {
			io.WriteString(ch.Stderr(), "sshtest: exec not configured\n")
		}
		var buf [4]byte
		binary.BigEndian.PutUint32(buf[:], uint32(status))
		ch.SendRequest("exit-status", false, buf[:])
		return
	}
}

// sessionCommand replies to one session request. For a valid exec or
// shell request it reports the command line ("" for shell) and true.
func sessionCommand(req *ssh.Request) (string, bool) {
	switch req.Type {
	case "pty-req", "env", "window-change":
		req.Reply(true, nil)
	case "exec", "shell":
		var cmd string
		if req.Type == "exec" {
			var p execPayload
			if err := ssh.Unmarshal(req.Payload, &p); err != nil {
				req.Reply(false, nil)
				return "", false
			}
			cmd = p.Command
		}
		req.Reply(true, nil)
		return cmd, true
	default:
		req.Reply(false, nil)
	}
	return "", false
}

type directTCPIPPayload struct {
	Host     string
	Port     uint32
	OrigHost string
	OrigPort uint32
}

func (s *Server) handleDirectTCPIP(nc ssh.NewChannel) {
	var p directTCPIPPayload
	if err := ssh.Unmarshal(nc.ExtraData(), &p); err != nil {
		nc.Reject(ssh.ConnectionFailed, "sshtest: bad direct-tcpip payload")
		return
	}
	requested := net.JoinHostPort(p.Host, strconv.Itoa(int(p.Port)))
	s.mu.Lock()
	s.fwd = append(s.fwd, requested)
	s.mu.Unlock()
	target, ok := s.opts.Resolver[p.Host]
	if !ok {
		nc.Reject(ssh.Prohibited, "sshtest: cannot resolve "+p.Host)
		return
	}
	conn, err := net.Dial("tcp", target)
	if err != nil {
		nc.Reject(ssh.ConnectionFailed, "sshtest: dial "+target+": "+err.Error())
		return
	}
	// Close closes the target too: the copy from it reads until the
	// target hangs up, which closing the ssh connection alone never causes.
	if !s.track(conn) {
		conn.Close()
		nc.Reject(ssh.ConnectionFailed, "sshtest: server closing")
		return
	}
	defer s.untrack(conn)
	ch, reqs, err := nc.Accept()
	if err != nil {
		conn.Close()
		return
	}
	s.spawn(func() { ssh.DiscardRequests(reqs) })
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); io.Copy(ch, conn); ch.CloseWrite() }()
	go func() { defer wg.Done(); io.Copy(conn, ch); conn.(*net.TCPConn).CloseWrite() }()
	wg.Wait()
	ch.Close()
	conn.Close()
}
