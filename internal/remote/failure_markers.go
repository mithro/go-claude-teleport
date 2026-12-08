package remote

import "strings"

// FailureMarkers are substrings of Claude Code's output that mean the
// destination did NOT resume (spec §6.2). Update when Claude changes its
// wording; TestHasFailureMarker pins the current set. Order matters:
// HasFailureMarker returns the first list entry that matches, so the
// specific markers come before "Please run /login" — a generic suffix
// several of the more specific messages also carry (e.g. an expired OAuth
// token) and must not shadow them.
var FailureMarkers = []string{
	"Not logged in",
	"Invalid API key",
	"No conversation found",
	"not found for",
	"Unable to resume",
	"OAuth token has expired",
	"Please run /login",
}

// HasFailureMarker returns the first marker found in text.
func HasFailureMarker(text string) (string, bool) {
	for _, m := range FailureMarkers {
		if strings.Contains(text, m) {
			return m, true
		}
	}
	return "", false
}

// placeholderEcho is how the placeholder command line reads in a pane
// once typed: tmuxx.TypeCommand quotes every word.
const placeholderEcho = "'claude-teleport' 'placeholder'"

// placeholderRejection opens the one line an OLDER claude-teleport on
// the pane's PATH prints (and exits 2) when the placeholder command line
// carries a flag it does not have. The pane's claude-teleport is found
// through that pane's PATH and need not be the helper whose version was
// checked.
const placeholderRejection = "claude-teleport: unknown flag:"

// PlaceholderRejectedMarker is in the ConfirmClaude error raised for it;
// internal/cli matches on it so the hint does not send the reader looking
// for a login problem.
const PlaceholderRejectedMarker = "rejected the command typed into it"

// PlaceholderRejected reports whether the LAST placeholder command typed
// into the pane was rejected by the claude-teleport installed there, and
// with which message ("unknown flag: --x"). Nothing starts in that case,
// so waiting out the start timeout cannot help.
//
// The same words appear in panes where nothing was rejected: the
// placeholder prints the source pane's saved output, and a resumed Claude
// shows its conversation, either of which may be about this very error.
// So only one line counts — the line DIRECTLY after the echoed command,
// and only when it begins with the message: the rejection is the first
// and only thing a rejecting claude-teleport prints. That line can still
// be the first line of saved output, so the text alone is not enough: the
// caller must also have found no live session and the pane back at its
// shell (ConfirmClaude checks the registry, then Local.paneAtShell).
//
// Escape sequences are removed before matching: the capture keeps them,
// and a shell with syntax highlighting (fish, zsh) colours the words of
// the echoed command separately.
//
// Unlike the Claude failure markers this looks at the whole capture, not
// only at output newer than the confirm's baseline: the rejection is
// printed within milliseconds of the keystroke and is usually already on
// screen at the first capture. Tying it to the last typed command keeps
// an earlier attempt's rejection, further up the scrollback, from being
// read as this one's.
func PlaceholderRejected(text string) (string, bool) {
	text = paneEscapes.ReplaceAllString(text, "")
	i := strings.LastIndex(text, placeholderEcho)
	if i < 0 {
		return "", false
	}
	_, after, typed := strings.Cut(text[i:], "\n")
	if !typed {
		return "", false
	}
	line, _, _ := strings.Cut(after, "\n")
	line = strings.TrimRight(line, " \r")
	if !strings.HasPrefix(line, placeholderRejection) {
		return "", false
	}
	return strings.TrimPrefix(line, "claude-teleport: "), true
}

// TrustPromptMarkers are the phrases of Claude Code's first-run trust
// dialog ("Quick safety check: Is this a project you created or one you
// trust? … ❯ No, exit / Yes, I trust this folder"), captured verbatim from
// 2.1.259 in the layer-2 container.
//
// It is deliberately NOT a failure marker: a Claude sitting at this dialog
// resumed fine, it is simply waiting for an answer and writes no registry
// entry until it gets one — which is how the first real teleport failed
// its start step (ruling R-P3-TRUST-1). The strings are matched against
// the pane's VISIBLE screen only (tmuxx.CaptureScreen): the same words in
// the scrollback describe a dialog that has already been answered.
var TrustPromptMarkers = []string{
	"Quick safety check",
	"Yes, I trust this folder",
}

// trustNoSelected/trustYesSelected are the dialog's two rendered choices
// with the selection marker on them, exactly as Claude Code 2.1.259 draws
// them (U+276F then one space; "❯ No, exit" before an answer, "❯ Yes, I
// trust this folder" after one Down). Nothing but a real dialog draws
// these, so either one alone identifies one.
const (
	trustNoSelected  = "❯ No, exit"
	trustYesSelected = "❯ Yes, I trust this folder"
)

// HasTrustPrompt reports whether text is a trust dialog waiting for an
// answer, and what identified it.
//
// A single phrase is not enough (PR #11 review): a resumed conversation
// that QUOTES the dialog — a transcript replayed on screen, a user asking
// what it meant — would otherwise make the confirm step type Down+Enter
// into a perfectly healthy Claude, or fail a good teleport with the trust
// advice. So it takes either a rendered selection line, which only the
// dialog itself draws, or BOTH phrases of the real dialog together.
func HasTrustPrompt(text string) (string, bool) {
	for _, sel := range []string{trustYesSelected, trustNoSelected} {
		if strings.Contains(text, sel) {
			return sel, true
		}
	}
	for _, m := range TrustPromptMarkers {
		if !strings.Contains(text, m) {
			return "", false
		}
	}
	return TrustPromptMarkers[0], true
}

// TrustAnswerSelected reports whether the pane is showing "Yes, I trust
// this folder" as the SELECTED choice — what a Down keystroke must have
// achieved before Enter may be pressed (PR #11 review minor 4).
func TrustAnswerSelected(text string) bool { return strings.Contains(text, trustYesSelected) }

// TrustPromptWaiting opens the ConfirmClaude error raised when the
// destination is at that dialog and the source carried no accepted trust
// to answer it with. internal/cli matches on it so it never advises
// `/login` for a Claude that resumed perfectly well (R-P3-TRUST-1 item 2).
const TrustPromptWaiting = "destination Claude is waiting at the trust prompt"
