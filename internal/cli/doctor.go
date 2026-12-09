package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/mithro/go-claude-teleport/internal/bootstrap"
	"github.com/mithro/go-claude-teleport/internal/orchestrate"
	"github.com/mithro/go-claude-teleport/internal/remote"
	"github.com/mithro/go-claude-teleport/internal/session"
	"github.com/mithro/go-claude-teleport/internal/sshx"
	"github.com/mithro/go-claude-teleport/internal/tmuxx"
	"github.com/mithro/go-claude-teleport/internal/version"
	"github.com/mithro/go-multi-binary/fatblob"
)

type check struct {
	name, detail string
	ok           bool
	// warn marks a row that is not a failure (ok is true, doctor's exit
	// status does not change) and is not fine either: it prints as "warn".
	warn bool
}

// localChecks runs the doctor checks that need no remote host. It never
// reads .credentials.json or sessions/*.key, and never prints a secret
// VALUE — "logged in" is inferred from file existence only (ruling: doctor
// must not surface credential contents).
func (a *app) localChecks() []check {
	var cs []check
	// Whether this binary is fat decides if it can install the helper onto a
	// remote that lacks it (zero-install cross-arch teleport).
	if img, err := fatblob.ReadSelf(); err != nil {
		cs = append(cs, check{name: "local claude-teleport", detail: version.Version + " (could not read self: " + err.Error() + ")", ok: true})
	} else if arches, err := bootstrap.Arches(img); err != nil {
		cs = append(cs, check{name: "local claude-teleport", detail: version.Version + " (not a fat binary; remotes must have claude-teleport installed)", ok: true})
	} else {
		cs = append(cs, check{name: "local claude-teleport", detail: fmt.Sprintf("%s (fat: carries %s; can bootstrap a remote helper)", version.Version, strings.Join(arches, ", ")), ok: true})
	}
	env := a.envSlice()
	pathLookup := func(bin string) (string, error) { return lookInPath(a.env["PATH"], bin) }
	if p, err := pathLookup("claude"); err != nil {
		cs = append(cs, check{name: "claude on PATH", detail: "not found (install Claude Code and log in)", ok: false})
	} else if v, err := claudeVersionFn(env); err != nil {
		cs = append(cs, check{name: "claude on PATH", detail: p + " but --version failed: " + err.Error(), ok: false})
	} else {
		cs = append(cs, check{name: "claude on PATH", detail: p + " (" + v + ")", ok: true})
	}
	if p, err := pathLookup("tmux"); err != nil {
		cs = append(cs, check{name: "tmux on PATH", detail: "not found (optional: needed to move tmux windows)", ok: true})
	} else {
		cs = append(cs, check{name: "tmux on PATH", detail: p, ok: true})
	}
	paths, err := a.resolvePaths()
	if err != nil {
		return append(cs, check{name: "config dir", detail: err.Error(), ok: false})
	}
	// A host with claude-profile keeps its sessions in ~/.claude-NAME and
	// may never have used ~/.claude at all, so "this one config dir has no
	// projects/" is only a failure when no config dir on the host has any.
	// Before anything asks for the list: see profileSourceCheck.
	source := profileSourceCheck(paths)
	profiles := paths.AllProfiles()
	var used []string
	for _, q := range paths.DistinctPaths() {
		if fi, err := os.Stat(q.ProjectsDir()); err == nil && fi.IsDir() {
			used = append(used, q.Profile().Label())
		}
	}
	if fi, err := os.Stat(paths.ProjectsDir()); err == nil && fi.IsDir() {
		cs = append(cs, check{name: "config dir", detail: paths.ConfigDir, ok: true})
	} else if len(used) > 0 {
		cs = append(cs, check{name: "config dir", detail: paths.ConfigDir + " has no projects/, but other profiles do (see below)", ok: true})
	} else {
		cs = append(cs, check{name: "config dir", detail: paths.ConfigDir + " has no projects/ (has Claude ever run here?)", ok: false})
	}
	if len(profiles) > 1 {
		cs = append(cs, check{name: "profiles", detail: fmt.Sprintf("%d config dirs: %s; with sessions: %s", len(profiles), session.ProfileLabels(profiles), strings.Join(used, ", ")), ok: true})
	}
	cs = append(cs, source...)
	if lp, err := pathLookup("claude"); err == nil {
		if real, rerr := filepath.EvalSymlinks(lp); rerr == nil && filepath.Base(real) == "claude-profile" {
			cs = append(cs, check{name: "claude launcher", detail: lp + " is claude-profile: it starts each session in its profile and keeps " + session.DefaultConfigDir(paths.Home) + " for Claude Desktop", ok: true})
		}
	}
	if _, err := os.Stat(paths.GlobalJSON); err != nil {
		cs = append(cs, check{name: "global json", detail: paths.GlobalJSON + " absent (Claude has not run, or a different CLAUDE_CONFIG_DIR)", ok: true})
	} else {
		cs = append(cs, check{name: "global json", detail: paths.GlobalJSON, ok: true})
	}
	if err := os.MkdirAll(paths.DataDir, 0o700); err != nil {
		cs = append(cs, check{name: "data dir writable", detail: err.Error(), ok: false})
	} else if f, err := os.CreateTemp(paths.DataDir, ".doctor-*"); err != nil {
		cs = append(cs, check{name: "data dir writable", detail: err.Error(), ok: false})
	} else {
		f.Close()
		os.Remove(f.Name())
		cs = append(cs, check{name: "data dir writable", detail: paths.DataDir, ok: true})
	}
	// ruling R-P3-23c: two brief-mandated checks missing from the first
	// round — tmux servers reachable under the socket dir, and an ssh
	// agent available (needed for any remote host that isn't purely
	// IdentityFile-authenticated).
	socketDir := tmuxSocketDir(env)
	if servers, err := tmuxx.ListServers(socketDir); err != nil {
		cs = append(cs, check{name: "tmux servers", detail: err.Error(), ok: false})
	} else {
		cs = append(cs, check{name: "tmux servers", detail: fmt.Sprintf("%d under %s (%s)", len(servers), socketDir, strings.Join(servers, ", ")), ok: true})
	}
	// R-P3-23g: a missing SSH_AUTH_SOCK is a WARNING, never a reason to
	// fail doctor on its own — an IdentityFile-only setup (no agent) is a
	// perfectly normal, fully working configuration.
	sock := a.env["SSH_AUTH_SOCK"]
	cs = append(cs, check{name: "SSH_AUTH_SOCK", detail: sockDetail(sock), ok: true})
	return cs
}

// profileSourceCheck says where the list of profiles above came from:
// this host's claude-profile (`claude-profile list --json`), or the
// ~/.claude-NAME naming pattern. A claude-profile that is installed but
// could not be asked is a WARNING and never a failure: claude-teleport
// carries on with the naming pattern, and this is the place that says so.
// Nothing is printed for a host without claude-profile.
func profileSourceCheck(paths session.Paths) []check {
	l := paths.Profiles.Quiet() // the row is the warning: not on stderr as well
	switch {
	case !l.FromTool && l.Warning != "":
		return []check{{name: "profile source", detail: l.Warning, ok: true, warn: true}}
	case l.Warning != "":
		return []check{{name: "profile source", detail: l.Tool + " list --json; " + l.Warning, ok: true, warn: true}}
	case l.FromTool:
		return []check{{name: "profile source", detail: l.Tool + " list --json", ok: true}}
	}
	return nil
}

func sockDetail(sock string) string {
	if sock == "" {
		return "not set (agent keys unavailable; fine if every remote uses -o IdentityFile)"
	}
	return sock
}

// remoteChecks dials host and runs the same kind of checks against it: it
// takes an already-connected remote.Endpoint so the logic is testable
// against an in-process Local standing in for "the remote host" (as the
// rest of Plan 03 does), with the real ssh dial living entirely in
// sshConfigCheck reports which keywords ~/.ssh/config sets for host that the
// teleport does not act on. They are valid ssh_config, so this is never a
// failure — it is the one place the gap between what the config asks for and
// what a teleport does is said out loud.
func (a *app) sshConfigCheck(host string, opts []string) check {
	overrides := map[string]string{}
	for _, o := range opts {
		if k, v, ok := strings.Cut(o, "="); ok && k != "" {
			overrides[k] = v
		}
	}
	cfg, err := loadSSHConfig(a.env["HOME"], overrides, func(string, ...any) {})
	if err != nil {
		return check{name: "ssh_config", detail: err.Error(), ok: false}
	}
	if cfg == nil {
		return check{name: "ssh_config", detail: "no ~/.ssh/config to read", ok: true}
	}
	ignored := sshx.IgnoredKeywords(cfg, host)
	if len(ignored) == 0 {
		return check{name: "ssh_config", detail: "every keyword it sets for " + host + " is acted on", ok: true}
	}
	return check{name: "ssh_config", detail: fmt.Sprintf("set for %s but not acted on: %s",
		host, strings.Join(ignored, ", ")), ok: true}
}

// newDoctorCmd's RunE.
func remoteChecks(ctx context.Context, ep remote.Endpoint, host string) ([]check, remote.HostInfo, error) {
	hi, err := ep.Hello(ctx)
	if err != nil {
		return nil, hi, fmt.Errorf("hello %s: %w", host, err)
	}
	var cs []check
	cs = append(cs, check{name: "remote claude-teleport", detail: fmt.Sprintf("%s (local %s)", hi.Version, version.Version), ok: hi.Version == version.Version})
	// M2: hi.ClaudeVersionErr ("claude --version" failed even though the
	// binary was found) must be surfaced, not swallowed by only checking
	// HasClaude.
	claudeDetail := hi.ClaudeVersion
	switch {
	case hi.ClaudeVersionErr != "":
		claudeDetail = fmt.Sprintf("found but --version failed: %s", hi.ClaudeVersionErr)
	case !hi.HasClaude:
		// HK-3: name every location resolveExe tried (remote.ClaudeSearchLocations,
		// built from the same lists resolveExe itself walks) rather than
		// leaving this row blank.
		claudeDetail = "not found (tried " + remote.ClaudeSearchLocations() + ")"
	}
	// HK-3: name which path resolveExe used, so a claude found only via a
	// $HOME/.local/bin (etc.) fallback — rather than the remote process's
	// own PATH — is visible here instead of just "ok".
	if hi.ClaudePath != "" {
		claudeDetail = fmt.Sprintf("%s (%s)", claudeDetail, hi.ClaudePath)
	}
	cs = append(cs, check{name: "remote claude", detail: claudeDetail, ok: hi.HasClaude && hi.ClaudeVersionErr == ""})
	cs = append(cs, check{name: "remote tmux", detail: fmt.Sprintf("present: %v", hi.HasTmux), ok: true})
	cs = append(cs, check{name: "remote claude-resume", detail: fmt.Sprintf("present: %v; home %s; config %s", hi.HasClaudeResume, hi.Home, hi.ConfigDir), ok: true})
	// Which config dirs the host has, and whether a teleport can use its
	// default one: claude-profile's launcher refuses to resume a session
	// in ~/.claude, so a teleport to such a host needs a profile.
	profDetail := fmt.Sprintf("%d: %s", len(hi.Profiles), session.ProfileLabels(hi.Profiles))
	switch {
	case hi.ClaudeIsProfileLauncher:
		profDetail += "; `claude` there is claude-profile, so a teleport needs a profile other than default (same-named as the source's, or --dest-profile)"
	case hi.HasClaudeProfile:
		profDetail += "; claude-profile is installed"
	}
	cs = append(cs, check{name: "remote profiles", detail: profDetail, ok: true})
	if hi.ProfilesWarning != "" {
		cs = append(cs, check{name: "remote profile source", detail: hi.ProfilesWarning, ok: true, warn: true})
	}
	rows, lerr := ep.ListSessions(ctx)
	sessDetail := fmt.Sprintf("%d listable", len(rows))
	if lerr != nil {
		sessDetail = lerr.Error()
	}
	cs = append(cs, check{name: "remote sessions", detail: sessDetail, ok: lerr == nil})
	return cs, hi, nil
}

// newDoctorCmd checks local prerequisites and, with a host, the same kind
// of thing there (spec §5 `doctor`): exit 4 when the host is unreachable,
// 1 when any check (local or remote) fails.
func newDoctorCmd(a *app) *cobra.Command {
	var via, opts []string
	cmd := &cobra.Command{
		Use:   "doctor [<host>]",
		Short: "check local (and remote) prerequisites",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			failed := false
			print := func(cs []check) {
				for _, c := range cs {
					status := "ok  "
					if c.warn {
						status = "warn"
					}
					if !c.ok {
						status, failed = "FAIL", true
					}
					fmt.Fprintf(a.stdout, "%s  %-18s %s\n", status, c.name, c.detail)
				}
			}
			print(a.localChecks())
			if len(args) == 1 {
				host := args[0]
				sshOpts, err := parseSSHOptions(opts)
				if err != nil {
					return usageErr(err)
				}
				// Before the dial, so it is still reported when the host
				// turns out to be unreachable.
				print([]check{a.sshConfigCheck(host, opts)})
				ep, closeFn, err := a.dialRemote(ctx, orchestrate.Options{Target: host, Via: via, SSHOptions: sshOpts})
				if err != nil {
					return exitErr(a.fail(err))
				}
				defer closeFn()
				cs, hi, err := remoteChecks(ctx, ep, host)
				if err != nil {
					return Exit(ExitUnreachable, "%v", err)
				}
				print(cs)
				// A version mismatch is exit 4, not 1 (spec §5, and what
				// preflight/compare-config already return for the same
				// peer): nothing the two hosts would do together can
				// work, and it is not a local problem to fix (A12).
				if hi.Version != version.Version {
					return Exit(ExitUnreachable, "claude-teleport version mismatch: here %s, %s %s — install the same version on both hosts", version.Version, host, hi.Version)
				}
			}
			if failed {
				return Exit(ExitFailed, "doctor found problems")
			}
			return nil
		},
	}
	remoteFlags(cmd, &via, &opts)
	return cmd
}
