package orchestrate

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mithro/go-claude-teleport/internal/job"
	"github.com/mithro/go-claude-teleport/internal/remote"
	"github.com/mithro/go-claude-teleport/internal/session"
)

// addProfile gives h a claude-profile style config dir ~/.claude-NAME,
// marked as used the way claude-profile (and session.DiscoverProfiles)
// recognises one, and returns h's Paths re-rooted there.
func addProfile(t *testing.T, h *host, name string) session.Paths {
	t.Helper()
	dir := filepath.Join(h.paths.Home, ".claude-"+name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".claude.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return h.paths.WithConfigDir(dir)
}

// seedSessionIn is seedSession for a session that lives in a profile: the
// claude that creates it runs with CLAUDE_CONFIG_DIR set to p's config dir.
func seedSessionIn(t *testing.T, p session.Paths, cwd string) {
	t.Helper()
	os.MkdirAll(cwd, 0o755)
	cmd := exec.Command("claude", "-p", "--session-id", sid, "remember the word pineapple")
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), "HOME="+p.Home, "CLAUDE_CONFIG_DIR="+p.ConfigDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("seed: %v\n%s", err, out)
	}
}

// transcriptsUnder lists every copy of the session's transcript below one
// config dir.
func transcriptsUnder(t *testing.T, configDir string) []string {
	t.Helper()
	hits, err := filepath.Glob(filepath.Join(configDir, "projects", "*", sid+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return hits
}

// rerun is `claude-teleport continue`: a fresh process, so fresh endpoints
// rooted at each host's DEFAULT config dir, running the stored job again.
func rerun(t *testing.T, o Options, src, dst *host) (*Plan, *job.Journal, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	driver := src
	if o.Direction == "from" {
		driver = dst
	}
	src.ep = remote.NewLocal(src.paths, selfExe(t), src.opts)
	dst.ep = remote.NewLocal(dst.paths, selfExe(t), dst.opts)
	factory := func(context.Context, Options) (remote.Endpoint, remote.Endpoint, func(), error) {
		return src.ep, dst.ep, func() {}, nil
	}
	err := RunJob(ctx, driver.paths.DataDir, sid, factory, t.Logf)
	jj, _, _ := job.Open(driver.paths.DataDir, sid)
	p, _ := PlanFromJournal(jj)
	return p, jj, err
}

// Issue #36: a session in profile "work" goes into the destination's own
// "work" profile — files, merges and all — and nothing lands in ~/.claude.
// The source endpoint is rooted at ~/.claude and nobody set
// CLAUDE_CONFIG_DIR: the session is found anyway (issue #35).
func TestE2EProfileSessionGoesToTheSameNamedProfile(t *testing.T) {
	src := newHost(t, "laptop.example", "alice", nil)
	dst := newHost(t, "big-storage.example", "bob", nil)
	srcWork := addProfile(t, src, "work")
	dstWork := addProfile(t, dst, "work")
	addProfile(t, dst, "other")
	cwd := filepath.Join(src.paths.Home, "proj")
	seedSessionIn(t, srcWork, cwd)

	p, j := teleport(t, baseOptions(), src, dst)
	if j.Outcome != "success" {
		t.Fatalf("outcome %q", j.Outcome)
	}
	if p.Options.SourceConfigDir != srcWork.ConfigDir || p.Options.DestConfigDir != dstWork.ConfigDir {
		t.Errorf("config dirs = %q -> %q, want %q -> %q", p.Options.SourceConfigDir, p.Options.DestConfigDir, srcWork.ConfigDir, dstWork.ConfigDir)
	}
	if !strings.Contains(p.DestConfigWhy, "same name") {
		t.Errorf("why = %q", p.DestConfigWhy)
	}
	if got := transcriptsUnder(t, dstWork.ConfigDir); len(got) != 1 {
		t.Errorf("transcripts in the destination's work profile: %v", got)
	}
	for _, dir := range []string{dst.paths.ConfigDir, filepath.Join(dst.paths.Home, ".claude-other")} {
		if got := transcriptsUnder(t, dir); len(got) != 0 {
			t.Errorf("the session must not be in %s: %v", dir, got)
		}
	}
	// The pty resume ran with the profile's CLAUDE_CONFIG_DIR: it appended
	// to the profile's copy rather than starting a new one elsewhere.
	dstCwd := filepath.Join(dst.paths.Home, "proj")
	tr, err := os.ReadFile(filepath.Join(dstWork.ProjectDir(dstCwd), sid+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(tr), src.paths.Home) {
		t.Errorf("destination transcript still names the source home:\n%s", tr)
	}
	var buf strings.Builder
	p.Render(&buf)
	for _, w := range []string{"config", "(profile work)", "same name"} {
		if !strings.Contains(buf.String(), w) {
			t.Errorf("plan render lacks %q:\n%s", w, buf.String())
		}
	}
}

// Issue #35: the destination has no profile of that name, so the session
// goes into its default config dir — which needs the source config dir
// mapped to the destination's. Without the mapping every session file kept
// its ~/.claude-work path and the destination refused the manifest ("is
// not under config dir") unless the user passed --map by hand.
func TestE2EProfileSessionToAHostWithoutThatProfile(t *testing.T) {
	src := newHost(t, "laptop.example", "alice", nil)
	dst := newHost(t, "big-storage.example", "bob", nil)
	srcWork := addProfile(t, src, "work")
	cwd := filepath.Join(src.paths.Home, "proj")
	seedSessionIn(t, srcWork, cwd)

	p, j := teleport(t, baseOptions(), src, dst)
	if j.Outcome != "success" {
		t.Fatalf("outcome %q", j.Outcome)
	}
	if p.Options.DestConfigDir != dst.paths.ConfigDir {
		t.Errorf("dest config dir = %q, want the default %q", p.Options.DestConfigDir, dst.paths.ConfigDir)
	}
	if !strings.Contains(p.DestConfigWhy, `no profile "work"`) {
		t.Errorf("why = %q", p.DestConfigWhy)
	}
	if got := transcriptsUnder(t, dst.paths.ConfigDir); len(got) != 1 {
		t.Errorf("transcripts in the destination's default config dir: %v", got)
	}
	mapped := false
	for _, m := range p.PathMap {
		if m.From == srcWork.ConfigDir && m.To == dst.paths.ConfigDir {
			mapped = true
		}
	}
	if !mapped {
		t.Errorf("no mapping %s -> %s in %v", srcWork.ConfigDir, dst.paths.ConfigDir, p.PathMap)
	}
}

// --dest-profile overrides the same-name default; --dest-config-dir names
// the directory itself.
func TestE2EDestProfileFlags(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(o *Options, other string)
	}{
		{"dest-profile", func(o *Options, _ string) { o.DestProfile = "other" }},
		{"dest-config-dir", func(o *Options, other string) { o.DestConfigDir = other }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := newHost(t, "laptop.example", "alice", nil)
			dst := newHost(t, "big-storage.example", "bob", nil)
			srcWork := addProfile(t, src, "work")
			addProfile(t, dst, "work")
			dstOther := addProfile(t, dst, "other")
			seedSessionIn(t, srcWork, filepath.Join(src.paths.Home, "proj"))
			o := baseOptions()
			tc.set(&o, dstOther.ConfigDir)
			p, j := teleport(t, o, src, dst)
			if j.Outcome != "success" {
				t.Fatalf("outcome %q", j.Outcome)
			}
			if p.Options.DestConfigDir != dstOther.ConfigDir || len(transcriptsUnder(t, dstOther.ConfigDir)) != 1 {
				t.Errorf("dest config dir = %q, transcripts %v", p.Options.DestConfigDir, transcriptsUnder(t, dstOther.ConfigDir))
			}
			if got := transcriptsUnder(t, filepath.Join(dst.paths.Home, ".claude-work")); len(got) != 0 {
				t.Errorf("must not also be in work: %v", got)
			}
		})
	}
}

// Issue #36's start step: the destination pane's shell has
// CLAUDE_CONFIG_DIR pointing somewhere else entirely (here ~/.claude, as
// the fixture sets it), and the session is in the "work" profile. The
// placeholder typed into the pane must make the resumed Claude use the
// profile, and the confirmation must look for its registry entry there.
func TestE2EProfileStartConfirmsInTheProfile(t *testing.T) {
	src := newHost(t, "laptop.example", "alice", nil)
	dst := newHost(t, "big-storage.example", "bob", newFakeTmux())
	srcWork := addProfile(t, src, "work")
	dstWork := addProfile(t, dst, "work")
	seedSessionIn(t, srcWork, filepath.Join(src.paths.Home, "proj"))

	o := baseOptions()
	o.State = "running"
	p, j := teleport(t, o, src, dst)
	if j.Outcome != "success" {
		t.Fatalf("outcome %q (start: %s)", j.Outcome, j.Step("start").Error)
	}
	if p.DestRegistry == nil || p.DestRegistry.Status != "idle" {
		t.Fatalf("destination registry = %+v", p.DestRegistry)
	}
	regs, err := session.ReadRegistry(dstWork.SessionsDir())
	if err != nil || len(regs) != 1 || regs[0].SessionID != sid {
		t.Errorf("the resumed Claude must have registered in the work profile: %+v %v", regs, err)
	}
	if regs, _ := session.ReadRegistry(dst.paths.SessionsDir()); len(regs) != 0 {
		t.Errorf("nothing may register in the default config dir: %+v", regs)
	}
	if got := transcriptsUnder(t, dst.paths.ConfigDir); len(got) != 0 {
		t.Errorf("the resumed Claude started a second transcript in ~/.claude: %v", got)
	}
}

// ~/.claude is a symlink to a profile directory on a host whose `claude`
// is claude-profile's launcher. The profile is then Claude Desktop's
// directory under another name: claude-profile lists it as reserved and
// its launcher starts and resumes nothing in it, under either name. So
// there is no name to put the session in under (this test used to expect
// the profile's: the teleport then installed everything and failed at its
// start step). It is refused at preflight, by default and by either name,
// whether or not the session is already there, and another profile works.
func TestBindDestRefusesASymlinkedDefaultUnderClaudeProfile(t *testing.T) {
	dst := newHost(t, "big-storage.example", "bob", nil)
	if err := os.RemoveAll(dst.paths.ConfigDir); err != nil {
		t.Fatal(err)
	}
	work := addProfile(t, dst, "work")
	other := addProfile(t, dst, "other")
	if err := os.Symlink(work.ConfigDir, dst.paths.ConfigDir); err != nil {
		t.Fatal(err)
	}
	for _, already := range []bool{false, true} {
		if already {
			tr := filepath.Join(work.ProjectDir("/w/p"), sid+".jsonl")
			os.MkdirAll(filepath.Dir(tr), 0o700)
			if err := os.WriteFile(tr, []byte(`{"type":"user","cwd":"/w/p"}`+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		dst.ep = remote.NewLocal(dst.paths, selfExe(t), dst.opts)
		hi, err := dst.ep.Hello(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if pr, ok := session.FindProfile(hi.Profiles, "work"); !ok || !pr.Reserved {
			t.Fatalf("the host must report work as reserved: %+v", hi.Profiles)
		}
		hi.HasClaudeProfile, hi.ClaudeIsProfileLauncher = true, true
		for name, o := range map[string]Options{
			"no flag":                {},
			"--dest-profile default": {DestProfile: "default"},
			"--dest-profile work":    {DestProfile: "work"},
			"--dest-config-dir work": {DestConfigDir: work.ConfigDir},
		} {
			dst.ep = remote.NewLocal(dst.paths, selfExe(t), dst.opts)
			p := &Plan{DestInfo: hi, Session: &session.Session{ID: session.ID(sid)}}
			p.SourceInfo.Home = "/home/alice"
			p.Options.SourceConfigDir = "/home/alice/.claude"
			var re *RefusedError
			err := p.bindDest(context.Background(), o, dst.ep)
			if !asRefused(err, &re) {
				t.Errorf("already there %v, %s: want a refusal, got %v (dest %q)", already, name, err, p.Options.DestConfigDir)
				continue
			}
			for _, w := range []string{"Claude Desktop", "--dest-profile", ": other)"} {
				if !strings.Contains(re.Reason, w) {
					t.Errorf("already there %v, %s: refusal lacks %q: %s", already, name, w, re.Reason)
				}
			}
			if dst.ep.Paths().ConfigDir != dst.paths.ConfigDir {
				t.Errorf("%s: a refused destination re-rooted the endpoint", name)
			}
		}
		if already {
			continue // the session is in the reserved directory: elsewhere would fork it
		}
		dst.ep = remote.NewLocal(dst.paths, selfExe(t), dst.opts)
		p := &Plan{DestInfo: hi, Session: &session.Session{ID: session.ID(sid)}}
		p.SourceInfo.Home = "/home/alice"
		if err := p.bindDest(context.Background(), Options{DestProfile: "other"}, dst.ep); err != nil || p.Options.DestConfigDir != other.ConfigDir {
			t.Errorf("a profile that is not reserved must work: %v (dest %q)", err, p.Options.DestConfigDir)
		}
	}
	// Without the launcher the same host takes the session in ~/.claude:
	// a plain `claude` resumes there.
	dst.ep = remote.NewLocal(dst.paths, selfExe(t), dst.opts)
	hi, _ := dst.ep.Hello(context.Background())
	hi.ClaudeIsProfileLauncher = false
	p := &Plan{DestInfo: hi, Session: &session.Session{ID: session.ID(sid)}}
	p.SourceInfo.Home = "/home/alice"
	p.Options.SourceConfigDir = "/home/alice/.claude"
	if err := p.bindDest(context.Background(), Options{}, dst.ep); err != nil {
		t.Errorf("without claude-profile's launcher: %v", err)
	}
}

func TestPreflightRefusesAnUnknownDestProfile(t *testing.T) {
	src := newHost(t, "laptop.example", "alice", nil)
	dst := newHost(t, "big-storage.example", "bob", nil)
	addProfile(t, dst, "work")
	seedSession(t, src, filepath.Join(src.paths.Home, "proj"))
	o := baseOptions()
	o.DestProfile = "nope"
	_, err := Preflight(context.Background(), o, src.ep, dst.ep, sid)
	var re *RefusedError
	if !asRefused(err, &re) || !strings.Contains(re.Reason, `no profile "nope"`) || !strings.Contains(re.Reason, "default, work") {
		t.Fatalf("want a refusal listing the profiles, got %v", err)
	}
}

// A destination will only root itself at a config dir it already has: the
// directory comes from the other host.
func TestPreflightRefusesADestConfigDirTheHostDoesNotHave(t *testing.T) {
	src := newHost(t, "laptop.example", "alice", nil)
	dst := newHost(t, "big-storage.example", "bob", nil)
	seedSession(t, src, filepath.Join(src.paths.Home, "proj"))
	o := baseOptions()
	o.DestConfigDir = filepath.Join(dst.paths.Home, ".ssh")
	_, err := Preflight(context.Background(), o, src.ep, dst.ep, sid)
	var re *RefusedError
	if !asRefused(err, &re) || !strings.Contains(re.Reason, "is not a Claude config dir") {
		t.Fatalf("want a refusal, got %v", err)
	}
	if dst.ep.Paths().ConfigDir != dst.paths.ConfigDir {
		t.Errorf("a refused config dir must not re-root the endpoint: %s", dst.ep.Paths().ConfigDir)
	}
}

// The session is already on the destination, in a profile: use that copy
// (a second one elsewhere would fork it), and refuse an explicit request
// for a different one.
func TestPreflightUsesTheProfileThatAlreadyHoldsTheSession(t *testing.T) {
	src := newHost(t, "laptop.example", "alice", nil)
	dst := newHost(t, "big-storage.example", "bob", nil)
	dstPcb := addProfile(t, dst, "pcb")
	addProfile(t, dst, "work")
	cwd := filepath.Join(src.paths.Home, "proj")
	seedSession(t, src, cwd)
	// The destination's copy: the same transcript, one record shorter
	// would be a fast-forward; identical is the simplest already-there.
	srcTr := filepath.Join(src.paths.ProjectDir(cwd), sid+".jsonl")
	raw, err := os.ReadFile(srcTr)
	if err != nil {
		t.Fatal(err)
	}
	dstCwd := filepath.Join(dst.paths.Home, "proj")
	dstTr := filepath.Join(dstPcb.ProjectDir(dstCwd), sid+".jsonl")
	os.MkdirAll(filepath.Dir(dstTr), 0o700)
	os.WriteFile(dstTr, []byte(strings.ReplaceAll(string(raw), src.paths.Home, dst.paths.Home)), 0o600)

	p, err := Preflight(context.Background(), baseOptions(), src.ep, dst.ep, sid)
	if err != nil {
		t.Fatal(err)
	}
	if p.Options.DestConfigDir != dstPcb.ConfigDir || !strings.Contains(p.DestConfigWhy, "already exists") {
		t.Errorf("dest = %q (%s), want the pcb profile", p.Options.DestConfigDir, p.DestConfigWhy)
	}

	dst.ep = remote.NewLocal(dst.paths, selfExe(t), dst.opts)
	o := baseOptions()
	o.DestProfile = "work"
	_, err = Preflight(context.Background(), o, src.ep, dst.ep, sid)
	var re *RefusedError
	if !asRefused(err, &re) || !strings.Contains(re.Reason, "would fork it") || !strings.Contains(re.Reason, dstPcb.ConfigDir) {
		t.Fatalf("want a refusal naming where the session is, got %v", err)
	}

	// In two places: never guess.
	other := filepath.Join(dst.paths.ProjectDir(dstCwd), sid+".jsonl")
	os.MkdirAll(filepath.Dir(other), 0o700)
	os.WriteFile(other, raw, 0o600)
	dst.ep = remote.NewLocal(dst.paths, selfExe(t), dst.opts)
	_, err = Preflight(context.Background(), baseOptions(), src.ep, dst.ep, sid)
	if !asRefused(err, &re) || !strings.Contains(re.Reason, "exists in 2 config dirs") || !strings.Contains(re.Reason, "--dest-profile") {
		t.Fatalf("want a refusal asking which, got %v", err)
	}
}

// Issue #36: with claude-profile's launcher as `claude`, a session put in
// ~/.claude can never be resumed. Say so at preflight, with the profiles
// to choose from, instead of failing at the start step with exit 5.
func TestBindDestRefusesTheReservedDefaultUnderClaudeProfile(t *testing.T) {
	dst := newHost(t, "big-storage.example", "bob", nil)
	addProfile(t, dst, "pcb")
	hi, err := dst.ep.Hello(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	hi.HasClaudeProfile, hi.ClaudeIsProfileLauncher = true, true
	newPlan := func() *Plan {
		p := &Plan{DestInfo: hi, Session: &session.Session{ID: session.ID(sid)}}
		p.SourceInfo.Home = "/home/alice"
		p.Options.SourceConfigDir = "/home/alice/.claude"
		return p
	}

	err = newPlan().bindDest(context.Background(), Options{}, dst.ep)
	var re *RefusedError
	if !asRefused(err, &re) {
		t.Fatalf("want a refusal, got %v", err)
	}
	// The profiles to choose from are the ones the launcher will start
	// a session in: not default, which is what is being refused.
	for _, w := range []string{"claude-profile", "--dest-profile", ": pcb)", "Claude Desktop"} {
		if !strings.Contains(re.Reason, w) {
			t.Errorf("refusal lacks %q: %s", w, re.Reason)
		}
	}

	// A profile is fine on the same host.
	p := newPlan()
	if err := p.bindDest(context.Background(), Options{DestProfile: "pcb"}, dst.ep); err != nil {
		t.Fatal(err)
	}
	if p.Options.DestConfigDir != filepath.Join(dst.paths.Home, ".claude-pcb") || dst.ep.Paths().ConfigDir != p.Options.DestConfigDir {
		t.Errorf("dest = %q, endpoint at %q", p.Options.DestConfigDir, dst.ep.Paths().ConfigDir)
	}
}

func asRefused(err error, target **RefusedError) bool {
	re, ok := err.(*RefusedError)
	if ok {
		*target = re
	}
	return ok
}
