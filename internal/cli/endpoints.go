// internal/cli/endpoints.go
package cli

import (
	"context"

	"github.com/mithro/go-claude-teleport/internal/orchestrate"
	"github.com/mithro/go-claude-teleport/internal/remote"
	"github.com/mithro/go-claude-teleport/internal/session"
)

// envSlice reconstructs a "KEY=VALUE" slice from a.env, for the free
// functions in transport.go (dialTarget, tmuxSocketDir, ...) that predate
// app and still take []string.
func envSlice(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}

// localEndpoint builds this host's Local with a pane probe when a tmux
// server is reachable ($TMUX first, then spec §9 discovery) — the same
// options `remote serve` builds on the far side, from the one function
// that knows how (transport.go's serverLocalOptions). Any dialled control
// connection is released by a.closers (Main runs them after
// root.Execute()).
func (a *app) localEndpoint(ctx context.Context, p session.Paths) *remote.Local {
	opts, closeProbe := serverLocalOptions(ctx, envSlice(a.env), a.logf)
	a.closers = append(a.closers, func() error { closeProbe(); return nil })
	return remote.NewLocal(p, a.selfExe, opts)
}

// dialRemote resolves and dials o.Target through o.Via, returning the
// remote endpoint (a `claude-teleport remote serve` on the far side). It
// is a thin wrapper over dialTarget (transport.go) — the ssh resolve/dial/
// jump-chain logic lives there exactly once.
func (a *app) dialRemote(ctx context.Context, o orchestrate.Options) (*remote.Client, func(), error) {
	specs := make([]string, 0, len(o.SSHOptions))
	for k, v := range o.SSHOptions {
		specs = append(specs, k+"="+v)
	}
	c, _, err := dialTarget(ctx, o.Target, o.Via, specs, envSlice(a.env), a.logf)
	if err != nil {
		return nil, nil, err
	}
	// Bootstrap the remote helper by default; --no-bootstrap opts out. a.flags
	// can be nil in tests that build an app directly, where the default holds.
	bootstrapEnabled := a.flags == nil || !a.flags.NoBootstrap
	ep, err := remote.NewClientOrBootstrap(ctx, c, remote.BootstrapOptions{Enabled: bootstrapEnabled}, a.logf)
	if err != nil {
		c.Close()
		return nil, nil, fail(ExitUnreachable, "%s: %v", o.Target, err)
	}
	return ep, func() { ep.Close(); c.Close() }, nil
}

// endpoints is the orchestrate.EndpointFactory: local on this side, ssh
// (or Options.LocalDest, tests only) on the other, ordered by Direction.
func (a *app) endpoints(ctx context.Context, o orchestrate.Options) (remote.Endpoint, remote.Endpoint, func(), error) {
	if err := a.ensurePaths(); err != nil {
		return nil, nil, nil, err
	}
	// This host's side is rooted at the config dir the options record for
	// it, when they do: a stored job's (the detached runner and `continue`
	// do not see the --config-dir the job was started with), or the one
	// --dest-config-dir names for a --from. It is the user's own choice on
	// the user's own machine, so it is taken as given here; the far side's
	// is only ever one that host already knows (remote.Local.UseConfigDir,
	// reached through orchestrate.Bind and Preflight).
	localDir := o.SourceConfigDir
	if o.Direction == "from" {
		localDir = o.DestConfigDir
	}
	localPaths := a.paths
	if localDir != "" {
		localPaths = localPaths.WithConfigDir(localDir)
	}
	// A teleport started from inside the session it moves: the session is
	// in this process's own config dir, even one claude-profile hides.
	// Only where it is hidden: Named also settles which copy of a session
	// found in several config dirs is meant, and where nothing is hidden
	// that question is still asked.
	if o.Direction != "from" && o.Selector.OwnEnvironment() && localPaths.OwnHidden() {
		localPaths.Named = true
	}
	local := a.localEndpoint(ctx, localPaths)
	// --config-dir on the source side says which config dir the session is
	// in: only that one is searched.
	local.OwnConfigDirOnly = o.Direction != "from" && a.configDir != ""
	var other remote.Endpoint
	closeFn := func() {}
	if o.LocalDest != nil {
		other = a.localEndpoint(ctx, *o.LocalDest)
	} else {
		c, cl, err := a.dialRemote(ctx, o)
		if err != nil {
			return nil, nil, nil, err
		}
		other, closeFn = c, cl
	}
	if o.Direction == "from" {
		return other, local, closeFn, nil
	}
	return local, other, closeFn, nil
}
