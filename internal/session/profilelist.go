package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// What a profile is on a host is claude-profile's decision, not this
// program's: its configuration can make any directory a profile
// (extra_profiles), hide one (ignore_profiles), and it has rules about
// names. So a host that has claude-profile is ASKED — `claude-profile list
// --json` — rather than its rules being copied here, where they would go
// stale. This file is the part of that which needs no process: what the
// answer means. Running the tool is internal/remote's (ListProfiles).

// ProfileListing is one host's answer to "which directories are
// profiles?".
type ProfileListing struct {
	// FromTool says Profiles is the host's claude-profile's own list. When
	// false there is no list (no claude-profile, or it could not be used)
	// and profiles are found by the naming pattern (DiscoverProfiles).
	FromTool bool
	// Profiles is the tool's list, in its order: name and directory.
	Profiles []Profile
	// Tool is the claude-profile that was asked; "" when the host has none.
	Tool string
	// Warning says, in one line, why a claude-profile that IS installed
	// could not be used, or what in its answer was passed over. "" when
	// there is nothing to say; a host without claude-profile is not a
	// problem and has none.
	Warning string
}

// ProfileSource asks for a host's ProfileListing at most once, the first
// time something needs it, and remembers the answer: discovery is used in
// many places and each would otherwise start a process. One process works
// from one answer.
//
// A nil *ProfileSource is a host that is not asked: the naming pattern.
type ProfileSource struct {
	once sync.Once
	list func() ProfileListing
	warn func(string)
	got  ProfileListing
}

// NewProfileSource makes a source that calls list when first needed.
func NewProfileSource(list func() ProfileListing) *ProfileSource {
	return &ProfileSource{list: list}
}

// WarnTo makes the source say its listing's Warning, once, at the moment
// the listing is first asked for: whichever command needed the list is
// then the one that tells the user it is not the one they expect. Call it
// before the source is used.
func (s *ProfileSource) WarnTo(warn func(warning string)) *ProfileSource {
	if s != nil {
		s.warn = warn
	}
	return s
}

// Listing is the host's answer; the zero ProfileListing for a nil source.
func (s *ProfileSource) Listing() ProfileListing { return s.load(false) }

// Quiet is Listing for a caller that shows the Warning itself (doctor): if
// this is the first time the listing is asked for, nothing is said through
// WarnTo, now or later.
func (s *ProfileSource) Quiet() ProfileListing { return s.load(true) }

func (s *ProfileSource) load(quiet bool) ProfileListing {
	if s == nil || s.list == nil {
		return ProfileListing{}
	}
	s.once.Do(func() {
		s.got = s.list()
		if !quiet && s.warn != nil && s.got.Warning != "" {
			s.warn(s.got.Warning)
		}
	})
	return s.got
}

// ParseProfileList reads the output of `claude-profile list --json` for a
// host whose home is home. Of that document only "profiles" is used, and
// of each profile only "name", "dir" and "reserved" — all documented by
// claude-profile as always present (its README, "For other tools"). The
// document has no version field; a claude-profile whose output has no
// "profiles" list is treated as one this program cannot use.
//
// skipped names the entries that were passed over: one without a name, and
// one whose directory is not absolute (claude-profile prints an
// extra_profiles directory as its configuration has it, and a relative one
// means a different directory wherever it is read from). The list is not
// checked against the disk here: that is VetProfileList.
func ParseProfileList(data []byte, home string) (profiles []Profile, skipped []string, err error) {
	var doc struct {
		Profiles *[]struct {
			Name     string `json:"name"`
			Dir      string `json:"dir"`
			Reserved bool   `json:"reserved"`
		} `json:"profiles"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, nil, fmt.Errorf("not the JSON expected: %w", err)
	}
	if doc.Profiles == nil {
		return nil, nil, errors.New(`no "profiles" list in its output`)
	}
	seen := map[string]bool{}
	for _, e := range *doc.Profiles {
		switch {
		case e.Name == "":
			skipped = append(skipped, fmt.Sprintf("a profile without a name (dir %s)", Printable(e.Dir)))
			continue
		case !filepath.IsAbs(e.Dir):
			skipped = append(skipped, fmt.Sprintf("%s (its directory %s is not absolute)", Printable(e.Name), Printable(e.Dir)))
			continue
		case seen[e.Name]:
			continue
		}
		seen[e.Name] = true
		dir := filepath.Clean(e.Dir)
		profiles = append(profiles, Profile{Name: e.Name, Dir: dir, Default: e.Name == DefaultProfile && dir == DefaultConfigDir(home), Reserved: e.Reserved})
	}
	return profiles, skipped, nil
}

// VetProfileList checks the profiles claude-profile listed against the
// disk and keeps the ones an endpoint may be rooted at. The list decides
// where a destination lets session files be written, and claude-profile
// does not validate extra_profiles: it lists "/", the home directory, a
// regular file, a directory that does not exist and one inside ~/.claude
// just as its configuration has them.
//
// A directory that fits the naming pattern — $HOME/.claude, a
// $HOME/.claude-NAME — is kept as listed: it is what was accepted before
// anything was asked. The one exception is such a name that leads, through
// a symlink, to "/", the home directory or one that contains it. Any other
// directory is kept only when it is an existing directory (not a file)
// that is not "/", not the home directory nor one that contains it, not
// reserved (Claude Desktop's under another name), not inside ~/.claude,
// and neither inside nor around the directory of another profile that was
// kept. skipped says what was passed over, and why.
func VetProfileList(home string, in []Profile) (kept []Profile, skipped []string) {
	realHome, realDefault := realDir(home), realDir(DefaultConfigDir(home))
	skip := func(p Profile, why string) {
		skipped = append(skipped, fmt.Sprintf("%s (its directory %s %s)", Printable(p.Name), Printable(p.Dir), why))
	}
	// Nothing is ever rooted at "/", the home directory or a directory
	// that contains it, whatever it is called: judged by the real path, so
	// a ~/.claude-x that is a symlink to "/" is caught too.
	tooWide := func(real string) bool {
		return real == string(filepath.Separator) || within(real, realHome)
	}
	var extra []Profile
	for _, p := range in {
		real := realDir(p.Dir)
		if fitsPattern(home, p.Dir) {
			if tooWide(real) {
				skip(p, "leads to the home directory or one that contains it")
				continue
			}
			kept = append(kept, p)
			continue
		}
		fi, err := os.Stat(p.Dir)
		switch {
		case err != nil:
			skip(p, "does not exist")
		case !fi.IsDir():
			skip(p, "is not a directory")
		case tooWide(real):
			skip(p, "is the home directory or contains it")
		case p.Reserved || within(realDefault, real):
			skip(p, "is Claude Desktop's: reserved")
		default:
			extra = append(extra, p)
		}
	}
	// Two profiles, one inside the other: files of the inner one would be
	// files of the outer one too. Which is passed over does not depend on
	// the names (the order of the list): the others are judged outermost
	// first, so of a nested pair the OUTER one is kept and the inner one
	// passed over — unless the inner one is a ~/.claude-NAME, which is
	// kept as listed, and then it is the outer one that goes.
	depth := func(p Profile) int { return strings.Count(realDir(p.Dir), string(filepath.Separator)) }
	sort.SliceStable(extra, func(i, j int) bool {
		if di, dj := depth(extra[i]), depth(extra[j]); di != dj {
			return di < dj
		}
		return extra[i].Name < extra[j].Name
	})
	for _, p := range extra {
		real, why := realDir(p.Dir), ""
		for _, q := range kept {
			switch qr := realDir(q.Dir); {
			case qr == real: // a second name for the same directory
			case within(qr, real):
				why = "is inside the directory of profile " + Printable(q.Name)
			case within(real, qr):
				why = "contains the directory of profile " + Printable(q.Name)
			}
			if why != "" {
				break
			}
		}
		if why != "" {
			skip(p, why)
			continue
		}
		kept = append(kept, p)
	}
	// The tool's order: default first, then by name.
	order := map[string]int{}
	for i, p := range in {
		order[p.Name] = i
	}
	sort.SliceStable(kept, func(i, j int) bool { return order[kept[i].Name] < order[kept[j].Name] })
	return kept, skipped
}

// fitsPattern reports whether dir is $HOME/.claude or a $HOME/.claude-NAME.
func fitsPattern(home, dir string) bool {
	dir = filepath.Clean(dir)
	if dir == DefaultConfigDir(home) {
		return true
	}
	base := filepath.Base(dir)
	return home != "" && filepath.Dir(dir) == filepath.Clean(home) && strings.HasPrefix(base, profilePrefix) && len(base) > len(profilePrefix)
}

// within reports whether path is dir or inside it.
func within(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// SkippedWarning is the Warning for entries that were passed over.
func SkippedWarning(tool string, skipped []string) string {
	if len(skipped) == 0 {
		return ""
	}
	return fmt.Sprintf("%s list --json: not used: %s", tool, strings.Join(skipped, "; "))
}

// Printable is s quoted for a one-line message: control characters and
// anything not printable escaped, and no more than 200 bytes of it. The
// names and directories of a profile list come from a configuration file
// and go to a terminal.
func Printable(s string) string {
	if len(s) > 200 {
		s = strings.ToValidUTF8(s[:200], "") + "…"
	}
	return strconv.Quote(s)
}
