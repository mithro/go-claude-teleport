package remote

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"strings"
	"sync"
	"unicode/utf8"
)

// An ssh channel has ONE flow-control window for everything the far side
// sends: its stdout and its stderr both count against it, and the window
// only reopens as the driver reads. So a remote process's stderr must be
// read for as long as the process runs, never just once it has finished:
// 2 MiB of unread stderr closes the window and the remote's stdout stalls
// behind it, for good (issue #34: a transfer of more than about 15,000
// files, one "send <path>" line each, hung for ever). The two helpers in
// this file are how every remote process started by this package has its
// stderr read: stderrTail for bulk streams, scanLines for the helper
// connection.

// maxStreamStderr is how much of a stream's remote stderr is kept for the
// error message a failed stream reports. When the helper says why it failed,
// that is the last thing it writes, so it is the end that is kept. When it
// does not (it was killed, the link died), whatever else is on its stderr
// ends up in the journal and in `status` in its place, which is why this is
// a few lines and not a few hundred.
const maxStreamStderr = 2 << 10

// stderrTail reads a remote process's stderr to its end, from the moment it
// is made, and keeps the last max bytes of it.
type stderrTail struct {
	max  int
	done chan struct{} // closed once the reader has reported EOF (or failed)

	mu      sync.Mutex
	buf     []byte
	dropped int64 // bytes read and no longer in buf
}

// drainStderr starts reading r and returns at once.
func drainStderr(r io.Reader, max int) *stderrTail {
	t := &stderrTail{max: max, done: make(chan struct{})}
	go func() {
		defer close(t.done)
		// A read error is the link dying: the stream's own Read, Write and
		// Wait report that, with more to say about it than this could.
		io.Copy(t, r)
	}()
	return t
}

// Write keeps the last max bytes of everything written. It never fails. buf
// is let grow to twice max before it is cut back, so a remote that writes
// one short line per packet does not cost a copy of the whole tail each
// time.
func (t *stderrTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > 2*t.max {
		// One byte more than max is kept: String looks at the byte before
		// the tail to tell whether the tail starts at the start of a line.
		over := len(t.buf) - (t.max + 1)
		t.dropped += int64(over)
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(p), nil
}

// Wait blocks until the remote stderr has been read to its end.
func (t *stderrTail) Wait() { <-t.done }

// String is the text to put in an error message: all of the stderr if it
// fits in max bytes, otherwise a note saying how much is not shown followed
// by the last whole lines that do fit.
func (t *stderrTail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	buf, dropped := t.buf, t.dropped
	over := len(buf) - t.max
	if over <= 0 {
		// Write cuts buf back to max+1 bytes, never fewer: nothing has been
		// dropped when buf is this short.
		return strings.TrimSpace(string(buf))
	}
	midLine := buf[over-1] != '\n'
	buf, dropped = buf[over:], dropped+int64(over)
	// A cut that fell inside a line leaves half of it: do not show that. A
	// cut that fell between two lines leaves only whole ones.
	if i := bytes.IndexByte(buf, '\n'); midLine && i >= 0 && i+1 < len(buf) {
		buf, dropped = buf[i+1:], dropped+int64(i+1)
	}
	return fmt.Sprintf("[the first %d bytes of the remote stderr are not shown] %s", dropped, strings.TrimSpace(string(buf)))
}

// clipLine cuts s to at most n bytes, on a character boundary, and marks it
// as cut.
func clipLine(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + " [cut]"
}

// maxStderrLine is the longest remote stderr line scanLines passes on
// whole; the rest of a longer line is read and dropped.
const maxStderrLine = 64 << 10

// scanLines calls fn for every line of r until r ends. Unlike a
// bufio.Scanner, it does not stop at a line longer than its buffer: a
// Scanner that gives up leaves the rest of r unread, which for a remote
// process's stderr is the stall described at the top of this file. A line
// longer than limit bytes is passed on cut to limit, and marked as cut.
func scanLines(r io.Reader, limit int, fn func(line string)) {
	const cutMark = " [line cut: too long]"
	br := bufio.NewReader(r)
	var line []byte
	cut, started := false, false
	emit := func() {
		if cut {
			line = append(line, cutMark...)
		}
		fn(string(line))
		line, cut, started = line[:0], false, false
	}
	for {
		chunk, isPrefix, err := br.ReadLine()
		if err != nil {
			if started {
				emit()
			}
			return
		}
		started = true
		if room := limit - len(line); len(chunk) > room {
			chunk, cut = chunk[:room], true
		}
		line = append(line, chunk...)
		if !isPrefix {
			emit()
		}
	}
}
