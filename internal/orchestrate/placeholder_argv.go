package orchestrate

import (
	"path/filepath"

	"github.com/mithro/go-claude-teleport/internal/session"
)

// PaneConfig says which Claude config dir a command typed into a pane must
// make the Claude it starts use. A pane's shell knows nothing about the
// teleport: it may export a CLAUDE_CONFIG_DIR of its own (another profile,
// a leftover from a launcher), and a plain `claude --resume` there would
// look in that directory and not find the session — or start a second one.
// So the command always says, for every config dir, ~/.claude included.
type PaneConfig struct {
	// Dir is the config dir the session lives in on the host the command
	// is typed on. "" means it is not known (a plan stored by a version
	// that did not record it): the pane's environment is left as it is.
	Dir string
	// Default says Dir is that host's $HOME/.claude.
	Default bool
	// FromEnv says the environment of that host's HELPER — the endpoint
	// the teleport talks to, a non-interactive ssh command on a remote
	// host — sets CLAUDE_CONFIG_DIR to Dir
	// (session.Paths.ConfigDirFromEnv). It only matters for the default
	// dir: Claude Code keeps its global config in $HOME/.claude.json when
	// the variable is absent and inside the directory when it is present,
	// whatever the value, and the project entry was merged into the one
	// the helper's Paths name. When this is set the started Claude must
	// therefore get the variable, naming the directory, whatever the pane
	// has.
	//
	// It says nothing about the PANE's environment, which nobody can know
	// before a command runs in it: a host may export the variable in an
	// interactive rc file only. That case is the placeholder's to see
	// (internal/cli placeholderEnv leaves a pane that already names
	// $HOME/.claude alone).
	FromEnv bool
}

// paneConfig describes dir on a host whose home is home. p is that host's
// endpoint Paths: when it is rooted at dir, it says whether the host's
// environment is what names the directory.
func paneConfig(home, dir string, p session.Paths) PaneConfig {
	if dir == "" {
		return PaneConfig{}
	}
	c := PaneConfig{Dir: dir, Default: sameDir(dir, session.DefaultConfigDir(home))}
	if p.ConfigDir != "" && sameDir(p.ConfigDir, dir) {
		c.FromEnv = p.ConfigDirFromEnv
	}
	return c
}

// PlaceholderArgv builds the built-in placeholder command line (spec §11).
// The argv keeps `--resume <uuid>` adjacent so go-tmux-saver's process
// resolver and procx.IsPlaceholderArgv keep recognising the pane.
//
// cfg names the config dir the session lives in. The placeholder is told
// with --config-dir, for $HOME/.claude as well, and starts its claude with
// CLAUDE_CONFIG_DIR set to a profile's directory, or for $HOME/.claude
// REMOVED unless the pane's own already names that directory;
// --export-config-dir is added when the helper's environment says the
// default directory needs the variable present (PaneConfig.FromEnv). Both
// go AFTER `--resume <uuid>` so that pair stays adjacent.
//
// What this relies on, on the host the command is typed on: a
// claude-teleport whose placeholder acts on --config-dir (every version
// that knows profiles; an older one accepts the flag and leaves the
// pane's environment alone, which is what happened before). Only
// --export-config-dir is new, and a claude-teleport without it fails
// with "unknown flag" in the pane rather than start Claude with the
// wrong global config; the confirm step recognises that
// (remote.PlaceholderRejected) and fails at once.
func PlaceholderArgv(id session.ID, savedOutput string, now bool, teleportedTo, teleportedAt string, cfg PaneConfig) []string {
	argv := []string{"claude-teleport", "placeholder", "--resume", string(id)}
	if cfg.Dir != "" {
		argv = append(argv, "--config-dir", filepath.Clean(cfg.Dir))
		if cfg.Default && cfg.FromEnv {
			argv = append(argv, "--export-config-dir")
		}
	}
	if savedOutput != "" {
		argv = append(argv, "--saved-output", savedOutput)
	}
	if now {
		argv = append(argv, "--now")
	}
	if teleportedTo != "" {
		argv = append(argv, "--teleported-to", teleportedTo)
		if teleportedAt != "" {
			argv = append(argv, "--teleported-at", teleportedAt)
		}
	}
	return argv
}

// SuspendArgv is what the `suspended` end state types (spec §9): go-tmux-
// saver's claude-resume when the destination has it, else our placeholder
// without --now.
//
// claude-resume takes no config dir, so a session in a profile always gets
// our placeholder: both are recognised as a suspended pane by everything
// that looks (go-tmux-saver, claude-profile, procx). For $HOME/.claude it
// is started through env(1), which fixes CLAUDE_CONFIG_DIR for it and the
// claude it later starts — removed, or set when the host's own
// environment sets it (PaneConfig.FromEnv). env execs the command, so the
// pane's process is still `claude-resume <uuid> ...`.
//
// Why env(1) and not an assignment prefix (`CLAUDE_CONFIG_DIR=DIR
// claude-resume ...`), which would also reach a shell function or alias
// called claude-resume: the command is typed with every word quoted
// (tmuxx.ShellQuote), and a quoted `NAME=value` is a command name, not an
// assignment; no prefix form UNSETS a variable, which is the common case
// here; and not every interactive shell has the prefix form. The
// destination only reports claude-resume when an executable of that name
// exists, and that executable is what env runs. What this costs is in the
// README's known limits: a function or alias is bypassed, a later restore
// by go-tmux-saver types its own plain `claude-resume <id>`, and env -u
// cannot leave alone a pane that itself names $HOME/.claude the way the
// placeholder does.
func SuspendArgv(id session.ID, savedOutput string, hasClaudeResume bool, cfg PaneConfig) []string {
	if hasClaudeResume && (cfg.Dir == "" || cfg.Default) {
		var argv []string
		switch {
		case cfg.Dir == "":
		case cfg.FromEnv:
			argv = []string{"env", "CLAUDE_CONFIG_DIR=" + filepath.Clean(cfg.Dir)}
		default:
			argv = []string{"env", "-u", "CLAUDE_CONFIG_DIR"}
		}
		argv = append(argv, "claude-resume", string(id))
		if savedOutput != "" {
			argv = append(argv, "--saved-output", savedOutput)
		}
		return argv
	}
	return PlaceholderArgv(id, savedOutput, false, "", "", cfg)
}
