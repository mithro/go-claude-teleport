package session

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"reflect"
)

// IsRecordPrefix reports whether every JSONL record in `existing` is, in
// order, the same record as in `incoming` under JSON semantic equality
// (decoded with UseNumber, then deep-equal) — i.e. existing's records are a
// record-wise prefix of incoming's, tolerating re-encoding (key order,
// whitespace) between the two files. existing having strictly more records
// than incoming, or any record differing, is false. A line that fails to
// parse on either side falls back to an exact byte comparison for that one
// line pair, so two byte-identical unparseable lines still count as equal.
func IsRecordPrefix(existing, incoming string) (bool, error) {
	inf, err := os.Open(incoming)
	if err != nil {
		return false, fmt.Errorf("is-record-prefix: %w", err)
	}
	defer inf.Close()
	is := bufio.NewScanner(inf)
	is.Buffer(make([]byte, 0, 64*1024), scannerBuf)

	prefix := true
	err = scanLines(existing, func(eLine []byte) error {
		iLine, ok, err := nextNonBlankLine(is)
		if err != nil {
			return fmt.Errorf("is-record-prefix: scan %s: %w", incoming, err)
		}
		if !ok {
			prefix = false
			return errStopScan
		}
		if !recordsEqual(eLine, iLine) {
			prefix = false
			return errStopScan
		}
		return nil
	})
	if err != nil && err != errStopScan {
		return false, err
	}
	return prefix, nil
}

// IsSameJSON reports whether the two files are each one JSON document and
// the two documents are equal under JSON semantic equality (decoded with
// UseNumber, then deep-equal) — the whole-document counterpart of
// IsRecordPrefix's per-record comparison. "One document" is decodeOne's
// strict notion: a file with anything but whitespace after the value —
// `{"a":1}} garbage` — does not parse, so it is never the same as a clean
// `{"a":1}`. A file that does not parse is simply not the same (false,
// nil); only a file that cannot be read is an error.
//
// Duplicate keys are invisible to this comparison: decoding keeps the last
// of them, so `{"a":1,"a":2}` equals `{"a":2}`. That is accepted — it is
// what any reader of the file sees too.
//
// It exists for the same reason IsRecordPrefix tolerates re-encoding: a
// destination may hold a .json session file written by an earlier teleport
// whose rewrite re-encoded the document (sorted keys, 2-space indentation),
// while RewriteJSON now sends the source's own formatting. The two differ
// in bytes and hash but say the same thing.
func IsSameJSON(existing, incoming string) (bool, error) {
	a, err := os.ReadFile(existing)
	if err != nil {
		return false, fmt.Errorf("is-same-json: %w", err)
	}
	b, err := os.ReadFile(incoming)
	if err != nil {
		return false, fmt.Errorf("is-same-json: %w", err)
	}
	av, aErr := decodeOne(a)
	bv, bErr := decodeOne(b)
	if aErr != nil || bErr != nil {
		return false, nil
	}
	return reflect.DeepEqual(av, bv), nil
}

// errStopScan is an internal sentinel used to end scanLines early once
// IsRecordPrefix already knows the answer; it never escapes IsRecordPrefix.
var errStopScan = errors.New("is-record-prefix: stop")

// nextNonBlankLine advances sc past blank lines and returns the next
// non-blank one; ok is false at EOF.
func nextNonBlankLine(sc *bufio.Scanner) ([]byte, bool, error) {
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		out := make([]byte, len(line))
		copy(out, line)
		return out, true, nil
	}
	return nil, false, sc.Err()
}

// recordsEqual compares two JSONL lines by JSON semantic equality (UseNumber
// decode, then deep-equal); if either side fails to parse, it falls back to
// an exact byte comparison of the two lines.
func recordsEqual(a, b []byte) bool {
	av, aErr := decodeOne(a)
	if aErr != nil {
		return bytes.Equal(a, b)
	}
	bv, bErr := decodeOne(b)
	if bErr != nil {
		return bytes.Equal(a, b)
	}
	return reflect.DeepEqual(av, bv)
}
