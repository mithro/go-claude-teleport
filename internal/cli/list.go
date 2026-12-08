package cli

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/mithro/go-claude-teleport/internal/session"
	"github.com/mithro/go-claude-teleport/internal/tmuxx"
)

type listRow struct {
	ID     string `json:"id"`
	State  string `json:"state"`
	Name   string `json:"name,omitempty"`
	PID    int    `json:"pid,omitempty"`
	Cwd    string `json:"cwd"`
	Branch string `json:"branch"`
	Last   string `json:"last_active"`
	Tmux   string `json:"tmux,omitempty"`
	Host   string `json:"host,omitempty"` // set only by `list --host`
	// Profile and ConfigDir say which of the host's Claude config dirs
	// holds the session (session.Profile's Name and Dir).
	Profile   string `json:"profile,omitempty"`
	ConfigDir string `json:"config_dir,omitempty"`
}

// listSessions enumerates every transcript under one config dir's
// projects/; see listSessionsIn.
func listSessions(p session.Paths, probe session.PaneProbe) ([]listRow, error) {
	return listSessionsIn([]session.Paths{p}, probe)
}

// listSessionsIn enumerates every transcript under projects/ of each config
// dir in all and marks the ones with a live registry entry as running; when
// probe is non-nil (Plan 03 wires tmuxx.Prober in) it additionally scans
// every pane for a placeholder holding a session id and marks that session
// suspended — a live registry entry for the same id always wins over a
// suspended pane.
//
// all is normally session.Paths.AllPaths: a host with claude-profile keeps
// each account's sessions in its own ~/.claude-NAME, and a listing of
// ~/.claude alone showed none of them. Each row says which config dir it
// came from.
func listSessionsIn(all []session.Paths, probe session.PaneProbe) ([]listRow, error) {
	// Keyed by config dir as well as id: a session copied between profiles
	// runs in one of them, and its other copy is only a transcript.
	type key struct{ dir, id string }
	running := map[key]session.Registry{}
	runningAnywhere := map[string]bool{}
	for _, p := range all {
		regs, err := session.ReadRegistry(p.SessionsDir())
		if err != nil {
			return nil, err
		}
		for _, r := range regs {
			if session.ProcAlive(p.ProcRoot, r.PID, r.ProcStart) {
				running[key{p.ConfigDir, r.SessionID}] = r
				runningAnywhere[r.SessionID] = true
			}
		}
	}
	suspended := map[string]session.PaneInfo{}
	if probe != nil {
		panes, err := probe.ListPanes()
		if err != nil {
			return nil, fmt.Errorf("list tmux panes: %w", err)
		}
		for _, pi := range panes {
			argv, _, ok := probe.PaneCommand(pi.PaneID)
			if !ok {
				continue
			}
			sid, placeholder, ok := session.ArgvSessionID(argv)
			if !ok || !placeholder || sid == "" {
				continue
			}
			if runningAnywhere[sid] {
				continue
			}
			suspended[sid] = pi
		}
	}
	var rows []listRow
	for _, p := range all {
		profile := p.Profile()
		transcripts, err := filepath.Glob(filepath.Join(p.ProjectsDir(), "*", "*.jsonl"))
		if err != nil {
			return nil, fmt.Errorf("glob transcripts: %w", err)
		}
		for _, t := range transcripts {
			id := strings.TrimSuffix(filepath.Base(t), ".jsonl")
			if !session.IsUUID(id) {
				continue
			}
			m, err := session.ReadMeta(t)
			if err != nil {
				return nil, err
			}
			// The project cwd, not the launch cwd: on a session that changed
			// directory those differ, and the CWD column has to name the
			// directory the session works in (see session.ProjectCwd).
			row := listRow{ID: id, State: session.StateIdle.String(),
				Cwd: session.ProjectCwdOf(m, filepath.Dir(t)), Branch: m.Branch, Last: m.LastTS,
				Profile: profile.Name, ConfigDir: profile.Dir}
			if r, ok := running[key{p.ConfigDir, id}]; ok {
				row.State, row.Name, row.PID, row.Tmux = session.StateRunning.String(), r.Name, r.PID, r.Tmux
			} else if pi, ok := suspended[id]; ok {
				row.State = session.StateSuspended.String()
				row.Tmux = tmuxx.RefString(&session.TmuxRef{Session: pi.Session, WindowID: pi.WindowID, PaneID: pi.PaneID})
			}
			rows = append(rows, row)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].State != rows[j].State {
			return rows[i].State == "running"
		}
		return rows[i].Last > rows[j].Last
	})
	return rows, nil
}

// profileLabel is the PROFILE column: the profile's name, or its
// directory when it has none.
func profileLabel(name, dir string) string {
	if name != "" {
		return name
	}
	return dir
}

func (a *app) listCmd() *cobra.Command {
	var host string
	var via, opts []string
	cmd := &cobra.Command{
		Use:   "list [--host <host>]",
		Short: "list sessions on this host (running / suspended / idle)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if host != "" {
				return a.listRemote(cmd.Context(), host, via, opts, a.json())
			}
			p, err := a.resolvePaths()
			if err != nil {
				return err
			}
			// Every config dir on the host — unless --config-dir named
			// one, which is a request for that one.
			all := p.DistinctPaths()
			if a.configDir != "" {
				all = []session.Paths{p}
			}
			rows, err := listSessionsIn(all, a.probe())
			if err != nil {
				return Exit(ExitFailed, "%v", err)
			}
			if a.json() {
				if rows == nil {
					rows = []listRow{}
				}
				b, _ := json.MarshalIndent(rows, "", "  ")
				fmt.Fprintln(a.stdout, string(b))
				return nil
			}
			// The PROFILE column appears only on a host that has more
			// than one config dir to tell apart.
			withProfile := len(all) > 1
			tw := tabwriter.NewWriter(a.stdout, 0, 0, 2, ' ', 0)
			if withProfile {
				fmt.Fprintln(tw, "ID\tSTATE\tPROFILE\tNAME\tPID\tCWD\tBRANCH\tLAST ACTIVE")
			} else {
				fmt.Fprintln(tw, "ID\tSTATE\tNAME\tPID\tCWD\tBRANCH\tLAST ACTIVE")
			}
			for _, r := range rows {
				pid := ""
				if r.PID != 0 {
					pid = fmt.Sprint(r.PID)
				}
				if withProfile {
					fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.ID[:8], r.State, profileLabel(r.Profile, r.ConfigDir), r.Name, pid, r.Cwd, r.Branch, r.Last)
					continue
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.ID[:8], r.State, r.Name, pid, r.Cwd, r.Branch, r.Last)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&host, "host", "", "list sessions on a remote host")
	remoteFlags(cmd, &via, &opts)
	return cmd
}
