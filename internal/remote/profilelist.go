package remote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/mithro/go-claude-teleport/internal/session"
)

// Asking a host's claude-profile which directories are profiles
// (`claude-profile list --json`; see session.ProfileListing for why it is
// asked rather than imitated). Each host asks its own: the driving process
// for the local side, the helper (`remote serve`) for the other.

// The bounds on one question. A healthy `list --json` answers in tens of
// milliseconds with a few kilobytes; these only have to be far above that
// and far below "the teleport looks hung". Variables so tests can shorten
// them.
var (
	profileListTimeout   = 10 * time.Second
	profileListMaxOutput = int64(1 << 20)
)

// profileToolEnv are the variables of the caller's environment that
// claude-profile is given, and no others: where the user's files are
// (HOME, and XDG_CONFIG_HOME, under which its configuration lives), how to
// find programs, and who the user is. In particular nothing of a Claude
// session this process may be running inside (CLAUDE_CONFIG_DIR,
// CLAUDE_PROFILE, CLAUDE_CODE_*, TMUX) reaches it: the list must be the
// host's, not the session's view of it.
var profileToolEnv = []string{"HOME", "PATH", "USER", "LOGNAME", "XDG_CONFIG_HOME", "XDG_RUNTIME_DIR"}

// profileToolOff, when not empty, makes ProfileSource ask nobody: the host
// is then what it is without claude-profile. It is not read from the
// environment or a file, so nothing can switch it at run time. It is set
// when the program is LINKED (-ldflags "-X …/internal/remote.profileToolOff=1"),
// which is what the tests that build and spawn a claude-teleport do:
// resolveExe looks in /usr/bin whatever PATH says, so a spawned helper
// would otherwise start the claude-profile of the machine running the
// tests.
var profileToolOff string

// ProfileSource is the session.ProfileSource of the host this process runs
// on: it finds claude-profile the way Hello does (HostInfo.HasClaudeProfile)
// and asks it, once, when a list of profiles is first needed. env is the
// process's environment (internal/cli reads it; this package does not).
// Cancelling ctx stops a claude-profile that is being waited for at once:
// an interrupted command does not sit out the tool's time.
func ProfileSource(ctx context.Context, home string, env []string) *session.ProfileSource {
	return session.NewProfileSource(func() session.ProfileListing {
		if profileToolOff != "" {
			return session.ProfileListing{}
		}
		tool, ok := resolveExe("claude-profile", home)
		if !ok {
			return session.ProfileListing{}
		}
		return ListProfiles(ctx, tool, home, env)
	})
}

// ListProfiles runs `tool list --json` and reads the profiles out of it.
// It never fails: a tool that cannot be started, exits non-zero, takes
// longer than profileListTimeout, prints more than profileListMaxOutput or
// prints something else than the JSON expected gives a listing that is
// not FromTool, with Warning saying which — claude-teleport then finds
// profiles by the naming pattern, as on a host without claude-profile. A
// claude-profile too old to have `list --json` is the non-zero exit; one
// whose own configuration is broken is too (it refuses every command).
//
// The command only reads. It gets no stdin, a minimal environment
// (profileToolEnv) and the home directory as its working directory. It
// runs in a session and process group of its own, and when its time is up
// or ctx is cancelled the whole group is killed: a child the tool started
// does not outlive the question. Should this process die first, the tool
// is killed with it (dieWithParent; Linux).
//
// The list is checked against the disk before it is believed
// (session.VetProfileList): it decides where session files may be written.
func ListProfiles(ctx context.Context, tool, home string, env []string) session.ProfileListing {
	out := session.ProfileListing{Tool: tool}
	unusable := func(format string, a ...any) session.ProfileListing {
		out.Warning = fmt.Sprintf("%s list --json %s; profiles are found by directory name instead (~/.claude and ~/.claude-NAME only: no extra_profiles, no ignore_profiles)",
			tool, fmt.Sprintf(format, a...))
		return out
	}
	asked := ctx
	ctx, cancel := context.WithTimeout(ctx, profileListTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, tool, "list", "--json")
	cmd.Dir = home
	for _, kv := range env {
		for _, keep := range profileToolEnv {
			if strings.HasPrefix(kv, keep+"=") {
				cmd.Env = append(cmd.Env, kv)
			}
		}
	}
	if cmd.Env == nil {
		cmd.Env = []string{}
	}
	var stdout, stderr capped
	stdout.max, stderr.max = profileListMaxOutput, 4096
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// A session of its own also means a Ctrl-C at the terminal does not
	// reach the tool. The parent-death signal is tied to the THREAD that
	// started the child, so this goroutine keeps its thread until the
	// tool has been waited for.
	dieWithParent(cmd.SysProcAttr)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	cmd.Cancel = func() error {
		// The group, not the process: the tool is its leader (Setsid), and
		// it has not been waited for yet, so the id cannot be anyone else's.
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	// A child that left the group and outlives the tool must not hold this
	// up through an inherited pipe.
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case asked.Err() != nil:
		return unusable("was interrupted")
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return unusable("did not finish in %s", profileListTimeout)
	case errors.As(err, &exit) && exit.ExitCode() >= 0:
		return unusable("failed (exit %d: %s)", exit.ExitCode(), oneLine(stderr.buf.String()))
	case err != nil:
		return unusable("could not be run (%v)", err)
	case stdout.over:
		return unusable("printed more than %d bytes", profileListMaxOutput)
	}
	profiles, skipped, err := session.ParseProfileList(stdout.buf.Bytes(), home)
	if err != nil {
		return unusable("printed %v", err)
	}
	profiles, unfit := session.VetProfileList(home, profiles)
	out.FromTool, out.Profiles = true, profiles
	out.Warning = session.SkippedWarning(tool, append(skipped, unfit...))
	return out
}

// capped is a Writer that keeps the first max bytes and notes that there
// were more. It never reports an error: the writer must be drained to its
// end or the process would block on a full pipe.
type capped struct {
	buf  bytes.Buffer
	max  int64
	over bool
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.max - int64(c.buf.Len()); int64(len(p)) > room {
		c.over = true
		if room > 0 {
			c.buf.Write(p[:room])
		}
	} else {
		c.buf.Write(p)
	}
	return len(p), nil
}

var _ io.Writer = (*capped)(nil)

// oneLine is s as one line fit for a message: its first non-empty line,
// without control characters, at most 300 bytes.
func oneLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(strings.Map(func(r rune) rune {
			if r < 0x20 || r == 0x7f {
				return ' '
			}
			return r
		}, line))
		if line == "" {
			continue
		}
		if len(line) > 300 {
			line = strings.ToValidUTF8(line[:300], "") + "…"
		}
		return line
	}
	return "no message"
}
