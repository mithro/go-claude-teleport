package remote

import (
	"io"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
)

func TestStderrTailKeepsEverythingThatFits(t *testing.T) {
	tail := drainStderr(strings.NewReader("  one\ntwo\n"), 64)
	tail.Wait()
	if got := tail.String(); got != "one\ntwo" {
		t.Errorf("String = %q", got)
	}
}

func TestStderrTailKeepsTheEndAndSaysWhatIsMissing(t *testing.T) {
	var in strings.Builder
	for i := 0; i < 1000; i++ {
		in.WriteString("a line of noise\n") // 16 bytes
	}
	in.WriteString("the reason\n")
	// OneByteReader: many small writes, so the tail is cut back many times.
	tail := drainStderr(iotest.OneByteReader(strings.NewReader(in.String())), 40)
	tail.Wait()
	// The last 40 bytes are the end of one noise line, a whole one (16
	// bytes) and "the reason\n" (11): the cut lands inside a line, and that
	// part line is dropped and counted too.
	got := tail.String()
	if !strings.HasSuffix(got, "] a line of noise\nthe reason") {
		t.Errorf("String = %q, want whole lines only, ending with the last one", got)
	}
	shown := len("a line of noise\nthe reason\n")
	want := "[the first " + strconv.Itoa(in.Len()-shown) + " bytes of the remote stderr are not shown]"
	if !strings.HasPrefix(got, want) {
		t.Errorf("String = %q, want prefix %q", got, want)
	}
}

// A cut that falls exactly between two lines leaves only whole lines: none
// of them is to be dropped as if it were half of one.
func TestStderrTailCutOnALineBoundaryKeepsEveryWholeLine(t *testing.T) {
	var in strings.Builder
	for i := 0; i < 1000; i++ {
		in.WriteString("a line of noise\n") // 16 bytes
	}
	for _, r := range []io.Reader{strings.NewReader(in.String()), iotest.OneByteReader(strings.NewReader(in.String()))} {
		tail := drainStderr(r, 32) // exactly two lines
		tail.Wait()
		want := "[the first " + strconv.Itoa(in.Len()-32) + " bytes of the remote stderr are not shown] a line of noise\na line of noise"
		if got := tail.String(); got != want {
			t.Errorf("String = %q, want %q", got, want)
		}
	}
}

func TestClipLine(t *testing.T) {
	for _, tc := range []struct {
		in   string
		n    int
		want string
	}{
		{"short", 10, "short"},
		{"exactly10!", 10, "exactly10!"},
		{"longer than ten", 10, "longer tha [cut]"},
		{"abcédef", 4, "abc [cut]"}, // never half of the two-byte é
	} {
		if got := clipLine(tc.in, tc.n); got != tc.want {
			t.Errorf("clipLine(%q, %d) = %q, want %q", tc.in, tc.n, got, tc.want)
		}
	}
}

func TestStderrTailOneLongLineIsKeptCut(t *testing.T) {
	tail := drainStderr(strings.NewReader(strings.Repeat("x", 100)+"END"), 10)
	tail.Wait()
	if got := tail.String(); got != "[the first 93 bytes of the remote stderr are not shown] xxxxxxxEND" {
		t.Errorf("String = %q", got)
	}
}

func TestScanLines(t *testing.T) {
	long := strings.Repeat("y", 10000) // longer than bufio's 4096-byte buffer
	in := "first\n\n" + long + "\r\nlast, no newline"
	var got []string
	scanLines(strings.NewReader(in), 8000, func(l string) { got = append(got, l) })
	want := []string{"first", "", long[:8000] + " [line cut: too long]", "last, no newline"}
	if len(got) != len(want) {
		t.Fatalf("got %d lines, want %d: %.80q", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("line %d = %.60q (%d bytes), want %.60q (%d bytes)", i, got[i], len(got[i]), want[i], len(want[i]))
		}
	}
}

// scanLines must read to the end whatever is in the way: stopping early is
// what leaves a remote's stderr unread.
func TestScanLinesReadsToTheEnd(t *testing.T) {
	r := strings.NewReader(strings.Repeat("z", 1<<20) + "\ntail\n")
	n := 0
	scanLines(r, 100, func(string) { n++ })
	if n != 2 {
		t.Errorf("lines = %d, want 2", n)
	}
	if rest, _ := io.ReadAll(r); len(rest) != 0 {
		t.Errorf("%d bytes left unread", len(rest))
	}
}
