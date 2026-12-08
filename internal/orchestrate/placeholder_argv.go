package orchestrate

import (
	"path/filepath"

	"github.com/mithro/go-claude-teleport/internal/session"
)

// placeholderConfigDir is the configDir argument of PlaceholderArgv for a
// session in dir on a host whose home is home: "" for $HOME/.claude, which
// a claude started with no CLAUDE_CONFIG_DIR already uses.
func placeholderConfigDir(home, dir string) string {
	if dir == "" || filepath.Clean(dir) == session.DefaultConfigDir(home) {
		return ""
	}
	return dir
}

// PlaceholderArgv builds the built-in placeholder command line (spec §11).
// The argv keeps `--resume <uuid>` adjacent so go-tmux-saver's process
// resolver and procx.IsPlaceholderArgv keep recognising the pane.
//
// configDir is the Claude config dir the session lives in on the host the
// command is typed on, or "" for $HOME/.claude. The placeholder exports it
// as CLAUDE_CONFIG_DIR to the claude it starts: a pane's shell knows
// nothing about profiles, and a plain `claude --resume` there would look
// in ~/.claude and not find the session. It goes AFTER `--resume <uuid>`
// so that pair stays adjacent.
func PlaceholderArgv(id session.ID, savedOutput string, now bool, teleportedTo, teleportedAt, configDir string) []string {
	argv := []string{"claude-teleport", "placeholder", "--resume", string(id)}
	if configDir != "" {
		argv = append(argv, "--config-dir", configDir)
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
// claude-resume takes no config dir, so a session outside $HOME/.claude
// always gets our placeholder: both are recognised as a suspended pane by
// everything that looks (go-tmux-saver, claude-profile, procx).
func SuspendArgv(id session.ID, savedOutput string, hasClaudeResume bool, configDir string) []string {
	if hasClaudeResume && configDir == "" {
		argv := []string{"claude-resume", string(id)}
		if savedOutput != "" {
			argv = append(argv, "--saved-output", savedOutput)
		}
		return argv
	}
	return PlaceholderArgv(id, savedOutput, false, "", "", configDir)
}
