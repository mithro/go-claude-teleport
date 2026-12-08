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
// $HOME/.claude, or a ~/.claude-NAME that Claude Code has used. Accepting
// any path would let a source decide where a destination writes "session
// files", which every other destination-side check exists to prevent.
func (l *Local) UseConfigDir(ctx context.Context, dir string) error {
	if dir == "" || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return &Error{Code: "usage", Message: fmt.Sprintf("use-config-dir: %q is not an absolute, clean path", dir)}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	known := false
	for _, p := range l.allPathsLocked() {
		if filepath.Clean(p.ConfigDir) == dir {
			known = true
		}
	}
	if !known {
		return &Error{Code: "refused", Message: fmt.Sprintf("%s is not a Claude config dir on %s (known: %s); a profile must exist — and have been used by Claude Code — before a session can be put in it",
			dir, l.Hostname, session.ProfileLabels(profilesOf(l.allPathsLocked())))}
	}
	if dir == filepath.Clean(l.base.ConfigDir) {
		l.paths = l.base // exactly as the environment had it
	} else {
		l.paths = l.paths.WithConfigDir(dir)
	}
	return nil
}

// allPathsLocked is every config dir of this host, the current one first:
// what discovery finds from where the endpoint is now, plus the one it
// was created with. l.mu must be held.
func (l *Local) allPathsLocked() []session.Paths {
	all := l.paths.AllPaths()
	for _, p := range all {
		if filepath.Clean(p.ConfigDir) == filepath.Clean(l.base.ConfigDir) {
			return all
		}
	}
	return append(all, l.base)
}

func (l *Local) allProfiles() []session.Profile {
	l.mu.Lock()
	defer l.mu.Unlock()
	return profilesOf(l.allPathsLocked())
}

func profilesOf(all []session.Paths) []session.Profile {
	out := make([]session.Profile, 0, len(all))
	for _, p := range all {
		out = append(out, p.Profile())
	}
	return out
}

// LocateSession lists the config dirs on this host holding a transcript
// for id (session.LocateSession).
func (l *Local) LocateSession(ctx context.Context, id session.ID) ([]session.Profile, error) {
	l.mu.Lock()
	all := l.allPathsLocked()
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
