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
	// Name is "default" for $HOME/.claude, the part after ".claude-" for a
	// ~/.claude-NAME directory, and "" for a config dir that follows
	// neither convention (one named only by CLAUDE_CONFIG_DIR).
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

// ProfileName is the Profile.Name of dir on a host whose home is home.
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
// claude-profile's own config can name further directories
// (extra_profiles) and hide some (ignore_profiles); this does not read
// that file. A directory outside ~/.claude-NAME is reachable the way it
// always was, by naming it with CLAUDE_CONFIG_DIR or --config-dir.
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
// the directory p already has changes nothing — in particular it keeps a
// CLAUDE_CONFIG_DIR that was explicitly set to $HOME/.claude.
func (p Paths) WithConfigDir(dir string) Paths {
	dir = filepath.Clean(dir)
	if dir == filepath.Clean(p.ConfigDir) {
		return p
	}
	q := p
	q.ConfigDir = dir
	if dir == DefaultConfigDir(p.Home) {
		q.ConfigDirFromEnv = false
		q.GlobalJSON = filepath.Join(p.Home, ".claude.json")
	} else {
		q.ConfigDirFromEnv = true
		q.GlobalJSON = filepath.Join(dir, ".claude.json")
	}
	return q
}

// Profile describes p's own config dir.
func (p Paths) Profile() Profile {
	return Profile{Name: ProfileName(p.Home, p.ConfigDir), Dir: p.ConfigDir, Default: filepath.Clean(p.ConfigDir) == DefaultConfigDir(p.Home), Real: realDir(p.ConfigDir)}
}

// AllProfiles is every config dir this host is known to have: p's own
// first — it is the one the environment (or --config-dir) named, and may
// follow no convention at all — then the discovered ones.
//
// A directory reachable under two names (~/.claude a symlink to
// ~/.claude-work, say) is listed under both: each name has to stay
// usable. Whatever COUNTS sessions goes through DistinctPaths instead.
func (p Paths) AllProfiles() []Profile {
	out := []Profile{p.Profile()}
	for _, pr := range DiscoverProfiles(p.Home) {
		if filepath.Clean(pr.Dir) != filepath.Clean(p.ConfigDir) {
			out = append(out, pr)
		}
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

// AllPaths is AllProfiles as Paths, p itself first.
func (p Paths) AllPaths() []Paths {
	profiles := p.AllProfiles()
	out := make([]Paths, 0, len(profiles))
	for _, pr := range profiles {
		out = append(out, p.WithConfigDir(pr.Dir))
	}
	return out
}

// KnownConfigDir reports whether dir is one of this host's config dirs
// (AllProfiles). It is the gate on re-rooting an endpoint: the directory
// arrives from the other host, and a destination that accepted any path
// would let a source choose where "session files" get written.
func (p Paths) KnownConfigDir(dir string) bool {
	dir = filepath.Clean(dir)
	for _, pr := range p.AllProfiles() {
		if filepath.Clean(pr.Dir) == dir {
			return true
		}
	}
	return false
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
	all := base.DistinctPaths()
	if len(all) == 1 {
		return Resolve(base, sel, probe)
	}
	if sel.Current && sel.ID == "" && sel.TmuxPane == "" {
		return nil, noSelectionError(all)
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
		return nil, fmt.Errorf("%w (looked in %d config dirs: %s)", notFound, len(all), ProfileLabels(base.AllProfiles()))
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
	if base.ConfigDirFromEnv && filepath.Clean(hits[0].Paths.ConfigDir) == filepath.Clean(base.ConfigDir) {
		return hits[0], nil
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
	return nil, fmt.Errorf("session %s exists in %d config dirs (%s); choose one with --config-dir DIR, or remove the stale copy", hits[0].ID, len(hits), strings.Join(where, ", "))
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
