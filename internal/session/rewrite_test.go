package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
)

func TestRewriteJSONL(t *testing.T) {
	m := NewPathMap(Mapping{"/home/alice", "/home/bob"})
	in := strings.Join([]string{
		`{"type":"user","cwd":"/home/alice/p","unknownField":{"deep":["/home/alice/q",1756289730123,0.1,1e21,true,null]},"n":12345678901234567890}`,
		`this line is not json`,
		`{"snapshot":{"trackedFileBackups":{"/home/alice/p/main.go":{"version":1}}},"html":"<b>&</b>"}`,
		``,
		`{"nothing":"to rewrite"}`,
	}, "\n") + "\n"
	var out bytes.Buffer
	st, err := RewriteJSONL(strings.NewReader(in), &out, m)
	if err != nil {
		t.Fatal(err)
	}
	if st.Records != 4 || st.Rewritten != 2 || st.Unparseable != 1 {
		t.Fatalf("stats %+v", st)
	}
	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	if len(lines) != 5 {
		t.Fatalf("got %d lines:\n%s", len(lines), out.String())
	}
	checks := []struct {
		line int
		want []string
	}{
		{0, []string{`"cwd":"/home/bob/p"`, `"/home/bob/q"`, `1756289730123`, `0.1`, `1e21`, `true`, `null`, `12345678901234567890`, `"unknownField"`}},
		{1, []string{`this line is not json`}},
		{2, []string{`"/home/bob/p/main.go":{"version":1}`, `"<b>&</b>"`}}, // keys rewritten; HTML not escaped
		{4, []string{`{"nothing":"to rewrite"}`}},
	}
	for _, c := range checks {
		for _, w := range c.want {
			if !strings.Contains(lines[c.line], w) {
				t.Errorf("line %d = %s\n  missing %s", c.line, lines[c.line], w)
			}
		}
	}
	if lines[3] != "" {
		t.Errorf("blank line must stay blank: %q", lines[3])
	}
	if lines[1] != "this line is not json" {
		t.Errorf("unparseable line must be verbatim: %q", lines[1])
	}
	// The whole output is the input with the path prefix replaced and
	// nothing else touched.
	if want := strings.ReplaceAll(in, "/home/alice", "/home/bob"); out.String() != want {
		t.Errorf("got\n%swant\n%s", out.String(), want)
	}
}

// A final line without a terminator is not given one: the output must be a
// faithful copy of the input apart from the rewritten strings, so that a
// file in which nothing is rewritten keeps its size and hash.
func TestRewriteJSONLLastLineWithoutNewline(t *testing.T) {
	m := NewPathMap(Mapping{"/home/alice", "/home/bob"})
	var out bytes.Buffer
	st, err := RewriteJSONL(strings.NewReader(`{"a":"/home/alice"}`), &out, m)
	if err != nil || st.Records != 1 || st.Rewritten != 1 || out.String() != `{"a":"/home/bob"}` {
		t.Fatalf("%q %+v %v", out.String(), st, err)
	}
	out.Reset()
	in := "{\"a\":1}\n{\"b\":\"/elsewhere\"}"
	st, err = RewriteJSONL(strings.NewReader(in), &out, m)
	if err != nil || st.Records != 2 || st.Rewritten != 0 || out.String() != in {
		t.Fatalf("%q %+v %v", out.String(), st, err)
	}
}

func TestRewriteJSON(t *testing.T) {
	in := `{"projects":{"/home/alice/p":{"allowedTools":["Bash(ls /home/alice/p)"]}},"numStartups":12,"keep":"<x>"}`
	var out bytes.Buffer
	st, err := RewriteJSON(strings.NewReader(in), &out, NewPathMap(Mapping{"/home/alice", "/home/bob"}))
	if err != nil || st.Records != 1 || st.Rewritten != 1 {
		t.Fatalf("%+v %v", st, err)
	}
	// The document keeps its own (here compact) formatting and key order;
	// only the two string literals holding a path differ.
	want := `{"projects":{"/home/bob/p":{"allowedTools":["Bash(ls /home/bob/p)"]}},"numStartups":12,"keep":"<x>"}`
	if out.String() != want {
		t.Errorf("got  %s\nwant %s", out.String(), want)
	}
	if _, err := RewriteJSON(strings.NewReader("{broken"), &out, NewPathMap()); err == nil {
		t.Fatal("broken document must be an error")
	}
}

var aliceToBob = NewPathMap(Mapping{"/home/alice", "/home/bob"})

// rewriteLine runs one record through RewriteJSONL and returns the output
// without the line terminator.
func rewriteLine(t *testing.T, in string, m PathMap) (string, RewriteStats) {
	t.Helper()
	var out bytes.Buffer
	st, err := RewriteJSONL(strings.NewReader(in+"\n"), &out, m)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(out.String(), "\n") {
		t.Fatalf("output line lost its terminator: %q", out.String())
	}
	return strings.TrimSuffix(out.String(), "\n"), st
}

// The record's keys stay in the order the source wrote them when one of its
// values is rewritten; decode/re-encode used to sort them.
func TestRewriteKeepsKeyOrder(t *testing.T) {
	got, st := rewriteLine(t, `{"type":"user","cwd":"/home/alice/p","sessionId":"x","a":1}`, aliceToBob)
	want := `{"type":"user","cwd":"/home/bob/p","sessionId":"x","a":1}`
	if got != want || st.Rewritten != 1 {
		t.Errorf("got  %s\nwant %s\nstats %+v", got, want, st)
	}
}

// A record in which no string changes is copied byte for byte, however
// unusual (but valid) its formatting: nothing is normalised.
func TestRewriteUnchangedRecordIsByteIdentical(t *testing.T) {
	for _, in := range []string{
		`{"z": 1, "a" : "x",  "m":[ 1 , 2 ]}`,                                          // spaces, unsorted keys
		`{"s":"caf\u00e9 \u2028 \ud83d\ude00","t":"a\/b","u":"\u002fhome\u002fother"}`, // escapes a re-encode would change
		`{"n":[1.0,1e3,1E+3,-0.0,0.10,12345678901234567890123,1.7976931348623157e309]}`,
		`{"html":"<b>&amp;</b>","q":"say \"hi\" \\ there","tab":"a\tb"}`,
		`{"path":"/home/alicette/p","other":"x/home/alice","rel":"home/alice"}`, // near misses of the map
		`  {"lead":"and trail"}  `,
		`{"dup":1,"dup":2}`,
		`"/elsewhere"`,
		`[]`,
		`null`,
	} {
		got, st := rewriteLine(t, in, aliceToBob)
		if got != in {
			t.Errorf("changed an untouched record:\n got  %s\n want %s", got, in)
		}
		if st.Records != 1 || st.Rewritten != 0 || st.Unparseable != 0 {
			t.Errorf("%s: stats %+v", in, st)
		}
	}
}

// Object keys are string literals too (file-history snapshots key on
// absolute paths); the value beside a rewritten key is left alone.
func TestRewriteKey(t *testing.T) {
	got, st := rewriteLine(t, `{"b":{"/home/alice/p/main.go": {"version": 1.0}}, "a":"x"}`, aliceToBob)
	want := `{"b":{"/home/bob/p/main.go": {"version": 1.0}}, "a":"x"}`
	if got != want || st.Rewritten != 1 {
		t.Errorf("got  %s\nwant %s\nstats %+v", got, want, st)
	}
}

// Two keys that rewrite to the same key both remain, in place: the rewrite
// never drops data. A reader that takes the last duplicate sees the later.
func TestRewriteCollidingKeysBothRemain(t *testing.T) {
	m := NewPathMap(Mapping{"/home/alice", "/home/bob"}, Mapping{"/srv/alice", "/home/bob"})
	got, _ := rewriteLine(t, `{"/home/alice/f":1,"/srv/alice/f":2}`, m)
	if want := `{"/home/bob/f":1,"/home/bob/f":2}`; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	var v map[string]int
	if err := json.Unmarshal([]byte(got), &v); err != nil || v["/home/bob/f"] != 2 {
		t.Errorf("decoded %v %v, want the later duplicate", v, err)
	}
}

// A path inside a string full of escaped quotes and backslashes: the escape
// scanning must find the true end of the literal, and the re-encoded
// literal must decode to exactly PathMap.Apply of the original value.
func TestRewriteStringWithEscapes(t *testing.T) {
	in := `{"cmd":"grep \"a\\\\b\" \"/home/alice/p/x.go\" C:\\dir\\ <&> \\","next":"\\\"","p":"\/home\/alice\/q","u":"\u002fhome\u002falice"}`
	got, st := rewriteLine(t, in, aliceToBob)
	want := `{"cmd":"grep \"a\\\\b\" \"/home/bob/p/x.go\" C:\\dir\\ <&> \\","next":"\\\"","p":"/home/bob/q","u":"/home/bob"}`
	if got != want || st.Rewritten != 1 {
		t.Errorf("got  %s\nwant %s\nstats %+v", got, want, st)
	}
	var v map[string]string
	if err := json.Unmarshal([]byte(got), &v); err != nil {
		t.Fatal(err)
	}
	if want := `grep "a\\b" "/home/bob/p/x.go" C:\dir\ <&> \`; v["cmd"] != want {
		t.Errorf("cmd decodes to %q, want %q", v["cmd"], want)
	}
}

func TestRewriteNested(t *testing.T) {
	in := `{"a":[["/home/alice/1",{"k":["/home/alice/2", 3, null, {"/home/alice/3":[true,"/home/alice"]}]}], "keep"], "z":{"y":{"x":"cd /home/alice/p && ls"}}}`
	got, st := rewriteLine(t, in, aliceToBob)
	want := `{"a":[["/home/bob/1",{"k":["/home/bob/2", 3, null, {"/home/bob/3":[true,"/home/bob"]}]}], "keep"], "z":{"y":{"x":"cd /home/bob/p && ls"}}}`
	if got != want || st.Rewritten != 1 {
		t.Errorf("got  %s\nwant %s\nstats %+v", got, want, st)
	}
}

// Lines that are not exactly one JSON value are copied verbatim — even when
// they contain something that looks like a rewritable string.
func TestRewriteUnparseableLinePassesThrough(t *testing.T) {
	in := strings.Join([]string{
		`not json "/home/alice/p"`,
		`{"cwd":"/home/alice/p"`,
		`{"cwd":"/home/alice/p"}}`,
		`{"cwd":"/home/alice/p"} {"cwd":"/home/alice/q"}`,
		`{"cwd":"/home/alice/p"}`,
	}, "\n") + "\n"
	var out bytes.Buffer
	st, err := RewriteJSONL(strings.NewReader(in), &out, aliceToBob)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(in, `{"cwd":"/home/alice/p"}`+"\n", `{"cwd":"/home/bob/p"}`+"\n", 1)
	if out.String() != want {
		t.Errorf("got\n%swant\n%s", out.String(), want)
	}
	if st.Records != 5 || st.Unparseable != 4 || st.Rewritten != 1 {
		t.Errorf("stats %+v", st)
	}
}

// The property the fix exists for: a file in which the (non-empty) path map
// matches nothing comes out byte-identical — blank and whitespace-only
// lines, CRLF terminators, an unparseable line and an unterminated last
// line included.
func TestRewriteJSONLWholeFileByteIdentityWhenNothingMatches(t *testing.T) {
	m := NewPathMap(Mapping{"/home/nobody", "/home/bob"})
	body := "{\"type\":\"user\",\"cwd\":\"/home/alice/p\",\"n\":1.50}\n" +
		"\n" +
		"  \t\n" +
		"{ \"b\" : \"caf\\u00e9\", \"a\" : \"x\\/y\" }\r\n" +
		"this line is not json\n" +
		"{\"k\":{\"/home/alice/p/main.go\":{\"version\":12345678901234567890}}}\n"
	for _, in := range []string{body, body + `{"last":"no newline"}`, ""} {
		var out bytes.Buffer
		st, err := RewriteJSONL(strings.NewReader(in), &out, m)
		if err != nil {
			t.Fatal(err)
		}
		if out.String() != in {
			t.Errorf("output differs from input:\n got  %q\n want %q", out.String(), in)
		}
		if st.Rewritten != 0 {
			t.Errorf("stats %+v", st)
		}
	}
}

// CRLF terminators and blank lines keep their exact bytes around a record
// that IS rewritten.
func TestRewriteJSONLKeepsTerminators(t *testing.T) {
	in := "{\"a\":\"/home/alice\"}\r\n\r\n{\"b\":\"/home/alice\"}\n \n{\"c\":\"/home/alice\"}"
	want := "{\"a\":\"/home/bob\"}\r\n\r\n{\"b\":\"/home/bob\"}\n \n{\"c\":\"/home/bob\"}"
	var out bytes.Buffer
	st, err := RewriteJSONL(strings.NewReader(in), &out, aliceToBob)
	if err != nil || out.String() != want || st.Records != 3 || st.Rewritten != 3 {
		t.Fatalf("%q %+v %v", out.String(), st, err)
	}
}

// A .json document keeps its own formatting: unchanged, it is byte
// identical (no re-indentation, no newline added or removed); changed, it
// differs only in the rewritten literals.
func TestRewriteJSONKeepsFormatting(t *testing.T) {
	for _, in := range []string{
		`{"z":1,"a":"/elsewhere/p"}`,
		"{\n\t\"z\": 1.0,\n\t\"a\": [ \"x\\/y\" ]\n}\n",
		"  [1, 2,\n 3]\n\n",
	} {
		var out bytes.Buffer
		st, err := RewriteJSON(strings.NewReader(in), &out, aliceToBob)
		if err != nil || out.String() != in || st.Records != 1 || st.Rewritten != 0 {
			t.Errorf("unchanged document: %q -> %q %+v %v", in, out.String(), st, err)
		}
	}
	in := "{\n    \"todos\": [\n        {\"path\": \"/home/alice/work/x\", \"n\": 1e3}\n    ],\n    \"a\": true\n}"
	want := strings.Replace(in, "/home/alice", "/home/bob", 1)
	var out bytes.Buffer
	st, err := RewriteJSON(strings.NewReader(in), &out, aliceToBob)
	if err != nil || out.String() != want || st.Rewritten != 1 {
		t.Errorf("changed document:\n got  %q\n want %q\n %+v %v", out.String(), want, st, err)
	}
	// Not one JSON document: an error and no output. That includes junk
	// starting with "}" or "]" after a complete value, which the
	// decode/re-encode implementation silently dropped.
	for _, bad := range []string{"", "  ", `{"a":1} x`, `{"a":"/home/alice"}{}`, `{"a":"/home/alice"}}`, `["/home/alice"]]`, `{"a":"/a"}} garbage`} {
		out.Reset()
		if _, err := RewriteJSON(strings.NewReader(bad), &out, aliceToBob); err == nil || out.Len() != 0 {
			t.Errorf("%q: err=%v out=%q, want an error and no output", bad, err, out.String())
		}
	}
}

// Strings that are not clean UTF-8 — a raw invalid byte, or a lone
// surrogate escape. Untouched, they keep their exact bytes (decode and
// re-encode would have turned both into U+FFFD); inside a string that IS
// rewritten they are coerced as before, and the result still decodes to
// what the reference implementation gives.
func TestRewriteInvalidUTF8AndLoneSurrogate(t *testing.T) {
	rawFF := string([]byte{0xff})
	loneSurrogate := `\` + `ud800` // the six bytes of a JSON escape, never a decoded rune

	untouched := `{"a":"x` + rawFF + ` /elsewhere/p","b":"` + loneSurrogate + ` /elsewhere/q","c":"` + rawFF + loneSurrogate + `"}`
	got, st := rewriteLine(t, untouched, aliceToBob)
	if got != untouched || st.Rewritten != 0 || st.Unparseable != 0 {
		t.Errorf("untouched strings changed:\n got  %q\n want %q\n stats %+v", got, untouched, st)
	}

	keep := `"keep":"` + rawFF + ` ` + loneSurrogate + ` /elsewhere"`
	in := `{"z":"` + rawFF + ` /home/alice/p",` + keep + `,"a":"` + loneSurrogate + ` /home/alice/q"}`
	got, st = rewriteLine(t, in, aliceToBob)
	if st.Rewritten != 1 || st.Unparseable != 0 {
		t.Errorf("stats %+v", st)
	}
	if !strings.Contains(got, keep) {
		t.Errorf("the untouched string beside the rewritten ones lost its bytes:\n got %q", got)
	}
	if !strings.HasPrefix(got, `{"z":"`) || !strings.Contains(got, `,"a":"`) || !strings.HasSuffix(got, ` /home/bob/q"}`) {
		t.Errorf("structure or key order changed: %q", got)
	}
	gotV, err := decodeOne([]byte(got))
	if err != nil {
		t.Fatalf("output is not JSON: %v: %q", err, got)
	}
	inV, err := decodeOne([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if want := referenceRewrite(inV, aliceToBob); !reflect.DeepEqual(gotV, want) {
		t.Errorf("decoded output differs from the reference:\n got  %#v\n want %#v", gotV, want)
	}
	replacement := string(rune(0xFFFD)) // what a decoder makes of either
	if v := gotV.(map[string]any); v["z"] != replacement+" /home/bob/p" || v["a"] != replacement+" /home/bob/q" {
		t.Errorf("rewritten strings decode to %q and %q", v["z"], v["a"])
	}
}

// A record far longer than the 1 MiB read buffer is still one record: it
// is rewritten at both ends and everything between is copied through.
func TestRewriteJSONLLineLongerThanReadBuffer(t *testing.T) {
	filler := strings.Repeat(`{"k":"0123456789 abcdefghij","n":[1.0,2e3]},`, 80_000) // ~3.4 MiB
	long := `{"first":"/home/alice/a","items":[` + filler + `{"k":"/home/alice/b"}],"last":"/home/alice/c"}`
	if len(long) < 3<<20 {
		t.Fatalf("fixture is only %d bytes", len(long))
	}
	in := `{"before":"/home/alice"}` + "\n" + long + "\n" + `{"after":"/home/alice"}` + "\n"
	var out bytes.Buffer
	st, err := RewriteJSONL(strings.NewReader(in), &out, aliceToBob)
	if err != nil {
		t.Fatal(err)
	}
	if st.Records != 3 || st.Rewritten != 3 || st.Unparseable != 0 {
		t.Errorf("stats %+v", st)
	}
	if want := strings.ReplaceAll(in, "/home/alice", "/home/bob"); out.String() != want {
		t.Errorf("long line was not rewritten faithfully (got %d bytes, want %d)", out.Len(), len(want))
	}
	// And untouched, it is byte-identical.
	out.Reset()
	if _, err := RewriteJSONL(strings.NewReader(in), &out, NewPathMap(Mapping{"/home/nobody", "/home/bob"})); err != nil || out.String() != in {
		t.Errorf("unmatched long line is not byte-identical (err %v)", err)
	}
}

// Deep nesting needs no recursion here: strings at every depth are found.
func TestRewriteDeepNesting(t *testing.T) {
	const depth = 5000 // encoding/json itself refuses beyond 10000
	var b strings.Builder
	for i := 0; i < depth; i++ {
		if i%2 == 0 {
			b.WriteString(`["/home/alice/a",`)
		} else {
			b.WriteString(`{"/home/alice/k":`)
		}
	}
	b.WriteString(`"/home/alice/innermost"`)
	for i := depth - 1; i >= 0; i-- {
		if i%2 == 0 {
			b.WriteString(`]`)
		} else {
			b.WriteString(`}`)
		}
	}
	in := b.String()
	got, st := rewriteLine(t, in, aliceToBob)
	if st.Rewritten != 1 || st.Unparseable != 0 {
		t.Fatalf("stats %+v", st)
	}
	if want := strings.ReplaceAll(in, "/home/alice", "/home/bob"); got != want {
		t.Errorf("deeply nested record was not rewritten faithfully")
	}
}

// endlessLines yields the same JSONL record until limit bytes are served,
// counting what was actually read from it.
type endlessLines struct {
	line        []byte
	off         int
	read, limit int
}

func (e *endlessLines) Read(p []byte) (int, error) {
	if e.read >= e.limit {
		return 0, io.EOF
	}
	n := 0
	for n < len(p) {
		c := copy(p[n:], e.line[e.off:])
		n += c
		e.off = (e.off + c) % len(e.line)
	}
	e.read += n
	return n, nil
}

type brokenPipe struct{ writes int }

func (b *brokenPipe) Write(p []byte) (int, error) {
	b.writes++
	return 0, io.ErrClosedPipe
}

// When the receiver goes away, RewriteJSONL stops at the first failed
// write instead of reading (and rewriting) the rest of the input first.
func TestRewriteJSONLStopsAtFirstWriteError(t *testing.T) {
	src := &endlessLines{line: []byte(`{"cwd":"/home/alice/p","text":"0123456789"}` + "\n"), limit: 256 << 20}
	dst := &brokenPipe{}
	_, err := RewriteJSONL(src, dst, aliceToBob)
	if !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("err = %v, want the write error", err)
	}
	// One output buffer (1 MiB) fills before the first real write; allow
	// generous read-ahead on top, but nothing like the whole input.
	if src.read > 8<<20 {
		t.Errorf("read %d bytes of input after the writer failed; want it to stop at once", src.read)
	}
	if dst.writes != 1 {
		t.Errorf("writer was called %d times, want 1", dst.writes)
	}
}

// referenceRewrite is the previous implementation's value walk: apply the
// path map to every string of a decoded JSON value, keys and values alike.
// The token-level rewrite must be semantically identical to it.
func referenceRewrite(v any, m PathMap) any {
	switch x := v.(type) {
	case string:
		return m.Apply(x)
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[m.Apply(k)] = referenceRewrite(val, m)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = referenceRewrite(val, m)
		}
		return out
	default:
		return v
	}
}

// For varied records, decoding the token-level output gives exactly what
// decoding the input and applying the path map to every string gives — the
// result of the old decode/rewrite/re-encode implementation.
func TestRewriteMatchesDecodedReference(t *testing.T) {
	m := NewPathMap(Mapping{"/home/alice", "/home/bob"}, Mapping{"/home/alice/deep/er", "/srv/x"})
	records := []string{
		`{"type":"user","cwd":"/home/alice/p","unknownField":{"deep":["/home/alice/q",1756289730123,0.1,1e21,true,null]},"n":12345678901234567890}`,
		`{"snapshot":{"trackedFileBackups":{"/home/alice/p/main.go":{"version":1,"backupFileName":"abc@v1"}}},"html":"<b>&</b>"}`,
		`{"message":{"content":[{"type":"tool_use","input":{"command":"cd /home/alice/deep/er && cat \"/home/alice/a b.txt\" > /home/alice.bak; echo '/home/alice'"}}]}}`,
		`{"text":"see (/home/alice/p), [/home/alice/q], </home/alice>, path=/home/alice/deep/er/f:12, /home/alicette, x/home/alice"}`,
		`{"esc":"line1\n/home/alice/p\tend \"/home/alice\" \\/home/alice\\ \u00e9\u2028 \ud83d\ude00 \/home\/alice\/s \u002fhome\u002falice"}`,
		`{ "spaced" : [ "/home/alice" , { "k" : "/home/alice/deep/er" } ] , "num" : -1.50E-3 }`,
		`{"/home/alice":"/home/alice","/home/alice/deep/er/x":{"/home/alice/y":["/home/alice/"]}}`,
		`{"empty":"","slash":"/","obj":{},"arr":[],"t":true,"f":false,"z":null,"unicode":"/home/alice/héllo/日本"}`,
		`["/home/alice/top-level-array", ["/home/alice"], 7]`,
		`"/home/alice/bare string"`,
		`{"nothing":"to rewrite","n":[1,2,3]}`,
		`12345`,
	}
	for _, in := range records {
		got, _ := rewriteLine(t, in, m)
		gotV, err := decodeOne([]byte(got))
		if err != nil {
			t.Errorf("output is not JSON: %v\n in  %s\n out %s", err, in, got)
			continue
		}
		inV, err := decodeOne([]byte(in))
		if err != nil {
			t.Fatalf("test record is not JSON: %v: %s", err, in)
		}
		if want := referenceRewrite(inV, m); !reflect.DeepEqual(gotV, want) {
			t.Errorf("decoded output differs from the reference:\n in   %s\n out  %s\n got  %#v\n want %#v", in, got, gotV, want)
		}
		// The same record as a .json document.
		var out bytes.Buffer
		if _, err := RewriteJSON(strings.NewReader(in), &out, m); err != nil || out.String() != got {
			t.Errorf("RewriteJSON disagrees with RewriteJSONL: %q vs %q (%v)", out.String(), got, err)
		}
	}
}
