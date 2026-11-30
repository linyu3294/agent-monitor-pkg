# How the three agents are integrated

A reading of how `agent-monitor` supports Cursor (`cursor-agent`), Claude Code
(`claude`), and Codewhale (`codewhale`) side by side. Written against the tree
at `feat/ai-integration-summary-feature`.

The short version: the codebase has **one internal model with three adapters**.
Cursor is the original shape; Claude Code and Codewhale are translated into it.
Almost every design decision below exists to keep that translation from lying.

---

## 1. The shared model

`internal/session/session.go` is the whole contract:

| Field | Meaning | Origin |
|---|---|---|
| `Source` | `cursor` / `claude` / `codewhale` | zero value is `cursor`, so every pre-existing path kept working when the other two were added |
| `ID` | UUID | Cursor chat id, Claude session uuid, Codewhale log filename |
| `ProjectDir` | Cursor-encoded workspace | Cursor stores it; the other two are *converted* into it |
| `WorktreeSlug` | encoded slug tail | derived from `ProjectDir` |
| `CWDHint` | absolute workspace | stated by the log, or inferred |
| `Mtime`, `LastRole`, `LastTool`, `LastText` | last-turn shape | bounded tail read |
| `State`, `PID`, `Paused` | filled by classifier + proctable | not by the scanner |

The key move is `ProjectDir`. Claude and Codewhale record an absolute `cwd`, not
a Cursor-style encoded directory. Rather than teach every downstream helper a
third path format, the adapters run the workspace through
`encodeCodewhaleCWD` (`scanner/codewhale.go:1076`) so that
`DecodeProjectPath`, `SlugFromEncoded`, worktree dedupe, tombstoning, and
`sessionWorkspace` all work unchanged.

The tick is one function graph (`tui/app.go:226` `refreshCmd`):

```
proctable.Refresh()                  ps + one bulk lsof
  ↓
scanner.Scan()                       walk 3 stores → candidates → Sessions
  ↓
proctable.BindClaudeSessions(        workspace join (Claude only)
    ClaudeWorkspaceIndex(raw))
  ↓
tui.EnrichStartingCards(raw, proc)   STARTING cards (Claude only)
  ↓
classifier.Classify(s, proc)         per card, in the TUI loop
```

---

## 2. The three layers that differ

Every CLI had to answer the same three questions. This is where the actual
integration work lives.

### 2a. Where is the session written?

| | Store | Shape | Window |
|---|---|---|---|
| Cursor | `~/.cursor/projects/<enc>/agent-transcripts/<id>/<id>.jsonl` | JSONL, one entry per message | 8 KB tail |
| Claude | `~/.claude/projects/<project-key>/<uuid>.jsonl` | JSONL, one record per event | 64 KB head, backwards-growing tail |
| Codewhale | `~/.codewhale/sessions/<uuid>.json` | **one JSON document**, not JSONL | 512 KB head, 64 KB tail floor, up to 8 MB for the document |

`scanner/scanner.go` owns Cursor inline (four-level hand-rolled descent, faster
than `filepath.Walk`). `scanner/claude.go` and `scanner/codewhale.go` are
add-ons that return the same `candidate` struct and are merged before sorting.

Two details are worth calling out:

- **Codewhale's schema is deliberately not trusted.** `resolveCWD`
  (`scanner/codewhale.go:615`) resolves the workspace in five ordered steps: a
  known key naming a git checkout → a checkout the log demonstrably worked in →
  the stated workspace → the busiest checkout mentioned → the most-mentioned
  existing directory. Every weak signal is `stat`ed before it is believed, and
  `--explain` prints the runner-up candidates so an inference is auditable as an
  inference. This is the most defensive code in the repo, and it is defensive
  because pinning a third party's JSON key names is how a card silently degrades.
- **Claude's directory name is never decoded.** `claude.go:13-17` explains why:
  paths containing `.` or `_` encode ambiguously, so the workspace comes from the
  record's own `cwd` field and is then re-encoded into Cursor form.

Both non-Cursor scanners adopt the Cursor rule that **worktree cards are
immortal** (one card per worktree always), with the same ghost-card guard: a
worktree-flagged session whose directory is gone falls back under the idle cutoff
(`agedOutWorktreeIsLive` → `isOrphanedWorktree`), and the workspace needed to
decide that is cached per `(path, mtime)` so a quiescent tick still reads nothing.

### 2b. Is it alive, and which pid is it?

This is the sharpest asymmetry, and the code is explicit about it.

| | Durable signal | Join |
|---|---|---|
| Cursor | holds `<chatId>/store.db` open | open file → chat id |
| Codewhale | holds a live marker or the log open | open file → session id; else `session_boot_owners.json`; else `<uuid>/runtime/owner.json` → pid validated against this tick's `ps` |
| Claude | **nothing** — opens the transcript, appends, closes | process `cwd` → workspace → transcript |

Claude is the hard one, and `proctable/claude.go` is where the repo's safety
philosophy is clearest:

- `BindClaudeSessions` (`:164`) first refuses when two live `claude` processes
  share a directory — they are indistinguishable, so neither is bound.
- It then keeps only transcripts written at or after the process started
  (`claudeStartSlack` = 90 s), and refuses unless exactly **one** survives.
- An open transcript, when the CLI does happen to hold one, wins outright
  (`markClaudeExact`), and deeper paths are rejected so a subagent's file can
  never bind the parent card (`claudeIDFromOpenPath:282`).

The stated reason is the right one: *an unbound card only loses its ACTIVE state;
a wrong binding would let `x` or `r` signal someone else's agent.* That is the
correct trade, and it is implemented rather than merely described.

Codewhale gets a third fallback (`bindCodewhaleViaLsof`, `:122`) because `ps` can
be denied inside a sandbox while `lsof` still works; state is then unknown and
recorded as the neutral `'S'` rather than invented.

Process identification differs by design:

- `claude`: `argv[0]` basename == `claude`, or the native-install path, or the
  npm form **only** when `argv[0]` is an interpreter.
- `codewhale`: `argv[0]` basename == `codewhale`, exact.
- `cursor-agent`: substring match on the command line.

Both strict cases carry a comment explaining that a substring match lights up a
card for a grep or an editor buffer.

### 2c. How is it launched, resumed, followed?

`wtbridge` is the only place that composes a CLI command line
(`LaunchCommandWith`, `wtbridge.go:348`). The result is a capability matrix where
unsupported rows are **hidden, not ignored** (`tui/keys.go:723` `newWtVisible`):

| | `asks:` | `net:` | `before:` | resume |
|---|---|---|---|---|
| cursor-agent | `--auto-review` / `--yolo` | `--sandbox disabled` | ✓ | `cursor-agent --resume <id>` (via `wt resume` when `wt` exists) |
| claude | `--permission-mode manual\|auto\|dontAsk`, `--dangerously-skip-permissions` | row hidden — no sandbox switch exists | ✓ | `claude --resume <id>` |
| codewhale | row hidden — the dial is inside the session (Shift+Tab) | row hidden | ✓ | `codewhale resume <id>` |

The reasoning that matters:

- **Codewhale is always unsandboxed.** `--sandbox-mode danger-full-access` is
  unconditional because omitting the flag leaves the sandbox shell in place,
  which hides `~/.bash_profile` and the AWS CLI. Cursor instead relies on its own
  configured default when `net: off`, because adding `--sandbox enabled` would
  change behaviour for someone who never asked.
- **`--approval-policy` is deliberately not passed to Codewhale.** It becomes the
  controlling source and freezes Shift+Tab, trapping the user inside the
  Auto-Review guardian. Cursor and Claude treat their flags as a *starting* mode
  only, so pinning them is safe — and for Claude it is *necessary*: 2.1.x starts
  in `auto`, so a bare `claude` would make the `on-request` label a lie.
- **`wt` is optional and never allowed to lose information.**
  `LaunchOptions.wtExpressible()` (`:403`) routes around `wt create --iterm`
  whenever a field would be dropped (auto posture, `net: on`, a setup command, or
  a non-Cursor agent). Every action has a git-native implementation in
  `gitops.go`: create, remove, sync, open, IDE, path.
- **`before:` uses `&&`, not `;`,** and sources `~/.bash_profile` in the same
  shell first, so a failed setup leaves the agent unlaunched with the error on
  screen. A half-prepared environment never gets an agent attached.
- **`f` (follow) is refused on Codewhale cards** and points the user at `a`
  instead of tailing the wrong file format.

Cursor-only conveniences retained: the resume gate that stops
`cursor-agent --resume` forking a duplicate chat when `store.db` is already held
(`keys.go:139`); that gate reads `proc.IsLive`, so it degrades to "allowed" for an
unbound session.

---

## 3. Classification: why the clock is not trusted for two of three

`classifier.Classify` reads content first:

```
paused                          → PAUSED
no live process                 → IDLE
assistant + tool_use tail       → ACTIVE
assistant + text only           → IDLE
user tail                       → THINKING
```

Then `trustsLiveProcess` (`classifier.go:44`) exempts Codewhale and Claude from the
"stale > 2 min ⇒ IDLE" rule, while Cursor keeps it. The reason is mechanical:
Codewhale writes one record per event and Claude writes the assistant message
*before* the tools run, so a live process sitting on a tool-call tail is waiting
on that tool — for a long build, the mtime rule would report IDLE on an agent that
is plainly working. A Cursor pid can idle without recording anything, so the clock
is the honest signal there.

`StateStarting` exists only for Claude: the CLI creates its transcript with the
first turn, so launch → first turn has a live process and no store record.
`EnrichStartingCards` gives the worktree stub card that agent's name and pid, which
is why the card can still be paused or killed.

---

## 4. What I verified

Run in `go/` on this machine:

- `go build ./...` — clean
- `go vet ./...` — clean
- `go test ./...` — 6 packages, all `ok` (classifier, proctable, scanner, tui,
  wtbridge; ~14 s dominated by the deliberate live-binary probes)

The flags this repo emits were checked against the installed binaries:

| Claim in code | Verified against | Result |
|---|---|---|
| `claude --permission-mode manual\|auto\|dontAsk` | `claude 2.1.332` help enum: `acceptEdits, auto, bypassPermissions, manual, dontAsk, plan` | valid |
| `claude --dangerously-skip-permissions`, `--resume <id>` | same | present |
| `codewhale --sandbox-mode danger-full-access --skip-onboarding --fresh` | `codewhale 0.10.4` help | all present; `danger-full-access` documented as "disables the sandbox entirely" |
| `codewhale --approval-policy` enum | help prints `on-request, untrusted, or never` | see F8 |
| `cursor-agent --auto-review`, `--yolo`, `--sandbox <mode>` | `cursor-agent 2026.11.22` help | present |
| prompt delivered as a trailing positional (`-- <prompt>`) | all three usage lines take `[prompt]` | consistent |

The repo also guards these itself: `TestClaudePermissionModesAcceptedByCLI` and
`TestApprovalFlagsAcceptedByCodewhale` probe the installed binaries and skip when
absent. That is better than asserting against a comment.

Not verified: `wt` is not installed on this machine, so every `wt` branch
(`wt create/resume/remove/sync/ide/open/path`) ran only through the git-native
fallbacks and the unit tests. Cursor and Codewhale liveness paths were read, not
exercised against a live session. No agent was launched.

---

## 5. Findings

Ordered by how much they would mislead someone.

**F1 — Doc drift: `auto` is documented as `acceptEdits`.**
`README.md:92`, `README.md:105`, and `SKILL.md:68` say Claude's `auto` posture is
`--permission-mode acceptEdits`. The code emits `--permission-mode auto`
(`wtbridge.go:359`), and the comment above it explains that the default row had to
be pinned because 2.1.x otherwise starts in `auto`. These are two *different*
modes in the CLI's own enum, so the docs describe a launch the dashboard does not
perform. Code and tests agree with each other; the prose is stale.

**F2 — Codewhale's storage format is described two contradictory ways.**
`README.md:167` says "Session logs are JSONL under `~/.codewhale/sessions/<uuid>.json`".
`scanner/codewhale.go:7-9` also says the content is JSONL — and then
`codewhaleDoc`'s comment (`:329-339`) says the opposite: "one JSON object per
session — not JSONL", with a note that reading it line-by-line returns the *first*
message and made working sessions show as IDLE. The third statement is the true
one; the other two are stale.

**F3 — The Codewhale read window is understated.**
`README.md:174` says "Codewhale: 512 KB head … and 64 KB tail". The 64 KB is only
the *floor* for the backward line scan. The document path reads up to
`codewhaleTailCeiling` = 8 MB into memory (`codewhale.go:55, 533`), and the first
sighting also runs `ExplainCodewhale`, which reads head, tail, and up to 8 MB
again. The mtime cache keeps this off the steady path, but "bounded head + tail"
reads as smaller than it is.

**F4 — "Fully read-only on agent runtime" is false for two hotkeys.**
`README.md:14` and `SKILL.md` both claim read-only on the runtime. `x` sends
`SIGSTOP`/`SIGCONT` and `r` sends `SIGCONT` then `SIGTERM`
(`proctable.go:380-441`). The prose at `README.md:182` ("read-only view") is
accurate about *reading*; the tagline is not. Storage really is untouched — that
part holds.

**F5 — A just-launched Codewhale is a stub card labelled `cursor`.**
`EnrichStartingCards` (`app.go:313`) only consults `ClaudeProcessAt`. Claude needs
it because it writes no transcript until the first turn; Codewhale normally
creates its log immediately, so the gap is narrower. But in that gap the worktree's
card is a `(no session)` stub whose `Source` is the zero value, and `AgentLabel()`
renders the zero value as `cursor` (`session.go:55-63`) with no pid. Claude has a
`STARTING` path; Codewhale has none. Worth confirming whether Codewhale can ever
launch without a log before deciding it needs one.

**F6 — `cursor-agent` detection is looser than the other two.**
`looksLikeCursorAgent` (`proctable.go:317`) substring-matches `cursor-agent` or
`/agent --use-system-ca` anywhere in the command line, while `looksLikeClaude` and
`looksLikeCodewhale` compare `argv[0]`'s basename and carry comments explaining why
substring matching is wrong. A `grep cursor-agent`, an editor buffer, or a shell
command would be picked up as an agent process. It predates the other two and was
not brought up to the same standard.

**F7 — The dashboard identifies its own wt-manager by prompt text.**
`proctable.go:199` sets `WtManager` when the command line contains the literal
`agent-monitor wt-manager`, which is satisfied only because
`lib/agent-prompt.md:1` begins "You are the agent-monitor wt-manager". Editing that
sentence silently turns the dashboard's own agent into an ordinary, removable card;
worse, any user prompt containing those words would be hidden as the wt-manager. A
dedicated argv marker or env var would be sturdier than prose coupling.

**F8 — `Approval.Flag()` is a test-only contract, and Codewhale's help disagrees with it.**
Nothing in a launch path calls `Flag()`; only `create_test.go` does, to assert the
enum. That is a legitimate validator, but it means the `Flag()`↔CLI agreement is
enforced only where tests run. Note also that `codewhale --help` documents
`--approval-policy` as `on-request, untrusted, or never`, while `Flag()` can emit
`auto`. Harmless today (Codewhale never receives the flag), and the test only
asserts the absence of "Invalid approval_policy" — so an `auto` that is accepted
but undocumented would pass. The comment at `wtbridge.go:164-176` claims `auto` is
in the enum from a `doctor` probe; the help text contradicts it.

**F9 — Small staleness.** `session.go:101` documents `PID` as "0 if no live
cursor-agent holds the chat" — accurate before Claude and Codewhale existed.
`keys.go:213` flashes "follow tails Cursor transcripts only" while the same
function happily follows Claude transcripts. Card `cmd:` rows are correct.

**F10 — Resume-gate strength varies by source.** `a` refuses when
`proc.IsLive(id)`. For Cursor that is an open `store.db` — strong. For Codewhale it
is one of three signals; if a runtime held no fd *and* left no ownership record,
the gate would open on a live session. The comment in `codewhale.go` acknowledges
a registry entry outlives its process; the reverse gap is not addressed.

---

## 6. Design notes worth keeping

These are the decisions that make the code hold up, and they are easy to undo by
accident:

1. **Zero value is the safe value, everywhere.** `Source` zero = Cursor (old
   behaviour), `Approval` zero = on-request, `Network` zero = confined,
   `LaunchOptions` zero = asks-first and no setup command. "An unset field cannot
   widen what an agent may do" is stated as a rule and implemented in three types.
2. **Refuse rather than guess, where the guess signals a process.** The Claude
   workspace join, the Codewhale `stat` verification, and `usableWorkspace`'s
   worktree exception all follow one rule: a card may be vaguer than reality, never
   more confident.
3. **Hide the row, don't ignore the field.** `newWtVisible` prevents the modal from
   advertising a control the launch would drop, and `wtExpressible` prevents `wt`
   from dropping it silently.
4. **One resolver per question, shared with the diagnostic.** `--explain` calls
   `resolveCWD`/`ExplainCodewhale`, the same code the card uses, so a diagnostic
   cannot disagree with the card it explains.
5. **Validate before interpolation.** `ttyDeviceRe` gates the pty path before it
   enters AppleScript, and `shellQuote` handles the prompt.
6. **Errors carry the first line of tool output.** `runIn`/`runGit` surface
   `wt`/git's own message instead of a bare exit code.

---

## 7. Map: where to change what

| To change… | Edit |
|---|---|
| Cursor store discovery | `scanner/scanner.go` (`Scan`) |
| Claude store discovery / last turn | `scanner/claude.go` |
| Codewhale workspace resolution | `scanner/codewhale.go` (`resolveCWD`) |
| Liveness / pid binding | `proctable/{proctable,claude,codewhale}.go` |
| ACTIVE/IDLE rules | `classifier/classifier.go` |
| Launch command per agent | `wtbridge/wtbridge.go` (`LaunchCommandWith`) |
| Modal fields and which rows show | `tui/keys.go` (`newWtVisible`, `handleNewWtKey`) |
| Hotkey behaviour | `tui/keys.go` |
| Card rendering | `tui/view.go` |
| `am` subcommands, tmux panes | `am`, `lib/follow.sh`, `lib/wt_bridge.sh` |
| Worktree actions without `wt` | `wtbridge/gitops.go` |

---

## Update (2026-11-29): bottom pane removed, usage summary added

The tmux worktree-manager pane is gone. `am` now runs the dashboard in a single
full-window pane, and the bottom of the dashboard carries a usage/account strip
(`u` for detail) built on a new `internal/usage` package.

This resolves finding **F7**: the `agent-monitor wt-manager` argv match existed
only to hide the dashboard's own pane. With the pane gone, its only remaining
behaviour was the ability to hide a real card whose prompt mentioned those words,
so the mechanism was removed rather than kept as dead code.

Hotkey consequences: `Enter` (focus in wt-manager) is gone, `u` is new, and
`am follow` / `am resume` now run in the current terminal instead of respawning a
pane. `lib/agent-prompt.md` is no longer referenced by anything.
