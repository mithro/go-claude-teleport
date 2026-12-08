package cli

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/mithro/go-claude-teleport/internal/placeholder"
	"github.com/mithro/go-claude-teleport/internal/session"
)

// placeholderEnv is the environment of the claude the placeholder starts.
//
// Without --config-dir it is the pane's own, untouched. With it, the
// session lives in that config dir, and the claude has to be told: a
// pane's shell knows nothing about the teleport and may export a
// CLAUDE_CONFIG_DIR of its own.
//
//   - A profile (anything but $HOME/.claude): the variable is set to it,
//     replacing whatever the pane has.
//   - $HOME/.claude, and the pane's own variable already names that very
//     directory (the same path, or the same place through symlinks): the
//     environment is left exactly as it is. This is a host
//     that runs Claude with the variable set to the default directory —
//     perhaps only in its interactive shell's rc file, where the helper a
//     teleport talks to never saw it — and Claude Code then keeps its
//     global config INSIDE the directory (it goes by the variable's
//     presence, not its value; see session.NewPaths). Removing it would
//     start Claude on $HOME/.claude.json, a file that host does not use.
//   - $HOME/.claude, and the pane's variable is absent, empty or names
//     some other directory: it is removed, which is how Claude Code is
//     told "the default".
//   - export (--export-config-dir): set to $HOME/.claude regardless. The
//     driver asks for this when the helper's own environment sets the
//     variable to the default directory, so the project entry was merged
//     into the .claude.json inside it, and a pane that does not export it
//     too would otherwise start Claude on the other file.
//
// A `claude` that is really claude-profile's launcher picks the profile
// from the session id and sets the variable itself; it is given the same
// answer here, so the two agree. (It never resumes in $HOME/.claude, and a
// teleport refuses to put a session there on such a host.)
func placeholderEnv(env []string, p session.Paths, explicit, export bool) []string {
	if !explicit {
		return env
	}
	want := filepath.Clean(p.ConfigDir)
	isDefault := want == session.DefaultConfigDir(p.Home)
	if isDefault && !export {
		if own := envValue(env, "CLAUDE_CONFIG_DIR"); own != "" && namesSameDir(own, want) {
			return env
		}
	}
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, "CLAUDE_CONFIG_DIR=") {
			out = append(out, kv)
		}
	}
	if export || !isDefault {
		out = append(out, "CLAUDE_CONFIG_DIR="+want)
	}
	return out
}

// namesSameDir reports whether a and b are the same directory: the same
// path once cleaned, or — both existing — the same place once symlinks
// are resolved (a pane exporting ~/cfg, a link to ~/.claude, runs Claude
// on the .claude.json inside ~/.claude all the same).
func namesSameDir(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ra, err := filepath.EvalSymlinks(a)
	if err != nil {
		return false
	}
	rb, err := filepath.EvalSymlinks(b)
	return err == nil && ra == rb
}

func (a *app) placeholderCmd() *cobra.Command {
	var o placeholder.Options
	var exportConfigDir bool
	cmd := &cobra.Command{
		Use:   "placeholder --resume <sid> [--config-dir DIR [--export-config-dir]] [--saved-output F] [--now] [--teleported-to HOST] [--teleported-at TS]",
		Short: "confirm, then resume a specific Claude session (typed into a pane by a teleport)",
		Long: `Shows which conversation the pane held (project, branch, title, last
active) and waits for Enter before exec'ing "claude --resume <sid>" from the
session's launch directory. Ctrl-C leaves a shell in the pane. When stdin is
not a terminal the resume happens immediately.

--saved-output prints a pane capture above the banner so the pane looks as
it did before; --now skips the wait; --teleported-to/--teleported-at say
where the session went and warn that resuming here forks it.

--config-dir names the Claude config dir the session lives in, and decides
the CLAUDE_CONFIG_DIR of the claude that is started. For a profile it is
set to the directory, whatever the pane's own environment says. For
$HOME/.claude it is removed (Claude Code then uses $HOME/.claude.json, as
it does when nothing is set) — unless the pane's own CLAUDE_CONFIG_DIR
already names $HOME/.claude, in which case the environment is left as it
is: that host keeps .claude.json inside the directory. --export-config-dir
sets it to $HOME/.claude in every case, for a host whose non-interactive
environment names that directory explicitly. Without --config-dir the
pane's environment is used as it is.

The argv contains "--resume <uuid>", so go-tmux-saver's process resolver
classifies the pane as a Claude pane and saves/restores it as such.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if o.SessionID == "" {
				return Exit(ExitUsage, "placeholder: --resume <sid> is required")
			}
			if exportConfigDir && a.configDir == "" {
				return Exit(ExitUsage, "placeholder: --export-config-dir needs --config-dir DIR")
			}
			p, err := a.resolvePaths()
			if err != nil {
				return err
			}
			o.ProjectsDir, o.Home = p.ProjectsDir(), p.Home
			d := placeholder.Decide(a.stdout, o, stdoutTTYFn(), stdinTTYFn(),
				func() (string, error) { return readLineInterruptible(a.stdin) })
			if d.Skip {
				return nil
			}
			if d.Chdir != "" {
				if err := chdirFn(d.Chdir); err != nil {
					return Exit(ExitFailed, "placeholder: chdir %s: %v", d.Chdir, err)
				}
			}
			path, err := lookPathFn(d.Argv[0])
			if err != nil {
				return Exit(ExitFailed, "placeholder: `claude` not found on PATH: %v", err)
			}
			if err := execveFn(path, d.Argv, placeholderEnv(os.Environ(), p, a.configDir != "", exportConfigDir)); err != nil {
				return Exit(ExitFailed, "placeholder: exec %s: %v", path, err)
			}
			return nil // unreachable in production: exec replaced the process
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.SessionID, "resume", "", "session id to resume (required)")
	f.StringVar(&o.SavedOutput, "saved-output", "", "print this file's content above the banner")
	f.BoolVar(&o.Now, "now", false, "do not wait for Enter")
	f.BoolVar(&exportConfigDir, "export-config-dir", false, "set CLAUDE_CONFIG_DIR to --config-dir even when that is $HOME/.claude")
	f.StringVar(&o.TeleportedTo, "teleported-to", "", "host the session was teleported to")
	f.StringVar(&o.TeleportedAt, "teleported-at", "", "when it was teleported (ISO 8601)")
	return cmd
}
