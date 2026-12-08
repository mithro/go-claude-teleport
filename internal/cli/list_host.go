package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"text/tabwriter"

	"github.com/mithro/go-claude-teleport/internal/orchestrate"
	"github.com/mithro/go-claude-teleport/internal/remote"
)

// renderRemoteSessions writes ep.ListSessions(ctx) in the same table/JSON
// shape `list` uses locally, with an extra HOST column. It is factored out
// from the ssh dial (listRemote, below) so it is directly testable against
// an in-process Local standing in for "the remote host" — the same pattern
// the rest of Plan 03 uses (Options.LocalDest, a.endpoints).
func renderRemoteSessions(ctx context.Context, w io.Writer, ep remote.Endpoint, host string, asJSON bool) error {
	rows, err := ep.ListSessions(ctx)
	if err != nil {
		return err
	}
	if asJSON {
		out := make([]listRow, len(rows))
		for i, r := range rows {
			out[i] = listRow{ID: string(r.ID), State: r.State, Name: r.Name, Cwd: r.Cwd, Branch: r.Branch, Last: r.LastTS, Tmux: r.Tmux, Host: host, Profile: r.Profile, ConfigDir: r.ConfigDir}
		}
		b, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return err
		}
		fmt.Fprintln(w, string(b))
		return nil
	}
	// M4: keep the local table's PID and TMUX columns (listRow carries
	// both) alongside the extra HOST column — PID is always blank here
	// (remote.SessionSummary has no pid field: only the LOCAL registry
	// scan can name one), TMUX comes straight from SessionSummary.Tmux.
	//
	// The PROFILE column appears only when the rows come from more than
	// one config dir, as in the local table.
	dirs := map[string]bool{}
	for _, r := range rows {
		dirs[r.ConfigDir] = true
	}
	withProfile := len(dirs) > 1
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if withProfile {
		fmt.Fprintln(tw, "HOST\tID\tSTATE\tPROFILE\tNAME\tPID\tCWD\tBRANCH\tTMUX\tLAST ACTIVE")
	} else {
		fmt.Fprintln(tw, "HOST\tID\tSTATE\tNAME\tPID\tCWD\tBRANCH\tTMUX\tLAST ACTIVE")
	}
	for _, r := range rows {
		if withProfile {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", host, r.ID.Short(), r.State, profileLabel(r.Profile, r.ConfigDir), r.Name, "", r.Cwd, r.Branch, r.Tmux, r.LastTS)
			continue
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", host, r.ID.Short(), r.State, r.Name, "", r.Cwd, r.Branch, r.Tmux, r.LastTS)
	}
	return tw.Flush()
}

// listRemote dials host (spec §5 `list --host`; --via/-o work as they do
// for a teleport) and renders its sessions.
func (a *app) listRemote(ctx context.Context, host string, via, opts []string, asJSON bool) error {
	sshOpts, err := parseSSHOptions(opts)
	if err != nil {
		return usageErr(err)
	}
	ep, closeFn, err := a.dialRemote(ctx, orchestrate.Options{Target: host, Via: via, SSHOptions: sshOpts})
	if err != nil {
		return exitErr(a.fail(err))
	}
	defer closeFn()
	if err := renderRemoteSessions(ctx, a.stdout, ep, host, asJSON); err != nil {
		return Exit(ExitFailed, "%s: %v", host, err)
	}
	return nil
}
