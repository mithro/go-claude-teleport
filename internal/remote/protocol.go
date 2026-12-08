// Package remote is the JSON-over-ssh helper protocol (spec §4.3): an
// Endpoint interface, a Local implementation, a Server that dispatches
// requests to it, and a Client that speaks to a remote Server.
package remote

import (
	"encoding/json"
	"fmt"

	"github.com/mithro/go-claude-teleport/internal/session"
)

type HostInfo struct {
	Version          string `json:"version"` // claude-teleport version
	Protocol         int    `json:"protocol"`
	Hostname         string `json:"hostname"`
	OS               string `json:"os"`
	Arch             string `json:"arch"`
	UID              int    `json:"uid"`
	Home             string `json:"home"`
	ConfigDir        string `json:"config_dir"`
	DataDir          string `json:"data_dir"`
	TmuxSocketDir    string `json:"tmux_socket_dir"`
	HasTmux          bool   `json:"has_tmux"`
	HasClaude        bool   `json:"has_claude"`
	ClaudePath       string `json:"claude_path,omitempty"` // resolveExe's result: LookPath, or which fallback location found it (HK-3)
	ClaudeVersion    string `json:"claude_version"`
	ClaudeVersionErr string `json:"claude_version_err,omitempty"` // `claude --version` failed; message, not swallowed
	HasClaudeResume  bool   `json:"has_claude_resume"`            // go-tmux-saver's claude-resume on PATH

	// Profiles is every Claude config dir on the host
	// (session.Paths.AllProfiles): the one this endpoint is rooted at
	// first — ConfigDir above — then the profiles the host's own
	// claude-profile lists (`claude-profile list --json`: a directory
	// anywhere, under the name its configuration gives it, and none it
	// hides), or without claude-profile $HOME/.claude and each
	// ~/.claude-NAME that Claude Code has used. The names are that
	// host's: the driver picks the destination's from this list, and
	// matches profiles between hosts by the names in it.
	Profiles []session.Profile `json:"profiles,omitempty"`
	// ProfilesWarning says, in one line, why Profiles is the naming
	// pattern's although claude-profile is installed here (it could not
	// be asked), or which of its entries were passed over. "" otherwise.
	// An optional field added without a protocol bump: a peer that does
	// not know it shows no warning, which is what it did before.
	ProfilesWarning string `json:"profiles_warning,omitempty"`
	// HasClaudeProfile says claude-profile is installed here.
	HasClaudeProfile bool `json:"has_claude_profile,omitempty"`
	// ClaudeIsProfileLauncher says the `claude` found here (ClaudePath) IS
	// claude-profile's launcher — a symlink to it — rather than Claude
	// Code itself. That launcher keeps $HOME/.claude for Claude Desktop
	// and refuses to resume a session there, so a teleport into the
	// default config dir of such a host can never start.
	ClaudeIsProfileLauncher bool `json:"claude_is_profile_launcher,omitempty"`
}

// StreamKind names the bulk channels. Direction is NOT a property of the
// kind: it lives in the stream id ("send:<n>" / "recv:<n>", see
// splitStreamID), so tar and pack are each opened in both directions —
// send on the producing host, recv on the consuming one.
type StreamKind string

const (
	StreamTar     StreamKind = "tar"     // transfer stream (send and recv)
	StreamCapture StreamKind = "capture" // pane capture (send only)
	StreamPack    StreamKind = "pack"    // git packfile (send and recv)
	StreamLog     StreamKind = "log"     // remote job log tail (send only)
)

type Request struct {
	ID   int             `json:"id"`
	Op   string          `json:"op"`
	Args json.RawMessage `json:"args"`
}

type Response struct {
	ID     int             `json:"id"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *Error          `json:"error,omitempty"`
}

// Error codes: "usage" | "not-found" | "conflict" | "drift" | "unavailable" | "internal".
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Message) }
