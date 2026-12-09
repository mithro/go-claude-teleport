# claude-teleport

Move one in-progress [Claude Code](https://docs.anthropic.com/en/docs/claude-code)
session — its transcript and every file Claude needs to resume it, the git
worktree it is working in, and the tmux window it lives in — from one
machine to another over ssh, confirm it resumed there, and leave the source
in a state you can resume locally or teleport back later.

> **Not** `claude --teleport`. Anthropic's own `claude --teleport` moves a
> session between claude.ai *cloud* environments. `claude-teleport` moves a
> session between *your own machines*. The two are unrelated.

## Quick start

```
claude-teleport --to big-storage.example
claude-teleport --from laptop.example
claude-teleport --to big-storage.example --via jump.example
```

With no `<session>` argument, the session you are typing this into (or the
Claude running in the current tmux pane) is the one that moves. `--to` and
`--from` are aliases for the canonical `--teleport-to`/`--teleport-from`;
exactly one is required.

Type `! claude-teleport --to big-storage.example` at the Claude prompt to
run it from inside the session being moved (`!`-mode: the command notices
it is a child of the session it is about to move — `$CLAUDE_PID` matches
the session's own registry entry). The parent Claude is `SIGSTOP`ped for
the duration of the freeze/capture/transfer/install/git-attach/start/shape
steps and `SIGCONT`ed as soon as the destination is confirmed (or the job
fails); on success the command exits with a one-line summary and this
Claude exits too; on failure it exits non-zero with the error and this
Claude simply continues. `!`-mode only works with `--to`, and only while
the session is `running`.

```
alice@laptop:~/github/x/.worktrees/feat$ claude-teleport --to big-storage.example --via jump.example
Session  3f2a9c1e (running) on laptop.example
  cwd    /home/alice/github/x/.worktrees/feat
  branch feat
Move     To big-storage.example via jump.example
  claude 2.1.247 -> 2.1.247
Git
  existing-main: /home/alice/github/x already exists on the destination (same root commit)
  branch feat is fast-forward'ed to 9c1e7b4 with a packfile of the missing objects
  linked worktree is created at /home/alice/github/x/.worktrees/feat
  dirty state carried: 0 staged, 1 modified, 1 untracked, 0 deleted
tmux
  existing group "work" on /tmp/tmux-1000/default, new window "claude" in /home/alice/github/x/.worktrees/feat
End state  running
Files      214 to send, 0 already present, 0 fast-forward, 0 already staged
… (log follows) …
done: session 3f2a9c1e is now on big-storage.example (running)
```

## Install

From the signed apt repository at <https://mith.ro/go-claude-teleport/>, on
Debian or Raspberry Pi OS. There is one per suite: `trixie`, `forky` and `sid`
for amd64, i386, arm64, armhf and riscv64, and `raspbian-trixie` and
`raspbian-forky` for 32-bit Raspberry Pi OS (ARMv6). Put your suite's name in
place of `trixie` below:

```sh
sudo install -d -m0755 /etc/apt/keyrings
curl -fsSL https://mith.ro/go-claude-teleport/go-claude-teleport.gpg | sudo tee /etc/apt/keyrings/go-claude-teleport.gpg > /dev/null
echo "deb [signed-by=/etc/apt/keyrings/go-claude-teleport.gpg] https://mith.ro/go-claude-teleport/trixie/ ./" \
  | sudo tee /etc/apt/sources.list.d/go-claude-teleport.list
sudo apt update
sudo apt install claude-teleport
```

The repository's signing key is
`0283 7CF4 768C C599 9D3B  C606 D9CE 9D5D 286E E181`
(`gpg --show-keys /etc/apt/keyrings/go-claude-teleport.gpg` shows it).

The package is a static binary with no suite-specific dependencies, so on a
derivative (Ubuntu, …) pick the Debian suite it is based on.
`claude-teleport version` prints the version without its suite suffix
(`0.24.post3` is `0.24` and 3 commits), so two hosts that installed the same
build from different suites match.

Every push to `main` is a build: the [Debian packages workflow](.github/workflows/deb.yml)
publishes the packages to the apt repository and to a
[GitHub Release](https://github.com/mithro/go-claude-teleport/releases) tagged
`build-<version>`, with the static binaries. `vX.Y` tags are made by hand, when
the version should change.

Or build it yourself:

```sh
go install github.com/mithro/go-claude-teleport/cmd/claude-teleport@latest
```

tmux placement: the window opens in the session the source used, or in the
one `--tmux-session NAME` names. Several tmux servers on a host are fine —
every live one is searched for the session being moved, the destination
prefers whichever server already holds the session the window is for, and
`--tmux-socket` picks between them when a name is on more than one.

`claude-teleport` (matching `--version`/protocol) must be installed on
**both** machines; `claude-teleport doctor <host>` checks this. Claude Code
itself must already be installed **and logged in** on the destination — the
tool never installs, configures or authenticates Claude Code, and never
reads or transfers credentials. A destination that isn't logged in makes
the teleport fail at the confirmation step (exit 5); nothing is lost, and
`claude-teleport continue <sid>` resumes once you've logged in there.

## Usage

```
claude-teleport [<session>] --to   <host> [--via <jump>]... [options]
claude-teleport [<session>] --from <host> [--via <jump>]... [options]
claude-teleport <tmux-session> <window> --to|--from <host> ...
claude-teleport continue <sid>            resume an interrupted job
claude-teleport status  <sid>             journal and manifest of a job
claude-teleport abandon <sid> [--delete-destination-files]
claude-teleport inspect [<session>] [--host <host>] [--json]
claude-teleport list [--host <host>] [--json]
claude-teleport compare-config <host> [--session <session>]
claude-teleport doctor [<host>]
claude-teleport placeholder --resume <sid> [--config-dir DIR [--export-config-dir]] [--saved-output F] [--now] [--teleported-to H] [--teleported-at TS]
claude-teleport version
```

`--teleport-to` / `--teleport-from` are the canonical spellings; `--to` /
`--from` are aliases. Exactly one is required for a teleport.

### Choosing the session

1. No argument: the session you are in (`$CLAUDE_CODE_SESSION_ID`), else the
   Claude running in the current tmux pane, else an error listing candidates.
2. A full session uuid.
3. A unique uuid prefix (≥ 4 hex characters) or a registry name.
4. Two words `<tmux-session> <window>` (window by index or name): the
   pane's running Claude, or the placeholder it left behind.

With `--from`, selection runs on the remote machine with the same rules.

The session is looked for in **every** profile on the source (see
[Profiles](#profiles-more-than-one-claude-config-dir)), so
`CLAUDE_CONFIG_DIR` does not have to be set to teleport a session that
lives in a profile. A `~/.claude` that claude-profile hides is not
searched, except by a command run from inside the session itself, which
looks in its own config dir.

To reach a config dir that is not searched, or to pick one copy of a
session that is in several, name the source's config dir:

- with `--to` (the source is this machine): `--config-dir DIR`, and then
  only DIR is searched;
- with `--from` (the source is the other machine): `--source-config-dir
  DIR`, which is searched as well as the profiles there, and a copy in it
  is the one taken. `--config-dir` then names this machine's config dir,
  where the session goes, so it is refused beside `--dest-profile` or a
  different `--dest-config-dir`: give only one.

### Options

| Flag | Meaning |
|---|---|
| `--via HOST` | jump host(s), repeatable, outermost first; composes with `ProxyJump` from `~/.ssh/config` |
| `-o KEY=VALUE` | ssh option override (`User`, `Port`, `IdentityFile`, `StrictHostKeyChecking=accept-new`, …) |
| `--dest-path DIR` | put the session's cwd at DIR on the destination instead of the same path (must be absolute) |
| `--map SRC=DST` | extra absolute path prefix rewrite, repeatable |
| `--dest-profile NAME` | put the session in the destination's profile NAME, as `claude-profile list` names it there (`~/.claude-NAME`, or a directory its `extra_profiles` gives that name; `default` is `~/.claude`) |
| `--dest-config-dir DIR` | the same, naming the destination config dir itself (absolute; must already be a config dir there: a profile, or `~/.claude`, or a `~/.claude-NAME` Claude Code has used) |
| `--source-config-dir DIR` | with `--from` only: the config dir on the source host the session is in (absolute; must already be a config dir there). Needed only for one the source does not search by itself, such as a `~/.claude` its claude-profile hides, or to pick one copy of a session that is in several config dirs there. With `--to` the source is this machine: use `--config-dir` |
| `--state auto\|running\|suspended\|idle` | destination end state; `auto` (default) preserves the source state |
| `--allow-config-drift` | turn blocking configuration drift into warnings |
| `--force` | allow non-fast-forward replacement of an existing copy of *this* session |
| `--tmux-socket NAME` | destination tmux socket name (default: same as the source) |
| `--no-tmux` | do not use tmux on the destination (end state must be `idle`) |
| `--exclude GLOB` | omit matching files from the repository transfer, repeatable |
| `--include-ignored` | also transfer gitignored files that git does not track (tracked files always travel); the plan says how many files and bytes this would add (see [Caveats](#caveats--known-limitations)) |
| `--dry-run` | preflight and plan only; nothing touched, nothing frozen |
| `--exit-timeout D` / `--start-timeout D` | bounded waits (defaults 30s / 90s) |
| `--config-dir DIR` | the config dir to use on *this* machine: where to look for the session, or with `--from` where to put it |
| `--log FILE` | additional log destination |
| `--json` | machine-readable output for `status`, `list`, `inspect`, `compare-config` |
| `-v` / `-q` | log level |

`--via`/`-o` aren't only for a teleport: `list --host`, `doctor <host>`,
`inspect --host` and `compare-config` all dial their target the same way
and accept the same `--via`/`-o` flags.

### Exit codes

| Code | Meaning |
|---|---|
| 0 | success |
| 1 | teleport failed; the job is left resumable (`continue`) |
| 2 | usage |
| 3 | preflight refused (drift, collision, unsupported state) — nothing was touched |
| 4 | remote unreachable or version mismatch |
| 5 | the destination Claude did not resume; the error quotes the last lines of the destination pane, which say why; resumable from that step |
| 6 | interrupted; the runner keeps going, the job is resumable |

## What moves, what never moves

Moved (paths under the session's config dir — `~/.claude`, or the profile
it lives in — to the [destination's config dir](#profiles-more-than-one-claude-config-dir)):

- `projects/<cwd>/<sid>.jsonl` — the transcript, plus the session's
  `subagents/` and `tool-results/` directories
- `file-history/<sid>/`, `tasks/<sid>/` (without the lock), `session-env/<sid>/`,
  `todos/<sid>*`
- the session's entry in `sessions-index.json` and its lines in
  `history.jsonl` (merged, never replacing other sessions' entries)
- `projects/<cwd>/memory/` — copied only if absent on the destination;
  otherwise diffed and reported, and left alone either way (never deleted
  by `abandon`)
- the project's entry in `~/.claude.json` (`projects["<cwd>"]`; for a
  profile, the `.claude.json` inside its directory) — added if absent so
  the trust dialog and allow-list survive; never modified if present
- the git repository / worktree (see below) and a capture of the tmux pane

**Never moved**, enforced in code and tests: `.credentials.json`,
`sessions/` (the live-process registry of *other* sessions), `*.key`,
`settings.json`, `plugins/`, and `~/.claude.json` as a whole. Nothing is
ever sent to any Claude API.

Absolute paths inside the moved JSON files are rewritten when the two
machines differ, including the munged project-directory name. `$HOME` is
mapped to the destination's `$HOME` automatically when they differ, and
the source config dir to the destination's when *they* differ; the
paths are otherwise identical by default. A moved file differs from its
source only where a path was actually rewritten: only the JSON strings
(keys and values) that contain a mapped path are replaced, and every other
byte — key order, unknown fields, numbers, whitespace — is copied as it is.
A file in which no path needed rewriting arrives byte-identical, with the
same size and SHA-256 as the source.

### Profiles: more than one Claude config dir

A machine can hold several Claude config dirs: `~/.claude`, plus one per
profile when [claude-profile](https://github.com/mithro/go-claude-profile)
(or a hand-set `CLAUDE_CONFIG_DIR`) is in use. `~/.claude` is the profile
called `default`.

Which directories are profiles, and what each is called, is
claude-profile's to say, so a machine that has it is **asked**:
claude-teleport runs `claude-profile list --json` there and takes the
`profiles` it prints — each machine asks its own claude-profile, the
remote one through the helper. That list is used as it is:

- a profile outside the `~/.claude-NAME` pattern (an `extra_profiles`
  entry in claude-profile's `config.json`) is a profile everywhere one is
  used: it is searched for the session, listed by `list` and `doctor`,
  accepted by `--config-dir`, chosen by `--dest-profile NAME` and
  `--dest-config-dir DIR`, matched by name with the other machine's, and
  found again by `continue` and `abandon`;
- a profile claude-profile leaves out (`ignore_profiles`, or a directory
  whose name it does not accept, such as `~/.claude-work.bak`) is not
  searched and not offered. That includes `~/.claude` itself
  (`ignore_profiles: ["default"]`): a machine that was not told which
  config dir to use — no `--config-dir`, no `CLAUDE_CONFIG_DIR`; the
  remote helper always — does not look there for a session, and a
  teleport that would otherwise fall back to it as the destination's
  default is refused with the profiles to choose from. A search that
  finds nothing says that `~/.claude` was not searched and how to name
  it. Two things do look there. A command run from **inside** the session
  (it takes the session from `CLAUDE_CODE_SESSION_ID` or its tmux pane)
  searches its own config dir, hidden or not: that is where it is
  running. And the check for an existing copy on the destination (step 2
  below) sees one in a hidden `~/.claude`, since a plain `claude
  --resume` there would find it. Naming a hidden **directory** still
  works: `--config-dir DIR` on this machine takes any directory as given,
  and `--dest-config-dir DIR` (or, for the source of a `--from`,
  `--source-config-dir DIR`) reaches one on the other machine provided it
  is `~/.claude` or a `~/.claude-NAME` that Claude Code has used — hiding
  a profile says what to look through, not that the directory stopped
  being a Claude config dir. (Not where `claude` on the destination is
  claude-profile's launcher: see below.)
  Such a directory has no profile name, so it is not matched with a
  same-named profile on the other machine, and `--dest-profile` cannot
  name it;
- a listed directory outside the `~/.claude-NAME` pattern is believed
  only if it is an existing directory of its own: not `/`, not the home
  directory or one that contains it, not `~/.claude` under another name
  or inside it (what claude-profile marks `reserved`), and not nested
  with another profile's directory: of two such directories one inside
  the other, the outer one is kept and the inner one left out, whatever
  they are called (a `~/.claude-NAME` is always the one kept). A
  `~/.claude-NAME` is believed as listed unless it leads, through a
  symlink, to `/`, the home directory or a parent of it. claude-profile
  does not check `extra_profiles`, and this list decides where the other
  machine may have session files written. An entry that fails is left
  out and named in the warning described below;
- `~/.claude` is also listed when it does not exist yet (claude-profile
  lists only what exists): a Claude started without `CLAUDE_CONFIG_DIR`
  would create it.

The tool is asked at most once per process, and only by a command that
needs the list. One teleport is up to three processes — the command you
type, the detached runner it starts, and the helper on the other machine
— and each asks for itself. It is given 10 seconds (it and anything it
started are then killed, as they are when the command is interrupted),
no input and a minimal environment (`HOME`, `PATH`, `USER`, `LOGNAME`,
`XDG_CONFIG_HOME`, `XDG_RUNTIME_DIR`): nothing of a Claude session the
teleport may be running inside.

Without claude-profile, the profiles are `~/.claude` and every
`~/.claude-NAME` that holds a `.claude.json` or `.credentials.json`. The
same list is the fallback when claude-profile is installed but cannot be
used — it exits non-zero (too old to have `list --json`, or its own
`config.json` is refused), does not answer in time, or prints something
else than the expected JSON. That never fails a teleport. Each process
reports it once, the first time it needs the list (so `list` and
`inspect` say it too, and the runner's copy is in the job's log): as a
`warning:` line for this machine and a `remote HOST: warning:` line for
the other one, whose helper's messages are relayed; as a `profile source`
row (`remote profile source` for the other machine in `doctor HOST`) with
the status `warn`, which does not fail `claude-teleport doctor`; and
inside the refusal when the other machine turns down a config dir it
would have known with the list.

The destination config dir is chosen in this order, and the plan prints
the choice and the reason (`config SRC -> DST`):

1. `--dest-profile NAME` or `--dest-config-dir DIR` (with `--from`:
   `--config-dir DIR`, since this machine is the destination, and only
   one of the three; the other
   machine is then the source, and `--source-config-dir DIR` says which
   of its config dirs the session is in, when it has to be said);
2. wherever the session **already is** on the destination — a second copy
   in another config dir would fork it. If it is in several, the teleport
   is refused and asks which;
3. the destination profile with the **same name** as the source's;
4. the destination's default, `~/.claude`.

Everything then uses that directory: the installed files, the
`.claude.json` project entry, the placeholder typed into the destination
pane and the wait for the resumed Claude to register.

The placeholder is always told the directory (`claude-teleport placeholder
--resume <id> --config-dir DIR`) and decides the `CLAUDE_CONFIG_DIR` of the
Claude it starts:

- a profile: set to its directory, replacing whatever the pane's shell
  exports;
- `~/.claude`, and the pane's shell exports nothing or some other
  directory: *removed* — Claude Code keeps its global config in
  `~/.claude.json` only when the variable is absent;
- `~/.claude`, and the pane's own shell already exports
  `CLAUDE_CONFIG_DIR` naming that same directory: left exactly as it is.
  Such a host keeps its `.claude.json` *inside* `~/.claude`, and removing
  the variable would start Claude on a file it does not use;
- `--export-config-dir` is added when the environment of the helper the
  teleport talks to (a non-interactive ssh command, or this machine's own
  for `--from`) sets `CLAUDE_CONFIG_DIR` to `~/.claude`: the project entry
  was then merged into the `.claude.json` inside the directory, so the
  variable is set for the started Claude whatever the pane exports.

For the `suspended` end state with go-tmux-saver's `claude-resume`, which
takes no config dir, `~/.claude` is handled by typing it as `env -u
CLAUDE_CONFIG_DIR claude-resume <id>` (`env CLAUDE_CONFIG_DIR=DIR
claude-resume <id>` in the last case above); a profile gets the
placeholder. The same goes for the placeholder left in the source pane,
and for `--from`, where the destination pane is on this machine. See the
[known limitations](#caveats--known-limitations) for what this does not
cover.

Where `claude` on the destination is claude-profile's launcher, the
launcher decides what can be resumed, and preflight refuses what it would
refuse, listing the profiles that do work:

- `~/.claude`, and any profile claude-profile marks `reserved` (the same
  directory under another name, such as a profile `~/.claude` is a
  symlink to, or one inside it): the launcher keeps these for Claude
  Desktop and starts nothing in them, under any name;
- a directory that is not a profile in the launcher's own list — one it
  hides, named with `--dest-config-dir`: it looks a session up in its own
  profiles only.

A profile or config dir the destination does not have is refused too:
nothing is created there. (With `--from`, the destination is this machine
and the directory you name is taken at your word, provided it exists and
the rules above allow it.)

A directory reachable under two names — `~/.claude` as a symlink to a
profile directory — keeps both names, and a session in it counts once.
Two real copies of a directory are two profiles, and a session found in
both has to be chosen with `--config-dir`.

`continue` follows a session that was moved on the destination since the
job started (for example with `claude-profile migrate --move`): if it is no
longer in the planned config dir and is in exactly one other, the job is
re-pointed there instead of installing a second copy. If it is in several,
the job stops and says where. The moved files are taken as they are: paths
inside them that name the old config dir are not rewritten again. After
such a move, `abandon --delete-destination-files` removes the session
files from where they are now: the destination's record of what the job
installed names their old paths, so the job passes the move along and a
file in the new config dir is deleted when it is still, byte for byte,
what the job installed at the same relative path in the old one. A file
changed since, a file the job did not install, and the directories the
move created are left; anything of the job's still at the old path is
removed as usual. The destination does not take the move on trust: only
the session's own files are matched (the transcript, its `<id>/`
directories and its `todos/<id>-agent-*.json`), only when nothing is left
at the old path, and only from a directory that is one of its config dirs
with no Claude running the session in it — or that no longer exists at
all: a profile removed after the move does not stop the clean-up. A
session still running in the old config dir is refused before anything is
touched. (After two moves, A to B to C, only what was installed into
A is matched.)

`list`, `doctor`, `compare-config` and `status` know about profiles:
`list` shows the sessions of every config dir with a PROFILE column
(`--config-dir DIR` for one only), `doctor` reports the profiles found
locally and on the remote, where each list came from when that needs
saying (`profile source`), and whether `claude` is claude-profile's
launcher, and `compare-config` compares the session's own config dir with
the one a teleport would choose on the other machine, by the order above
(`--dest-profile` / `--dest-config-dir`, else — with `--session` — where
the session already is there, else the same-named profile, else the
default). It says which two directories it compared and why on stderr
(`comparing SRC here with DST on HOST (why)`); stdout is the table, or the
JSON report, as before. A choice a teleport would refuse is refused the
same way, with exit 3. In particular, against a host whose `claude` is
claude-profile's launcher, `compare-config` from `~/.claude` (or from a
profile the host does not have) now needs `--dest-profile NAME`: a
teleport cannot put a session in that host's `~/.claude`, so there is
nothing there to compare with.

### Path mapping

By default the session's cwd (and everything under it) lands at the same
absolute path on the destination. To put it somewhere else:

- `--dest-path DIR` — the session's own cwd only, on the destination.
- `--map SRC=DST` — any other absolute path prefix, repeatable.

`--map` entries, the automatic `$HOME`-to-`$HOME` rewrite and the
config-dir-to-config-dir rewrite are combined and applied
longest-prefix-first, regardless of flag order — so a `--map` for a subtree
of `$HOME` always wins over the whole-`$HOME` rewrite for the paths it
covers. A `--map` for the source config dir itself replaces the automatic
one.

`inspect --host` and `--dry-run` print the resulting map (`Paths` section)
before anything moves.

## Git

`M` is the main repository directory, `W` the worktree the session runs in
(`W == M` for a plain checkout).

| Case | What happens |
|---|---|
| `M` absent on the destination | the whole repository is transferred (minus other linked worktrees, `--exclude`d files and gitignored files git does not track — a **tracked** file always travels, even under a directory `.gitignore` lists, and so does a tracked submodule directory there); `W`'s linked-worktree metadata is repaired for the destination paths — exactly what `git worktree repair` does, e.g. `~/repo/.worktrees/x` becomes the destination's main repo `~/repo` plus a repaired worktree at `~/repo/.worktrees/x` |
| `M` present on the destination | it must be the same repository (same root commit), else refused at preflight; only the missing objects travel, as one packfile; the branch is created or fast-forwarded — **never rewound**; a linked worktree is created at `W` (refused if `W` exists or the branch is checked out elsewhere), or a plain checkout is fast-forwarded in place (refused unless clean and on the same branch); the dirty state (staged/modified/untracked) is then applied on top; uncommitted deletions are reported but never performed |
| not a git repository | the cwd is copied as plain files |

The tool uses go-git in-process; it never runs `git`. `inspect --host` and
`--dry-run` print every one of these decisions, and the caveats below,
before anything moves.

The plan also lists **what is left behind on the source**, as warnings
rather than refusals:

```
Git
  fresh-main: /home/alice/github/x is absent on the destination; the whole repository is transferred
  2 other linked worktree(s) are NOT transferred (their branches are):
    /home/alice/github/x/.worktrees/a [feature/a]
    /home/alice/github/x/.worktrees/b [feature/b] — 2 uncommitted path(s) exist ONLY on the source
  gitignored files are NOT transferred: 1234 file(s), 17.5 MB (.venv/ 17.0 MB, tmp/scratch.bin 500.0 KB); pass --include-ignored to send them
```

- every other linked worktree is named with its branch. Its checkout never
  travels; uncommitted changes in it exist only on the source and are
  flagged per worktree — commit or move them first if you need them on the
  destination. The count is of paths (every staged, modified, untracked or
  deleted file), so it can exceed the lines `git status` prints, which
  shows an untracked directory as one. A detached worktree has no branch:
  its commits arrive with the repository but nothing names them. A
  worktree whose status cannot be read, or is not read within 10 seconds,
  is still listed, as one whose uncommitted changes are unknown. Four are
  inspected at a time and the whole listing is given 30 seconds; a
  worktree still waiting or unfinished then is listed as not inspected,
  with the same warning that its uncommitted changes are unknown.
- the gitignored, untracked files of the main checkout and the session's
  worktree are counted and sized, with the largest paths named, so the
  cost of `--include-ignored` is visible before choosing. The figure is
  what the flag would add to this transfer: a file that an `--exclude`
  pattern matches is not sent with the flag either, so it is not counted.
  The other worktrees' checkouts are not part of that figure. Counting is
  bounded (500,000 paths or 2 seconds); past that the line reads `at
  least N file(s)` rather than giving a figure that is silently short.

## tmux

The destination server is found by the source's socket *name*
(`--tmux-socket` overrides it), then `default`, then the only live server
in tmux's socket directory; otherwise preflight fails listing what it found.
That directory is where tmux itself keeps its sockets:
`$TMUX_TMPDIR/tmux-<uid>/`, with `/tmp` for an unset `$TMUX_TMPDIR`. Sessions
are looked for on every live server there, and on the one `$TMUX` names when
that is somewhere else (a server started with `-S`).
**A server is never started.** The window goes into the source's session
group (created as `new-session -d` if absent), with the same window name
and `automatic-rename` setting. The source pane's scrollback is replayed
above Claude's banner so the pane looks as it did.

| `--state` | Destination result |
|---|---|
| `running` | Claude running in the new window, confirmed |
| `suspended` | confirmed, then `/exit`'d, then go-tmux-saver's `claude-resume` is typed into the pane if present there, else the built-in `placeholder` — Enter resumes |
| `idle` | confirmed, then `/exit`'d, then the window we created is removed |
| `auto` (default) | the same state the source session was in |

A source session already in a suspended state (its pane's foreground
command is go-tmux-saver's `claude-resume` or `claude-teleport
placeholder`) teleports its saved transcript, not a live process; exiting
it on the source is then a no-op — the placeholder it already shows keeps
working locally.

Without tmux on the destination (or `--no-tmux`), only `--state idle` is
possible: Claude is resumed under a pty on the ssh session, confirmed the
same way, then exited.

## Configuration drift

Before moving anything, both machines' Claude configuration is compared and
the session's transcript is scanned for what it actually used:

| Difference | Effect |
|---|---|
| any hook difference (settings or an installed plugin's hooks) | **refuse** |
| a *used* MCP server, plugin, skill or sub-agent type missing or different | **refuse** |
| `permissions.deny` or `defaultMode` differs | **refuse** |
| Claude version, model, effort, unused servers/plugins/skills, `allowedTools`, `env`, keybindings, CLAUDE.md/agents/commands | warn |
| destination lacks the project entry | info (it is carried over) |

`--allow-config-drift` downgrades every refusal to a warning.
`claude-teleport compare-config HOST [--session <session>]` prints the same
table on its own — without `--session` everything counts as used;
`--dest-cwd` sets the working directory the *remote* side is inventoried
under (project-scoped hooks/MCP servers are keyed by cwd — pass it when the
project lives at a different path on the destination), and
`--dest-profile NAME` / `--dest-config-dir DIR` choose the remote config
dir when the default choice (the one a teleport would make, see
[Profiles](#profiles-more-than-one-claude-config-dir)) is not the one to
compare against. `HOST` may also be
an absolute path to a local Claude config directory (`--dest-home` for its
home), running the whole comparison locally. Nothing from the configuration
is ever copied.

## The state machine, and what happens when it breaks

A teleport is a job keyed by the session id, journaled under
`~/.local/share/claude-teleport/jobs/<sid>/` on both machines. It runs in a
detached runner; the foreground command streams its log. Steps:

1. **preflight** — resolve, compare versions and configuration, plan git
   and tmux, check every destination path for collisions, print the plan
2. **freeze** — a running source Claude is `SIGSTOP`ped by a tiny freezer
   process that, if the runner dies for any reason, `SIGCONT`s it and hands
   its terminal back (it types `fg` into the source pane it was given at
   freeze time, and nowhere else), so a dead runner leaves a live,
   usable session behind
3. **capture** — the source pane's scrollback
4. **transfer** — one gzip'd tar stream over a dedicated ssh channel, each
   file verified by size and SHA-256 into a staging directory
5. **install** — rewrite paths, move into place, merge index/history/project entry
6. **git-attach** — repair or create the worktree, index the pack, apply the dirty state
7. **start** — open the window, start Claude, **confirm** it resumed
   (registry entry alive in our pane, no login/API/"no conversation" errors
   on screen, prompt reached)
8. **shape** — reach the requested end state
9. **thaw+exit** — `SIGCONT`, `/exit` the source Claude, type the
   placeholder into its pane
10. **record** — history on both machines

The source is only exited (step 9) once step 7 has positively confirmed the
destination session is alive and Claude has resumed — a teleport never
leaves you with neither end usable. Every step first re-checks reality
(files, processes, panes); the journal is a hint. On failure the runner
thaws the source, marks the step, and exits 1. **Nothing is ever deleted
and nothing is rolled back.** Then:

```
claude-teleport status  <sid>     # what happened, which step, the manifest
claude-teleport continue <sid>    # pick up at the first incomplete step (re-running the original command does the same)
claude-teleport abandon <sid>     # give up; --delete-destination-files removes only what this job installed and that is unchanged since
```

`abandon --delete-destination-files` refuses if the destination session is
still running there (exit the session on the destination first); it never
deletes memory files, and it deletes only manifest entries this specific
job recorded as installed, re-verifying each file's hash first, so anything
touched since is left alone — and listed, since it has to be moved away by
hand before the session is teleported there again. Two kinds of file count
as untouched although their bytes changed: a git index that still stages
what the installed one did (any `git status` rewrites it), and the path
files of a linked worktree that the job itself rewrote for the destination.

The only existing file ever overwritten on the destination is an older copy
of the *same* session's transcript when the incoming one extends it (a
fast-forward — how teleporting back works). Anything else that already
exists with different content stops the job at preflight.

When a transfer or pack stream fails, the step's error (in the log and in
`status`) leads with the side that failed first, the source or the
destination, and then gives what the other side said, as `(also: …)`. A
failure on a remote host is reported as its helper's exit status and what
the helper wrote to stderr: the last whole lines of it, at most 2 KiB,
after a note saying how many earlier bytes are not shown. When the helper
itself reports the failure (a file it cannot read, a full disk), that report
is the last thing it writes, so it is there. When the helper is killed or
the link is lost, it says nothing and the error has only its exit status or
the link's own error.

The helper no longer writes a line for every file it sends or receives
(`claude-teleport remote stream … --verbose`, run by hand, still does). Older
versions did, and read that output only once the stream had ended, which
hung any transfer of more than about 15,000 files to or from a remote host.
Upgrading either end avoids that hang. The host that runs the teleport now
reads the helper's output as it arrives, so a new version there works with
any helper. A new helper writes too little for an old version on the other
end to stall on. Only old versions at both ends still hang.

### `--dry-run` and `inspect`

`--dry-run` runs preflight only (step 1): resolve, compare, plan, print —
nothing is touched, nothing is frozen. `claude-teleport inspect [<session>]`
lists a session's state, directories and every file that would be
transferred without needing a destination; `inspect [<session>] --host
<host>` runs the exact preflight a teleport would and prints the same plan
and drift table `--dry-run` would show (or the refusal, exit 3), against a
throwaway job id that never touches this session's own journal.

`inspect --host <host>` inspects a LOCAL session and preflights it TOWARD
that host — it never inspects a session living there. To see what is on
another machine, use `claude-teleport list --host <host>` (and teleport it
here with `--from <host>` to inspect it locally).

## Caveats / known limitations

- **`$TMUX_TMPDIR` is read the way tmux reads it**, as the parent of
  `tmux-<uid>/`. Earlier builds took it for the socket directory itself, and
  so found none of the servers of a user who sets it. Nothing changes when
  it is unset. Both ends of a teleport read their own.
- **Staged deletions do not travel.** Only staged blobs and dirty
  working-tree files are sent; a `git rm --cached` on the source is not
  replayed on the destination.
- **`--include-ignored` is inert in existing-main mode.** It only affects a
  fresh-main transfer; when the repository already exists on the
  destination, gitignored destination content is preserved as-is and
  ignored source files are not force-sent. The plan still says how much
  gitignored content stays behind; in this mode the figure covers only
  the checkout the session runs in (the main checkout's ignored files
  are no part of the transfer when a linked worktree is being attached).
- **Other linked worktrees are never transferred.** In a fresh-main
  transfer their branches travel with the repository, their checkouts do
  not; in existing-main mode only the session's own commits travel. The
  plan lists them and flags uncommitted changes, but does not refuse.
- **Submodule gitlinks transfer stale in existing-main mode.** When the
  repository already exists on the destination, the gitlink (commit
  pointer) moves and submodule working trees are not synced. In a
  fresh-main transfer submodules travel as files with the rest of the
  repository and arrive as they are on the source; nothing is initialised
  or updated on the destination.
- **The `relativeworktrees` git extension is unsupported** and fails loudly
  at the git-attach step rather than silently mishandling the worktree.
- **`.git/info/exclude`-only cleanliness is not verified** — a working tree
  that's "clean" only because of local, untracked excludes can look dirtier
  (or cleaner) than intended on the destination.
- **Memory files are copied only if absent** on the destination; if one
  already exists with different content it is left alone and reported, and
  `abandon --delete-destination-files` never removes it either way.
- **A Claude that IS the pane's own command may not stay frozen.** The
  freeze is a `SIGSTOP` on the process group, and tmux sends `SIGCONT` to
  a stopped pane process of its own accord — so when Claude was started as
  the pane's command (`tmux new-window claude …`, no shell in between) it
  can be woken up again mid-teleport. Running Claude from a shell inside
  the pane — the normal case — is unaffected. The teleport still completes:
  the source is re-frozen only until step 9, which thaws it and asks it to
  exit.
- **The trust dialog is only answered in a tmux pane.** When the
  destination's Claude Code has never been trusted for that directory it
  stops at its first-run "Quick safety check" dialog and registers
  nothing; the teleport carries the source's own answer and presses it
  there for you. Without tmux on the destination (`--no-tmux`, or no live
  server), the resume runs under a pty with no pane to type into, so a
  session that would hit that dialog fails confirmation instead — accept
  it once on the destination (`claude` in that directory) and re-run
  `claude-teleport continue <session>`.
- **Repository files that changed between attempts, on `continue`.** For
  a regular working-tree file of the repository that this job already
  installed, what `continue` does depends on which side changed it since
  (the source's files are read again when its Claude is in a tmux pane):

  | source's copy | destination's copy | `continue` |
  |---|---|---|
  | unchanged | as installed | nothing to do |
  | unchanged | changed (edited by hand) | left alone: the destination's version stands, and it is not compared again |
  | unchanged | gone | installed again |
  | changed | as installed | the newer copy is sent and replaces it; the replaced content came from the source (but a program that has the file open loses what it writes afterwards, see below) |
  | changed | changed | stops at install and names the file; neither version is overwritten |
  | changed | gone | the newer copy is installed |
  | deleted | any | stops at capture and names the file: a job in progress cannot carry a deletion |

  "As installed" is judged on the destination, from its own record of
  what this job placed there: the same content and the same permission
  bits (a `chmod` on the destination counts as a change there). A file
  the job did not put there is never replaced, and the record only
  counts for the teleport that wrote it, while that teleport is in
  progress — a new teleport of the same session, after this one finished
  or was abandoned, meets such a file as a collision. (The record is
  closed when the job ends. If the destination never hears of that —
  the job was abandoned while the destination was unreachable, the
  driver's job directory was lost, or the session was later driven from
  the other host — the record stays open, but each teleport has a name of
  its own that the record carries, so a later one still cannot use it.)
  After a stop for a file that changed on both sides, move
  the destination's copy out of the way and run `continue` again to take
  the source's version. Making the two identical also lets `continue`
  go on, but the file is then the destination's own: its later edits
  there are left alone, and a later change on the source stops again.
  A replacement installs the source's content, permission bits and
  modification time, as a first install does; extended attributes and
  ACLs are not carried.

  A replacement never opens a gap at the file's path. The newer copy is
  made ready next to the file as `<file>.claude-teleport.new` and the two
  names are exchanged in one step; what the exchange displaced is checked
  again under that name and only then removed — if it turns out to have
  been written to at the last moment, it is exchanged back and the
  install stops, naming the file. Where the kernel or filesystem cannot
  exchange two names (and outside Linux), the destination's copy is moved
  to `<file>.claude-teleport.replaced` instead and the newer one is
  placed only if the path is still empty; a file that appeared there in
  the meantime is kept and the install stops. If the helper is killed in
  the middle, one of those two copies stays next to the file. The next
  `continue` removes it (or puts it back, if the file itself is missing),
  and so does the end of the job, finished or abandoned. A file under one
  of those names that is not a copy the job made is never touched, and
  the replacement of its neighbour stops until it is moved away. The plan
  of a teleport warns when the tree it is about to send contains a file
  with one of those names: it travels like any other file.

  **A program that has the file open while it is replaced writes to the
  old copy.** The replacement changes which file the name refers to (as
  `git checkout` does); a process that opened the file before — a log it
  appends to, a SQLite database, a memory-mapped file — still holds the
  displaced copy. What it writes before that copy has been checked is
  seen and stops the install, as above; what it writes after is written
  to a copy that has already been removed, so it is lost, and the file at
  the path does not show it. Stop such a program on the destination
  before running `continue`.

  When a `continue` replaced files it prints one warning: the updated
  files arrived, but files **created** on the source after the transfer
  was planned did not, so the tree on the destination may be inconsistent
  (a replaced file can refer to one that is not there).

  This covers file content only. **A change committed on the source
  after the job installed the repository is not carried**: nothing inside
  a git directory is ever replaced (a moved branch ref would arrive
  without the commits it names) — a `.git` in any spelling of its case,
  a submodule's, and a bare repository kept in the working tree, which is
  recognised by its `HEAD`, `objects` and `refs` — and the list of files
  is the one made at preflight, so files **created** on the source after
  the first attempt — new commits' objects included — are not picked up.
  The destination recognises git directories on its own disk too, below
  the repository's root: any directory holding `objects/`, `refs/` and a
  `HEAD` that git would accept (`ref: refs/…` or an object id), whether or
  not the transfer lists those files. So nothing is replaced in a
  repository the transfer does not fully describe, and a directory
  that merely holds files of those names (a `HEAD` with other content) is
  not mistaken for one.
  When the source's repository itself changed (a commit, a moved ref, a
  configuration change, or a file the destination counts as part of a
  git directory), `continue` stops at install and says so; the
  destination's repository and working tree stay as the job installed
  them. Abandon the job together with what it installed (`claude-teleport
  abandon <sid> --delete-destination-files`) and teleport again.
  That abandon deletes what is still as the job left it. This includes
  an index that git merely refreshed (`git status`) and the two path
  files of a linked worktree that the job itself rewrote for the
  destination. **Whatever was changed or added on the destination since
  is kept** — an edited file, a new one, an index with something staged
  in it, commits made there — and `abandon` lists the installed files it
  did not delete. Those have to be moved away by hand before the session
  is teleported there again: the next teleport refuses a destination
  directory that still exists, naming what it found.
  A git index file is the one file there that never stops a `continue` —
  any `git status` rewrites it on either machine — and once installed it
  is always the destination's, so changes staged on the source after a
  failed attempt do not reach the destination's index. That holds for
  every index: the checkout's, a linked worktree's and a submodule's.
- **The placeholder in the pane is the destination's installed
  `claude-teleport`.** The command typed into a pane is found through that
  pane's `PATH`, which need not be the helper a teleport talked to (a
  bootstrapped helper lives in a cache directory). An installed
  `claude-teleport` from before profiles accepts `--config-dir` without
  acting on it, so the Claude it starts still follows the pane's own
  `CLAUDE_CONFIG_DIR`; one that does not know a flag at all
  (`--export-config-dir`) prints "unknown flag", which the start step
  recognises: it fails at once and says the installed version is older.
  Install the same version on both hosts.
- **An old config dir that is no longer recognised as one.** After a
  followed move, `abandon --delete-destination-files` is refused ("is not
  a Claude config dir", nothing deleted, on every retry) when the
  directory the session was moved out of still exists but no longer holds
  a `.claude.json` or `.credentials.json` — which is how config dirs are
  recognised. Either remove the leftover directory altogether (a
  directory that is gone does not stop the clean-up) or put an empty
  `.claude.json` (`{}`) back in it, then re-run the command.
- **`CLAUDE_CONFIG_DIR=~/.claude` exported only in an interactive rc
  file.** The helper does not see it, so the session's project entry
  (trust, project-scoped MCP servers) is merged into `~/.claude.json`,
  while the Claude started in the pane keeps the pane's variable and reads
  `~/.claude/.claude.json`. Claude starts on that host's real
  configuration, but without the carried-over project entry (its trust
  prompt is answered when the source had accepted it). Export the variable
  where a non-interactive ssh command sees it too and both agree.
- **`claude-resume` through `env`.** For `~/.claude`, the suspended state
  types `env -u CLAUDE_CONFIG_DIR claude-resume <id>` (or `env
  CLAUDE_CONFIG_DIR=DIR ...`). An assignment prefix cannot be used: the
  command is typed with every word quoted, there is no prefix form that
  unsets a variable, and not every interactive shell has one. So:
  `env` runs the `claude-resume` *executable* on the pane's `PATH`, not a
  shell function or alias of that name; when go-tmux-saver later restores
  the pane it types its own plain `claude-resume <id>`, and the pane's
  environment decides again; and, unlike the placeholder, `env -u` cannot
  look at the pane first, so on the host of the previous point
  `claude-resume` is started without the variable.
- **Profiles are what each machine's claude-profile lists.** A remote
  machine accepts only its own profiles, `~/.claude`, a `~/.claude-NAME`
  Claude Code has used, and its own `CLAUDE_CONFIG_DIR` if its login
  environment sets one, so that the other side cannot choose an arbitrary
  place to write session files. A local directory outside those rules can
  be named with `--config-dir`.
- **The remote helper asks claude-profile in its own environment.** That
  is a non-interactive ssh login's, so an `XDG_CONFIG_HOME` set only in
  an interactive shell is not seen by the claude-profile it asks, and the
  list can differ from what `claude-profile list` prints in a terminal
  there. When it cannot be asked at all, the warning is relayed
  (`remote HOST: warning: …`) and `claude-teleport doctor HOST` shows it.
- **The profile list is read once per process.** A profile created or
  hidden while a teleport is running is seen by the next command. A
  claude-profile that cannot be asked is reported by each process that
  needs the list: the command, its detached runner (in the job's log)
  and the remote helper may each say it once.
- **`-p` (print) session confirmation is best-effort.** Non-interactive
  runs are confirmed via the registry's `status` turning `busy` after a
  turn rather than a prompt actually being reached on screen.

## Security

- `.credentials.json` and `sessions/*.key` are never read or transferred —
  the destination must already be logged in on its own.
- Configuration drift output redacts secret values; only hashes of
  hooks/plugin/CLAUDE.md content are compared and shown.
- Every path written on the destination is checked to stay under that
  session's own destination directories; wire job ids are validated before
  being used as filesystem paths.
- Nothing from either machine's Claude configuration or transcript is ever
  sent to any Claude API.
- **An unknown ssh host key is refused**, like `ssh -o
  StrictHostKeyChecking=yes`: the host must already be in `known_hosts`.
  Pass `-o StrictHostKeyChecking=accept-new` for that one invocation to
  accept and record a first-time key — it is appended to `known_hosts` in
  plain (non-hashed) form. A key that CHANGED is refused under both of
  those settings (`-o StrictHostKeyChecking=no` skips host verification
  altogether — it is honoured, and it is not a default).

## Requirements

- Linux on both machines — `/proc` is read directly (process tables, freeze/
  thaw, registry liveness), so this is a hard requirement, not a portability
  gap; tmux ≥ 3.3 where tmux is used, but tmux is optional — `--no-tmux`/
  `--state idle` needs none.
- ssh reachable with keys (agent or `~/.ssh/id_*`), and each host already
  in `known_hosts` — an unknown key is refused unless that invocation
  passes `-o StrictHostKeyChecking=accept-new`, which records it. The link
  is kept honest with keepalives — `ServerAliveInterval` 15s and
  `ServerAliveCountMax` 3 by default, unlike OpenSSH's off-by-default,
  because a teleport runs unattended and a half-open link would hang it
  instead of failing it into a continuable job. Both keywords are read
  from `-o` and from `~/.ssh/config`; `ServerAliveInterval=0` turns
  keepalives off, while `ServerAliveCountMax=0` is a hard error (it reads
  like "tolerate no misses" but would silently mean the default 3).
  `ProxyJump` is honoured; `ProxyCommand` is not — use `--via`.
  `Match all`, `Match host` and `Match exec` are honoured. An `exec`
  guard is run only if it names a command on an allow list — `true`,
  `false`, `test`, `[`, `grep`, `hostname`, `id`, `uname` — which
  `-o MatchExecAllow=cmd,...` extends and `-o MatchExecAllow=none`
  empties; it is run directly rather than through a shell, so no pipes,
  redirects, globs or `%h`-style tokens, and it is cut off after 5s.
  A guard that cannot be decided, including a command that is not
  allowed, is skipped with a warning rather than failing every host as
  it once did.
- Every keyword in the config, and in the files it `Include`s, is
  checked against the set `ssh_config(5)` defines. One that is not
  defined is an error naming its file and line — a typo means the
  setting you think is in force is not, which is what `ssh` itself says
  about a config it cannot read. `IgnoreUnknown <pattern-list>` in the
  config, or `-o IgnoreUnknown=...`, is the way past it, including when
  a newer OpenSSH has keywords this build predates. Of the keywords
  that *are* defined, a teleport acts on twelve; `claude-teleport
  doctor <host>` lists the others your config sets for that host, and
  [docs/ssh-config-keywords.md](docs/ssh-config-keywords.md) gives the
  verdict on every one of the 123, with the reasoning.
- The same `claude-teleport` version on both ends (`claude-teleport doctor
  <host>` checks this, plus `claude` on `PATH`, the config directory, and
  more) and a logged-in Claude Code on the destination.

## Development

```sh
go vet ./... && go test -race ./...                                # unit tests
go test -race -tags tmuxlive ./internal/...                        # opt-in: a throwaway tmux server
test/integration/build.sh && go test -tags integration ./test/integration/ -v   # docker: source, jump, dest
```

The `tmuxlive`, `integration` and `realclaude` suites are all opt-in build
tags: a plain `go test ./...` never starts a container or a real Claude. It
does start one throwaway tmux server when `tmux` is installed
(`test/fakeclaude`'s `TestTmuxField`); the `tmuxlive` tests start more. CI
runs `tmuxlive` over the same `./internal/...` as above on every push, and
the tagged docker suites on their own schedule.

No test touches your own tmux servers, with or without a tag, and whether or
not you run them from inside tmux:

- Every package whose tests can reach tmux runs them behind
  `testsock.Main` (its `TestMain`), which unsets `$TMUX` and `$TMUX_PANE`
  and points `$TMUX_TMPDIR` at an empty private directory, for the test
  binary and everything it starts. `internal/cli`, which reads those from
  the environment a test hands it, also refuses (panics) under test on an
  environment that leads to a server no test started. A test's own
  `$TMUX_TMPDIR` must be a directory registered as its own
  (`testsock.TempDir`, `testsock.Own` or `testsock.Dir`); a plain
  `t.TempDir()` is refused.
- A test that needs a real server starts its own (`testsock.TmuxServer`)
  with `-f /dev/null`, on a socket in a directory made for that test and
  always named with `-S`. The server is killed when the test ends, and the
  test fails if it or a pane's process is still running afterwards. A
  process that could not be identified (its start time could not be read)
  is not checked, and the test's log says so.

A unix socket's path is limited to about 107 bytes. When a test's temp
directory is too long for one (a long `$TMPDIR`), its sockets go in a private
directory under `$XDG_RUNTIME_DIR`, or else `/run/user/<uid>`, which is
removed with them (`internal/testsock`); that fallback never writes in
`/tmp`. No `TMPDIR` override is needed. With neither directory usable those
tests skip, and under `CI=true` they fail instead. To check for
timing-dependent failures, repeat just the `tmuxlive` tests:

```sh
go test -race -count=20 -tags tmuxlive \
  ./internal/tmuxx/ ./internal/remote/ ./internal/orchestrate/ ./internal/testsock/ \
  -run 'TestLive|TestClient(RoundTrip|ContextTimeout)$|TestFreezerRestores|TestThaw(Fg|OwnerDied)$|TestStartTestServer|TestTmuxServer|TestStopTmuxServer'
```

The tmux control-mode client is copied from
[go-tmux-saver](https://github.com/mithro/go-tmux-saver) (same author).
Licence: Apache-2.0.
