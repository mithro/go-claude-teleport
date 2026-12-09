package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/kevinburke/ssh_config"
	"github.com/spf13/cobra"

	"github.com/mithro/go-claude-teleport/internal/procx"
	"github.com/mithro/go-claude-teleport/internal/remote"
	"github.com/mithro/go-claude-teleport/internal/session"
	"github.com/mithro/go-claude-teleport/internal/sshx"
	"github.com/mithro/go-claude-teleport/internal/tmuxx"
)

// fail is shorthand for Plan 01's cli.Exit: it returns a *cli.ExitError
// carrying a spec §5 exit code out of a cobra RunE (Plan 01's Main maps it).
func fail(code int, format string, args ...any) error {
	return Exit(code, format, args...)
}

// envValue(env []string, key string) string is defined by Plan 01
// (internal/cli/compare.go, Task 21); do not redefine it here.

// envPaths derives session.Paths from an environment slice using Plan 01's
// session.NewPaths (the one place the CLAUDE_CONFIG_DIR / .claude.json rule
// lives); missing $HOME is an error.
func envPaths(env []string) (session.Paths, error) {
	home := envValue(env, "HOME")
	if home == "" {
		return session.Paths{}, errors.New("HOME is not set")
	}
	// The fourth argument is CLAUDE_CONFIG_DIR's PRESENCE (T26-2): an env
	// slice cannot carry "set to empty" meaningfully — Claude Code treats
	// an empty value as unset — so a non-empty value is exactly presence.
	cfg := envValue(env, "CLAUDE_CONFIG_DIR")
	p := session.NewPaths(home, cfg, envValue(env, "XDG_DATA_HOME"), cfg != "")
	// Which directories are profiles on this host is its claude-profile's
	// to say; it is asked when (and if) the list is first needed. Where a
	// list that could not be had is reported is the caller's to say
	// (warnProfilesTo).
	p.Profiles = profileSourceFn(context.Background(), home, env)
	return p, nil
}

// warnProfilesTo makes p's profile source report, once, on w, that this
// host's claude-profile could not be asked. For the remote helper w is its
// stderr, every line of which the driver logs as "remote HOST: …"
// (remote.NewClient): that is how the other machine's warning reaches the
// person running the teleport.
func warnProfilesTo(p session.Paths, w io.Writer) {
	p.Profiles.WarnTo(func(warning string) { fmt.Fprintf(w, "warning: %s\n", warning) })
}

// cmdEnv is how Plan 01's Main hands the env slice and stdio to commands:
// it stores them in the root command's context under this key (Main is
// modified in this task to do so; see the wiring note below).
type cmdEnvKey struct{}

type cmdEnv struct {
	env    []string
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
}

func envOf(cmd *cobra.Command) cmdEnv {
	if v, ok := cmd.Context().Value(cmdEnvKey{}).(cmdEnv); ok {
		return v
	}
	return cmdEnv{env: os.Environ(), stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr}
}

func stderrLogf(w io.Writer) func(string, ...any) {
	return func(format string, args ...any) { fmt.Fprintf(w, format+"\n", args...) }
}

func selfExe() string {
	exe, err := os.Executable()
	if err != nil {
		return "claude-teleport"
	}
	return exe
}

// serverLocalOptions builds the remote.LocalOptions used by every
// server-side / non-app construction of a remote.Local (remote serve,
// remote stream, compare's local half) — and, through a.localEndpoint,
// this host's own endpoint too, so the two can never drift apart.
//
// Tmux MUST be wired here: remote.Local refuses every tmux op outright
// when opts.Tmux is nil (local_tmux.go's "unavailable" guard), so a
// `remote serve` built without it reports "no usable tmux server" for
// every destination — even one with a live server — and preflight then
// refuses any end state but idle. That was the single biggest failure in
// the Docker integration suite (task-25-report.md, Bug 1).
//
// The pane Probe must be wired here too (finding A4): remote.NewLocal
// derives none of its own, so without it every SUSPENDED session on this
// host reads as idle over the wire — selector rule 4 (<tmux-session>
// <window>) cannot resolve there, a placeholder pane is invisible to a
// remote ResolveSession/InspectSession, and `--from host` silently
// downgrades the end state. The probe spans every live tmux server on the
// host, plus the one named by $TMUX if it sits elsewhere, so a session is
// found whichever server it is on; the returned closeFn releases the
// control connections it holds (a no-op when no server is reachable).
func serverLocalOptions(ctx context.Context, env []string, logf func(string, ...any)) (remote.LocalOptions, func()) {
	opts := remote.LocalOptions{
		ProcRoot: "/proc",
		// tmuxx.Dial, not tmuxx.DialControl directly: it is the package's
		// one swappable dialer (tmuxx.FindServer's own liveness probe
		// already goes through it) and defaults to DialControl.
		Tmux:          func(ctx context.Context, sock string) (tmuxx.Transport, error) { return tmuxx.Dial(ctx, sock) },
		TmuxSocketDir: tmuxSocketDir(env),
		Logf:          logf,
	}
	noop := func() {}
	// Every live server, not one: a host may run several at once and the
	// registry locates a pane without naming a socket, so binding one
	// server and attributing every session to it is a guess.
	sockets, err := tmuxx.ListLiveServers(opts.TmuxSocketDir)
	if err != nil {
		sockets = nil
	}
	// $TMUX names the server this process is running inside, which can sit
	// outside the socket dir entirely (a -S path, or another TMUX_TMPDIR).
	// It can also be one of the sockets just listed under another spelling
	// (tmux resolves a symlinked $TMUX_TMPDIR, the listing does not), and
	// the same server must not be dialled and probed twice.
	if t := envValue(env, "TMUX"); t != "" {
		own := strings.SplitN(t, ",", 2)[0]
		found := false
		for _, s := range sockets {
			if tmuxx.SameSocket(s, own) {
				found = true
				break
			}
		}
		if !found {
			sockets = append(sockets, own)
		}
	}
	if len(sockets) == 0 {
		return opts, noop
	}
	procs, err := procx.Scan(opts.ProcRoot)
	if err != nil {
		return opts, noop
	}
	transports := map[string]tmuxx.Transport{}
	for _, s := range sockets {
		tr, err := tmuxx.Dial(ctx, s)
		if err != nil {
			// One unreachable server must not hide the others.
			continue
		}
		transports[s] = tr
	}
	if len(transports) == 0 {
		return opts, noop
	}
	opts.Probe = tmuxx.MultiProber(ctx, transports, procs)
	return opts, func() {
		for _, tr := range transports {
			tr.Close()
		}
	}
}

// tmuxSocketDir is where this user's tmux servers keep their sockets:
// $TMUX_TMPDIR/tmux-<uid>, or /tmp/tmux-<uid> when $TMUX_TMPDIR is unset
// (internal/cli is the one place allowed to read it; tmuxx.SocketDir has
// the layout). Every tmux discovery this package does starts here, with
// the environment it was given.
func tmuxSocketDir(env []string) string {
	if tmuxTestEnv != nil {
		env = tmuxTestEnv(env)
	}
	return tmuxx.SocketDir(envValue(env, "TMUX_TMPDIR"), os.Getuid())
}

// tmuxTestEnv is nil outside this package's tests. Most of them hand Main
// an environment of two or three variables, and with no $TMUX_TMPDIR in it
// discovery would look in /tmp/tmux-<uid> and attach to every tmux server
// the developer has running. The package's TestMain sets this to a function
// that gives such an environment the test binary's own private
// $TMUX_TMPDIR and an empty $TMUX and $TMUX_PANE, and panics on one that
// still leads to a server no test started.
//
// It is applied in two places. Main applies it to the environment it is
// given, so that everything a command does with it is covered, including
// the children it starts with that environment (the detached runner in
// teleport.go, a remote serve) and not only this process's own discovery.
// tmuxSocketDir applies it again for the tests that build an app without
// going through Main.
var tmuxTestEnv func(env []string) []string

// loadSSHConfig reads and decodes ~/.ssh/config for a run with these -o
// overrides. It consumes the two options that steer the decode rather than
// the connection: MatchExecAllow, which is ours and is removed so it never
// reaches Resolve, and IgnoreUnknown, which is a real ssh_config keyword and
// so is read without being removed. A missing file is not an error; any other
// open failure is, rather than being taken for "no config".
func loadSSHConfig(home string, overrides map[string]string, logf func(string, ...any)) (*ssh_config.Config, error) {
	var execAllow, ignoreUnknown []string
	for k, v := range overrides {
		if strings.EqualFold(k, "MatchExecAllow") {
			execAllow = strings.Split(v, ",")
			delete(overrides, k)
		}
		if strings.EqualFold(k, "IgnoreUnknown") {
			ignoreUnknown = append(ignoreUnknown, v)
		}
	}
	sshConfigPath := filepath.Join(home, ".ssh", "config")
	b, err := os.ReadFile(sshConfigPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// No ~/.ssh/config: a nil config, which Resolve reads as "nothing
		// to consult".
		return nil, nil
	case err != nil:
		return nil, fail(ExitUsage, "%s: %v", sshConfigPath, err)
	}
	cfg, err := sshx.DecodeConfig(b, sshx.ConfigOptions{
		Path: sshConfigPath, Home: home, ExecAllow: execAllow,
		IgnoreUnknown: ignoreUnknown, Warnf: logf,
	})
	var unknownErr *sshx.UnknownKeywordError
	switch {
	case errors.As(err, &unknownErr):
		// Already names every file and line it found, including any
		// Include'd ones, so do not prefix it with just this file.
		return nil, fail(ExitUsage, "%v", err)
	case err != nil:
		return nil, fail(ExitUsage, "~/.ssh/config: %v", err)
	}
	return cfg, nil
}

// dialTarget resolves target (with --via hops and -o overrides) through
// ~/.ssh/config and dials it with 3 attempts. Honours -o UserKnownHostsFile
// and -o StrictHostKeyChecking (via Resolved.Options). Exit code 2 for bad
// input, 4 when the host cannot be reached or authenticated.
func dialTarget(ctx context.Context, target string, via []string, opts []string, env []string, logf func(string, ...any)) (*sshx.Client, sshx.Resolved, error) {
	t, err := sshx.ParseTarget(target)
	if err != nil {
		return nil, sshx.Resolved{}, fail(ExitUsage, "%v", err)
	}
	for _, v := range via {
		vt, err := sshx.ParseTarget(v)
		if err != nil {
			return nil, sshx.Resolved{}, fail(ExitUsage, "--via %q: %v", v, err)
		}
		t.Via = append(t.Via, vt)
	}
	overrides := map[string]string{}
	for _, o := range opts {
		k, v, ok := strings.Cut(o, "=")
		if !ok || k == "" {
			return nil, sshx.Resolved{}, fail(ExitUsage, "-o %q: want KEY=VALUE", o)
		}
		overrides[k] = v
	}
	home := envValue(env, "HOME")
	cfg, err := loadSSHConfig(home, overrides, logf)
	if err != nil {
		return nil, sshx.Resolved{}, err
	}
	localUser := envValue(env, "USER")
	if localUser == "" {
		localUser = "root"
	}
	r, err := sshx.Resolve(t, cfg, overrides, localUser)
	if err != nil {
		return nil, sshx.Resolved{}, fail(ExitUsage, "%v", err)
	}
	o := sshx.Options{
		KnownHostsFile: filepath.Join(home, ".ssh", "known_hosts"),
		AgentSocket:    envValue(env, "SSH_AUTH_SOCK"),
		Home:           home,
		Logf:           logf,
		LocalUser:      localUser,
	}
	if kh, ok := r.Options["UserKnownHostsFile"]; ok {
		o.KnownHostsFile = kh
	}
	c, err := sshx.Redial(ctx, 3, 500*time.Millisecond, logf, func(ctx context.Context) (*sshx.Client, error) {
		return sshx.Dial(ctx, r, cfg, overrides, o)
	})
	if err != nil {
		return nil, r, fail(ExitUnreachable, "%v", err)
	}
	return c, r, nil
}

// AddTransportCommands registers remote serve|stream and internal-runner.
func AddTransportCommands(root *cobra.Command) {
	root.AddCommand(statusCmd())

	remoteCmd := &cobra.Command{Use: "remote", Short: "internal: remote helper", Hidden: true}
	remoteCmd.AddCommand(&cobra.Command{
		Use:  "serve",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			e := envOf(cmd)
			p, err := envPaths(e.env)
			if err != nil {
				return fail(ExitUsage, "%v", err)
			}
			warnProfilesTo(p, e.stderr)
			opts, closeProbe := serverLocalOptions(cmd.Context(), e.env, stderrLogf(e.stderr))
			defer closeProbe()
			local := remote.NewLocal(p, selfExe(), opts)
			if err := remote.Serve(cmd.Context(), e.stdin, e.stdout, local); err != nil {
				return fail(ExitFailed, "remote serve: %v", err)
			}
			return nil
		},
	})
	remoteCmd.AddCommand(&cobra.Command{
		Use:  "stream <kind> <job> <stream-id>",
		Args: cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			e := envOf(cmd)
			p, err := envPaths(e.env)
			if err != nil {
				return fail(ExitUsage, "%v", err)
			}
			warnProfilesTo(p, e.stderr)
			opts, closeProbe := serverLocalOptions(cmd.Context(), e.env, stderrLogf(e.stderr))
			defer closeProbe()
			// The line per file is for someone running this by hand with
			// --verbose. The driving side never asks for it: it shows none
			// of this command's stderr unless the stream fails, and then
			// the lines would crowd out the reason.
			if opts.StreamFileLines, err = cmd.Flags().GetBool("verbose"); err != nil {
				return fail(ExitUsage, "remote stream: %v", err)
			}
			// The driving side stops a send it has no more use for by
			// closing the ssh session, which closes this process's stdout.
			// By default the next write there kills a Go program with
			// SIGPIPE, and nothing deferred runs: the temporary file a
			// rewritten transcript is sent from would stay in the job
			// directory. With the signal ignored the write fails with EPIPE
			// instead, the send returns that error and cleans up.
			signal.Ignore(syscall.SIGPIPE)
			local := remote.NewLocal(p, selfExe(), opts)
			if err := remote.ServeStream(cmd.Context(), remote.StreamKind(args[0]), args[1], args[2], e.stdin, e.stdout, local); err != nil {
				return fail(ExitFailed, "%v", err)
			}
			return nil
		},
	})
	root.AddCommand(remoteCmd)
	// internal-runner is registered by root.go (newInternalRunnerCmd, Task
	// 21) — the real orchestrator now exists; there is no provisional stub
	// to fall back to.
}
