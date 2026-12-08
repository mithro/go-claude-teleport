package remote

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/mithro/go-claude-teleport/internal/procx"
	"github.com/mithro/go-claude-teleport/internal/session"
	"github.com/mithro/go-claude-teleport/internal/tmuxx"
	"github.com/mithro/go-claude-teleport/internal/version"
)

const confirmPoll = 250 * time.Millisecond

// StartClaude types the placeholder/claude argv into the destination pane.
func (l *Local) StartClaude(ctx context.Context, ref *session.TmuxRef, id session.ID, jobID string, argv []string) error {
	if ref == nil {
		return &Error{Code: "usage", Message: "start-claude: nil pane ref"}
	}
	l.opts.Logf("start: typing %q into %s", strings.Join(argv, " "), ref.PaneID)
	return l.TypeCommand(ctx, ref, argv)
}

// ClaudeStatus returns the registry entry for id when its pid is alive.
func (l *Local) ClaudeStatus(ctx context.Context, id session.ID) (*session.Registry, bool, error) {
	reg, ok, err := procx.RegistryForSession(l.paths.SessionsDir(), id)
	if err != nil || !ok {
		return nil, false, err
	}
	procs, err := l.procs()
	if err != nil {
		return nil, false, err
	}
	if !procs.Alive(reg.PID, reg.ProcStart) {
		return nil, false, nil
	}
	return reg, true, nil
}

// ConfirmClaude implements spec §6.2: registry entry alive in our pane, no
// failure marker in NEW pane output, and status idle — or, for a `-p` run
// that never reaches idle, busy after it has produced a turn (case 3) —
// all within timeout.
//
// trusted is the source session's own answer to Claude Code's first-run
// trust dialog (ruling R-P3-TRUST-1 item 2). A destination Claude sitting
// at that dialog has resumed but writes no registry entry until it is
// answered: with trusted set, this answers it once, in the job's own pane
// only; without it, nothing is typed and the failure says so precisely.
func (l *Local) ConfirmClaude(ctx context.Context, ref *session.TmuxRef, id session.ID, timeout time.Duration, trusted bool) (*session.Registry, error) {
	// Both sides of this comparison are tmux's STORED session-name spelling
	// (R-PRB-2): Claude Code writes registry.tmux from #{session_name}, and
	// TmuxRef.Session carries the same spelling — so no decoding here, on
	// either side, or an escaped name could never match.
	wantTmux := ""
	if ref != nil {
		wantTmux = tmuxx.RefString(ref)
	}
	// M3: one control connection for the whole poll, not one per 250ms
	// iteration — the old shape spawned a `tmux -C attach-session` process
	// per poll, ~240 of them over a 60s --start-timeout. Run is serialised
	// and the transport is reusable; a Capture error still aborts, so there
	// is nothing to re-dial for.
	var t tmuxx.Transport
	if ref != nil {
		var err error
		if t, err = l.dial(ctx, ref.SocketPath); err != nil {
			return nil, err
		}
		defer t.Close()
	}
	deadline := time.Now().Add(timeout)
	last := "no registry entry for the session yet"

	// M4: capture-pane -S - returns the WHOLE scrollback every time, which
	// can still hold a failure marker (a stale login prompt, ...) left by
	// an earlier, unrelated confirm attempt — this call always runs in a
	// freshly re-spawned runner process (job continue/retry) with no
	// memory of that attempt, so it cannot tell "stale" from "current" any
	// other way. The first capture of THIS call is therefore treated as
	// the pre-existing baseline and is never itself scanned; only output
	// beyond it (this attempt's own new output, appended after the start
	// keystroke that preceded this call) is checked. capture-pane's
	// history is append-only in the ordinary case, so later captures keep
	// the baseline as a byte-prefix; if that ever breaks (e.g. tmux's
	// history-limit trimmed old lines), fall back to scanning the whole
	// capture rather than silently miss real output.
	//
	// Disclosed trade-off: a failure that manifests in the fraction of a
	// second between the start keystroke and this call's first capture
	// would be folded into the baseline and missed here; confirmation
	// still fails (via timeout) rather than succeeding wrongly, just with
	// a less specific error. See task-21-report.md.
	var markerBaseline []byte
	haveMarkerBaseline := false

	// M5 (spec §6.2 case 3): a `-p` (print) run's registry never reports
	// "idle" — fakeclaude/real Claude Code do one exchange and remove the
	// registry entry on exit rather than looping back to a prompt — so
	// success for one is declared once its transcript has grown past this
	// call's own baseline size (evidence a turn actually completed) while
	// status is "busy". T26-1 closed task-21-report.md's disclosed
	// detectability gap by capturing real registry entries (Claude Code
	// 2.1.247 and 2.1.259): "kind" is "interactive" for a print run and an
	// interactive one alike, and the field that actually differs is
	// "entrypoint" ("sdk-cli" for -p, "cli" for a terminal session), so
	// that is what the acceptance below gates on.
	// Baselined once, up front, rather than at the first busy+print
	// sighting: the growth that matters is growth since this call began.
	transcriptBaseline := int64(-1)
	if n, terr := l.transcriptSize(id); terr == nil {
		transcriptBaseline = n
	}
	// B11: a print run removes its registry entry the moment it finishes,
	// so the poll can miss the busy-with-a-completed-turn window entirely —
	// one iteration sees it, the next sees nothing, and the confirm then
	// burns the whole --start-timeout on a run that in fact succeeded.
	// Remembering the print entry we DID see lets the same evidence (its
	// transcript grew past the baseline) be accepted one poll late. Only a
	// run whose entrypoint said "sdk-cli" qualifies: an interactive Claude
	// whose entry disappears has not resumed, however much it wrote on the
	// way down.
	var lastPrintReg *session.Registry

	// answeredTrust: the trust dialog is answered at most once per call —
	// the keystrokes are only ever sent while the pane is SHOWING the
	// dialog and no registry entry exists, and a second send after that
	// could land in a Claude that has meanwhile reached its prompt.
	answeredTrust := false
	// trustStuck: the Down keystroke did not move the selection, so Enter
	// was withheld — reported as the reason this confirm gives up.
	trustStuck := false

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rejected := ""
		if ref != nil {
			text, err := tmuxx.Capture(ctx, t, ref.PaneID)
			if err != nil {
				return nil, &Error{Code: "internal", Message: err.Error()}
			}
			rejected, _ = PlaceholderRejected(string(text))
			if !haveMarkerBaseline {
				markerBaseline, haveMarkerBaseline = text, true
			} else {
				fresh := text
				if len(text) >= len(markerBaseline) && bytes.HasPrefix(text, markerBaseline) {
					fresh = text[len(markerBaseline):]
				}
				if m, hit := HasFailureMarker(string(fresh)); hit {
					return nil, &Error{Code: "conflict", Message: fmt.Sprintf("destination Claude did not resume: pane shows %q", m)}
				}
			}
		}
		reg, ok, err := l.ClaudeStatus(ctx, id)
		if err != nil {
			return nil, err
		}
		// Only when no Claude is running the session AND the pane is back
		// at its shell. A placeholder that was accepted is still the
		// pane's foreground while it prints the source pane's saved
		// output — whose first line may read exactly like a rejection —
		// and until the Claude it starts has registered; one that was
		// rejected has exited.
		if !ok && rejected != "" && l.paneAtShell(ctx, t, ref.PaneID) {
			return nil, &Error{Code: "conflict", Message: fmt.Sprintf("the claude-teleport found on PATH in pane %s on %s %s (%q): it is an older version than this one (%s). Install the same version on %s, then run claude-teleport continue %s",
				tmuxx.RefString(ref), l.Hostname, PlaceholderRejectedMarker, rejected, version.Version, l.Hostname, id)}
		}
		switch {
		case !ok:
			if lastPrintReg != nil && transcriptBaseline >= 0 {
				if n, terr := l.transcriptSize(id); terr == nil && n > transcriptBaseline {
					l.opts.Logf("confirm: the print-mode run for %s exited between polls; its transcript grew %d -> %d bytes, so its turn completed", id, transcriptBaseline, n)
					return lastPrintReg, nil
				}
			}
			last = "no live registry entry for the session"
			// R-P3-TRUST-1 item 2: no registry entry AND the pane is
			// showing the trust dialog right now (the VISIBLE screen, not
			// the scrollback — the same words up there describe a dialog
			// already answered). This is the one place where the two
			// facts together mean "waiting for a human", so it is the one
			// place allowed to answer for them.
			if ref != nil {
				marker, waiting, err := l.trustPrompt(ctx, t, ref)
				if err != nil {
					return nil, err
				}
				if waiting {
					if !trusted {
						return nil, &Error{Code: "conflict", Message: fmt.Sprintf("%s on %s pane %s; accept it there, then run claude-teleport continue %s",
							TrustPromptWaiting, l.Hostname, tmuxx.RefString(ref), id)}
					}
					if !answeredTrust {
						answeredTrust = true
						l.opts.Logf("confirm: %s shows Claude's trust prompt (%q); the source session was trusted, so answering %q in pane %s (Down, Enter)", tmuxx.RefString(ref), marker, "Yes, I trust this folder", ref.PaneID)
						if err := tmuxx.SendKeys(ctx, t, ref.PaneID, "Down"); err != nil {
							return nil, &Error{Code: "internal", Message: err.Error()}
						}
						l.opts.Sleep(500 * time.Millisecond)
						// Self-validating (PR #11 review): Enter answers
						// whatever is SELECTED, so it is only pressed once
						// the pane really shows "Yes, I trust this folder"
						// selected. If the Down never landed, pressing it
						// anyway would answer "No, exit" and kill the
						// destination Claude; the confirm fails instead,
						// saying which half did not take.
						screen, err := tmuxx.CaptureScreen(ctx, t, ref.PaneID)
						if err != nil {
							return nil, &Error{Code: "internal", Message: err.Error()}
						}
						if !TrustAnswerSelected(string(screen)) {
							trustStuck = true
							l.opts.Logf("confirm: %s still does not show %q selected after Down; not pressing Enter", tmuxx.RefString(ref), trustYesSelected)
						} else if err := tmuxx.SendKeys(ctx, t, ref.PaneID, "Enter"); err != nil {
							return nil, &Error{Code: "internal", Message: err.Error()}
						}
					}
					last = "the destination Claude is answering its trust prompt"
					if trustStuck {
						last = fmt.Sprintf("the trust prompt's selection did not move to %q, so it was left unanswered — accept it on %s pane %s and re-run continue", trustYesSelected, l.Hostname, tmuxx.RefString(ref))
					}
				}
			}
		case wantTmux != "" && !samePane(reg, ref):
			last = fmt.Sprintf("registry pane %q is not our pane %q", reg.Tmux, wantTmux)
		case reg.Status == "idle":
			return reg, nil
		// Real `claude -p` (2.1.247/2.1.259) never carries a status field
		// while alive, so this arm cannot fire for it; print-mode acceptance
		// for real Claude Code rests on the !ok arm above (lastPrintReg + transcript growth), not here.
		case reg.Status == "busy" && strings.EqualFold(reg.Entrypoint, "sdk-cli"):
			lastPrintReg = reg
			if n, terr := l.transcriptSize(id); terr == nil {
				if transcriptBaseline < 0 {
					transcriptBaseline = n
				} else if n > transcriptBaseline {
					return reg, nil
				}
			}
			last = "print-mode run is busy; waiting for its turn to finish"
		default:
			last = fmt.Sprintf("registry status is %q, waiting for idle", reg.Status)
		}
		if time.Now().After(deadline) {
			msg := fmt.Sprintf("destination Claude not confirmed within %s: %s", timeout, last)
			// Say what the pane actually shows. "No registry entry" has many
			// causes — not logged in, a launcher that refused the session,
			// a missing binary, a prompt nobody answered — and the pane is
			// the only place that says which; without it the reader is left
			// to guess, and the guess printed next to this used to be wrong.
			if ref != nil {
				if screen, serr := tmuxx.CaptureScreen(ctx, t, ref.PaneID); serr == nil {
					if tail := PaneTail(string(screen), paneTailLines); tail != "" {
						msg += fmt.Sprintf("\n%s on %s shows:\n%s", tmuxx.RefString(ref), l.Hostname, tail)
					}
				}
			}
			return nil, &Error{Code: "conflict", Message: msg}
		}
		l.opts.Sleep(confirmPoll)
	}
}

// paneTailLines is how much of the destination pane a failed confirmation
// quotes: enough for a launcher's refusal or a login prompt, which are a
// few lines, without pasting a whole screen into a journal.
const paneTailLines = 12

// PaneTailMarker introduces the pane excerpt in a failed confirmation's
// message; the driver looks for it to know the reason is already on show.
const PaneTailMarker = " shows:\n"

// paneAtShell reports whether nothing but shells runs in the pane: the
// process tmux started there has no descendant that is not a shell (the
// same reading of "foreground" as tmuxx.State). Anything that cannot be
// established — the pane's pid, the process table — is a no: the caller
// then keeps waiting, which is what it did before it could tell.
func (l *Local) paneAtShell(ctx context.Context, t tmuxx.Transport, paneID string) bool {
	panePID, err := tmuxx.PanePID(ctx, t, paneID)
	if err != nil {
		return false
	}
	procs, err := l.procs()
	if err != nil {
		return false
	}
	if _, ok := procs.Get(panePID); !ok {
		return false
	}
	for _, pid := range procs.Subtree(panePID) {
		if pid == panePID {
			continue
		}
		if p, ok := procs.Get(pid); ok && !tmuxx.IsShell(p.Comm) {
			return false
		}
	}
	return true
}

// paneEscapes matches terminal escape sequences: CSI (ESC [ ... final
// byte), OSC (ESC ] ... BEL or ESC \, never past the end of its line),
// character-set designations (ESC ( B) and two-character escapes.
var paneEscapes = regexp.MustCompile("\x1b\\[[0-?]*[ -/]*[@-~]|\x1b\\][^\x07\x1b\n]*(?:\x07|\x1b\\\\)?|\x1b[()*+].|\x1b[@-Z\\\\^_]")

// PaneTail returns the last n non-blank lines of a pane's screen, each
// indented, with trailing whitespace dropped. Blank lines are skipped
// because a pane's screen is mostly empty rows below the last output.
//
// The screen is captured with its escape sequences (colours, and whatever
// else the program in the pane printed). They are removed, and so is any
// other control character: this text goes into an error message, the job
// journal and the terminal of whoever runs the teleport, and it comes from
// another machine.
func PaneTail(screen string, n int) string {
	var lines []string
	for _, line := range strings.Split(paneEscapes.ReplaceAllString(screen, ""), "\n") {
		line = strings.Map(func(r rune) rune {
			if r == '\t' {
				return ' '
			}
			// U+FFFD is what an invalid byte (a raw C1 control, say) reads as.
			if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || r == '�' {
				return -1
			}
			return r
		}, line)
		if line = strings.TrimRight(line, " "); line != "" {
			lines = append(lines, "    "+line)
		}
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// samePane reports whether reg names the same tmux window and pane as ref,
// disregarding the session name. A tmux window id (@N) and pane id (%N) are
// unique per server, so a grouped-session alias (e.g. "default-3:@7.%9")
// names the very same pane as "default:@7.%9". Comparing the full
// "<session>:@win.%pane" string would spuriously reject a grouped alias and
// fail confirmation for a destination Claude that in fact resumed correctly
// (issue #19: grouped destination sessions never confirm).
func samePane(reg *session.Registry, ref *session.TmuxRef) bool {
	if ref == nil {
		return false
	}
	_, win, pane, ok := reg.TmuxParts()
	return ok && win == ref.WindowID && pane == ref.PaneID
}

// trustPrompt reports whether ref's VISIBLE screen is showing Claude
// Code's first-run trust dialog, and which marker matched.
func (l *Local) trustPrompt(ctx context.Context, t tmuxx.Transport, ref *session.TmuxRef) (string, bool, error) {
	screen, err := tmuxx.CaptureScreen(ctx, t, ref.PaneID)
	if err != nil {
		return "", false, &Error{Code: "internal", Message: err.Error()}
	}
	m, hit := HasTrustPrompt(string(screen))
	return m, hit, nil
}

// transcriptSize returns id's transcript size, used only as growth
// evidence for the print-mode (`-p`) acceptance case above.
func (l *Local) transcriptSize(id session.ID) (int64, error) {
	path, err := session.FindTranscript(l.paths.ProjectsDir(), id)
	if err != nil {
		return 0, err
	}
	fi, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

// exitSigtermGrace and exitSigkillGrace are R-P3-PROOF-7's fixed windows
// for the signal fallback below, once a typed /exit does not take within
// its own share (the caller's full timeout — see ExitClaude). They are
// small and deliberately NOT derived from timeout: the ruling's own words
// are "the SIGTERM grace + SIGKILL grace live INSIDE a sensible total,
// they do not stack a fresh 30s on top" — a fixed 5s+3s added to whatever
// timeout already was stays sensible (38s total for the 30s default)
// without shrinking the graceful wait that already worked before this
// fallback existed.
const (
	exitSigtermGrace = 5 * time.Second
	exitSigkillGrace = 3 * time.Second
)

// ExitClaude implements spec §6.3: in tmux, /exit + Enter then wait for
// the pid to go; without a pane, SIGTERM then wait.
//
// R-P3-PROOF-7 (deliberate spec extension — §6.3 does not itself say this):
// a real-host validation run left a completed move's source Claude
// stranded because a typed /exit landed while an update banner had changed
// its input state, so Enter never submitted it (see fix-exit-brief.md).
// Since a typed /exit can fail to take for ANY reason — that banner, a
// modal, an extended-keys quirk — the pane path below now falls back to
// the no-pane path's own signal escalation (SIGTERM, then SIGKILL) rather
// than give up after one unconfirmed keystroke. Each signal is guarded by
// the start-time Alive check (see signalIfAlive) so a recycled pid is
// never touched, and only a pid still alive after SIGKILL's own grace
// returns the conflict error.
func (l *Local) ExitClaude(ctx context.Context, ref *session.TmuxRef, pid int, startTime string, timeout time.Duration) error {
	if ref != nil {
		// A pane can still be sent keys after its foreground process has
		// already exited (they just land on the shell) — no alive check
		// needed, WaitGone below is what actually confirms the exit.
		t, err := l.dial(ctx, ref.SocketPath)
		if err != nil {
			return err
		}
		defer t.Close()
		if err := tmuxx.SendKeys(ctx, t, ref.PaneID, "/exit"); err != nil {
			return err
		}
		l.opts.Sleep(500 * time.Millisecond)
		if err := tmuxx.SendKeys(ctx, t, ref.PaneID, "Enter"); err != nil {
			return err
		}
		// The graceful /exit gets the caller's WHOLE timeout, exactly as
		// it always has — unchanged for the ordinary case where it takes.
		if err := procx.WaitGone(l.procs, pid, startTime, timeout, confirmPoll, l.opts.Sleep); err == nil {
			return nil
		}
		l.opts.Logf("exit: /exit did not take within %s; sending SIGTERM to pid %d", timeout, pid)
		if err := l.signalIfAlive(pid, startTime, syscall.SIGTERM, "SIGTERM"); err != nil {
			return err
		}
		if err := procx.WaitGone(l.procs, pid, startTime, exitSigtermGrace, confirmPoll, l.opts.Sleep); err == nil {
			return nil
		}
		l.opts.Logf("exit: pid %d still running %s after SIGTERM; sending SIGKILL", pid, exitSigtermGrace)
		if err := l.signalIfAlive(pid, startTime, syscall.SIGKILL, "SIGKILL"); err != nil {
			return err
		}
		if err := procx.WaitGone(l.procs, pid, startTime, exitSigkillGrace, confirmPoll, l.opts.Sleep); err != nil {
			total := timeout + exitSigtermGrace + exitSigkillGrace
			return &Error{Code: "conflict", Message: fmt.Sprintf("claude (pid %d) still running after %s (/exit, then SIGTERM, then SIGKILL all tried): %v", pid, total, err)}
		}
		return nil
	}
	// No pane: signal the pid directly, escalating exactly as the pane
	// branch does — SIGTERM, then SIGKILL as the guaranteed stop. fix-fr2's
	// thaw+exit signal-exit (orchestrate.runThawExit, ruling R-P3-PROOF-8
	// item 3) calls this branch with a nil ref when the source pane could
	// not be foregrounded for a graceful quit, and relies on SIGKILL to end
	// a source that ignores SIGTERM. signalIfAlive guards each signal
	// against a recycled pid; WaitGone confirms the exit between them.
	if err := l.signalIfAlive(pid, startTime, syscall.SIGTERM, "SIGTERM"); err != nil {
		return err
	}
	if err := procx.WaitGone(l.procs, pid, startTime, timeout, confirmPoll, l.opts.Sleep); err == nil {
		return nil
	}
	l.opts.Logf("exit: pid %d still running %s after SIGTERM; sending SIGKILL", pid, timeout)
	if err := l.signalIfAlive(pid, startTime, syscall.SIGKILL, "SIGKILL"); err != nil {
		return err
	}
	if err := procx.WaitGone(l.procs, pid, startTime, exitSigkillGrace, confirmPoll, l.opts.Sleep); err != nil {
		return &Error{Code: "conflict", Message: fmt.Sprintf("claude (pid %d) still running after SIGTERM then SIGKILL: %v", pid, err)}
	}
	return nil
}

// signalIfAlive sends sig to pid, but only when procs still reports it
// alive with EXACTLY startTime (never a recycled pid) — shared by
// ExitClaude's no-pane branch and its pane-branch signal fallback
// (R-P3-PROOF-7). name is the signal's name for the wrapped error text.
func (l *Local) signalIfAlive(pid int, startTime string, sig syscall.Signal, name string) error {
	procs, err := l.procs()
	if err != nil {
		return err
	}
	if !procs.Alive(pid, startTime) {
		return nil
	}
	if err := syscall.Kill(pid, sig); err != nil {
		return fmt.Errorf("%s pid %d: %w", name, pid, err)
	}
	return nil
}
