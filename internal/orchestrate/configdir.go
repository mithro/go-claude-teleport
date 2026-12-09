package orchestrate

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/mithro/go-claude-teleport/internal/job"
	"github.com/mithro/go-claude-teleport/internal/remote"
	"github.com/mithro/go-claude-teleport/internal/session"
	"github.com/mithro/go-claude-teleport/internal/transfer"
)

// A host can hold several Claude config dirs (claude-profile's
// ~/.claude-NAME profiles) and a session lives in exactly one. An endpoint
// is rooted at one config dir at a time, so before anything else is asked
// of it, each endpoint has to be moved to the one this teleport is about:
// the source's is wherever the session was found, the destination's is
// chosen below. Both are recorded in Options so that every later process
// working on the job — the detached runner, continue, abandon — roots its
// endpoints the same way (Bind).

// Bind re-roots both endpoints at the config dirs o records. It is a no-op
// for an endpoint already there, and for a side o says nothing about (a
// plan stored by a version that predates profiles).
func Bind(ctx context.Context, o Options, src, dst remote.Endpoint) error {
	if err := useConfigDir(ctx, src, o.SourceConfigDir); err != nil {
		return fmt.Errorf("source config dir: %w", err)
	}
	if err := useConfigDir(ctx, dst, o.DestConfigDir); err != nil {
		return fmt.Errorf("destination config dir: %w", err)
	}
	return nil
}

// useConfigDir roots ep at dir. The endpoint is told even when it is
// there already: being told is what makes the directory the endpoint's
// own where the host's claude-profile hides it (a $HOME/.claude every
// helper starts at), and `continue` and `abandon` of a job in such a
// directory need exactly that.
func useConfigDir(ctx context.Context, ep remote.Endpoint, dir string) error {
	if dir == "" {
		return nil
	}
	return ep.UseConfigDir(ctx, filepath.Clean(dir))
}

// BindSourceChoice roots the source endpoint at the config dir the user
// named for it (--source-config-dir with --from; with --to the source is
// this machine and --config-dir did it already), before the session is
// looked for: it is how a session in a directory the source hides is
// reached. Nothing to do when none was named.
func BindSourceChoice(ctx context.Context, o Options, src remote.Endpoint) error {
	if o.Direction != "from" || o.SourceConfigDir == "" {
		return nil
	}
	if err := useConfigDir(ctx, src, o.SourceConfigDir); err != nil {
		if msg, ok := refusalMessage(err); ok {
			return refusef("--source-config-dir: %s", msg)
		}
		return fmt.Errorf("source config dir: %w", err)
	}
	return nil
}

func sameDir(a, b string) bool { return filepath.Clean(a) == filepath.Clean(b) }

// holds reports whether dir is one of the directories in profiles. known
// is the host's own list of its profiles (HostInfo.Profiles), which says
// what each directory really is once symlinks are resolved there: a
// session found in ~/.claude is in ~/.claude-work too when the first is a
// symlink to the second, and only that host can tell.
func holds(profiles []session.Profile, dir string, known []session.Profile) bool {
	real := filepath.Clean(dir)
	for _, k := range known {
		if sameDir(k.Dir, dir) {
			real = k.RealDir()
		}
	}
	for _, p := range profiles {
		if sameDir(p.Dir, dir) || p.RealDir() == real {
			return true
		}
	}
	return false
}

// listedAt is the entries of a host's list of profiles for the config
// dir dir: none when the host does not list it, several when it has the
// directory under more than one name.
func listedAt(known []session.Profile, dir string) []session.Profile {
	var out []session.Profile
	for _, k := range known {
		if sameDir(k.Dir, dir) {
			out = append(out, k)
		}
	}
	return out
}

func profileDirs(profiles []session.Profile) string {
	dirs := make([]string, 0, len(profiles))
	for _, p := range profiles {
		dirs = append(dirs, p.Dir)
	}
	return strings.Join(dirs, ", ")
}

// usableLabels names the profiles of a host that claude-profile's
// launcher will start a session in: every one but ~/.claude and the
// reserved ones.
func usableLabels(profiles []session.Profile, home string) string {
	var ok []session.Profile
	for _, p := range profiles {
		if p.Name != "" && !p.Default && !p.Reserved && !sameDir(p.Dir, session.DefaultConfigDir(home)) {
			ok = append(ok, p)
		}
	}
	return session.ProfileLabels(ok)
}

// describeDir names a config dir for a message: "DIR (profile NAME)".
// known is the list of profiles of the host the directory is on
// (HostInfo.Profiles): only that host knows what its claude-profile
// configuration calls a directory.
func describeDir(known []session.Profile, home, dir string) string {
	if name := session.NameOfDir(known, home, dir); name != "" {
		return fmt.Sprintf("%s (profile %s)", dir, name)
	}
	return dir
}

// bindSource roots the source endpoint where the session was found
// (ResolveSession looks in every config dir) and records it.
func (p *Plan) bindSource(ctx context.Context, src remote.Endpoint) error {
	dir := p.Session.Paths.ConfigDir
	if dir == "" {
		dir = src.Paths().ConfigDir
	}
	if err := useConfigDir(ctx, src, dir); err != nil {
		return err
	}
	p.Options.SourceConfigDir = dir
	p.SourceInfo.ConfigDir = dir
	return nil
}

// DestChoice is everything the choice of a destination config dir depends
// on. It is a value, not an endpoint, so that whatever needs the answer a
// teleport would give — the teleport itself, and compare-config — asks the
// same question.
type DestChoice struct {
	Host, Home string            // the destination's hostname and $HOME
	Profiles   []session.Profile // its config dirs, as it reports them (HostInfo.Profiles)
	Launcher   bool              // its `claude` is claude-profile's launcher
	Default    string            // the config dir its own environment names
	// SessionID and Located say where the session already is on the
	// destination (LocateSession). Both are empty when no session is
	// being considered.
	SessionID session.ID
	Located   []session.Profile
	// SourceProfile is the name the SOURCE host gives the session's config
	// dir (session.NameOfDir over its HostInfo.Profiles); "" when it has
	// none there.
	SourceProfile string
	// DestProfile and DestConfigDir are what the user asked for.
	DestProfile, DestConfigDir string
}

// ChooseDestConfigDir picks the destination's config dir and says why.
//
// In order:
//  1. what the user asked for (--dest-config-dir, --dest-profile);
//  2. where the session already is on the destination — a second copy in
//     another profile would fork it, and is exactly how a re-run used to
//     leave a duplicate in ~/.claude;
//  3. the profile with the same name as the source's, when the
//     destination has one — an account's sessions stay with that account;
//  4. the config dir the destination's own environment names.
//
// Refused (a *RefusedError), with the profiles to choose from, when the
// answer cannot work: an unknown profile, a session that already lives
// somewhere else than the user asked for, one that lives in several
// places, and a default that the destination's claude-profile hides
// (nobody chose it).
//
// On a host whose `claude` is claude-profile's launcher more is refused,
// because the launcher decides what can be resumed and the teleport would
// otherwise get all the way to its start step and fail there:
//   - ~/.claude, and any profile that is the same directory under another
//     name or lies inside it ("reserved" in claude-profile's list): the
//     launcher keeps them for Claude Desktop and starts nothing there
//     (its internal/cli/launcher.go: "nothing is started in Claude
//     Desktop's"). There is no name such a directory can be resumed
//     under, so it is never swapped for one;
//   - a directory that is not a profile in the launcher's own list (one
//     it hides, named with --dest-config-dir): its --resume looks the
//     session up in its own profiles only, and would not find it.
func ChooseDestConfigDir(c DestChoice) (dir, why string, err error) {
	host, home, profiles, located, id := c.Host, c.Home, c.Profiles, c.Located, c.SessionID
	var want string
	switch {
	case c.DestConfigDir != "":
		want, why = filepath.Clean(c.DestConfigDir), "asked for with --dest-config-dir"
	case c.DestProfile != "":
		pr, ok := session.FindProfile(profiles, c.DestProfile)
		if !ok {
			return "", "", refusef("%s has no profile %q (profiles there: %s)", host, c.DestProfile, session.ProfileLabels(profiles))
		}
		want, why = pr.Dir, "asked for with --dest-profile"
	}
	switch {
	case want != "":
		if len(located) > 0 && !holds(located, want, profiles) {
			return "", "", refusef("session %s already exists on %s in %s; installing it into %s as well would fork it. Teleport into the profile that has it, or move it first (claude-profile migrate --move)",
				id.Short(), host, profileDirs(located), describeDir(profiles, home, want))
		}
	case len(located) == 1:
		want, why = located[0].Dir, "the session already exists there"
	case len(located) > 1:
		return "", "", refusef("session %s exists in %d config dirs on %s (%s); say which one to use with --dest-profile NAME or --dest-config-dir DIR",
			id.Short(), len(located), host, profileDirs(located))
	default:
		srcName := c.SourceProfile
		if pr, ok := session.FindProfile(profiles, srcName); ok && srcName != session.DefaultProfile {
			want, why = pr.Dir, "the profile with the same name as the source's"
		} else {
			want, why = c.Default, "the destination's own default"
			if srcName != "" && srcName != session.DefaultProfile {
				why = fmt.Sprintf("the destination's own default: it has no profile %q", srcName)
			}
			// The default nobody named, on a host that does not count it
			// among its profiles: claude-profile hides it there
			// (ignore_profiles). What is hidden is not chosen unasked.
			if len(listedAt(profiles, want)) == 0 {
				return "", "", refusef("%s is the default config dir on %s, and claude-profile hides it there; say where the session should go with --dest-profile NAME (profiles on %s: %s) or --dest-config-dir DIR",
					want, host, host, session.ProfileLabels(profiles))
			}
		}
	}
	if c.Launcher {
		at := listedAt(profiles, want)
		reserved, usable := sameDir(want, session.DefaultConfigDir(home)), false
		alias := ""
		for _, k := range at {
			if k.Reserved && !k.Default {
				reserved, alias = true, k.Name
			}
			usable = usable || k.Name != ""
		}
		switch {
		case reserved:
			what := want
			if alias != "" && !sameDir(want, session.DefaultConfigDir(home)) {
				what = fmt.Sprintf("%s (profile %s: it is %s under another name, or inside it)", want, alias, session.DefaultConfigDir(home))
			}
			msg := fmt.Sprintf("`claude` on %s is claude-profile, which keeps %s for Claude Desktop and will not resume a session there; choose a profile with --dest-profile NAME (profiles on %s: %s)",
				host, what, host, usableLabels(profiles, home))
			if holds(located, want, profiles) {
				msg += fmt.Sprintf(". The session is already in %s: move it into a profile first (claude-profile migrate --move --from default --to NAME %s)", want, id)
			}
			return "", "", refusef("%s", msg)
		case !usable:
			return "", "", refusef("`claude` on %s is claude-profile, which resumes a session only in a profile of its own list, and %s is not one (it is hidden there, or was never a profile); choose a profile with --dest-profile NAME (profiles on %s: %s)",
				host, want, host, usableLabels(profiles, home))
		}
	}
	return want, why, nil
}

// DescribeDir names a config dir for a message: "DIR (profile NAME)".
// known is the list of profiles of the host the directory is on.
func DescribeDir(known []session.Profile, home, dir string) string {
	return describeDir(known, home, dir)
}

// bindDest chooses the destination's config dir (ChooseDestConfigDir),
// roots the destination endpoint there and records the choice and the
// reason for it.
func (p *Plan) bindDest(ctx context.Context, o Options, dst remote.Endpoint) error {
	located, err := dst.LocateSession(ctx, p.Session.ID)
	if err != nil {
		return err
	}
	want, why, err := ChooseDestConfigDir(DestChoice{
		Host: p.DestInfo.Hostname, Home: p.DestInfo.Home, Profiles: p.DestInfo.Profiles,
		Launcher: p.DestInfo.ClaudeIsProfileLauncher, Default: dst.Paths().ConfigDir,
		SessionID: p.Session.ID, Located: located,
		// The source's name for its directory, which its own list of
		// profiles carries: an extra_profiles entry has a name its path
		// does not show.
		SourceProfile: session.NameOfDir(p.SourceInfo.Profiles, p.SourceInfo.Home, p.Options.SourceConfigDir),
		DestProfile:   o.DestProfile, DestConfigDir: o.DestConfigDir,
	})
	if err != nil {
		return err
	}
	if err := useConfigDir(ctx, dst, want); err != nil {
		if msg, ok := refusalMessage(err); ok {
			return refusef("%s", msg)
		}
		return err
	}
	p.Options.DestConfigDir = want
	p.DestInfo.ConfigDir = want
	p.DestConfigWhy = why
	return nil
}

// adoptMovedSession handles a session that changed config dir on the
// destination between two runs of one job — typically installed by an
// earlier attempt and then moved into a profile by hand (claude-profile
// migrate --move) because the start step could not resume it where it
// was. Carrying on regardless would find nothing at the planned paths and
// install the whole session a second time, next to the one that moved.
//
// When it now lives in exactly one other config dir, the job follows it
// there: the plan and the manifest are re-pointed and the destination is
// re-rooted, so the remaining steps verify and merge against the copy
// that exists. When it lives in several, the job stops and says so.
func adoptMovedSession(ctx context.Context, p *Plan, j *job.Journal, src, dst remote.Endpoint, logf func(string, ...any)) error {
	if p.Session == nil {
		return nil
	}
	located, err := dst.LocateSession(ctx, p.Session.ID)
	if err != nil {
		return err
	}
	cur := dst.Paths().ConfigDir
	host, home := p.DestInfo.Hostname, p.DestInfo.Home
	if len(located) == 0 {
		return nil
	}
	if holds(located, cur, p.DestInfo.Profiles) {
		if len(located) > 1 {
			logf("note: session %s exists in %d config dirs on %s (%s); this job works on the copy in %s", p.Session.ID.Short(), len(located), host, profileDirs(located), cur)
		}
		return nil
	}
	if len(located) > 1 {
		return fmt.Errorf("session %s is no longer in %s on %s: it now exists in %d other config dirs (%s). Nothing was installed again. Remove the copies that should not exist, then run claude-teleport continue %s",
			p.Session.ID.Short(), cur, host, len(located), profileDirs(located), p.JobID)
	}
	to := located[0].Dir
	logf("session %s is no longer in %s on %s: it was moved to %s. Following it there instead of installing a second copy.", p.Session.ID.Short(), cur, host, describeDir(p.DestInfo.Profiles, home, to))
	if err := dst.UseConfigDir(ctx, to); err != nil {
		return fmt.Errorf("follow the session to %s: %w", to, err)
	}
	if err := p.retargetDest(cur, to); err != nil {
		return err
	}
	raw, err := p.ToJSON()
	if err != nil {
		return err
	}
	j.Plan = raw
	if err := j.Save(); err != nil {
		return err
	}
	if err := src.JournalPut(ctx, j); err != nil {
		return fmt.Errorf("journal put (source): %w", err)
	}
	if err := dst.JournalPut(ctx, j); err != nil {
		return fmt.Errorf("journal put (destination): %w", err)
	}
	return nil
}

// retargetDest re-points everything in the plan that names a path under
// the destination config dir from to another one: the manifest's
// destination paths and the merge inputs.
//
// Only WHERE things go changes — placement. The path map is NOT touched:
// it also decides what the CONTENT of a rewritten file says, and the files
// that moved hold content rewritten for the directory they were first
// installed in (a move between profiles copies them byte for byte). The
// manifest is rebuilt from the path map whenever the source pane is
// captured again, so a map re-pointed at the new directory would produce
// different bytes, and hashes, for every transcript that mentions a path
// under the config dir; the moved copy would then read as a diverged one.
// Instead the directory the content was planned for is remembered
// (DestMovedFrom) and every manifest built later has its destination
// paths moved the same way (placeMoved).
func (p *Plan) retargetDest(from, to string) error {
	swap := session.NewPathMap(session.Mapping{From: from, To: to})
	m, err := transfer.Load(p.ManifestPath)
	if err != nil {
		return fmt.Errorf("retarget manifest: %w", err)
	}
	moveSessionEntries(m, swap)
	if err := m.Save(p.ManifestPath); err != nil {
		return fmt.Errorf("retarget manifest: %w", err)
	}
	if p.DestMovedFrom == "" {
		p.DestMovedFrom = from
	}
	if sameDir(p.DestMovedFrom, to) { // moved back to where it was planned
		p.DestMovedFrom = ""
	}
	if p.Extras != nil {
		if p.Extras.IndexEntry != nil {
			p.Extras.IndexEntry.FullPath = swap.ApplyPath(p.Extras.IndexEntry.FullPath)
		}
		for i := range p.Extras.Memory {
			p.Extras.Memory[i].Dst = swap.ApplyPath(p.Extras.Memory[i].Dst)
		}
	}
	for i := range p.Collisions {
		p.Collisions[i].Dst = swap.ApplyPath(p.Collisions[i].Dst)
	}
	p.Options.DestConfigDir = to
	p.DestInfo.ConfigDir = to
	p.DestConfigWhy = "the session was moved there on the destination"
	return nil
}

// placeMoved gives a freshly built manifest the placement of a session
// that was followed to another config dir (retargetDest): the path map
// still places session files under the directory the job first planned
// for, and they belong where the session is now.
func (p *Plan) placeMoved(m *transfer.Manifest) {
	if p.DestMovedFrom == "" || sameDir(p.DestMovedFrom, p.Options.DestConfigDir) {
		return
	}
	moveSessionEntries(m, session.NewPathMap(session.Mapping{From: p.DestMovedFrom, To: p.Options.DestConfigDir}))
}

// MovedDest reports the move a job followed on the destination, for the
// one thing that still needs both ends of it: deleting what the job
// installed (abandon --delete-destination-files), whose record on the
// destination names the files where they were written. nil when the
// session is where the job first put it.
//
// From is the directory the job FIRST installed into. A session moved
// twice (A to B, then B to C) is reported as A to C; anything installed
// while it sat in B is recorded under B and is not matched.
func (p *Plan) MovedDest() *transfer.Moved {
	from, to := p.DestMovedFrom, p.Options.DestConfigDir
	if from == "" || to == "" || sameDir(from, to) {
		return nil
	}
	return &transfer.Moved{From: filepath.Clean(from), To: filepath.Clean(to)}
}

// moveSessionEntries applies swap to the destination of everything but
// repository content. A move between profiles takes the session's files;
// a repository that happens to sit inside the old config dir (someone
// working on ~/.claude itself) stays where it is.
func moveSessionEntries(m *transfer.Manifest, swap session.PathMap) {
	for i := range m.Entries {
		if c := m.Entries[i].Category; c == session.CatRepo || c == session.CatWorktree {
			continue
		}
		m.Entries[i].Dst = swap.ApplyPath(m.Entries[i].Dst)
	}
}
