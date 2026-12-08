package session

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// RewriteStats reports what a rewrite touched: Records is the number of
// records seen (non-blank .jsonl lines, or 1 for a .json document),
// Rewritten the number of those in which at least one string changed, and
// Unparseable the number of .jsonl lines that are not valid JSON and were
// therefore copied verbatim.
type RewriteStats struct{ Records, Rewritten, Unparseable int }

// decodeOne decodes data as exactly ONE JSON value (numbers as json.Number)
// with nothing but whitespace after it — the same notion of "one document"
// json.Valid has, which is what RewriteJSONL and RewriteJSON validate with,
// so the rewrite, IsRecordPrefix and IsSameJSON agree on what parses.
//
// The check after the value must be Token() == io.EOF, not !More(): More
// reports false when the next byte is "}" or "]", so `{"a":1}} garbage`
// would pass as the document {"a":1} and a file with such junk would
// compare equal to a clean one.
func decodeOne(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing data after JSON value")
	}
	return v, nil
}

// appendRewritten appends rec — one VALID JSON value, as checked by the
// caller — to dst with the path map applied to every string literal, and
// reports whether any literal changed.
//
// It works on the record's bytes, not on a decoded value, so that the
// output differs from the input ONLY where a path was actually rewritten.
// Decoding into a map and re-encoding (what this code used to do) sorts
// object keys and normalises escapes and whitespace, so a record in which
// nothing was rewritten still came out as different bytes — same size,
// different hash — and a destination copy could not be compared with its
// source. Here every byte outside a changed string literal is copied
// through: key order, number spelling (1.0, 1e3, integers beyond float64
// precision), whitespace, and the escapes of untouched strings.
//
// Because rec is valid JSON, a '"' outside a string always opens a string
// literal, so no structural parsing is needed: both object keys and values
// are literals and both are rewritten (file-history snapshots key on
// absolute paths). Each literal is decoded, passed through PathMap.Apply,
// and replaced by a freshly encoded literal (no HTML escaping) only if the
// result differs. A replaced literal is re-encoded as a whole, so escapes
// elsewhere in THAT string are normalised (`\/` becomes `/`, the
// six bytes `\u00e9` become the letter é itself); its decoded value is exactly Apply's result.
//
// Two distinct keys of one object that rewrite to the same key both remain
// in the output, in their original positions. (The decode/re-encode
// implementation kept only one of them.) A JSON reader that takes the last
// duplicate — encoding/json, JavaScript's JSON.parse — sees the later one.
func appendRewritten(dst, rec []byte, m PathMap) ([]byte, bool) {
	// A path needs a "/", which a string literal can spell `/`, `\/` or
	// `\u002f`. A record with neither a slash nor a backslash therefore
	// has nothing to rewrite; nor has any record under an empty map.
	if m.Empty() || !bytes.ContainsAny(rec, `/\`) {
		return append(dst, rec...), false
	}
	changed := false
	start := 0 // rec[start:i] is input not yet copied to dst
	for i := 0; i < len(rec); i++ {
		if rec[i] != '"' {
			continue
		}
		// Find the closing quote. rec is valid JSON, so the literal is
		// terminated and a backslash is always followed by another byte.
		j := i + 1
		hasSlash, hasEscape := false, false
		for ; j < len(rec) && rec[j] != '"'; j++ {
			switch rec[j] {
			case '\\':
				hasEscape = true
				j++
			case '/':
				hasSlash = true
			}
		}
		if j >= len(rec) {
			break // not reachable for valid JSON; copy the rest verbatim
		}
		lit := rec[i : j+1]
		if hasSlash || hasEscape {
			var s string
			ok := true
			if hasEscape {
				ok = json.Unmarshal(lit, &s) == nil
			} else {
				// Without escapes the literal's content is its value.
				s = string(lit[1 : len(lit)-1])
			}
			if ok {
				if n := m.Apply(s); n != s {
					dst = append(dst, rec[start:i]...)
					dst = appendJSONString(dst, n)
					start = j + 1
					changed = true
				}
			}
		}
		i = j
	}
	return append(dst, rec[start:]...), changed
}

// appendJSONString appends s as a JSON string literal, without the HTML
// escaping json.Marshal applies ("<", ">" and "&" stay as they are).
func appendJSONString(dst []byte, s string) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		// Encoding a string cannot fail; json.Marshal is the fallback only
		// so that this function has no error to propagate.
		raw, _ := json.Marshal(s)
		return append(dst, raw...)
	}
	return append(dst, bytes.TrimRight(b.Bytes(), "\n")...)
}

// RewriteJSONL streams r to w line by line, applying the path map to every
// string (object keys and values) of every line that is valid JSON. See
// appendRewritten: only the string literals that actually change are
// replaced, every other byte is copied through, so a file in which nothing
// is rewritten comes out byte-identical to the input and a rewritten record
// keeps its key order and formatting.
//
// A line that is not valid JSON is copied verbatim and counted in
// RewriteStats.Unparseable. A blank (empty or whitespace-only) line is
// copied verbatim and not counted as a record. Line terminators are copied
// as they are: every line that ended with "\n" (or "\r\n") still does, and
// a final line without a terminator is NOT given one — appending it would
// make an otherwise untouched file differ from its source.
//
// That is a faithful copy of a hazard, not the absence of one. A transcript
// whose last line is unterminated (typically a write that was cut short) is
// just as unterminated on the destination, and a Claude Code that resumes
// there and appends will glue its next record onto that line — exactly as
// it would have on the source. The teleport itself does not depend on the
// terminator: the fast-forward check (IsRecordPrefix) compares record-wise
// and the staged file replaces the destination's rather than being appended.
//
// A failed write is returned at once, not after the rest of a possibly
// huge input has been read and rewritten for nobody.
func RewriteJSONL(r io.Reader, w io.Writer, m PathMap) (RewriteStats, error) {
	var st RewriteStats
	br := bufio.NewReaderSize(r, 1<<20)
	bw := bufio.NewWriterSize(w, 1<<20)
	var buf []byte
	write := func(parts ...[]byte) error {
		for _, p := range parts {
			if _, err := bw.Write(p); err != nil {
				return fmt.Errorf("rewrite jsonl: write: %w", err)
			}
		}
		return nil
	}
	for {
		line, err := br.ReadBytes('\n')
		if len(line) == 0 && err == io.EOF {
			break
		}
		if err != nil && err != io.EOF {
			return st, fmt.Errorf("rewrite jsonl: read: %w", err)
		}
		body := bytes.TrimRight(line, "\r\n")
		var werr error
		switch {
		case len(bytes.TrimSpace(body)) == 0:
			werr = write(line)
		case !json.Valid(body):
			st.Records++
			st.Unparseable++
			werr = write(line)
		default:
			st.Records++
			var changed bool
			buf, changed = appendRewritten(buf[:0], body, m)
			if changed {
				st.Rewritten++
			}
			werr = write(buf, line[len(body):]) // the line's own terminator
		}
		if werr != nil {
			return st, werr
		}
		if err == io.EOF {
			break
		}
	}
	if err := bw.Flush(); err != nil {
		return st, fmt.Errorf("rewrite jsonl: write: %w", err)
	}
	return st, nil
}

// RewriteJSON rewrites a single JSON document the same way RewriteJSONL
// rewrites one line (see appendRewritten): the document keeps its own
// formatting — indentation, key order, trailing newline or none — and
// differs from the input only in the string literals the path map changed,
// so an unchanged document comes out byte-identical. A document that is
// not valid JSON is an error and nothing is written.
func RewriteJSON(r io.Reader, w io.Writer, m PathMap) (RewriteStats, error) {
	var st RewriteStats
	data, err := io.ReadAll(r)
	if err != nil {
		return st, fmt.Errorf("rewrite json: read: %w", err)
	}
	// Unmarshal into a RawMessage validates the whole document (one value,
	// nothing but whitespace around it) and names the offset of a fault.
	var probe json.RawMessage
	if err := json.Unmarshal(data, &probe); err != nil {
		return st, fmt.Errorf("rewrite json: parse: %w", err)
	}
	st.Records = 1
	out, changed := appendRewritten(nil, data, m)
	if changed {
		st.Rewritten = 1
	}
	if _, err := w.Write(out); err != nil {
		return st, fmt.Errorf("rewrite json: write: %w", err)
	}
	return st, nil
}
