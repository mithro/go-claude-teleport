package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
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
	got  ProfileListing
}

// NewProfileSource makes a source that calls list when first needed.
func NewProfileSource(list func() ProfileListing) *ProfileSource {
	return &ProfileSource{list: list}
}

// Listing is the host's answer; the zero ProfileListing for a nil source.
func (s *ProfileSource) Listing() ProfileListing {
	if s == nil || s.list == nil {
		return ProfileListing{}
	}
	s.once.Do(func() { s.got = s.list() })
	return s.got
}

// ParseProfileList reads the output of `claude-profile list --json` for a
// host whose home is home. Of that document only "profiles" is used, and
// of each profile only "name" and "dir" — both documented by claude-profile
// as always present (its README, "For other tools"). The document has no
// version field; a claude-profile whose output has no "profiles" list is
// treated as one this program cannot use.
//
// skipped names the entries that were passed over: one without a name, and
// one whose directory is not absolute (claude-profile prints an
// extra_profiles directory as its configuration has it, and a relative one
// means a different directory wherever it is read from).
func ParseProfileList(data []byte, home string) (profiles []Profile, skipped []string, err error) {
	var doc struct {
		Profiles *[]struct {
			Name string `json:"name"`
			Dir  string `json:"dir"`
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
			skipped = append(skipped, fmt.Sprintf("a profile without a name (dir %q)", e.Dir))
			continue
		case !filepath.IsAbs(e.Dir):
			skipped = append(skipped, fmt.Sprintf("%s (its directory %q is not absolute)", e.Name, e.Dir))
			continue
		case seen[e.Name]:
			continue
		}
		seen[e.Name] = true
		dir := filepath.Clean(e.Dir)
		profiles = append(profiles, Profile{Name: e.Name, Dir: dir, Default: e.Name == DefaultProfile && dir == DefaultConfigDir(home)})
	}
	return profiles, skipped, nil
}

// SkippedWarning is the Warning for entries ParseProfileList passed over.
func SkippedWarning(tool string, skipped []string) string {
	if len(skipped) == 0 {
		return ""
	}
	return fmt.Sprintf("%s list --json: not used: %s", tool, strings.Join(skipped, "; "))
}
