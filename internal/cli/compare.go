package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/mithro/go-claude-teleport/internal/claudecfg"
	"github.com/mithro/go-claude-teleport/internal/orchestrate"
	"github.com/mithro/go-claude-teleport/internal/remote"
	"github.com/mithro/go-claude-teleport/internal/session"
)

// resolveSessionCwdUsage resolves --session (if given) into a *session.Session,
// the cwd to compare from (the session's launch cwd, the environment's PWD,
// or the process cwd) and the usage scan for that session, shared by the
// local and remote compare-config branches below.
func (a *app) resolveSessionCwdUsage(sel string) (*session.Session, string, *session.Usage, error) {
	var s *session.Session
	var err error
	cwd := a.env["PWD"]
	if sel != "" {
		if s, err = a.resolveSession(strings.Fields(sel)); err != nil {
			return nil, "", nil, err
		}
		// The cwd preflight compares from: the project cwd, whose entry
		// supplies the project-scoped MCP servers and allowed tools. The
		// launch cwd of a session that changed directory usually has no
		// entry at all, so comparing from it drops those rows silently.
		cwd = s.ProjectCwd()
	} else if cwd == "" {
		if cwd, err = os.Getwd(); err != nil {
			return nil, "", nil, Exit(ExitFailed, "getwd: %v", err)
		}
	}
	var usage *session.Usage
	if s != nil {
		if usage, err = session.ScanUsage(s); err != nil {
			return nil, "", nil, Exit(ExitFailed, "%v", err)
		}
	}
	return s, cwd, usage, nil
}

// lookInPath finds bin in a PATH string (exec.LookPath consults the process
// environment; we must honour the environment handed to Main).
func lookInPath(pathEnv, bin string) (string, error) {
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		p := filepath.Join(dir, bin)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s: %w", bin, exec.ErrNotFound)
}

func envValue(env []string, key string) string {
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			return v
		}
	}
	return ""
}

// claudeVersionFn runs `claude --version` (the one subprocess besides tmux,
// spec §10) with the given environment; swappable in tests.
var claudeVersionFn = func(env []string) (string, error) {
	bin, err := lookInPath(envValue(env, "PATH"), "claude")
	if err != nil {
		return "", err
	}
	cmd := exec.Command(bin, "--version")
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("claude --version: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

func (a *app) envSlice() []string {
	out := make([]string, 0, len(a.env))
	for k, v := range a.env {
		out = append(out, k+"="+v)
	}
	return out
}

// localClaudeVersion prefers the running session's registry, then the
// transcript, then `claude --version`.
func (a *app) localClaudeVersion(s *session.Session) (string, error) {
	if s != nil && s.Registry != nil && s.Registry.Version != "" {
		return s.Registry.Version, nil
	}
	if s != nil && s.Version != "" {
		return s.Version, nil
	}
	return claudeVersionFn(a.envSlice())
}

func (a *app) compareConfigCmd() *cobra.Command {
	var sel, destHome, destCwd, destProfile, destConfigDir string
	var allowDrift bool
	var via, opts []string
	cmd := &cobra.Command{
		Use:   "compare-config <host> [--session <session>]",
		Short: "compare Claude configuration here with a destination and classify the drift",
		Long: `Prints the configuration drift table (hooks, permissions, MCP servers,
plugins, skills, sub-agents, model, CLAUDE.md, ...) between this host and
the destination. With --session only what that session used can block;
without it everything counts as used. Exit 3 when anything blocks unless
--allow-config-drift is given.

<host> may also be an absolute path to a Claude config directory on this
machine (with --dest-home for its home directory); the comparison then runs
entirely locally. Anything else is dialled as an ssh target (--via/-o work
as they do for a teleport).

For a remote <host>, --dest-cwd sets the working directory the REMOTE side
is inventoried under (project-scoped hooks/permissions/MCP servers are keyed
by cwd); it has no effect on the local branch above. Without it, the local
cwd is reused for the remote side too: if the same project lives under a
different path on the destination, this can report spurious project-scoped
MCP-server drift purely from the path mismatch — pass --dest-cwd to compare
against the project's actual path on the destination.

A remote <host> may hold several Claude config dirs (the profiles its
claude-profile lists; without it, ~/.claude and ~/.claude-NAME). The one
compared against is the one a teleport would put the session in:
--dest-profile NAME or --dest-config-dir DIR if given, else (with
--session) where that session already is on <host>, else the profile
named like the local one (by this machine's claude-profile), else the
host's default. Both directories and the reason are named on stderr
("comparing ... here with ... on <host> (why)"); stdout is the table or
the JSON report. A choice a teleport would refuse is refused here as well
(exit 3): a host's default that its claude-profile hides is not fallen
back to, and against a host whose claude is claude-profile's launcher,
where ~/.claude is reserved, --dest-profile NAME is needed unless a
same-named profile or the session itself is already there.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := args[0]
			// Check if target is remote (hostname) before doing other operations.
			info, statErr := os.Stat(target)
			switch {
			case !filepath.IsAbs(target):
				// A hostname: dial it over the Plan 02 remote transport.
				return a.compareConfigRemote(cmd, target, via, opts, sel, destCwd, destProfile, destConfigDir, allowDrift)
			case statErr != nil && !errors.Is(statErr, fs.ErrNotExist):
				// The path exists as far as the filesystem is concerned but Stat
				// itself failed (permissions, a symlink loop, ...): surface that,
				// don't silently reinterpret it as "must be a remote hostname".
				return Exit(ExitFailed, "stat %s: %v", target, statErr)
			case statErr != nil || !info.IsDir():
				return Exit(ExitUsage, "compare-config %s: remote comparison not implemented yet (an absolute config-dir path works locally)", target)
			}
			p, err := a.resolvePaths()
			if err != nil {
				return err
			}
			s, cwd, usage, err := a.resolveSessionCwdUsage(sel)
			if err != nil {
				return err
			}
			// The session's own config dir: it may be in any profile.
			if s != nil {
				p = s.Paths
			}
			ver, err := a.localClaudeVersion(s)
			if err != nil {
				return Exit(ExitFailed, "%v", err)
			}
			src, err := claudecfg.Collect(p, cwd, "local", ver)
			if err != nil {
				return Exit(ExitFailed, "%v", err)
			}
			// Build the destination Paths explicitly: NewPaths' CLAUDE_CONFIG_DIR
			// heuristic (GlobalJSON always inside ConfigDir) is wrong for a normal
			// home layout, where ~/.claude.json sits next to ~/.claude. With
			// --dest-home, prefer <destHome>/.claude.json when it exists; without
			// it (or when that file is absent) fall back to <target>/.claude.json,
			// as before.
			destHomeGiven := destHome != ""
			effectiveHome := destHome
			if effectiveHome == "" {
				effectiveHome = filepath.Dir(target)
			}
			dstPaths := session.Paths{Home: effectiveHome, ConfigDir: target, GlobalJSON: filepath.Join(target, ".claude.json")}
			if destHomeGiven {
				if fi, err := os.Stat(filepath.Join(effectiveHome, ".claude.json")); err == nil && !fi.IsDir() {
					dstPaths.GlobalJSON = filepath.Join(effectiveHome, ".claude.json")
				}
			}
			dst, err := claudecfg.Collect(dstPaths, cwd, target, ver)
			if err != nil {
				return Exit(ExitFailed, "%v", err)
			}
			rep := claudecfg.Compare(src, dst, usage)
			if allowDrift {
				rep = rep.Downgrade()
			}
			if a.json() {
				b, err := rep.JSON()
				if err != nil {
					return Exit(ExitFailed, "%v", err)
				}
				fmt.Fprintln(a.stdout, string(b))
			} else {
				rep.Render(a.stdout)
			}
			if rep.Blocking {
				return Exit(ExitRefused, "configuration drift would block a teleport")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&sel, "session", "", "session selector; limits blocking to what the session used")
	cmd.Flags().StringVar(&destHome, "dest-home", "", "home directory for a local destination config dir")
	cmd.Flags().StringVar(&destCwd, "dest-cwd", "", "cwd for the REMOTE inventory host (remote comparison only; default: reuse the local cwd)")
	cmd.Flags().StringVar(&destProfile, "dest-profile", "", "claude-profile profile to compare against on a remote <host> (default: the one a teleport would choose)")
	cmd.Flags().StringVar(&destConfigDir, "dest-config-dir", "", "Claude config dir to compare against on a remote <host>")
	cmd.Flags().BoolVar(&allowDrift, "allow-config-drift", false, "downgrade blocking drift to warnings")
	remoteFlags(cmd, &via, &opts)
	return cmd
}

// compareConfigRemote is the compareConfigCmd branch for a <host> that
// isn't a local config-dir path: it dials host over the Plan 02 remote
// transport and compares this machine's inventory with the remote's,
// keeping --session usage analysis, --allow-config-drift, --json and
// ExitRefused-on-blocking identical to the local branch above. destCwd, when
// set, is the cwd the REMOTE InventoryHost call uses (the local branch's cwd
// is unaffected); empty reuses the local cwd for both, per the Long text's
// documented limitation.
//
// Each side is one Claude config dir. Locally it is the session's own
// (with --session; it may live in any profile), else the environment's.
// On the host it is the one a teleport would choose, for the same reasons
// (orchestrate.ChooseDestConfigDir); the output names both and the reason.
func (a *app) compareConfigRemote(cmd *cobra.Command, host string, via, opts []string, sel, destCwd, destProfile, destConfigDir string, allowDrift bool) error {
	ctx := cmd.Context()
	p, err := a.resolvePaths()
	if err != nil {
		return err
	}
	if destProfile != "" && destConfigDir != "" {
		return Exit(ExitUsage, "--dest-profile and --dest-config-dir are mutually exclusive")
	}
	if destConfigDir != "" && !filepath.IsAbs(destConfigDir) {
		return Exit(ExitUsage, "--dest-config-dir must be absolute, got %q", destConfigDir)
	}
	s, cwd, usage, err := a.resolveSessionCwdUsage(sel)
	if err != nil {
		return err
	}
	if s != nil {
		p = s.Paths
	}
	dstCwd := cwd
	if destCwd != "" {
		dstCwd = destCwd
	}
	localOpts, closeProbe := serverLocalOptions(ctx, a.envSlice(), stderrLogf(a.stderr))
	defer closeProbe()
	local := remote.NewLocal(p, selfExe(), localOpts)
	localInfo, _ := local.Hello(ctx)
	src, err := local.InventoryHost(ctx, cwd, localInfo.ClaudeVersion)
	if err != nil {
		return Exit(ExitFailed, "local inventory: %v", err)
	}
	rc, closeRemote, err := openRemote(cmd, host, via, opts)
	if err != nil {
		return err
	}
	defer closeRemote()
	// The same gate preflight applies (orchestrate/preflight.go, ruling
	// R-P3-28c): two claude-teleport releases do not agree on the
	// inventory's wire shape, so a comparison across them reports drift
	// that is really a protocol difference. Refuse before any of it is
	// collected or rendered — exit 4, spec §5, exactly as a teleport
	// against the same peer would.
	if ri := rc.Info(); ri.Version != localInfo.Version {
		return fail(ExitUnreachable, "claude-teleport version mismatch: here %s, %s %s — install the same version on both hosts", localInfo.Version, host, ri.Version)
	}
	// The config dir a teleport to this host would use, chosen the same
	// way (orchestrate.ChooseDestConfigDir): asked for, else where the
	// session already is there, else the same-named profile, else the
	// host's default. What a teleport would refuse is refused here too,
	// with the same words — the comparison would otherwise be against a
	// directory no teleport ends up in.
	ri := rc.Info()
	choice := orchestrate.DestChoice{
		Host: ri.Hostname, Home: ri.Home, Profiles: ri.Profiles, Launcher: ri.ClaudeIsProfileLauncher,
		Default: rc.Paths().ConfigDir,
		// This host's own name for the directory: what its claude-profile
		// calls it, which the path alone does not show.
		SourceProfile: p.Profile().Name,
		DestProfile:   destProfile, DestConfigDir: destConfigDir,
	}
	if choice.Host == "" {
		choice.Host = host
	}
	if s != nil {
		choice.SessionID = s.ID
		if choice.Located, err = rc.LocateSession(ctx, s.ID); err != nil {
			return Exit(ExitFailed, "%s: locate session %s: %v", host, s.ID.Short(), err)
		}
	}
	remoteDir, why, err := orchestrate.ChooseDestConfigDir(choice)
	if err != nil {
		var re *orchestrate.RefusedError
		if errors.As(err, &re) {
			return Exit(ExitRefused, "a teleport to %s would be refused: %s", host, re.Reason)
		}
		return Exit(ExitFailed, "%v", err)
	}
	// Told even when the helper is there already: being told is what
	// makes a ~/.claude its claude-profile hides the helper's own.
	if err := rc.UseConfigDir(ctx, filepath.Clean(remoteDir)); err != nil {
		return Exit(ExitRefused, "%s: %v", host, err)
	}
	// Which two directories were compared, and why that one over there.
	// On stderr in both modes: stdout is the table or the JSON report, as
	// it was before there was a choice to explain, and whatever reads it
	// keeps working.
	fmt.Fprintf(a.stderr, "comparing %s here with %s on %s (%s)\n",
		orchestrate.DescribeDir(p.AllProfiles(), p.Home, p.ConfigDir), orchestrate.DescribeDir(ri.Profiles, ri.Home, rc.Paths().ConfigDir), host, why)
	dst, err := rc.InventoryHost(ctx, dstCwd, rc.Info().ClaudeVersion)
	if err != nil {
		return Exit(ExitFailed, "%s inventory: %v", host, err)
	}
	rep := claudecfg.Compare(src, dst, usage)
	if allowDrift {
		rep = rep.Downgrade()
	}
	if a.json() {
		b, err := rep.JSON()
		if err != nil {
			return Exit(ExitFailed, "%v", err)
		}
		fmt.Fprintln(a.stdout, string(b))
	} else {
		rep.Render(a.stdout)
	}
	if rep.Blocking {
		return Exit(ExitRefused, "configuration drift would block a teleport")
	}
	return nil
}
