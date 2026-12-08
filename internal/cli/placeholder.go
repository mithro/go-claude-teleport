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
// pane's shell knows nothing about profiles, so CLAUDE_CONFIG_DIR is set
// to it — or REMOVED when it is $HOME/.claude, because Claude Code moves
// its global config inside the directory whenever the variable is present
// at all, even with the default value (see session.NewPaths).
//
// A `claude` that is really claude-profile's launcher picks the profile
// from the session id and sets the variable itself; it is given the same
// answer here, so the two agree.
func placeholderEnv(env []string, p session.Paths, explicit bool) []string {
	if !explicit {
		return env
	}
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, "CLAUDE_CONFIG_DIR=") {
			out = append(out, kv)
		}
	}
	if filepath.Clean(p.ConfigDir) != session.DefaultConfigDir(p.Home) {
		out = append(out, "CLAUDE_CONFIG_DIR="+p.ConfigDir)
	}
	return out
}

func (a *app) placeholderCmd() *cobra.Command {
	var o placeholder.Options
	cmd := &cobra.Command{
		Use:   "placeholder --resume <sid> [--config-dir DIR] [--saved-output F] [--now] [--teleported-to HOST] [--teleported-at TS]",
		Short: "confirm, then resume a specific Claude session (typed into a pane by a teleport)",
		Long: `Shows which conversation the pane held (project, branch, title, last
active) and waits for Enter before exec'ing "claude --resume <sid>" from the
session's launch directory. Ctrl-C leaves a shell in the pane. When stdin is
not a terminal the resume happens immediately.

--saved-output prints a pane capture above the banner so the pane looks as
it did before; --now skips the wait; --teleported-to/--teleported-at say
where the session went and warn that resuming here forks it.

--config-dir names the Claude config dir (profile) the session lives in;
it is exported as CLAUDE_CONFIG_DIR to the claude that is started, so the
session is found whatever the pane's own environment says.

The argv contains "--resume <uuid>", so go-tmux-saver's process resolver
classifies the pane as a Claude pane and saves/restores it as such.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if o.SessionID == "" {
				return Exit(ExitUsage, "placeholder: --resume <sid> is required")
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
			if err := execveFn(path, d.Argv, placeholderEnv(os.Environ(), p, a.configDir != "")); err != nil {
				return Exit(ExitFailed, "placeholder: exec %s: %v", path, err)
			}
			return nil // unreachable in production: exec replaced the process
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.SessionID, "resume", "", "session id to resume (required)")
	f.StringVar(&o.SavedOutput, "saved-output", "", "print this file's content above the banner")
	f.BoolVar(&o.Now, "now", false, "do not wait for Enter")
	f.StringVar(&o.TeleportedTo, "teleported-to", "", "host the session was teleported to")
	f.StringVar(&o.TeleportedAt, "teleported-at", "", "when it was teleported (ISO 8601)")
	return cmd
}
