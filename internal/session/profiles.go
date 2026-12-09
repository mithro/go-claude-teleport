package session

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// DefaultProfile is the name of $HOME/.claude, the config dir Claude Code
// uses when CLAUDE_CONFIG_DIR is not set. The name is claude-profile's.
const DefaultProfile = "default"

// profilePrefix is how a profile's config dir is named under $HOME:
// ~/.claude-NAME (claude-profile's convention).
const profilePrefix = ".claude-"

// Profile is one Claude Code config dir on a host.
//
// A host can hold several: claude-profile (github.com/mithro/go-claude-profile)
// keeps each account in its own ~/.claude-NAME and starts Claude with
// CLAUDE_CONFIG_DIR pointing at it. A session lives in exactly one of them,
// so everything that locates, installs or resumes a session has to know
// which. This type crosses the wire in remote.HostInfo.
type Profile struct {
	// Name is what claude-profile on that host calls the directory, when
	// it was asked (ProfileListing): "default" for $HOME/.claude, NAME for
	// ~/.claude-NAME, the key of an extra_profiles entry for a directory
	// anywhere else. Without claude-profile it is "default" or the part
	// after ".claude-". "" for a config dir that is no profile (one named
	// only by CLAUDE_CONFIG_DIR).
	Name string `json:"name"`
	Dir  string `json:"dir"`
	// Default marks $HOME/.claude. With claude-profile installed it is
	// reserved for Claude Desktop: its launcher refuses to resume there.
	Default bool `json:"default,omitempty"`
	// Real is Dir with symlinks resolved, as the host itself sees it. Two
	// profiles with the same Real are one directory under two names
	// (~/.claude a symlink to ~/.claude-work): both names stay usable, and
	// a session in it is one session, not two copies. "" from a host that
	// does not report it.
	Real string `json:"real,omitempty"`
	// Reserved says the directory is Claude Desktop's under another name:
	// it is, with symlinks resolved, $HOME/.claude, inside it, or the home
	// directory itself. claude-profile says so in its list ("reserved"),
	// and its launcher starts and resumes nothing in such a profile; this
	// program then does not send a session there. Where claude-profile
	// was not asked it is worked out the same way (reservedDir). $HOME/.claude
	// itself is told by Default, whatever this says.
	Reserved bool `json:"reserved,omitempty"`
}

// RealDir is Real, or the cleaned Dir when the host did not report one.
func (p Profile) RealDir() string {
	if p.Real != "" {
		return p.Real
	}
	return filepath.Clean(p.Dir)
}

// Label names the profile for a human: its name when it has one, else the
// directory.
func (p Profile) Label() string {
	if p.Name != "" {
		return p.Name
	}
	return p.Dir
}

// DefaultConfigDir is $HOME/.claude.
func DefaultConfigDir(home string) string { return filepath.Join(home, ".claude") }

// ProfileName is the name the naming pattern alone gives dir on a host
// whose home is home. A host's claude-profile can say otherwise — a
// directory anywhere under a name of its own, a ~/.claude-NAME that is no
// profile — so this is the answer only where nobody could ask it: use
// Paths.Profile on the host itself and NameOfDir for another host's.
func ProfileName(home, dir string) string {
	dir = filepath.Clean(dir)
	if dir == DefaultConfigDir(home) {
		return DefaultProfile
	}
	if base := filepath.Base(dir); filepath.Dir(dir) == filepath.Clean(home) && strings.HasPrefix(base, profilePrefix) && len(base) > len(profilePrefix) {
		return base[len(profilePrefix):]
	}
	return ""
}

// DiscoverProfiles lists the config dirs under home: $HOME/.claude first
// (always, whether or not it exists yet — it is where a Claude started
// without CLAUDE_CONFIG_DIR will put things), then every ~/.claude-NAME
// that Claude Code has actually used as a config dir, sorted by name.
//
// "Has used" is claude-profile's own test (profile.Discover): the
// directory holds a .claude.json or a .credentials.json. That keeps out
// look-alikes such as ~/.claude-tmp or ~/.claude-server-commander, which
// are not config dirs. Only existence is checked: neither file is ever
// read here (the credentials file must not be).
//
// This is the naming pattern only, for a host that has no claude-profile
// to ask (or one that could not be used). claude-profile's configuration
// can name further directories (extra_profiles) and hide some
// (ignore_profiles); where it is installed its own list is used instead
// (Paths.discovered).
func DiscoverProfiles(home string) []Profile {
	out := []Profile{{Name: DefaultProfile, Dir: DefaultConfigDir(home), Default: true, Real: realDir(DefaultConfigDir(home))}}
	if home == "" {
		return out
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		return out
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, profilePrefix) || len(name) == len(profilePrefix) {
			continue
		}
		dir := filepath.Join(home, name)
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
			continue
		}
		if !isFile(filepath.Join(dir, ".claude.json")) && !isFile(filepath.Join(dir, ".credentials.json")) {
			continue
		}
		out = append(out, Profile{Name: name[len(profilePrefix):], Dir: dir, Real: realDir(dir)})
	}
	sort.SliceStable(out[1:], func(i, j int) bool { return out[1+i].Name < out[1+j].Name })
	return out
}

func isFile(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}

// NameOfDir is the name of the config dir dir on a host, going by the
// list of profiles that host reported (HostInfo.Profiles): the host asked
// its own claude-profile, and this side cannot. Listed under two names,
// the naming pattern's wins, else the first. A directory the list does
// not have at all (a list from before it was used, or no list) is named
// by the pattern.
func NameOfDir(profiles []Profile, home, dir string) string {
	dir = filepath.Clean(dir)
	conv := ProfileName(home, dir)
	name, listed := "", false
	for _, p := range profiles {
		if filepath.Clean(p.Dir) != dir {
			continue
		}
		if p.Name == conv {
			return conv
		}
		if !listed {
			name, listed = p.Name, true
		}
	}
	if listed {
		return name
	}
	return conv
}

// FindProfile returns the profile called name.
func FindProfile(profiles []Profile, name string) (Profile, bool) {
	for _, p := range profiles {
		if p.Name == name && name != "" {
			return p, true
		}
	}
	return Profile{}, false
}

// ProfileLabels renders the profiles' names for a message.
func ProfileLabels(profiles []Profile) string {
	names := make([]string, 0, len(profiles))
	for _, p := range profiles {
		names = append(names, p.Label())
	}
	if len(names) == 0 {
		return "(none)"
	}
	return strings.Join(names, ", ")
}

// WithConfigDir returns p re-rooted at another config dir on the same
// host: Home, DataDir and ProcRoot are the host's and stay; ConfigDir,
// ConfigDirFromEnv and GlobalJSON follow dir.
//
// The layout follows what a Claude started for that directory will see
// (see NewPaths): $HOME/.claude is used by a Claude that has NO
// CLAUDE_CONFIG_DIR in its environment, so its global config is
// $HOME/.claude.json; any other directory can only be reached by setting
// the variable, which also moves the global config inside it. Asking for
// the directory p already has changes no path — in particular it keeps a
// CLAUDE_CONFIG_DIR that was explicitly set to $HOME/.claude.
//
// Whoever calls this chose the directory, and the result says so (Named)
// in the one case where nothing else does: $HOME/.claude without
// CLAUDE_CONFIG_DIR set.
func (p Paths) WithConfigDir(dir string) Paths {
	dir = filepath.Clean(dir)
	if dir == filepath.Clean(p.ConfigDir) {
		p.Named = p.Named || (dir == DefaultConfigDir(p.Home) && !p.ConfigDirFromEnv)
		return p
	}
	q := p
	q.ConfigDir = dir
	q.Named = false
	if dir == DefaultConfigDir(p.Home) {
		q.Named = true
		q.ConfigDirFromEnv = false
		q.GlobalJSON = filepath.Join(p.Home, ".claude.json")
	} else {
		q.ConfigDirFromEnv = true
		q.GlobalJSON = filepath.Join(dir, ".claude.json")
	}
	return q
}

// discovered lists this host's profiles, and says whether the list is
// claude-profile's own (fromTool) or the naming pattern's.
//
// claude-profile's list is taken as it is — its names, its directories,
// what it left out — with one addition: $HOME/.claude when it does not
// exist yet. claude-profile lists only what is there; here it is a
// destination all the same, the place a Claude started without
// CLAUDE_CONFIG_DIR will use. A $HOME/.claude that DOES exist and is not
// in the list was left out on purpose (ignore_profiles) and stays out.
func (p Paths) discovered() (found []Profile, fromTool bool) {
	l := p.Profiles.Listing()
	if !l.FromTool {
		found = DiscoverProfiles(p.Home)
		for i := range found {
			found[i].Reserved = !found[i].Default && reservedDir(p.Home, found[i].Dir)
		}
		return found, false
	}
	def := DefaultConfigDir(p.Home)
	hasDefault := false
	for _, pr := range l.Profiles {
		hasDefault = hasDefault || filepath.Clean(pr.Dir) == def
	}
	if fi, err := os.Stat(def); !hasDefault && (err != nil || !fi.IsDir()) {
		found = append(found, Profile{Name: DefaultProfile, Dir: def, Default: true})
	}
	found = append(found, l.Profiles...)
	for i := range found {
		found[i].Real = realDir(found[i].Dir)
	}
	return found, true
}

// reservedDir reports whether dir, with symlinks resolved, is $HOME/.claude,
// inside it, or the home directory: Claude Desktop's files under another
// name (claude-profile's profile.InDesktop).
func reservedDir(home, dir string) bool {
	real := realDir(dir)
	return real == realDir(home) || within(realDir(DefaultConfigDir(home)), real)
}

// OwnHidden reports whether p's own config dir is a $HOME/.claude that
// this host's claude-profile hides, and that nobody named: p is rooted
// there only because that is where a process without CLAUDE_CONFIG_DIR
// starts — every remote helper does. claude-profile leaves an existing
// $HOME/.claude out of its list for one reason, ignore_profiles
// ["default"], and what is hidden is not searched and not offered.
//
// A $HOME/.claude that WAS named (CLAUDE_CONFIG_DIR, --config-dir, a
// driver that re-rooted the endpoint there: Named) is p's own like any
// other named directory and is not hidden.
func (p Paths) OwnHidden() bool {
	found, fromTool := p.discovered()
	return p.ownHidden(found, fromTool)
}

func (p Paths) ownHidden(found []Profile, fromTool bool) bool {
	dir := filepath.Clean(p.ConfigDir)
	if !fromTool || p.ConfigDirFromEnv || p.Named || dir != DefaultConfigDir(p.Home) {
		return false
	}
	for _, f := range found {
		if filepath.Clean(f.Dir) == dir {
			return false
		}
	}
	return true
}

// Profile describes p's own config dir, under the name this host gives it.
func (p Paths) Profile() Profile {
	found, fromTool := p.discovered()
	return p.profileAmong(found, fromTool)
}

// profileAmong is Profile given the host's discovered profiles.
//
// Without claude-profile the name is the naming pattern's. With it, the
// name is the one its list has the directory under; under two (an
// extra_profiles entry for a ~/.claude-NAME that is a profile anyway), the
// pattern's wins, else the first. A directory that is NOT in its list is
// p's own only because something named it outright — CLAUDE_CONFIG_DIR or
// --config-dir — and then:
//   - one Claude Code has already used has no name: claude-profile saw it
//     and does not call it a profile (ignore_profiles, a name no profile
//     may have, a name extra_profiles gave to another directory);
//   - one not used yet gets the pattern's name, unless the list has that
//     name for a different directory: a ~/.claude-NAME made a moment ago
//     is NAME.
//
// A name is what the other host matches on, so a directory is not given
// one its own host would not recognise.
func (p Paths) profileAmong(found []Profile, fromTool bool) Profile {
	dir := filepath.Clean(p.ConfigDir)
	out := Profile{Dir: p.ConfigDir, Default: dir == DefaultConfigDir(p.Home), Real: realDir(p.ConfigDir)}
	conv := ProfileName(p.Home, dir)
	if !fromTool || out.Default {
		out.Name = conv
		out.Reserved = !out.Default && reservedDir(p.Home, dir)
		return out
	}
	listed := false
	for _, f := range found {
		if filepath.Clean(f.Dir) != dir {
			continue
		}
		out.Reserved = out.Reserved || f.Reserved
		if f.Name == conv {
			out.Name = conv
			return out
		}
		if !listed {
			out.Name, listed = f.Name, true
		}
	}
	if listed || usedConfigDir(dir) {
		return out
	}
	if _, taken := FindProfile(found, conv); !taken {
		out.Name = conv
	}
	return out
}

// usedConfigDir reports whether dir is a directory that Claude Code has
// used as a config dir: it holds a .claude.json or a .credentials.json
// (claude-profile's test, and DiscoverProfiles'). Existence only.
func usedConfigDir(dir string) bool {
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return false
	}
	return isFile(filepath.Join(dir, ".claude.json")) || isFile(filepath.Join(dir, ".credentials.json"))
}

// AllProfiles is every config dir this host is known to have: p's own
// first — it is the one the environment (or --config-dir) named, and may
// follow no convention at all — then the discovered ones: claude-profile's
// own list where the host has it, else the naming pattern's.
//
// p's own is listed even when claude-profile hides it (ignore_profiles),
// when it was named outright: hiding is about what gets searched and
// offered unasked. The one config dir nobody names is the $HOME/.claude a
// process without CLAUDE_CONFIG_DIR starts at; hidden (OwnHidden), it is
// left out, and the list can then be empty.
//
// A directory reachable under two names (~/.claude a symlink to
// ~/.claude-work, or an extra_profiles entry for a directory that is a
// profile already) is listed under both: each name has to stay usable.
// Whatever COUNTS sessions goes through DistinctPaths instead.
func (p Paths) AllProfiles() []Profile {
	found, fromTool := p.discovered()
	own := p.profileAmong(found, fromTool)
	var out []Profile
	if !p.ownHidden(found, fromTool) {
		out = append(out, own)
	}
	for _, pr := range found {
		if filepath.Clean(pr.Dir) == filepath.Clean(p.ConfigDir) && pr.Name == own.Name {
			continue
		}
		out = append(out, pr)
	}
	return out
}

// DistinctPaths is AllPaths with each real directory once, under the
// first name it is listed by: listing a directory twice would make every
// session in it look like two copies.
func (p Paths) DistinctPaths() []Paths { return DistinctPaths(p.AllPaths()) }

// DistinctPaths drops from all every Paths whose config dir is, once
// symlinks are resolved, the directory of an earlier one.
func DistinctPaths(all []Paths) []Paths {
	seen := map[string]bool{}
	out := make([]Paths, 0, len(all))
	for _, q := range all {
		if real := realDir(q.ConfigDir); !seen[real] {
			seen[real] = true
			out = append(out, q)
		}
	}
	return out
}

// realDir is dir with symlinks resolved, or cleaned when it cannot be
// resolved (it does not exist yet).
func realDir(dir string) string {
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		return real
	}
	return filepath.Clean(dir)
}

// AllPaths is AllProfiles as Paths, p itself first, each directory once
// (two names for one directory are one Paths).
func (p Paths) AllPaths() []Paths {
	profiles := p.AllProfiles()
	seen := map[string]bool{}
	out := make([]Paths, 0, len(profiles))
	for _, pr := range profiles {
		if dir := filepath.Clean(pr.Dir); !seen[dir] {
			seen[dir] = true
			if dir == filepath.Clean(p.ConfigDir) {
				out = append(out, p)
				continue
			}
			out = append(out, p.WithConfigDir(pr.Dir))
		}
	}
	return out
}

// HiddenHint is what a search that found nothing adds when it did not look
// in p's own $HOME/.claude because the host's claude-profile hides it
// (OwnHidden): where it did not look, and how to make it. "" otherwise.
func (p Paths) HiddenHint() string {
	if !p.OwnHidden() {
		return ""
	}
	return fmt.Sprintf("%s was not searched: claude-profile hides it on this host (ignore_profiles). To look there, name it: --config-dir %s on that machine itself, --source-config-dir %s when it is the source of a --from",
		p.ConfigDir, p.ConfigDir, p.ConfigDir)
}

// KnownConfigDir reports whether dir is a config dir of this host that an
// endpoint may be re-rooted at. It is the gate on re-rooting: the
// directory arrives from the other host, and a destination that accepted
// any path would let a source choose where "session files" get written.
//
// Known are:
//   - the host's profiles (AllProfiles): p's own, and what claude-profile
//     lists there — wherever the directory is — or, without it, what the
//     naming pattern finds;
//   - $HOME/.claude and any ~/.claude-NAME that Claude Code has used (it
//     holds a .claude.json or a .credentials.json), even when
//     claude-profile does not list it: one that ignore_profiles hides, or
//     one whose name it does not accept.
//
// The second group is never searched and never offered; it is reached
// only by somebody naming the directory outright (--dest-config-dir, or a
// job that recorded it). Hiding a profile says what to look through, not
// what the directory is: it is still a Claude config dir of this user's,
// which is all this gate has ever asked, and it is exactly what was
// accepted before claude-profile was asked anything. What stays refused
// is everything else: ~/.ssh, a path the other host made up.
func (p Paths) KnownConfigDir(dir string) bool {
	dir = filepath.Clean(dir)
	for _, pr := range p.AllProfiles() {
		if filepath.Clean(pr.Dir) == dir {
			return true
		}
	}
	if dir == DefaultConfigDir(p.Home) {
		return true
	}
	base := filepath.Base(dir)
	return p.Home != "" && filepath.Dir(dir) == filepath.Clean(p.Home) &&
		strings.HasPrefix(base, profilePrefix) && len(base) > len(profilePrefix) && usedConfigDir(dir)
}

// LocateSession lists the config dirs on this host that hold a transcript
// for id, p's own first. More than one means the session was copied
// between profiles; none means it is not on this host.
func LocateSession(p Paths, id ID) ([]Profile, error) {
	return LocateSessionIn(p.AllPaths(), id)
}

// LocateSessionIn is LocateSession over an explicit list of config dirs.
func LocateSessionIn(all []Paths, id ID) ([]Profile, error) {
	var out []Profile
	for _, q := range DistinctPaths(all) {
		hits, err := filepath.Glob(filepath.Join(q.ProjectsDir(), "*", string(id)+".jsonl"))
		if err != nil {
			return nil, fmt.Errorf("glob transcripts under %s: %w", q.ProjectsDir(), err)
		}
		for _, h := range hits {
			if isFile(h) {
				out = append(out, q.Profile())
				break
			}
		}
	}
	return out, nil
}

// ResolveAcross is Resolve over every config dir on the host (AllPaths),
// so a session is found whichever profile it lives in and nobody has to
// export CLAUDE_CONFIG_DIR first. The returned Session's Paths name the
// config dir it was found in; the caller re-roots itself there.
//
// One session:
//   - found in exactly one config dir: that one;
//   - found in several (it was copied between profiles): the directory
//     the environment named explicitly, if it is among them; else the one
//     copy that is running; else an error listing them — picking one at
//     random would move whichever history happened to sort first.
//
// A selector matching DIFFERENT sessions in different config dirs (a
// short prefix) is ambiguous exactly as it is within one.
func ResolveAcross(base Paths, sel Selector, probe PaneProbe) (*Session, error) {
	return ResolveAcrossIn(base, base.DistinctPaths(), sel, probe)
}

// ResolveAcrossIn is ResolveAcross over an explicit list of config dirs
// (each real directory once); base is the caller's own, which says what
// was named and what was left out.
func ResolveAcrossIn(base Paths, all []Paths, sel Selector, probe PaneProbe) (*Session, error) {
	// A search that finds nothing says so with what it did not look in.
	hinted := func(err error) error {
		if h := base.HiddenHint(); h != "" && errors.Is(err, ErrNotFound) {
			return fmt.Errorf("%w. %s", err, h)
		}
		return err
	}
	switch len(all) {
	case 0:
		// base is a hidden $HOME/.claude and claude-profile lists nothing.
		return nil, hinted(fmt.Errorf("%w: this host has no Claude config dir to search: claude-profile lists no profile", ErrNotFound))
	case 1:
		// all[0] is base itself, unless base is hidden.
		s, err := Resolve(all[0], sel, probe)
		return s, hinted(err)
	}
	if sel.Current && sel.ID == "" && sel.TmuxPane == "" {
		return nil, hinted(noSelectionError(all))
	}
	var hits []*Session
	var notFound error
	for _, p := range all {
		s, err := Resolve(p, sel, probe)
		switch {
		case err == nil:
			hits = append(hits, s)
		case errors.Is(err, ErrNotFound):
			if notFound == nil {
				notFound = err
			}
		default:
			return nil, fmt.Errorf("config dir %s: %w", p.ConfigDir, err)
		}
	}
	if len(hits) == 0 {
		return nil, hinted(fmt.Errorf("%w (looked in %d config dirs: %s)", notFound, len(all), pathLabels(all)))
	}
	ids := map[ID]bool{}
	for _, s := range hits {
		ids[s.ID] = true
	}
	if len(ids) > 1 {
		var cands []string
		for _, s := range hits {
			cands = append(cands, fmt.Sprintf("%s  (%s)", s.ID, s.Paths.Profile().Label()))
		}
		return nil, fmt.Errorf("the selector is ambiguous across config dirs; candidates:\n  %s", strings.Join(cands, "\n  "))
	}
	if len(hits) == 1 {
		return hits[0], nil
	}
	if base.ConfigDirFromEnv || base.Named {
		for _, s := range hits {
			if filepath.Clean(s.Paths.ConfigDir) == filepath.Clean(base.ConfigDir) {
				return s, nil
			}
		}
	}
	var running []*Session
	var where []string
	for _, s := range hits {
		if s.State == StateRunning {
			running = append(running, s)
		}
		where = append(where, s.Paths.ConfigDir)
	}
	if len(running) == 1 {
		return running[0], nil
	}
	// The same words on either side of a teleport: this host may be the
	// source of a --from, where --config-dir names the other machine's.
	return nil, fmt.Errorf("session %s exists in %d config dirs (%s); choose one with --config-dir DIR on that machine itself (--source-config-dir DIR when it is the source of a --from), or remove the stale copy", hits[0].ID, len(hits), strings.Join(where, ", "))
}

// pathLabels names the config dirs of all for a message.
func pathLabels(all []Paths) string {
	ps := make([]Profile, 0, len(all))
	for _, p := range all {
		ps = append(ps, p.Profile())
	}
	return ProfileLabels(ps)
}

// noSelectionError is resolveCurrent's "nothing was selected" answer for a
// host with several config dirs: the running sessions of all of them.
func noSelectionError(all []Paths) error {
	var cands []string
	for _, p := range all {
		live, err := liveRegistry(p)
		if err != nil {
			return fmt.Errorf("config dir %s: %w", p.ConfigDir, err)
		}
		for _, r := range live {
			cands = append(cands, fmt.Sprintf("  %s  %-12s %s  (%s)", r.SessionID, r.Name, r.Cwd, p.Profile().Label()))
		}
	}
	if len(cands) == 0 {
		return fmt.Errorf("%w: no session given and none running (set CLAUDE_CODE_SESSION_ID, run inside tmux, or pass a session id)", ErrNotFound)
	}
	return fmt.Errorf("no session given; running sessions:\n%s", strings.Join(cands, "\n"))
}
