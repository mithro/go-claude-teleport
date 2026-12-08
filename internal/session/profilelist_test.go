package session

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// listed makes a ProfileSource holding what `claude-profile list --json`
// would have said: pairs of name and directory, in its order.
func listed(home string, nameDir ...string) *ProfileSource {
	l := ProfileListing{FromTool: true, Tool: "/fake/claude-profile"}
	for i := 0; i+1 < len(nameDir); i += 2 {
		dir := filepath.Clean(nameDir[i+1])
		l.Profiles = append(l.Profiles, Profile{Name: nameDir[i], Dir: dir, Default: nameDir[i] == DefaultProfile && dir == DefaultConfigDir(home)})
	}
	return NewProfileSource(func() ProfileListing { return l })
}

func names(ps []Profile) string {
	var out []string
	for _, p := range ps {
		out = append(out, p.Name+"="+p.Dir)
	}
	return strings.Join(out, " ")
}

// The document is claude-profile's `list --json` (its README, "For other
// tools"): only "profiles", and of each only name and dir, are read.
func TestParseProfileList(t *testing.T) {
	doc := `{
	  "accounts": ["me@example.com"],
	  "account_details": [{"email": "me@example.com", "color": {"light": "#000"}, "color_source": "config"}],
	  "profiles": [
	    {"name": "default", "dir": "/home/a/.claude", "default": true, "reserved": true, "account": "", "logged_in": false, "chromes": []},
	    {"name": "far", "dir": "/srv/claude/far/", "default": false, "reserved": false, "account": "me@example.com", "logged_in": true, "chromes": [], "note": "x"},
	    {"name": "me@example.com", "dir": "/home/a/.claude-me@example.com", "default": false, "reserved": false, "account": "", "logged_in": false, "chromes": []},
	    {"name": "rel", "dir": "some/dir"},
	    {"name": "", "dir": "/nameless"},
	    {"name": "far", "dir": "/a/second/far"},
	    {"name": "a_key_from_the_future", "dir": "/x", "schema": 9}
	  ],
	  "configs": [{"name": "default", "from": "default"}],
	  "chromes": []
	}`
	got, skipped, err := ParseProfileList([]byte(doc), "/home/a")
	if err != nil {
		t.Fatal(err)
	}
	want := []Profile{
		{Name: "default", Dir: "/home/a/.claude", Default: true, Reserved: true},
		{Name: "far", Dir: "/srv/claude/far"},
		{Name: "me@example.com", Dir: "/home/a/.claude-me@example.com"},
		{Name: "a_key_from_the_future", Dir: "/x"},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("(-want +got):\n%s", diff)
	}
	if len(skipped) != 2 || !strings.Contains(skipped[0], "rel") || !strings.Contains(skipped[1], "without a name") {
		t.Errorf("skipped = %q", skipped)
	}
	if w := SkippedWarning("/usr/bin/claude-profile", skipped); !strings.Contains(w, "rel") || strings.Contains(w, "\n") {
		t.Errorf("warning = %q", w)
	}
	if SkippedWarning("x", nil) != "" {
		t.Error("nothing skipped is no warning")
	}
	// Names and directories come from a configuration file and go to a
	// terminal: nothing in them may reach it raw.
	_, skipped, err = ParseProfileList([]byte(`{"profiles": [{"name": "evil\u001b[31m\nname", "dir": "rel\u0007\u001b]0;t\u0007"}, {"name": "", "dir": "/x\ny"}]}`), "/home/a")
	if err != nil || len(skipped) != 2 {
		t.Fatalf("skipped %q, %v", skipped, err)
	}
	if w := SkippedWarning("tool", skipped); strings.ContainsAny(w, "\x1b\x07\n") || !strings.Contains(w, `\x1b[31m\nname`) {
		t.Errorf("control characters must be escaped: %q", w)
	}
	if p := Printable(strings.Repeat("é", 300)); len(p) > 210 {
		t.Errorf("Printable must bound its length: %d bytes", len(p))
	}

	// No profiles at all is an answer.
	if got, _, err := ParseProfileList([]byte(`{"profiles": []}`), "/home/a"); err != nil || len(got) != 0 {
		t.Errorf("empty list: %v %v", got, err)
	}
}

func TestParseProfileListRefusesWhatIsNotTheDocument(t *testing.T) {
	for name, doc := range map[string]string{
		"empty":             ``,
		"text":              "default  /home/a/.claude\nwork  /home/a/.claude-work\n",
		"truncated":         `{"profiles": [{"name": "work", "dir": "/home/a/.claude-work"}`,
		"a list":            `[{"name": "work", "dir": "/x"}]`,
		"no profiles key":   `{"accounts": []}`,
		"profiles null":     `{"profiles": null}`,
		"profiles a string": `{"profiles": "work"}`,
		"dir a number":      `{"profiles": [{"name": "work", "dir": 1}]}`,
		"trailing text":     `{"profiles": []} and more`,
	} {
		if got, _, err := ParseProfileList([]byte(doc), "/home/a"); err == nil {
			t.Errorf("%s: accepted as %v", name, got)
		}
	}
}

func TestProfileSourceAsksOnce(t *testing.T) {
	calls := 0
	src := NewProfileSource(func() ProfileListing {
		calls++
		return ProfileListing{FromTool: true, Profiles: []Profile{{Name: "far", Dir: "/srv/far"}}}
	})
	home, base := profileHome(t)
	_ = home
	base.Profiles = src
	if calls != 0 {
		t.Fatal("asked before anything needed the list")
	}
	base.AllProfiles()
	base.WithConfigDir("/srv/far").AllPaths()
	base.KnownConfigDir("/srv/far")
	if _, err := LocateSession(base, profSID); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Errorf("asked %d times, want once", calls)
	}
	var none *ProfileSource
	if l := none.Listing(); l.FromTool || l.Warning != "" {
		t.Errorf("a nil source is no listing: %+v", l)
	}
}

// profileToolHome is a home with ~/.claude and the used directories
// ~/.claude-work and ~/.claude-old, plus a config dir outside the naming
// pattern. Its claude-profile lists default, far (the outside one) and
// work, and not old: what extra_profiles {"far": …} and ignore_profiles
// ["old"] make it say.
func profileToolHome(t *testing.T) (home string, base Paths, far, old string) {
	t.Helper()
	home, base = profileHome(t, "work", "old")
	far = filepath.Join(home, "elsewhere", "far")
	old = filepath.Join(home, ".claude-old")
	mustWrite(t, filepath.Join(far, ".claude.json"), "{}")
	base.Profiles = listed(home, "default", filepath.Join(home, ".claude"), "far", far, "work", filepath.Join(home, ".claude-work"))
	return home, base, far, old
}

func TestAllProfilesIsWhatClaudeProfileLists(t *testing.T) {
	home, base, far, old := profileToolHome(t)
	if got, want := names(base.AllProfiles()), "default="+filepath.Join(home, ".claude")+" far="+far+" work="+filepath.Join(home, ".claude-work"); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	for _, p := range base.AllProfiles() {
		if p.Real != realDir(p.Dir) || p.Default != (p.Name == "default") {
			t.Errorf("profile %+v: Real or Default wrong", p)
		}
	}
	// Rooted at the extra profile: it is first, under claude-profile's
	// name for it, with the layout of a Claude started with
	// CLAUDE_CONFIG_DIR set.
	atFar := base.WithConfigDir(far)
	if pr := atFar.Profile(); pr.Name != "far" || pr.Default {
		t.Errorf("own profile = %+v, want far", pr)
	}
	if !atFar.ConfigDirFromEnv || atFar.GlobalJSON != filepath.Join(far, ".claude.json") {
		t.Errorf("layout: %+v", atFar)
	}
	if got := atFar.AllProfiles(); len(got) != 3 || got[0].Name != "far" {
		t.Errorf("got %s", names(got))
	}
	if len(base.AllPaths()) != 3 || len(base.DistinctPaths()) != 3 {
		t.Errorf("paths: %d all, %d distinct, want 3", len(base.AllPaths()), len(base.DistinctPaths()))
	}
	// A hidden profile that was NAMED (CLAUDE_CONFIG_DIR, --config-dir) is
	// this Paths' own and stays listed, first. It has no name: the host's
	// claude-profile has no profile called that.
	atOld := base.WithConfigDir(old)
	if got := atOld.AllProfiles(); len(got) != 4 || got[0].Dir != old || got[0].Name != "" {
		t.Errorf("got %s", names(got))
	}
	// A ~/.claude-NAME nobody has used yet is NAME, listed or not...
	if pr := base.WithConfigDir(filepath.Join(home, ".claude-fresh")).Profile(); pr.Name != "fresh" {
		t.Errorf("a fresh profile dir: %+v", pr)
	}
	// ...unless claude-profile has that name for another directory.
	if pr := base.WithConfigDir(filepath.Join(home, ".claude-far")).Profile(); pr.Name != "" {
		t.Errorf("a name taken by another directory was given out: %+v", pr)
	}
}

// claude-profile lists ~/.claude only when it exists. Here it is a
// destination even before that — unless it exists and was left out, which
// is ignore_profiles.
func TestDefaultConfigDirWithClaudeProfilesList(t *testing.T) {
	home := t.TempDir()
	work := filepath.Join(home, ".claude-work")
	mustWrite(t, filepath.Join(work, ".claude.json"), "{}")
	base := NewPaths(home, work, "", true)
	base.Profiles = listed(home, "work", work)
	if got := names(base.AllProfiles()); got != "work="+work+" default="+filepath.Join(home, ".claude") {
		t.Errorf("~/.claude does not exist yet and must still be listed: %s", got)
	}
	mustMkdir(t, filepath.Join(home, ".claude"))
	if got := names(base.AllProfiles()); got != "work="+work {
		t.Errorf("~/.claude exists and claude-profile left it out: %s", got)
	}
	// Named outright it is still usable.
	if !base.KnownConfigDir(filepath.Join(home, ".claude")) {
		t.Error("~/.claude must stay a known config dir")
	}
}

// One directory under two names: listed under both, searched once.
func TestTwoNamesForOneDirectoryInClaudeProfilesList(t *testing.T) {
	home, base := profileHome(t, "work")
	work, def := filepath.Join(home, ".claude-work"), filepath.Join(home, ".claude")
	base.Profiles = listed(home, "default", def, "alias", work, "desk", def, "work", work)
	if got := names(base.AllProfiles()); got != "default="+def+" alias="+work+" desk="+def+" work="+work {
		t.Errorf("got %s", got)
	}
	if len(base.AllPaths()) != 2 {
		t.Errorf("AllPaths must hold each directory once: %d", len(base.AllPaths()))
	}
	// The pattern's name wins for the directory's own profile.
	if pr := base.WithConfigDir(work).Profile(); pr.Name != "work" {
		t.Errorf("own name = %q, want work", pr.Name)
	}
	if got := base.WithConfigDir(work).AllProfiles(); len(got) != 4 || got[0].Name != "work" {
		t.Errorf("rooted at work: %s", names(got))
	}
	putTranscript(t, work, "/w/p", profSID)
	located, err := LocateSession(base, profSID)
	if err != nil || len(located) != 1 || located[0].Name != "work" {
		t.Errorf("located %+v %v, want once, as work", located, err)
	}
}

func TestExtraProfileIsSearchedAndHiddenProfileIsNot(t *testing.T) {
	_, base, far, old := profileToolHome(t)
	putTranscript(t, far, "/w/p", profSID)
	putTranscript(t, old, "/w/q", profSID2)

	located, err := LocateSession(base, profSID)
	if err != nil || len(located) != 1 || located[0].Name != "far" || located[0].Dir != far {
		t.Fatalf("located %+v %v, want the extra profile", located, err)
	}
	s, err := ResolveAcross(base, Selector{ID: profSID}, nil)
	if err != nil || s.Paths.ConfigDir != far || s.Paths.GlobalJSON != filepath.Join(far, ".claude.json") {
		t.Fatalf("resolve in the extra profile: %v %+v", err, s)
	}

	if located, err := LocateSession(base, profSID2); err != nil || len(located) != 0 {
		t.Errorf("a hidden profile was searched: %+v %v", located, err)
	}
	_, err = ResolveAcross(base, Selector{ID: profSID2}, nil)
	if err == nil || !strings.Contains(err.Error(), "default, far, work") || strings.Contains(err.Error(), "old") {
		t.Errorf("want not found, naming the profiles searched and not the hidden one: %v", err)
	}
	// Named outright, the hidden directory is judged on what it holds.
	explicit := base.WithConfigDir(old)
	if s, err := Resolve(explicit, Selector{ID: profSID2}, nil); err != nil || s.Paths.ConfigDir != old {
		t.Errorf("--config-dir on a hidden profile: %v %+v", err, s)
	}
}

// The gate on re-rooting an endpoint.
func TestKnownConfigDirWithClaudeProfilesList(t *testing.T) {
	home, base, far, old := profileToolHome(t)
	mustWrite(t, filepath.Join(home, ".claude-work.bak", ".claude.json"), "{}")
	mustMkdir(t, filepath.Join(home, ".claude-unused"))
	mustWrite(t, filepath.Join(home, "elsewhere", "other", ".claude.json"), "{}")
	for dir, want := range map[string]bool{
		far:                                     true,  // claude-profile lists it
		old:                                     true,  // hidden, but a config dir Claude Code has used
		filepath.Join(home, ".claude-work.bak"): true,  // no profile to claude-profile, same argument
		filepath.Join(home, ".claude"):          true,  //
		filepath.Join(home, ".claude-unused"):   false, // never used
		filepath.Join(home, ".claude-"):         false, //
		filepath.Join(home, "elsewhere/other"):  false, // used, but nothing lists it
		filepath.Join(home, ".ssh"):             false, //
		filepath.Join(far, "projects"):          false, // inside a profile is not a profile
	} {
		if got := base.KnownConfigDir(dir); got != want {
			t.Errorf("KnownConfigDir(%s) = %v, want %v", dir, got, want)
		}
	}
}

// A claude-profile that could not be asked changes nothing about a host:
// it is the naming pattern, exactly as without the tool.
func TestAnUnusableListingIsTheNamingPattern(t *testing.T) {
	home, base, far, _ := profileToolHome(t)
	plain := base
	plain.Profiles = nil
	base.Profiles = NewProfileSource(func() ProfileListing {
		return ProfileListing{Tool: "/fake/claude-profile", Warning: "it failed"}
	})
	if diff := cmp.Diff(plain.AllProfiles(), base.AllProfiles()); diff != "" {
		t.Errorf("(-pattern +unusable):\n%s", diff)
	}
	if got := names(base.AllProfiles()); !strings.Contains(got, "old=") || strings.Contains(got, "far=") {
		t.Errorf("got %s", got)
	}
	if base.KnownConfigDir(far) {
		t.Error("a directory only claude-profile could vouch for must not be known")
	}
	putTranscript(t, filepath.Join(home, ".claude-work"), "/w/p", profSID)
	if _, err := ResolveAcross(base, Selector{ID: profSID}, nil); err != nil {
		t.Errorf("a session must still be found: %v", err)
	}
}

// NameOfDir is how one host names a directory of the other: by the list
// that host sent, which carries its claude-profile's names.
func TestNameOfDir(t *testing.T) {
	list := []Profile{
		{Name: "default", Dir: "/home/a/.claude", Default: true},
		{Name: "alias", Dir: "/home/a/.claude-work"},
		{Name: "far", Dir: "/srv/far"},
		{Name: "", Dir: "/home/a/.claude-old"}, // hidden there, named outright
		{Name: "work", Dir: "/home/a/.claude-work"},
	}
	for dir, want := range map[string]string{
		"/srv/far":              "far",
		"/srv/far/":             "far",
		"/home/a/.claude-work":  "work", // the pattern's name among several
		"/home/a/.claude-old":   "",     // the list says it has no name
		"/home/a/.claude":       "default",
		"/home/a/.claude-newer": "newer", // not listed: the pattern
		"/srv/unknown":          "",
	} {
		if got := NameOfDir(list, "/home/a", dir); got != want {
			t.Errorf("NameOfDir(%q) = %q, want %q", dir, got, want)
		}
	}
	if got := NameOfDir(nil, "/home/a", "/home/a/.claude-work"); got != "work" {
		t.Errorf("without a list: %q", got)
	}
}

// claude-profile does not validate extra_profiles, and the list decides
// where session files may be written: an entry outside the naming pattern
// must be a real, separate directory.
func TestVetProfileList(t *testing.T) {
	home, _ := profileHome(t, "work")
	def, work := filepath.Join(home, ".claude"), filepath.Join(home, ".claude-work")
	far := filepath.Join(home, "elsewhere", "far")
	file := filepath.Join(home, "elsewhere", "a-file")
	desk := filepath.Join(home, "elsewhere", "desk") // a symlink to ~/.claude
	mustMkdir(t, far)
	mustMkdir(t, filepath.Join(far, "nested"))
	mustMkdir(t, filepath.Join(def, "sub"))
	mustMkdir(t, filepath.Join(work, "inner"))
	mustWrite(t, file, "x")
	if err := os.Symlink(def, desk); err != nil {
		t.Fatal(err)
	}
	in := []Profile{
		{Name: "default", Dir: def, Default: true, Reserved: true},
		{Name: "a-file", Dir: file},
		{Name: "desk", Dir: desk, Reserved: true},
		{Name: "desk-unflagged", Dir: desk}, // the same, had the tool not said so
		{Name: "far", Dir: far},
		{Name: "gone", Dir: filepath.Join(home, "not", "there")},
		{Name: "home", Dir: home},
		{Name: "in-default", Dir: filepath.Join(def, "sub")},
		{Name: "in-far", Dir: filepath.Join(far, "nested")},
		{Name: "in-work", Dir: filepath.Join(work, "inner")},
		{Name: "parent-of-home", Dir: filepath.Dir(home)},
		{Name: "root", Dir: "/"},
		{Name: "unused", Dir: filepath.Join(home, ".claude-unused")}, // fits the pattern: kept as listed
		{Name: "work", Dir: work},
		{Name: "work2", Dir: work}, // a second name for a profile is not "inside" it
	}
	kept, skipped := VetProfileList(home, in)
	if got, want := names(kept), "default="+def+" far="+far+" unused="+filepath.Join(home, ".claude-unused")+" work="+work+" work2="+work; got != want {
		t.Errorf("kept\n got  %s\n want %s", got, want)
	}
	if !kept[0].Reserved {
		t.Error("the reserved flag of a kept profile must survive")
	}
	all := strings.Join(skipped, "\n")
	for name, why := range map[string]string{
		"a-file": "is not a directory", "desk": "reserved", "desk-unflagged": "reserved", "gone": "does not exist",
		"home": "home directory", "in-default": "reserved", "in-far": `inside the directory of profile "far"`,
		"in-work": `inside the directory of profile "work"`, "parent-of-home": "home directory", "root": "home directory",
	} {
		found := false
		for _, s := range skipped {
			found = found || strings.HasPrefix(s, `"`+name+`" `) && strings.Contains(s, why)
		}
		if !found {
			t.Errorf("%s must be skipped saying %q:\n%s", name, why, all)
		}
	}
	if len(skipped) != 10 {
		t.Errorf("%d skipped, want 10:\n%s", len(skipped), all)
	}
}

// The warning is said once, by whichever use of the list comes first, and
// not at all when the first is doctor's (Quiet), which shows it itself.
func TestProfileSourceWarnsOnceOnFirstUse(t *testing.T) {
	bad := func() ProfileListing { return ProfileListing{Tool: "/x/claude-profile", Warning: "it failed"} }
	var said []string
	_, base := profileHome(t, "work")
	base.Profiles = NewProfileSource(bad).WarnTo(func(w string) { said = append(said, w) })
	if len(said) != 0 {
		t.Fatal("warned before the list was needed")
	}
	base.AllProfiles()
	base.KnownConfigDir("/x")
	base.Profiles.Listing()
	base.Profiles.Quiet()
	if len(said) != 1 || said[0] != "it failed" {
		t.Errorf("said %q, want the warning once", said)
	}

	said = nil
	quiet := NewProfileSource(bad).WarnTo(func(w string) { said = append(said, w) })
	if l := quiet.Quiet(); l.Warning != "it failed" {
		t.Errorf("Quiet must still return the warning: %+v", l)
	}
	quiet.Listing()
	if len(said) != 0 {
		t.Errorf("a quiet first use must stay quiet: %q", said)
	}

	said = nil
	NewProfileSource(func() ProfileListing { return ProfileListing{FromTool: true} }).WarnTo(func(w string) { said = append(said, w) }).Listing()
	var none *ProfileSource
	none.WarnTo(func(string) {}).Listing()
	if len(said) != 0 {
		t.Errorf("nothing to warn about: %q", said)
	}
}

// ignore_profiles ["default"]: claude-profile leaves an existing ~/.claude
// out of its list. A Paths rooted there only because nothing was named —
// every remote helper — must not search or offer it; one that named it
// (CLAUDE_CONFIG_DIR, --config-dir) has it as its own.
func TestAHiddenDefaultIsNotSearchedUnlessNamed(t *testing.T) {
	home, base := profileHome(t, "work")
	def, work := filepath.Join(home, ".claude"), filepath.Join(home, ".claude-work")
	base.Profiles = listed(home, "work", work)
	putTranscript(t, def, "/w/p", profSID)

	if !base.OwnHidden() {
		t.Fatal("an unnamed ~/.claude that claude-profile leaves out is hidden")
	}
	if got := names(base.AllProfiles()); got != "work="+work {
		t.Errorf("profiles = %s, want only work", got)
	}
	if got := base.AllPaths(); len(got) != 1 || got[0].ConfigDir != work {
		t.Errorf("paths = %+v", got)
	}
	if located, err := LocateSession(base, profSID); err != nil || len(located) != 0 {
		t.Errorf("a hidden default was searched: %+v %v", located, err)
	}
	if _, err := ResolveAcross(base, Selector{ID: profSID}, nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("a session in a hidden default must not be found unasked: %v", err)
	}
	// A session in the one profile left is found although base is elsewhere.
	putTranscript(t, work, "/w/q", profSID2)
	if s, err := ResolveAcross(base, Selector{ID: profSID2}, nil); err != nil || s.Paths.ConfigDir != work {
		t.Errorf("resolve in the only listed profile: %v %+v", err, s)
	}
	// The gate still takes the directory: it is a Claude config dir.
	if !base.KnownConfigDir(def) {
		t.Error("~/.claude named outright must be accepted")
	}

	named := NewPaths(home, def, "", true)
	named.ProcRoot = base.ProcRoot
	named.Profiles = base.Profiles
	if named.OwnHidden() {
		t.Error("a ~/.claude that was named is not hidden")
	}
	if got := named.AllProfiles(); len(got) != 2 || got[0].Dir != def || got[0].Name != "default" {
		t.Errorf("named: %s", names(got))
	}
	if s, err := ResolveAcross(named, Selector{ID: profSID}, nil); err != nil || s.Paths.ConfigDir != def {
		t.Errorf("named: %v %+v", err, s)
	}

	// Nothing listed and the default hidden: an error that says so.
	base.Profiles = listed(home)
	if _, err := ResolveAcross(base, Selector{ID: profSID}, nil); !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "--config-dir") {
		t.Errorf("no config dir to search: %v", err)
	}
	// Without claude-profile nothing is ever hidden.
	base.Profiles = nil
	if base.OwnHidden() || len(base.AllProfiles()) != 2 {
		t.Errorf("the naming pattern hides nothing: %s", names(base.AllProfiles()))
	}
}

// Where claude-profile was not asked, "reserved" is worked out as it
// works it out: a profile that is ~/.claude under another name.
func TestReservedWithoutClaudeProfilesList(t *testing.T) {
	home := t.TempDir()
	work := filepath.Join(home, ".claude-work")
	mustWrite(t, filepath.Join(work, ".claude.json"), "{}")
	mustWrite(t, filepath.Join(home, ".claude-other", ".claude.json"), "{}")
	if err := os.Symlink(work, filepath.Join(home, ".claude")); err != nil {
		t.Fatal(err)
	}
	base := NewPaths(home, "", "", false)
	for _, p := range base.AllProfiles() {
		if want := p.Name == "work"; p.Reserved != want {
			t.Errorf("profile %s: reserved = %v, want %v", p.Name, p.Reserved, want)
		}
	}
	if pr := base.WithConfigDir(work).Profile(); !pr.Reserved {
		t.Errorf("own profile: %+v", pr)
	}
}

// Which of two nested extra profiles is passed over must not depend on
// what they are called: the outer one is kept, the inner one is not.
func TestVetProfileListNestedPairsDoNotDependOnNames(t *testing.T) {
	home, _ := profileHome(t)
	parent := filepath.Join(home, "x", "parent")
	child := filepath.Join(parent, "child")
	mustMkdir(t, child)
	for _, c := range []struct{ parentName, childName string }{{"aparent", "zchild"}, {"zparent", "achild"}} {
		in := []Profile{{Name: c.parentName, Dir: parent}, {Name: c.childName, Dir: child}}
		sort.Slice(in, func(i, j int) bool { return in[i].Name < in[j].Name }) // the tool's order
		kept, skipped := VetProfileList(home, in)
		if got, want := names(kept), c.parentName+"="+parent; got != want {
			t.Errorf("%v: kept %s, want %s", c, got, want)
		}
		if len(skipped) != 1 || !strings.Contains(skipped[0], `"`+c.childName+`"`) || !strings.Contains(skipped[0], `inside the directory of profile "\"`+c.parentName+`\""`) && !strings.Contains(skipped[0], `inside the directory of profile "`+c.parentName+`"`) {
			t.Errorf("%v: skipped %q", c, skipped)
		}
	}
}

// A ~/.claude-NAME is kept as listed, except one that leads to "/", the
// home directory or a parent of it: every other profile would be inside it.
// And an extra directory around a ~/.claude-NAME's real directory goes,
// not the named profile.
func TestVetProfileListJudgesPatternNamesByTheirRealPath(t *testing.T) {
	home, _ := profileHome(t, "work")
	far := filepath.Join(home, "elsewhere", "far")
	store := filepath.Join(home, "store")
	mustMkdir(t, far)
	mustMkdir(t, filepath.Join(store, "linked"))
	for name, target := range map[string]string{"root": "/", "home": home, "up": filepath.Dir(home), "linked": filepath.Join(store, "linked")} {
		if err := os.Symlink(target, filepath.Join(home, ".claude-"+name)); err != nil {
			t.Fatal(err)
		}
	}
	in := []Profile{
		{Name: "far", Dir: far},
		{Name: "home", Dir: filepath.Join(home, ".claude-home")},
		{Name: "linked", Dir: filepath.Join(home, ".claude-linked")},
		{Name: "root", Dir: filepath.Join(home, ".claude-root")},
		{Name: "store", Dir: store},
		{Name: "up", Dir: filepath.Join(home, ".claude-up")},
		{Name: "work", Dir: filepath.Join(home, ".claude-work")},
	}
	kept, skipped := VetProfileList(home, in)
	if got, want := names(kept), "far="+far+" linked="+filepath.Join(home, ".claude-linked")+" work="+filepath.Join(home, ".claude-work"); got != want {
		t.Errorf("kept\n got  %s\n want %s", got, want)
	}
	all := strings.Join(skipped, "\n")
	for name, why := range map[string]string{"root": "leads to the home directory", "home": "leads to the home directory", "up": "leads to the home directory", "store": `contains the directory of profile "linked"`} {
		found := false
		for _, s := range skipped {
			found = found || strings.HasPrefix(s, `"`+name+`" `) && strings.Contains(s, why)
		}
		if !found {
			t.Errorf("%s must be skipped saying %q:\n%s", name, why, all)
		}
	}
	if len(skipped) != 4 {
		t.Errorf("%d skipped, want 4:\n%s", len(skipped), all)
	}
}

// A search that did not look in a hidden ~/.claude says so, and how to
// look there; a process asking about the session it runs inside (Named)
// does look there.
func TestAHiddenDefaultIsNamedInTheErrorAndSearchedFromInside(t *testing.T) {
	home, base := profileHome(t, "work")
	def, work := filepath.Join(home, ".claude"), filepath.Join(home, ".claude-work")
	putTranscript(t, def, "/w/p", profSID)
	mustWrite(t, filepath.Join(home, ".claude-other", ".claude.json"), "{}")
	for name, src := range map[string]*ProfileSource{"one profile": listed(home, "work", work), "none": listed(home), "two": listed(home, "work", work, "other", filepath.Join(home, ".claude-other"))} {
		base.Profiles = src
		_, err := ResolveAcross(base, Selector{ID: profSID}, nil)
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s: %v", name, err)
		}
		for _, w := range []string{def + " was not searched", "claude-profile hides it", "--config-dir " + def, "--source-config-dir " + def} {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%s: the error lacks %q: %v", name, w, err)
			}
		}
		inside := base
		inside.Named = true
		if s, err := ResolveAcross(inside, Selector{ID: profSID}, nil); err != nil || s.Paths.ConfigDir != def {
			t.Errorf("%s: from inside the session: %v", name, err)
		}
	}
	// Nothing hidden: no hint.
	base.Profiles = nil
	if _, err := ResolveAcross(base, Selector{ID: profSID2}, nil); err == nil || strings.Contains(err.Error(), "not searched") {
		t.Errorf("no hint when nothing is hidden: %v", err)
	}
	if !(Selector{Current: true, ID: profSID}).OwnEnvironment() || !(Selector{Current: true, TmuxPane: "%1"}).OwnEnvironment() ||
		(Selector{ID: profSID}).OwnEnvironment() || (Selector{Current: true}).OwnEnvironment() {
		t.Error("OwnEnvironment: only a selector taken from the process's own environment")
	}
}
