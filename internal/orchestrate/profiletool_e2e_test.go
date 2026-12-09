package orchestrate

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mithro/go-claude-teleport/internal/remote"
	"github.com/mithro/go-claude-teleport/internal/session"
)

// fakeClaudeProfile writes an executable claude-profile whose `list
// --json` runs body, and makes h ask it for its profiles, as a host with
// claude-profile installed does. No real claude-profile is involved.
func fakeClaudeProfile(t *testing.T, h *host, body string) {
	t.Helper()
	tool := filepath.Join(t.TempDir(), "claude-profile")
	script := "#!/bin/sh\nif [ \"$*\" != 'list --json' ]; then echo \"unexpected arguments: $*\" >&2; exit 64; fi\n" + body + "\n"
	if err := os.WriteFile(tool, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	home := h.paths.Home
	h.paths.Profiles = session.NewProfileSource(func() session.ProfileListing {
		return remote.ListProfiles(context.Background(), tool, home, []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")})
	})
	h.ep = remote.NewLocal(h.paths, selfExe(t), h.opts)
}

// claudeProfileLists gives h a claude-profile that lists these profiles
// (pairs of name and directory) and nothing else.
func claudeProfileLists(t *testing.T, h *host, nameDir ...string) {
	t.Helper()
	var ps []string
	for i := 0; i+1 < len(nameDir); i += 2 {
		ps = append(ps, fmt.Sprintf(`{"name": %q, "dir": %q, "default": %v, "reserved": false, "account": "", "logged_in": false, "chromes": []}`,
			nameDir[i], nameDir[i+1], nameDir[i] == "default"))
	}
	doc := filepath.Join(t.TempDir(), "list.json")
	if err := os.WriteFile(doc, []byte(`{"accounts": [], "account_details": [], "profiles": [`+strings.Join(ps, ", ")+`], "configs": [], "chromes": []}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeClaudeProfile(t, h, "cat '"+doc+"'")
}

// extraProfile makes a used config dir outside the ~/.claude-NAME pattern.
func extraProfile(t *testing.T, h *host, rel string) session.Paths {
	t.Helper()
	dir := filepath.Join(h.paths.Home, rel)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".claude.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return h.paths.WithConfigDir(dir)
}

// A profile that exists only because claude-profile says so (an
// extra_profiles entry: a directory outside ~/.claude-NAME) is a profile
// everywhere. The session is found in the source's without anyone naming
// the directory; it goes into the destination's profile of the SAME NAME,
// which is a different path there; and `continue` — fresh endpoints rooted
// at each host's default — finds both again.
func TestE2EExtraProfileGoesToTheSameNamedExtraProfile(t *testing.T) {
	src := newHost(t, "laptop.example", "alice", nil)
	dst := newHost(t, "big-storage.example", "bob", nil)
	srcFar := extraProfile(t, src, "elsewhere/cc-far")
	dstFar := extraProfile(t, dst, "srv/claude/far")
	addProfile(t, dst, "work")
	claudeProfileLists(t, src, "default", src.paths.ConfigDir, "far", srcFar.ConfigDir)
	claudeProfileLists(t, dst, "default", dst.paths.ConfigDir, "far", dstFar.ConfigDir, "work", filepath.Join(dst.paths.Home, ".claude-work"))
	seedSessionIn(t, srcFar, filepath.Join(src.paths.Home, "proj"))

	o := baseOptions()
	p, j := teleport(t, o, src, dst)
	if j.Outcome != "success" {
		t.Fatalf("outcome %q", j.Outcome)
	}
	if p.Options.SourceConfigDir != srcFar.ConfigDir || p.Options.DestConfigDir != dstFar.ConfigDir {
		t.Errorf("config dirs = %q -> %q, want %q -> %q", p.Options.SourceConfigDir, p.Options.DestConfigDir, srcFar.ConfigDir, dstFar.ConfigDir)
	}
	if !strings.Contains(p.DestConfigWhy, "same name") {
		t.Errorf("why = %q", p.DestConfigWhy)
	}
	if got := transcriptsUnder(t, dstFar.ConfigDir); len(got) != 1 {
		t.Errorf("transcripts in the destination's far profile: %v", got)
	}
	for _, dir := range []string{dst.paths.ConfigDir, filepath.Join(dst.paths.Home, ".claude-work")} {
		if got := transcriptsUnder(t, dir); len(got) != 0 {
			t.Errorf("the session must not be in %s: %v", dir, got)
		}
	}
	var buf strings.Builder
	p.Render(&buf)
	if want := srcFar.ConfigDir + " (profile far) -> " + dstFar.ConfigDir + " (profile far)"; !strings.Contains(buf.String(), want) {
		t.Errorf("plan render lacks %q:\n%s", want, buf.String())
	}

	p, j, err := rerun(t, o, src, dst)
	if err != nil || j.Outcome != "success" {
		t.Fatalf("continue: %v (outcome %q)", err, j.Outcome)
	}
	if p.Options.DestConfigDir != dstFar.ConfigDir || len(transcriptsUnder(t, dstFar.ConfigDir)) != 1 || len(transcriptsUnder(t, dst.paths.ConfigDir)) != 0 {
		t.Errorf("continue: dest %q, transcripts far %v default %v", p.Options.DestConfigDir, transcriptsUnder(t, dstFar.ConfigDir), transcriptsUnder(t, dst.paths.ConfigDir))
	}
}

// --dest-profile takes claude-profile's name for a directory anywhere, and
// --dest-config-dir the directory itself.
func TestE2EDestFlagsReachAnExtraProfile(t *testing.T) {
	for _, flag := range []string{"dest-profile", "dest-config-dir"} {
		t.Run(flag, func(t *testing.T) {
			src := newHost(t, "laptop.example", "alice", nil)
			dst := newHost(t, "big-storage.example", "bob", nil)
			dstFar := extraProfile(t, dst, "srv/claude/far")
			claudeProfileLists(t, dst, "default", dst.paths.ConfigDir, "far", dstFar.ConfigDir)
			seedSession(t, src, filepath.Join(src.paths.Home, "proj"))
			o := baseOptions()
			if flag == "dest-profile" {
				o.DestProfile = "far"
			} else {
				o.DestConfigDir = dstFar.ConfigDir
			}
			p, j := teleport(t, o, src, dst)
			if j.Outcome != "success" || p.Options.DestConfigDir != dstFar.ConfigDir || len(transcriptsUnder(t, dstFar.ConfigDir)) != 1 {
				t.Errorf("outcome %q, dest %q, transcripts %v", j.Outcome, p.Options.DestConfigDir, transcriptsUnder(t, dstFar.ConfigDir))
			}
			if got := transcriptsUnder(t, dst.paths.ConfigDir); len(got) != 0 {
				t.Errorf("must not also be in ~/.claude: %v", got)
			}
		})
	}
}

// A profile claude-profile hides on the destination (ignore_profiles) is
// not chosen for having the source profile's name, and is not offered by
// name; its directory named outright is still a Claude config dir and is
// used.
func TestE2EHiddenDestProfileIsNotOfferedButCanBeNamed(t *testing.T) {
	src := newHost(t, "laptop.example", "alice", nil)
	dst := newHost(t, "big-storage.example", "bob", nil)
	srcOld := addProfile(t, src, "old")
	dstOld := addProfile(t, dst, "old")
	claudeProfileLists(t, dst, "default", dst.paths.ConfigDir) // no "old": hidden
	seedSessionIn(t, srcOld, filepath.Join(src.paths.Home, "proj"))

	p, err := Preflight(context.Background(), baseOptions(), src.ep, dst.ep, sid)
	if err != nil {
		t.Fatal(err)
	}
	if p.Options.DestConfigDir != dst.paths.ConfigDir || !strings.Contains(p.DestConfigWhy, `no profile "old"`) {
		t.Errorf("dest = %q (%s), want the default: the same-named profile is hidden", p.Options.DestConfigDir, p.DestConfigWhy)
	}

	dst.ep = remote.NewLocal(dst.paths, selfExe(t), dst.opts)
	o := baseOptions()
	o.DestProfile = "old"
	_, err = Preflight(context.Background(), o, src.ep, dst.ep, sid)
	var re *RefusedError
	if !asRefused(err, &re) || !strings.Contains(re.Reason, `no profile "old"`) {
		t.Fatalf("--dest-profile for a hidden profile must be refused, got %v", err)
	}

	dst.ep = remote.NewLocal(dst.paths, selfExe(t), dst.opts)
	o = baseOptions()
	o.DestConfigDir = dstOld.ConfigDir
	p, j := teleport(t, o, src, dst)
	if j.Outcome != "success" || p.Options.DestConfigDir != dstOld.ConfigDir || len(transcriptsUnder(t, dstOld.ConfigDir)) != 1 {
		t.Errorf("--dest-config-dir on the hidden profile: outcome %q, dest %q, transcripts %v", j.Outcome, p.Options.DestConfigDir, transcriptsUnder(t, dstOld.ConfigDir))
	}
}

// A claude-profile that is installed and broken on both hosts never fails
// a teleport: each side falls back to the naming pattern, and the
// teleport is the one a host without claude-profile would have done.
func TestE2EBrokenClaudeProfileFallsBackToTheNamingPattern(t *testing.T) {
	src := newHost(t, "laptop.example", "alice", nil)
	dst := newHost(t, "big-storage.example", "bob", nil)
	srcWork := addProfile(t, src, "work")
	dstWork := addProfile(t, dst, "work")
	fakeClaudeProfile(t, src, "echo 'claude-profile: config.json: bad' >&2\nexit 2")
	fakeClaudeProfile(t, dst, "echo 'not json at all'")
	seedSessionIn(t, srcWork, filepath.Join(src.paths.Home, "proj"))

	p, j := teleport(t, baseOptions(), src, dst)
	if j.Outcome != "success" || p.Options.DestConfigDir != dstWork.ConfigDir || len(transcriptsUnder(t, dstWork.ConfigDir)) != 1 {
		t.Errorf("outcome %q, dest %q, transcripts %v", j.Outcome, p.Options.DestConfigDir, transcriptsUnder(t, dstWork.ConfigDir))
	}
	for _, h := range []*host{src, dst} {
		if w := h.paths.Profiles.Listing().Warning; w == "" {
			t.Errorf("%s: the fallback must leave a warning to show", h.name)
		}
	}
}

// Where `claude` is claude-profile's launcher, the launcher decides what
// can be resumed: it looks a session up in the profiles of its own list
// only. A directory it hides is therefore refused at preflight even when
// named with --dest-config-dir (which works on a host with a plain
// `claude`: TestE2EHiddenDestProfileIsNotOfferedButCanBeNamed).
func TestBindDestRefusesAHiddenDirectoryUnderClaudeProfile(t *testing.T) {
	dst := newHost(t, "big-storage.example", "bob", nil)
	dstOld := addProfile(t, dst, "old")
	dstWork := addProfile(t, dst, "work")
	claudeProfileLists(t, dst, "default", dst.paths.ConfigDir, "work", dstWork.ConfigDir) // no "old"
	hi, err := dst.ep.Hello(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	hi.HasClaudeProfile, hi.ClaudeIsProfileLauncher = true, true
	newPlan := func() *Plan {
		dst.ep = remote.NewLocal(dst.paths, selfExe(t), dst.opts)
		p := &Plan{DestInfo: hi, Session: &session.Session{ID: session.ID(sid)}}
		p.SourceInfo.Home = "/home/alice"
		p.Options.SourceConfigDir = "/home/alice/.claude"
		return p
	}
	var re *RefusedError
	err = newPlan().bindDest(context.Background(), Options{DestConfigDir: dstOld.ConfigDir}, dst.ep)
	if !asRefused(err, &re) {
		t.Fatalf("want a refusal, got %v", err)
	}
	for _, w := range []string{"only in a profile of its own list", dstOld.ConfigDir, ": work)"} {
		if !strings.Contains(re.Reason, w) {
			t.Errorf("refusal lacks %q: %s", w, re.Reason)
		}
	}
	p := newPlan()
	if err := p.bindDest(context.Background(), Options{DestConfigDir: dstWork.ConfigDir}, dst.ep); err != nil || p.Options.DestConfigDir != dstWork.ConfigDir {
		t.Errorf("--dest-config-dir on a listed profile: %v (dest %q)", err, p.Options.DestConfigDir)
	}
}

// ignore_profiles ["default"] on the destination, and a teleport with no
// flags whose source profile has no namesake there: the only place left
// is the ~/.claude the helper happens to start at, which the user hid. It
// is not chosen unasked; the refusal says what to choose from. Naming it
// is a choice and is honoured.
func TestPreflightDoesNotFallBackToAHiddenDefault(t *testing.T) {
	src := newHost(t, "laptop.example", "alice", nil)
	dst := newHost(t, "big-storage.example", "bob", nil)
	dstWork := addProfile(t, dst, "work")
	claudeProfileLists(t, dst, "work", dstWork.ConfigDir) // ~/.claude exists and is not listed
	seedSession(t, src, filepath.Join(src.paths.Home, "proj"))

	_, err := Preflight(context.Background(), baseOptions(), src.ep, dst.ep, sid)
	var re *RefusedError
	if !asRefused(err, &re) {
		t.Fatalf("want a refusal, got %v", err)
	}
	for _, w := range []string{dst.paths.ConfigDir, "hides it", "--dest-profile", ": work)", "--dest-config-dir"} {
		if !strings.Contains(re.Reason, w) {
			t.Errorf("refusal lacks %q: %s", w, re.Reason)
		}
	}

	for name, set := range map[string]func(*Options){
		"--dest-profile work":         func(o *Options) { o.DestProfile = "work" },
		"--dest-config-dir ~/.claude": func(o *Options) { o.DestConfigDir = dst.paths.ConfigDir },
	} {
		dst.ep = remote.NewLocal(dst.paths, selfExe(t), dst.opts)
		o := baseOptions()
		set(&o)
		p, err := Preflight(context.Background(), o, src.ep, dst.ep, sid)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		want := dstWork.ConfigDir
		if o.DestConfigDir != "" {
			want = dst.paths.ConfigDir
		}
		if p.Options.DestConfigDir != want {
			t.Errorf("%s: dest %q, want %q", name, p.Options.DestConfigDir, want)
		}
	}
}

// A job whose destination is a ~/.claude the destination's claude-profile
// hides (the user named it with --dest-config-dir). `continue` and
// `abandon` open fresh endpoints, which start at that very directory, so
// rooting them there changes no path — and must still make the directory
// the endpoint's own, or it would be neither searched nor listed.
func TestE2EJobInAHiddenDefaultCanBeContinuedAndAbandoned(t *testing.T) {
	src := newHost(t, "laptop.example", "alice", nil)
	dst := newHost(t, "big-storage.example", "bob", nil)
	dstWork := addProfile(t, dst, "work")
	claudeProfileLists(t, dst, "work", dstWork.ConfigDir) // ~/.claude exists and is hidden
	seedSession(t, src, filepath.Join(src.paths.Home, "proj"))

	o := baseOptions()
	o.DestConfigDir = dst.paths.ConfigDir
	p, j := teleport(t, o, src, dst)
	if j.Outcome != "success" || p.Options.DestConfigDir != dst.paths.ConfigDir || len(transcriptsUnder(t, dst.paths.ConfigDir)) != 1 {
		t.Fatalf("outcome %q, dest %q, transcripts %v", j.Outcome, p.Options.DestConfigDir, transcriptsUnder(t, dst.paths.ConfigDir))
	}

	// continue
	p, j, err := rerun(t, o, src, dst)
	if err != nil || j.Outcome != "success" {
		t.Fatalf("continue: %v (outcome %q)", err, j.Outcome)
	}
	if p.Options.DestConfigDir != dst.paths.ConfigDir || len(transcriptsUnder(t, dst.paths.ConfigDir)) != 1 || len(transcriptsUnder(t, dstWork.ConfigDir)) != 0 {
		t.Errorf("continue: dest %q, transcripts default %v work %v", p.Options.DestConfigDir, transcriptsUnder(t, dst.paths.ConfigDir), transcriptsUnder(t, dstWork.ConfigDir))
	}

	// abandon: what internal/cli does with a stored plan before it cleans
	// up — fresh endpoints, each side bound on its own.
	ctx := context.Background()
	src.ep = remote.NewLocal(src.paths, selfExe(t), src.opts)
	dst.ep = remote.NewLocal(dst.paths, selfExe(t), dst.opts)
	if _, err := dst.ep.ResolveSession(ctx, session.Selector{ID: session.ID(sid)}); err == nil {
		t.Fatal("fixture: a fresh endpoint must not search the hidden default")
	}
	srcOnly, dstOnly := p.Options, p.Options
	srcOnly.DestConfigDir, dstOnly.SourceConfigDir = "", ""
	if err := Bind(ctx, srcOnly, src.ep, dst.ep); err != nil {
		t.Fatal(err)
	}
	if err := Bind(ctx, dstOnly, src.ep, dst.ep); err != nil {
		t.Fatal(err)
	}
	if s, err := dst.ep.ResolveSession(ctx, session.Selector{ID: session.ID(sid)}); err != nil || s.Paths.ConfigDir != dst.paths.ConfigDir {
		t.Errorf("after Bind the destination must find the job's session in the hidden default: %v", err)
	}
	rows, err := dst.ep.ListSessions(ctx)
	if err != nil || len(rows) != 1 {
		t.Errorf("after Bind the destination must list the hidden default's session: %d rows, %v", len(rows), err)
	}
	hi, _ := dst.ep.Hello(ctx)
	if got := session.ProfileLabels(hi.Profiles); got != "default, work" {
		t.Errorf("after Bind: profiles = %s", got)
	}
}

// --from a host that hides its ~/.claude, for a session that is in it:
// the session is not found unasked, the error says where it did not look
// and which flag names it, and --source-config-dir reaches it.
func TestPreflightFromASourceThatHidesItsDefault(t *testing.T) {
	src := newHost(t, "big-storage.example", "bob", nil)
	dst := newHost(t, "laptop.example", "alice", nil)
	srcWork := addProfile(t, src, "work")
	claudeProfileLists(t, src, "work", srcWork.ConfigDir) // ~/.claude exists and is hidden
	seedSession(t, src, filepath.Join(src.paths.Home, "proj"))

	o := baseOptions()
	o.Direction, o.Target = "from", "bob@big-storage.example"
	_, err := Preflight(context.Background(), o, src.ep, dst.ep, sid)
	if err == nil {
		t.Fatal("a session in a hidden default must not be found unasked")
	}
	for _, w := range []string{src.paths.ConfigDir + " was not searched", "--source-config-dir " + src.paths.ConfigDir} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("the error lacks %q: %v", w, err)
		}
	}

	o.SourceConfigDir = src.paths.ConfigDir
	p, j := teleport(t, o, src, dst)
	if j.Outcome != "success" || p.Options.SourceConfigDir != src.paths.ConfigDir || len(transcriptsUnder(t, dst.paths.ConfigDir)) != 1 {
		t.Errorf("--source-config-dir: outcome %q, source %q, transcripts %v", j.Outcome, p.Options.SourceConfigDir, transcriptsUnder(t, dst.paths.ConfigDir))
	}
	if _, j, err := rerun(t, o, src, dst); err != nil || j.Outcome != "success" {
		t.Errorf("continue of a job whose source is a hidden default: %v (outcome %q)", err, j.Outcome)
	}

	// A directory the source does not have is refused, by the source.
	src.ep = remote.NewLocal(src.paths, selfExe(t), src.opts)
	o.SourceConfigDir = filepath.Join(src.paths.Home, ".ssh")
	var re *RefusedError
	if _, err := Preflight(context.Background(), o, src.ep, dst.ep, sid); !asRefused(err, &re) || !strings.Contains(re.Reason, "--source-config-dir") {
		t.Errorf("want a refusal naming the flag, got %v", err)
	}
	// With --to the flag means nothing and does nothing.
	o = baseOptions()
	o.SourceConfigDir = filepath.Join(src.paths.Home, ".ssh")
	if err := BindSourceChoice(context.Background(), o, src.ep); err != nil {
		t.Errorf("--to: %v", err)
	}
}

// --from a source that has the session in two config dirs: it is refused
// as ambiguous, the error names the flag that picks one for a --from, and
// --source-config-dir picks it.
func TestPreflightFromASourceWithTwoCopies(t *testing.T) {
	src := newHost(t, "big-storage.example", "bob", nil)
	dst := newHost(t, "laptop.example", "alice", nil)
	srcWork := addProfile(t, src, "work")
	cwd := filepath.Join(src.paths.Home, "proj")
	seedSession(t, src, cwd)
	seedSessionIn(t, srcWork, cwd)

	o := baseOptions()
	o.Direction, o.Target = "from", "bob@big-storage.example"
	_, err := Preflight(context.Background(), o, src.ep, dst.ep, sid)
	if err == nil || !strings.Contains(err.Error(), "exists in 2 config dirs") || !strings.Contains(err.Error(), "--source-config-dir DIR") {
		t.Fatalf("two copies on the source: want a refusal naming --source-config-dir, got %v", err)
	}

	src.ep = remote.NewLocal(src.paths, selfExe(t), src.opts)
	o.SourceConfigDir = srcWork.ConfigDir
	p, err := Preflight(context.Background(), o, src.ep, dst.ep, sid)
	if err != nil {
		t.Fatalf("--source-config-dir: %v", err)
	}
	if p.Options.SourceConfigDir != srcWork.ConfigDir {
		t.Errorf("--source-config-dir picks the copy: source %q", p.Options.SourceConfigDir)
	}
}

// The fork check looks where nothing else does: a copy of the session in
// a ~/.claude the destination hides is still a copy a plain `claude
// --resume` there finds. Sending the session to another profile is
// refused, and with no flag it goes where it already is.
func TestPreflightSeesACopyInAHiddenDefault(t *testing.T) {
	src := newHost(t, "laptop.example", "alice", nil)
	dst := newHost(t, "big-storage.example", "bob", nil)
	dstWork := addProfile(t, dst, "work")
	claudeProfileLists(t, dst, "work", dstWork.ConfigDir)
	seedSession(t, src, filepath.Join(src.paths.Home, "proj"))
	tr := filepath.Join(dst.paths.ProjectDir("/w/p"), sid+".jsonl")
	os.MkdirAll(filepath.Dir(tr), 0o700)
	os.WriteFile(tr, []byte(`{"type":"user","cwd":"/w/p"}`+"\n"), 0o600)

	o := baseOptions()
	o.DestProfile = "work"
	var re *RefusedError
	if _, err := Preflight(context.Background(), o, src.ep, dst.ep, sid); !asRefused(err, &re) || !strings.Contains(re.Reason, "would fork it") || !strings.Contains(re.Reason, dst.paths.ConfigDir) {
		t.Fatalf("--dest-profile work with a copy in the hidden default must be refused as a fork, got %v", err)
	}
	if got := transcriptsUnder(t, dstWork.ConfigDir); len(got) != 0 {
		t.Errorf("a second copy was installed: %v", got)
	}

	dst.ep = remote.NewLocal(dst.paths, selfExe(t), dst.opts)
	p, err := Preflight(context.Background(), baseOptions(), src.ep, dst.ep, sid)
	if err != nil || p.Options.DestConfigDir != dst.paths.ConfigDir || !strings.Contains(p.DestConfigWhy, "already exists there") {
		t.Errorf("no flag: %v, dest %q (%s); want the directory that has it", err, destOf(p), whyOf(p))
	}
}

func destOf(p *Plan) string {
	if p == nil {
		return ""
	}
	return p.Options.DestConfigDir
}

func whyOf(p *Plan) string {
	if p == nil {
		return ""
	}
	return p.DestConfigWhy
}
