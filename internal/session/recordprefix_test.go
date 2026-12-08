package session

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsRecordPrefix(t *testing.T) {
	dir := t.TempDir()
	const (
		r1 = `{"type":"user","cwd":"/home/alice/p"}`
		r2 = `{"type":"assistant","n":1.5}`
		r3 = `{"type":"user","cwd":"/home/alice/q"}`
	)
	base := filepath.Join(dir, "base")
	mustWrite(t, base, r1+"\n"+r2+"\n")

	identical := filepath.Join(dir, "identical")
	mustWrite(t, identical, r1+"\n"+r2+"\n")

	extraTrailing := filepath.Join(dir, "extra-trailing")
	mustWrite(t, extraTrailing, r1+"\n"+r2+"\n"+r3+"\n")

	reencoded := filepath.Join(dir, "reencoded")
	mustWrite(t, reencoded, `{ "cwd": "/home/alice/p",   "type": "user" }`+"\n"+r2+"\n")

	diverged := filepath.Join(dir, "diverged")
	mustWrite(t, diverged, r1+"\n"+`{"type":"assistant","n":1.6}`+"\n")

	shorter := filepath.Join(dir, "shorter")
	mustWrite(t, shorter, r1+"\n")

	unparseableSame := filepath.Join(dir, "unparseable-same")
	mustWrite(t, unparseableSame, "not json at all\n"+r2+"\n")

	unparseableExisting := filepath.Join(dir, "unparseable-existing")
	mustWrite(t, unparseableExisting, "not json at all\n"+r2+"\n")

	unparseableDiff := filepath.Join(dir, "unparseable-diff")
	mustWrite(t, unparseableDiff, "different unparseable text\n"+r2+"\n")

	empty := filepath.Join(dir, "empty")
	mustWrite(t, empty, "")

	for _, tc := range []struct {
		name, existing, incoming string
		want                     bool
	}{
		{"identical", base, identical, true},
		{"identical to itself", base, base, true},
		{"incoming has extra trailing records", base, extraTrailing, true},
		{"re-encoded with different key order/whitespace", base, reencoded, true},
		{"a diverged record", base, diverged, false},
		{"existing longer than incoming", base, shorter, false},
		{"empty existing is always a prefix", empty, base, true},
		{"unparseable line falls back to exact byte comparison: equal", unparseableExisting, unparseableSame, true},
		{"unparseable line falls back to exact byte comparison: differs", unparseableExisting, unparseableDiff, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := IsRecordPrefix(tc.existing, tc.incoming)
			if err != nil {
				t.Fatalf("IsRecordPrefix: %v", err)
			}
			if got != tc.want {
				t.Errorf("IsRecordPrefix(%s, %s) = %v, want %v", filepath.Base(tc.existing), filepath.Base(tc.incoming), got, tc.want)
			}
		})
	}

	if _, err := IsRecordPrefix(base, filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing incoming must be an error")
	}
	if _, err := IsRecordPrefix(filepath.Join(dir, "missing"), base); err == nil {
		t.Fatal("missing existing must be an error")
	}
}

func TestIsSameJSON(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		mustWrite(t, p, content)
		return p
	}
	base := write("base", `{"path":"/home/bob/x","n":1.50,"l":[1,2]}`)
	for _, tc := range []struct {
		name, content string
		want          bool
	}{
		{"identical", `{"path":"/home/bob/x","n":1.50,"l":[1,2]}`, true},
		{"re-indented with sorted keys", "{\n  \"l\": [\n    1,\n    2\n  ],\n  \"n\": 1.50,\n  \"path\": \"/home/bob/x\"\n}\n", true},
		{"a different value", `{"path":"/home/bob/y","n":1.50,"l":[1,2]}`, false},
		{"a different number spelling", `{"path":"/home/bob/x","n":1.5,"l":[1,2]}`, false},
		{"array order matters", `{"path":"/home/bob/x","n":1.50,"l":[2,1]}`, false},
		{"not JSON", `{"path":`, false},
		{"empty", ``, false},
		// Junk after the value must not be read as the clean document, on
		// either side: "}" and "]" are where a lax check lets it through.
		{"trailing } junk", `{"path":"/home/bob/x","n":1.50,"l":[1,2]}} garbage`, false},
		{"trailing ] junk", `{"path":"/home/bob/x","n":1.50,"l":[1,2]}]`, false},
		{"trailing value", `{"path":"/home/bob/x","n":1.50,"l":[1,2]} {}`, false},
		{"trailing whitespace only", `{"path":"/home/bob/x","n":1.50,"l":[1,2]}` + " \n\t", true},
	} {
		other := write("other", tc.content)
		got, err := IsSameJSON(other, base)
		if err != nil || got != tc.want {
			t.Errorf("%s (existing side): IsSameJSON = %v, %v; want %v", tc.name, got, err, tc.want)
		}
		got, err = IsSameJSON(base, other)
		if err != nil || got != tc.want {
			t.Errorf("%s (incoming side): IsSameJSON = %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}
	// The same junk on BOTH sides is still two files that do not parse.
	arr := write("arr", `[1,2]`)
	for _, junk := range []string{`[1,2]]`, `[1,2]}`} {
		if got, err := IsSameJSON(write("junk-a", junk), write("junk-b", junk)); err != nil || got {
			t.Errorf("%s on both sides: IsSameJSON = %v, %v; want false", junk, got, err)
		}
		if got, err := IsSameJSON(write("junk-a", junk), arr); err != nil || got {
			t.Errorf("%s against [1,2]: IsSameJSON = %v, %v; want false", junk, got, err)
		}
	}
	// Duplicate keys are invisible (the last one wins on decode): accepted.
	if got, err := IsSameJSON(write("dup", `{"a":1,"a":2}`), write("nodup", `{"a":2}`)); err != nil || !got {
		t.Errorf("duplicate keys: IsSameJSON = %v, %v; want true", got, err)
	}
	if _, err := IsSameJSON(filepath.Join(dir, "missing"), base); err == nil {
		t.Error("a missing existing file must be an error")
	}
	if _, err := IsSameJSON(base, filepath.Join(dir, "missing")); err == nil {
		t.Error("a missing incoming file must be an error")
	}
}

// TestIsRecordPrefixOfCopyWrittenByReencodingRewrite covers the transition
// from the decode/re-encode rewrite to the token-level one. A destination
// may still hold a transcript an earlier teleport wrote with the old
// implementation: every record re-encoded compactly with sorted keys,
// normalised escapes and a newline after the last line. The incoming copy
// is now the source's own bytes (original key order, spacing and escapes,
// possibly no final newline) with only the paths replaced, plus the records
// added since. It must still be recognised as a fast-forward of the old
// copy — and a genuinely different record must still be refused.
func TestIsRecordPrefixOfCopyWrittenByReencodingRewrite(t *testing.T) {
	m := NewPathMap(Mapping{"/home/alice", "/home/bob"})
	source := []string{
		`{"type":"user","cwd":"/home/alice/p","sessionId":"s","n":1.50,"big":12345678901234567890}`,
		`{ "type" : "assistant", "message" : {"content":[{"text":"caf\u00e9 <b> \/home\/alice\/q"}]}, "a" : 1e3 }`,
		`this line is not json`,
		`{"snapshot":{"trackedFileBackups":{"/home/alice/p/main.go":{"version":1}}},"isSnapshotUpdate":false}`,
	}
	// What the old implementation left on the destination.
	var old bytes.Buffer
	for _, line := range source {
		v, err := decodeOne([]byte(line))
		if err != nil {
			old.WriteString(line + "\n")
			continue
		}
		enc := json.NewEncoder(&old)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(referenceRewrite(v, m)); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(old.String(), `{"big":12345678901234567890,"cwd":"/home/bob/p","n":1.50,"sessionId":"s","type":"user"}`) {
		t.Fatalf("the simulated old copy is not key-sorted:\n%s", old.String())
	}
	// What the token-level rewrite sends now: the same records and two more,
	// the last one unterminated.
	grown := strings.Join(append(append([]string{}, source...),
		`{"type":"user","cwd":"/home/alice/p","text":"more"}`,
		`{"type":"assistant","z":1,"a":2}`), "\n")
	var incoming bytes.Buffer
	if _, err := RewriteJSONL(strings.NewReader(grown), &incoming, m); err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(incoming.String(), old.String()) {
		t.Fatal("the incoming copy is a plain byte prefix match; the test would prove nothing")
	}

	dir := t.TempDir()
	oldPath, inPath := filepath.Join(dir, "old.jsonl"), filepath.Join(dir, "incoming.jsonl")
	mustWrite(t, oldPath, old.String())
	mustWrite(t, inPath, incoming.String())
	if ok, err := IsRecordPrefix(oldPath, inPath); err != nil || !ok {
		t.Errorf("old re-encoded copy must be a record prefix of the verbatim incoming copy: %v %v", ok, err)
	}

	// Same shape, but the destination's second record really differs.
	divergedPath := filepath.Join(dir, "diverged.jsonl")
	mustWrite(t, divergedPath, strings.Replace(old.String(), `"a":1e3`, `"a":1e4`, 1))
	if ok, err := IsRecordPrefix(divergedPath, inPath); err != nil || ok {
		t.Errorf("a diverged record must not be a prefix: %v %v", ok, err)
	}
}
