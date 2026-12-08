package session

import (
	"path/filepath"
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
		{Name: "default", Dir: "/home/a/.claude", Default: true},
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
