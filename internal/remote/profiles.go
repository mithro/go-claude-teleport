package remote

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"

	"github.com/mithro/go-claude-teleport/internal/session"
)

// Ops for hosts with several Claude config dirs (claude-profile's
// ~/.claude-NAME profiles). An endpoint is rooted at ONE config dir at a
// time — every other op reads its sessions/, projects/, history.jsonl and
// global config from there — and these two let the driver find out which
// one a session needs and move the endpoint to it.
const (
	OpUseConfigDir  = "use-config-dir"
	OpLocateSession = "locate-session"
)

type useConfigDirArgs struct {
	Dir string `json:"dir"`
}

type locateSessionArgs struct {
	ID session.ID `json:"id"`
}
type locateSessionResult struct {
	Profiles []session.Profile `json:"profiles"`
}

var profileOps = map[string]handler{
	OpUseConfigDir: func(ctx context.Context, ep Endpoint, a json.RawMessage) (any, error) {
		v, err := decode[useConfigDirArgs](a)
		if err != nil {
			return nil, err
		}
		if err := ep.UseConfigDir(ctx, v.Dir); err != nil {
			return nil, err
		}
		return PathsResult{Paths: ep.Paths()}, nil
	},
	OpLocateSession: func(ctx context.Context, ep Endpoint, a json.RawMessage) (any, error) {
		v, err := decode[locateSessionArgs](a)
		if err != nil {
			return nil, err
		}
		ps, err := ep.LocateSession(ctx, v.ID)
		return locateSessionResult{Profiles: ps}, err
	},
}

// UseConfigDir re-roots this endpoint at another of the host's config
// dirs. Everything it does afterwards — resolving and inventorying the
// session, diffing and installing a manifest, merging the sessions index,
// history and the global config's project entry, reading the registry to
// confirm a resumed Claude — happens there.
//
// The directory comes from the driver, which on the destination means
// from the other host. It is therefore only ever one this host already
// has (session.Paths.KnownConfigDir): the one its own environment named,
// $HOME/.claude, a ~/.claude-NAME that Claude Code has used, or whatever
// this host's own claude-profile lists as a profile, wherever it is.
// Accepting any path would let a source decide where a destination writes
// "session files", which every other destination-side check exists to
// prevent.
//
// A profile that claude-profile hides (ignore_profiles) is not offered, but
// it is accepted here: the gate asks whether the directory is a Claude config dir of
// this host, and it still is (see KnownConfigDir for the argument).
func (l *Local) UseConfigDir(ctx context.Context, dir string) error {
	if dir == "" || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return &Error{Code: "usage", Message: fmt.Sprintf("use-config-dir: %q is not an absolute, clean path", dir)}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if dir != filepath.Clean(l.base.ConfigDir) && !l.paths.KnownConfigDir(dir) {
		msg := fmt.Sprintf("%s is not a Claude config dir on %s (known: %s); a profile must exist — be one `claude-profile list` shows there, or a ~/.claude-NAME Claude Code has used — before a session can be put in it",
			dir, l.Hostname, session.ProfileLabels(l.allProfilesLocked()))
		// The one place a claude-profile that could not be asked on THIS
		// host can be said to a driver on another: the refusal it most
		// likely caused.
		if w := l.base.Profiles.Listing().Warning; w != "" {
			msg += ". Note: " + w
		}
		return &Error{Code: "refused", Message: msg}
	}
	// Either way the result is Named (session.Paths.WithConfigDir): the
	// driver chose this directory, so it is the endpoint's own for every
	// op — Hello, ResolveSession, ListSessions, LocateSession — even where
	// it is a $HOME/.claude the host's claude-profile hides.
	if dir == filepath.Clean(l.base.ConfigDir) {
		l.paths = l.base.WithConfigDir(dir) // the paths exactly as the environment had them
	} else {
		l.paths = l.paths.WithConfigDir(dir)
	}
	return nil
}

// allPathsLocked is allProfilesLocked as Paths, each directory once.
// l.mu must be held.
func (l *Local) allPathsLocked() []session.Paths {
	seen := map[string]bool{}
	var all []session.Paths
	for _, pr := range l.allProfilesLocked() {
		dir := filepath.Clean(pr.Dir)
		if seen[dir] {
			continue
		}
		seen[dir] = true
		switch dir {
		case filepath.Clean(l.paths.ConfigDir):
			all = append(all, l.paths)
		case filepath.Clean(l.base.ConfigDir):
			all = append(all, l.base)
		default:
			all = append(all, l.paths.WithConfigDir(dir))
		}
	}
	return all
}

func (l *Local) allProfiles() []session.Profile {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.allProfilesLocked()
}

// allProfilesLocked is every profile of this host under every name it has
// (session.Paths.AllProfiles: one directory can have two), with the config
// dir the endpoint is rooted at first and the one it was created with
// among them. l.mu must be held.
//
// The exception is a $HOME/.claude that the host's claude-profile hides
// (session.Paths.OwnHidden). An endpoint starts there when its environment
// names nothing — every remote helper does — and that is not a choice
// anybody made: it is then neither searched nor reported. Once something
// has named it (UseConfigDir) it is the endpoint's own like any other.
func (l *Local) allProfilesLocked() []session.Profile {
	out := l.paths.AllProfiles()
	has := func(dir string) bool {
		for _, p := range out {
			if filepath.Clean(p.Dir) == filepath.Clean(dir) {
				return true
			}
		}
		return false
	}
	if !has(l.base.ConfigDir) && !l.base.OwnHidden() {
		out = append(out, l.base.Profile())
	}
	return out
}

// LocateSession lists the config dirs on this host holding a transcript
// for id (session.LocateSession).
//
// It looks in one directory more than is searched or reported otherwise:
// a $HOME/.claude that the host's claude-profile hides. The question here
// is whether putting the session somewhere would make a SECOND copy of
// it, and a copy in $HOME/.claude is one a plain `claude --resume` there
// finds, hidden or not. Looking is not offering.
func (l *Local) LocateSession(ctx context.Context, id session.ID) ([]session.Profile, error) {
	l.mu.Lock()
	all := l.allPathsLocked()
	def := session.DefaultConfigDir(l.base.Home)
	found := false
	for _, p := range all {
		found = found || filepath.Clean(p.ConfigDir) == def
	}
	if !found {
		if filepath.Clean(l.base.ConfigDir) == def {
			all = append(all, l.base)
		} else {
			all = append(all, l.paths.WithConfigDir(def))
		}
	}
	l.mu.Unlock()
	return session.LocateSessionIn(all, id)
}

func (c *Client) UseConfigDir(ctx context.Context, dir string) error {
	var pr PathsResult
	if err := c.call(ctx, OpUseConfigDir, useConfigDirArgs{Dir: dir}, &pr); err != nil {
		return err
	}
	c.mu.Lock()
	c.paths = pr.Paths
	c.info.ConfigDir = pr.Paths.ConfigDir
	c.mu.Unlock()
	return nil
}

func (c *Client) LocateSession(ctx context.Context, id session.ID) ([]session.Profile, error) {
	var out locateSessionResult
	if err := c.call(ctx, OpLocateSession, locateSessionArgs{ID: id}, &out); err != nil {
		return nil, err
	}
	return out.Profiles, nil
}
