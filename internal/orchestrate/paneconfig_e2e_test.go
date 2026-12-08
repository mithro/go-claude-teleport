package orchestrate

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mithro/go-claude-teleport/internal/remote"
	"github.com/mithro/go-claude-teleport/internal/session"
)

// paneExports makes every pane of h's tmux start with extra in its
// environment, after the fixture's own: what a shell rc file exporting
// CLAUDE_CONFIG_DIR does on a real host.
func paneExports(h *host, extra ...string) {
	base := h.tmux.env
	h.tmux.env = func(paneID, sess, win string) []string { return append(base(paneID, sess, win), extra...) }
}

// recordClaudesConfigDir makes the fake claude started in h's panes write
// the CLAUDE_CONFIG_DIR it was given ("unset" for none) to the returned
// file.
func recordClaudesConfigDir(h *host) (string, string) {
	saw := filepath.Join(h.paths.Home, "claude-saw-config-dir")
	return saw, `FAKECLAUDE_RUN_CHILD=echo "${CLAUDE_CONFIG_DIR-unset}" > ` + saw
}

func readSaw(t *testing.T, path string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		raw, err := os.ReadFile(path)
		if err == nil && len(raw) > 0 {
			return strings.TrimSpace(string(raw))
		}
		if time.Now().After(deadline) {
			t.Fatalf("the claude in the pane never recorded its CLAUDE_CONFIG_DIR: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The session goes into the destination's ~/.claude, and the destination
// pane's shell exports CLAUDE_CONFIG_DIR for another profile. The Claude
// started there must use ~/.claude all the same — with the variable
// REMOVED, which is how Claude Code is told "the default" — and the
// confirmation must find it registered there.
func TestE2EDefaultConfigDirStartIgnoresThePanesOwn(t *testing.T) {
	src := newHost(t, "laptop.example", "alice", nil)
	dst := newHost(t, "big-storage.example", "bob", newFakeTmux())
	other := addProfile(t, dst, "other")
	saw, record := recordClaudesConfigDir(dst)
	paneExports(dst, "CLAUDE_CONFIG_DIR="+other.ConfigDir, record)
	seedSession(t, src, filepath.Join(src.paths.Home, "proj"))

	o := baseOptions()
	o.State = "running"
	p, j := teleport(t, o, src, dst)
	if j.Outcome != "success" {
		t.Fatalf("outcome %q (start: %s)", j.Outcome, j.Step("start").Error)
	}
	if p.Options.DestConfigDir != dst.paths.ConfigDir {
		t.Fatalf("fixture: planned into %q, want the default", p.Options.DestConfigDir)
	}
	if got := readSaw(t, saw); got != "unset" {
		t.Errorf("the resumed Claude ran with CLAUDE_CONFIG_DIR=%s, want it unset", got)
	}
	regs, err := session.ReadRegistry(dst.paths.SessionsDir())
	if err != nil || len(regs) != 1 || regs[0].SessionID != sid {
		t.Errorf("the resumed Claude must have registered in ~/.claude: %+v %v", regs, err)
	}
	if regs, _ := session.ReadRegistry(other.SessionsDir()); len(regs) != 0 {
		t.Errorf("nothing may register in the pane's own profile: %+v", regs)
	}
	if got := transcriptsUnder(t, other.ConfigDir); len(got) != 0 {
		t.Errorf("a second transcript was started in the pane's own profile: %v", got)
	}
}

// The other environment: the destination pane's shell exports
// CLAUDE_CONFIG_DIR=$HOME/.claude itself (an interactive rc file), which
// the helper never saw — its Paths say "default, variable unset". No
// --export-config-dir is typed, and the placeholder must leave the pane's
// variable alone: that host keeps .claude.json inside the directory.
func TestE2EDefaultConfigDirStartKeepsAPaneThatNamesIt(t *testing.T) {
	src := newHost(t, "laptop.example", "alice", nil)
	dst := newHost(t, "big-storage.example", "bob", newFakeTmux())
	if dst.paths.ConfigDirFromEnv {
		t.Fatal("fixture: the helper must not see the variable")
	}
	saw, record := recordClaudesConfigDir(dst)
	paneExports(dst, "CLAUDE_CONFIG_DIR="+dst.paths.ConfigDir, record)
	seedSession(t, src, filepath.Join(src.paths.Home, "proj"))

	o := baseOptions()
	o.State = "running"
	_, j := teleport(t, o, src, dst)
	if j.Outcome != "success" {
		t.Fatalf("outcome %q (start: %s)", j.Outcome, j.Step("start").Error)
	}
	if got := readSaw(t, saw); got != dst.paths.ConfigDir {
		t.Errorf("the resumed Claude ran with CLAUDE_CONFIG_DIR=%s, want the pane's own %s kept", got, dst.paths.ConfigDir)
	}
	regs, err := session.ReadRegistry(dst.paths.SessionsDir())
	if err != nil || len(regs) != 1 || regs[0].SessionID != sid {
		t.Errorf("the resumed Claude must have registered in ~/.claude: %+v %v", regs, err)
	}
}

// And the helper's environment DOES set the variable to $HOME/.claude
// while the pane's shell exports another profile: --export-config-dir is
// typed, and the started Claude gets the variable naming ~/.claude — where
// the helper merged the project entry.
func TestE2EDefaultConfigDirStartExportsWhenTheHelperDoes(t *testing.T) {
	src := newHost(t, "laptop.example", "alice", nil)
	dst := newHost(t, "big-storage.example", "bob", newFakeTmux())
	other := addProfile(t, dst, "other")
	dst.paths.ConfigDirFromEnv = true
	dst.paths.GlobalJSON = filepath.Join(dst.paths.ConfigDir, ".claude.json")
	dst.ep = remote.NewLocal(dst.paths, selfExe(t), dst.opts)
	saw, record := recordClaudesConfigDir(dst)
	paneExports(dst, "CLAUDE_CONFIG_DIR="+other.ConfigDir, record)
	seedSession(t, src, filepath.Join(src.paths.Home, "proj"))

	o := baseOptions()
	o.State = "running"
	_, j := teleport(t, o, src, dst)
	if j.Outcome != "success" {
		t.Fatalf("outcome %q (start: %s)", j.Outcome, j.Step("start").Error)
	}
	if got := readSaw(t, saw); got != dst.paths.ConfigDir {
		t.Errorf("the resumed Claude ran with CLAUDE_CONFIG_DIR=%s, want %s", got, dst.paths.ConfigDir)
	}
	if regs, _ := session.ReadRegistry(other.SessionsDir()); len(regs) != 0 {
		t.Errorf("nothing may register in the pane's own profile: %+v", regs)
	}
}

// The same, for the `suspended` end state: the command left in the pane
// names ~/.claude, so the Claude it starts later is not sent elsewhere.
func TestE2EDefaultConfigDirSuspendNamesTheConfigDir(t *testing.T) {
	src := newHost(t, "laptop.example", "alice", nil)
	dst := newHost(t, "big-storage.example", "bob", newFakeTmux())
	other := addProfile(t, dst, "other")
	paneExports(dst, "CLAUDE_CONFIG_DIR="+other.ConfigDir)
	seedSession(t, src, filepath.Join(src.paths.Home, "proj"))

	// Before anything is typed into a pane: with a claude-resume on this
	// machine the suspended state would run it, and that form has its own
	// test (with a stand-in) below.
	if hi, err := dst.ep.Hello(context.Background()); err != nil || hi.HasClaudeResume {
		t.Skipf("claude-resume is installed on this machine (%v); see TestE2ESuspendWithClaudeResumeFixesTheConfigDir", err)
	}
	o := baseOptions()
	o.State = "suspended"
	p, j := teleport(t, o, src, dst)
	if j.Outcome != "success" {
		t.Fatalf("outcome %q (shape: %s)", j.Outcome, j.Step("shape").Error)
	}
	argv := strings.Join(waitPlaceholderForeground(t, dst, p.DestRef), " ")
	if !strings.Contains(argv, "--resume "+sid+" --config-dir "+dst.paths.ConfigDir) || strings.Contains(argv, "--export-config-dir") {
		t.Errorf("placeholder argv = %s", argv)
	}
}

// With go-tmux-saver's claude-resume on the destination, ~/.claude keeps
// it — started through env(1) so that it, and the Claude it starts later,
// do not inherit the pane's CLAUDE_CONFIG_DIR. The pane's process is still
// `claude-resume <uuid>`.
func TestE2ESuspendWithClaudeResumeFixesTheConfigDir(t *testing.T) {
	src := newHost(t, "laptop.example", "alice", nil)
	dst := newHost(t, "big-storage.example", "bob", newFakeTmux())
	other := addProfile(t, dst, "other")
	// A stand-in claude-resume where Hello looks for one: it records what
	// it was given and waits, as the real one waits for Enter.
	bin := filepath.Join(dst.paths.Home, ".local", "bin")
	saw := filepath.Join(dst.paths.Home, "claude-resume-saw")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\necho \"${CLAUDE_CONFIG_DIR-unset}\" > " + saw + "\nread _\n"
	if err := os.WriteFile(filepath.Join(bin, "claude-resume"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	paneExports(dst, "CLAUDE_CONFIG_DIR="+other.ConfigDir, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	dst.ep = remote.NewLocal(dst.paths, selfExe(t), dst.opts)
	if hi, err := dst.ep.Hello(context.Background()); err != nil || !hi.HasClaudeResume {
		t.Fatalf("fixture: claude-resume not found on the destination: %+v %v", hi.HasClaudeResume, err)
	}
	seedSession(t, src, filepath.Join(src.paths.Home, "proj"))

	o := baseOptions()
	o.State = "suspended"
	p, j := teleport(t, o, src, dst)
	if j.Outcome != "success" {
		t.Fatalf("outcome %q (shape: %s)", j.Outcome, j.Step("shape").Error)
	}
	if got := readSaw(t, saw); got != "unset" {
		t.Errorf("claude-resume ran with CLAUDE_CONFIG_DIR=%s, want it unset", got)
	}
	argv := strings.Join(waitPlaceholderForeground(t, dst, p.DestRef), " ")
	if !strings.Contains(argv, "claude-resume "+sid) || strings.Contains(argv, "claude-teleport") {
		t.Errorf("pane argv = %s", argv)
	}
}

// paneConfig: what each kind of config dir makes the typed command say.
func TestPaneConfig(t *testing.T) {
	home := "/home/bob"
	def := session.NewPaths(home, "", "", false)
	defFromEnv := session.NewPaths(home, home+"/.claude", "", true)
	work := def.WithConfigDir(home + "/.claude-work")
	for _, tc := range []struct {
		name string
		dir  string
		p    session.Paths
		want PaneConfig
	}{
		{"not recorded", "", def, PaneConfig{}},
		{"default", home + "/.claude", def, PaneConfig{Dir: home + "/.claude", Default: true}},
		{"default named by the environment", home + "/.claude", defFromEnv, PaneConfig{Dir: home + "/.claude", Default: true, FromEnv: true}},
		{"profile", home + "/.claude-work", work, PaneConfig{Dir: home + "/.claude-work", FromEnv: true}},
		// An endpoint rooted somewhere else says nothing about dir.
		{"endpoint elsewhere", home + "/.claude", work, PaneConfig{Dir: home + "/.claude", Default: true}},
		{"no endpoint", home + "/.claude", session.Paths{}, PaneConfig{Dir: home + "/.claude", Default: true}},
	} {
		if got := paneConfig(home, tc.dir, tc.p); got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}
