package tui

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/agent-monitor/agent-monitor/internal/proctable"
	"github.com/agent-monitor/agent-monitor/internal/scanner"
	"github.com/agent-monitor/agent-monitor/internal/session"
	"github.com/agent-monitor/agent-monitor/internal/wtbridge"
)

// handleKey routes a keypress based on the current modal state.
func (m *model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch m.state {
	case stateHelp:
		// Any key closes the help modal.
		m.state = stateList
		return m, nil
	case stateUsage:
		// Any key closes the usage modal.
		m.state = stateList
		return m, nil
	case stateNewWt:
		return m.handleNewWtKey(msg)
	case stateConfirmRemove:
		return m.handleConfirmRemoveKey(msg)
	}
	return m.handleListKey(msg)
}

// handleListKey covers the default (card list) state.
func (m *model) handleListKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	switch key {
	case "Q":
		// Q must actually destroy the tmux session — otherwise the
		// `am` supervisor loop immediately respawns the dashboard
		// after tea.Quit and nothing visible happens. We kill the
		// session first (which also kills the supervisor's bash),
		// then quit the binary as a fallback for non-tmux invocations.
		// Monitored cursor-agent worker-servers run in *other*
		// processes and are untouched.
		sess := os.Getenv("AM_TMUX_SESSION")
		if sess == "" {
			sess = "agent-monitor"
		}
		_ = exec.Command("tmux", "kill-session", "-t", sess).Run()
		return m, tea.Quit
	case "ctrl+c":
		// Quitting here only makes the `am` supervisor respawn the
		// dashboard, and a second Ctrl-C during that respawn gap used
		// to kill the pane outright.
		return m, m.flashConfirm("ctrl+c does nothing here", "q = detach   Q = kill the agent-monitor session")
	case "q", "D":
		// Detach tmux, leave the dashboard running. We don't try to be
		// clever — if not in tmux, just exit.
		_ = exec.Command("tmux", "detach-client").Run()
		return m, nil
	case "j", "down":
		if len(m.sessions) > 0 && m.selected < len(m.sessions)-1 {
			m.selected++
		}
		return m, nil
	case "k", "up":
		if m.selected > 0 {
			m.selected--
		}
		return m, nil
	case "g":
		m.selected = 0
		return m, nil
	case "G":
		if len(m.sessions) > 0 {
			m.selected = len(m.sessions) - 1
		}
		return m, nil
	case "?":
		m.state = stateHelp
		return m, nil
	case "u":
		// The strip already carries the headline; `u` opens the full account
		// and consumption detail behind it.
		m.state = stateUsage
		return m, nil
	case "p":
		m.paused = !m.paused
		title := "auto-refresh paused"
		if !m.paused {
			title = "auto-refresh resumed"
		}
		return m, m.flashConfirm(title, "")
	case "e":
		m.showEmpty = !m.showEmpty
		title := "hiding worktrees with no chat"
		if m.showEmpty {
			title = "showing worktrees with no chat"
		}
		return m, tea.Batch(m.flashConfirm(title, ""), m.refreshCmd())
	case "r":
		return m.startRemove()
	case "y":
		s := m.selectedSession()
		if s == nil {
			return m, nil
		}
		_ = pbcopy(s.ID)
		return m, m.flashConfirm("copied chat id to clipboard", s.ID)
	case "a":
		return m.handleResume()
	case "f":
		return m.handleFollow()
	case "t":
		return m.handleFocusTab()
	case "x":
		return m.handlePauseToggle()
	case "n":
		return m.openNewWt()
	case "i":
		return m.handleIDE()
	case "o":
		return m.handleOpen()
	case "s":
		return m.handleSync()
	}
	return m, nil
}

// handleResume gates the `a` hotkey on live-process state — the central
// fix for the "resume creates a new card" bug.
func (m *model) handleResume() (tea.Model, tea.Cmd) {
	s := m.selectedSession()
	if s == nil {
		return m, nil
	}
	if s.ID == scanner.NoSessionID {
		// A stub card stands for a worktree whose agent has not written a
		// transcript yet; there is no id any CLI could resume.
		return m, m.flashConfirm("no session on this worktree yet", "wait for the agent to write its first turn")
	}
	// Idle and active agents are attached to an iTerm tab. Only a paused
	// agent — not attached, not thinking — can be opened with `a`.
	if m.attached(s) {
		return m, m.flashConfirm(
			fmt.Sprintf("session %s is already attached in another terminal", short(s.ID)),
			"press x to pause it, which closes that tab",
		)
	}
	pid := m.proc.PID(s.ID)
	if pid == 0 {
		pid = s.PID
	}
	// The scan can still name a process pause has already killed, because
	// auto-refresh may be paused. Only a process that is actually running
	// has to be released before the new tab opens.
	leftover := pid > 0 && proctable.ProcessAlive(pid)
	delete(m.shelved, s.ID)
	sess := *s
	return m, m.runWtCmd(
		fmt.Sprintf("resumed %s in new iTerm tab", short(s.ID)),
		func() error {
			if leftover {
				_ = detachAgent(pid)
				proctable.WaitUntilGone(pid, 2*time.Second)
			}
			return m.openResumeTab(&sess)
		},
	)
}

// attached reports whether `a` must refuse. A tab that is still open, or a
// process that is still running, is not paused. A session the user already
// paused is attachable even when the last scan still lists its process:
// that scan stays stale while dashboard auto-refresh is paused.
func (m *model) attached(s *session.Session) bool {
	if s == nil {
		return false
	}
	_, shelved := m.shelved[s.ID]
	pid := m.proc.PID(s.ID)
	if pid == 0 {
		pid = s.PID
	}
	alive := pid > 0 && proctable.ProcessAlive(pid)
	hasTTY := false
	if alive {
		if tty, ok := wtbridge.SessionTTY(pid); ok && tty != "" {
			hasTTY = true
		}
	}
	return attachRefused(m.proc.IsLive(s.ID), alive, shelved, hasTTY, m.proc.IsPaused(s.ID))
}

// attachRefused is the `a` gate, split out so the stale-scan cases can be
// tested without a process table.
//
// scannedLive is the last snapshot. pidAlive is a fresh check of that pid.
// shelved means this card was paused: the tab was closed, and `a` is what
// opens it again. A dead pid is never attached, even when the snapshot
// still says live.
func attachRefused(scannedLive, pidAlive, shelved, hasTTY, stopped bool) bool {
	if !scannedLive || !pidAlive || shelved {
		return false
	}
	if hasTTY {
		return true
	}
	return !stopped
}

func (m *model) openResumeTab(s *session.Session) error {
	cwd := m.resolveRepoPath(s)
	if cwd == "" {
		return fmt.Errorf("can't resolve workspace path")
	}
	switch s.Source {
	case session.SourceCodewhale:
		return wtbridge.OpenITerm(cwd, "codewhale resume "+s.ID)
	case session.SourceClaude:
		return wtbridge.OpenITerm(cwd, "claude --resume "+s.ID)
	default:
		return m.wt.Resume(s.ID, cwd)
	}
}

// handleFocusTab brings the selected card's iTerm tab to the front.
//
// The tab labels cannot identify an agent: each CLI sets its own tab title
// and iTerm appends the job name, so two codewhale tabs read the same. The
// card already knows the agent's pid, and the pid knows its pty, so one
// keystroke lands in the right tab without guessing from a label.
func (m *model) handleFocusTab() (tea.Model, tea.Cmd) {
	s := m.selectedSession()
	if s == nil {
		return m, nil
	}
	pid := s.PID
	if pid == 0 {
		pid = m.proc.PID(s.ID)
	}
	if pid == 0 {
		return m, m.flashConfirm("no live agent process for this card", "(nothing to focus)")
	}
	tty := wtbridge.TTYForPID(pid)
	if tty == "" {
		return m, m.flashConfirm(
			fmt.Sprintf("agent pid %d is not attached to a terminal", pid),
			"it was started in the background, so it has no tab",
		)
	}
	return m, m.runWtCmd(
		fmt.Sprintf("focused %s in iTerm", short(s.ID)),
		func() error { return wtbridge.FocusITermTTY(tty) },
	)
}

// handleFollow runs `am follow <id>` in a new iTerm tab. We delegate to
// the launcher rather than re-implement, since `am follow` already has
// its own JSONL pretty-tail logic.
func (m *model) handleFollow() (tea.Model, tea.Cmd) {
	s := m.selectedSession()
	if s == nil {
		return m, nil
	}
	if s.Source == session.SourceCodewhale {
		return m, m.flashConfirm(
			"follow tails Cursor transcripts only",
			"press 'a' to resume this Codewhale session in a new tab",
		)
	}
	if s.ID == scanner.NoSessionID {
		return m, m.flashConfirm(
			"no transcript to tail yet",
			"the agent has not written its first turn",
		)
	}
	id := s.ID
	return m, m.runWtCmd(
		fmt.Sprintf("following %s in new iTerm tab", short(id)),
		func() error {
			// Reuse iTerm-tab spawning by going through `wt resume`'s
			// cwd machinery — but for follow we want a tail loop, not
			// `cursor-agent --resume`. The simplest portable path:
			// open iTerm with `am follow <id>`.
			am, err := exec.LookPath("am")
			if err != nil {
				return err
			}
			return wtbridge.OpenITerm("", fmt.Sprintf("%s follow %s", am, id))
		},
	)
}

func detachAgent(pid int) error {
	if pid <= 0 {
		return nil
	}
	tty, ttyOK := wtbridge.SessionTTY(pid)
	err := proctable.ReleaseSession(pid)
	if ttyOK && tty != "" {
		_ = wtbridge.CloseITermTTY(tty)
	}
	return err
}

// handlePauseToggle stops the selected agent and closes its iTerm tab.
// It does not resume. `a` is what attaches a paused agent.
func (m *model) handlePauseToggle() (tea.Model, tea.Cmd) {
	s := m.selectedSession()
	if s == nil {
		return m, nil
	}
	id := s.ID
	pid := m.proc.PID(id)
	if pid == 0 {
		pid = s.PID
	}
	live := pid > 0 && (m.proc.IsLive(id) || id == scanner.NoSessionID || m.proc.IsPaused(id) || s.Paused)
	if id != scanner.NoSessionID {
		live = pid > 0 && (m.proc.IsLive(id) || m.proc.IsPaused(id))
	}
	if !live {
		return m, m.flashConfirm(fmt.Sprintf("%s is already paused", short(id)), "press a to attach it in a new tab")
	}
	if id != scanner.NoSessionID {
		if m.shelved == nil {
			m.shelved = map[string]struct{}{}
		}
		m.shelved[id] = struct{}{}
	}
	s.State = session.StatePaused
	s.Paused = true
	return m, m.runWtCmd(
		fmt.Sprintf("paused %s", short(id)),
		func() error { return detachAgent(pid) },
	)
}

// handleIDE opens an nvim+Diffview iTerm tab for a worktree-backed card.
func (m *model) handleIDE() (tea.Model, tea.Cmd) {
	s := m.selectedSession()
	if s == nil {
		return m, nil
	}
	if s.WorktreeSlug == "" {
		return m, m.flashConfirm("no worktree attached to this session", "(IDE tab is worktree-only)")
	}
	primary := sessionPrimary(s)
	if primary == "" {
		return m, m.flashConfirm("can't resolve the repo for this session", s.Project)
	}
	slug := s.WorktreeSlug
	if real := scanner.SlugFromEncoded(primary, slug); real != "" {
		slug = real
	}
	repo := primary
	return m, m.runWtCmd(
		fmt.Sprintf("opened IDE for %s", slug),
		func() error { return m.wt.IDE(repo, slug) },
	)
}

// handleOpen opens the worktree (or primary) in Cursor.
func (m *model) handleOpen() (tea.Model, tea.Cmd) {
	s := m.selectedSession()
	if s == nil {
		return m, nil
	}
	if s.WorktreeSlug == "" {
		// A primary card opens whatever directory the agent ran in, even
		// when that directory is not itself a repo — a Cursor window on
		// ~/Documents is the common case.
		dir := sessionWorkspace(s)
		if dir == "" {
			return m, m.flashConfirm("can't resolve the workspace for this session", s.Project)
		}
		return m, m.runWtCmd(
			fmt.Sprintf("opening %s in Cursor", dir),
			func() error { return exec.Command("cursor", dir).Start() },
		)
	}
	primary := sessionPrimary(s)
	if primary == "" {
		return m, m.flashConfirm("can't resolve the repo for this session", s.Project)
	}
	slug := s.WorktreeSlug
	if real := scanner.SlugFromEncoded(primary, slug); real != "" {
		slug = real
	}
	return m, m.runWtCmd(
		fmt.Sprintf("opening %s in Cursor", primary),
		func() error { return m.wt.Open(primary, slug) },
	)
}

// handleSync rebases the session's worktree (or primary checkout) onto
// its base.
func (m *model) handleSync() (tea.Model, tea.Cmd) {
	s := m.selectedSession()
	if s == nil {
		return m, nil
	}
	// Sync operates on the checkout the session lives in: the worktree
	// for a worktree card, the primary otherwise.
	repo := m.resolveRepoPath(s)
	if repo == "" {
		return m, m.flashConfirm("can't resolve the workspace for this session", s.Project)
	}
	return m, m.runWtCmd("synced onto base", func() error { return m.wt.Sync(repo) })
}

// startRemove pops the y/N confirm bar for the `r` hotkey.
//
// Removal policy:
//   - Worktree card: kill the agent AND remove the worktree + branch
//     (`wt remove --force` when wt is installed, plain git otherwise).
//     y/N confirm because the branch deletion is destructive — work in
//     progress on that branch will be gone.
//   - Primary card: kill the agent (SIGTERM, swallowed if already idle)
//     and tombstone the card so it disappears on the next refresh. No
//     filesystem changes — primary checkout stays.
func (m *model) startRemove() (tea.Model, tea.Cmd) {
	s := m.selectedSession()
	if s == nil {
		return m, nil
	}
	m.state = stateConfirmRemove
	if s.WorktreeSlug != "" {
		slug := s.WorktreeSlug
		if primary := sessionPrimary(s); primary != "" {
			if real := scanner.SlugFromEncoded(primary, slug); real != "" {
				slug = real
			}
		}
		m.confirm = confirmBar{
			title:    fmt.Sprintf("Kill agent %s and remove worktree '%s'? (branch will be deleted)", short(s.ID), slug),
			subtitle: "y=yes   any other key=no",
		}
		return m, nil
	}
	m.confirm = confirmBar{
		title:    fmt.Sprintf("Kill agent %s? (primary checkout — agent terminated, card dropped)", short(s.ID)),
		subtitle: "y=yes   any other key=no",
	}
	return m, nil
}

// handleConfirmRemoveKey routes keys while the y/N confirm is up.
//
// Reachable for both card types (worktree and primary). Worktree cards
// trigger an additional worktree removal after the kill so the
// directory and branch are deleted alongside the agent.
func (m *model) handleConfirmRemoveKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	m.state = stateList
	if key != "y" && key != "Y" {
		m.confirm = confirmBar{}
		return m, nil
	}
	s := m.selectedSession()
	if s == nil {
		m.confirm = confirmBar{}
		return m, nil
	}
	id := s.ID
	hasWorktree := s.WorktreeSlug != ""
	primary := sessionPrimary(s)
	slug := s.WorktreeSlug
	if hasWorktree && primary != "" {
		if real := scanner.SlugFromEncoded(primary, slug); real != "" {
			slug = real
		}
	}

	// Tombstone the card so it disappears on the next refresh tick
	// instead of lingering until the removal finishes. Worktree cards
	// are keyed by project dir, not chat id: every stub card shares the
	// "(no session)" id, so an id tombstone would hide all of them.
	tomb := tombstoneKey(*s)
	m.tombstones[tomb] = struct{}{}

	label := fmt.Sprintf("killed agent %s", short(id))
	if hasWorktree {
		label = fmt.Sprintf("removed worktree '%s' (agent %s killed)", slug, short(id))
	}
	return m, tea.Batch(
		m.runRemoveCmd(
			label,
			tomb,
			func() error {
				// proctable.Kill returns an error if the chat had no
				// live process to begin with (idle agent). That's the
				// expected case for "remove an idle card" — swallow
				// it so the worktree-removal path still runs.
				if err := m.proc.Kill(id); err != nil && s.PID != 0 {
					_ = proctable.KillPID(s.PID)
				}
				if hasWorktree {
					if primary == "" {
						return fmt.Errorf("could not infer primary repo for worktree '%s'", slug)
					}
					return m.wt.Remove(primary, slug, true)
				}
				return nil
			},
		),
		m.refreshCmd(),
	)
}

// openNewWt enters the new-worktree modal.
func (m *model) openNewWt() (tea.Model, tea.Cmd) {
	m.state = stateNewWt
	m.form.err = ""
	repo := ""
	if s := m.selectedSession(); s != nil {
		repo = m.inferRepo(s)
	}
	m.form.repo.SetValue(repo)
	m.form.branch.SetValue("")
	m.form.prompt.SetValue("")
	// Re-applied on every open, so clearing the field for one launch does not
	// silently discard the operator's configured default for the next one.
	m.form.before.SetValue(m.opts.DefaultBefore)
	// Prefill a base the repo actually has. The field used to be a fixed
	// "origin/main", which is wrong for repos defaulting to master, for
	// remotes not named origin, and for repos with no remote at all —
	// creating a worktree there failed with "invalid reference".
	if base := wtbridge.DefaultBase(repo); base != "" {
		m.form.base.SetValue(base)
	} else {
		m.form.base.SetValue("")
	}
	m.form.repo.Blur()
	m.form.branch.Blur()
	m.form.base.Blur()
	m.form.prompt.Blur()
	m.form.before.Blur()
	// Workspace folders like ~/Documents are not git repos. When we can
	// still infer one, leave the cursor on branch so typing works the
	// same as before. Otherwise focus repo so the missing path is obvious.
	if strings.TrimSpace(repo) == "" {
		m.form.focused = fieldRepo
		m.form.repo.Focus()
	} else {
		m.form.focused = fieldBranch
		m.form.branch.Focus()
	}
	return m, textinput.Blink
}

// inferRepo picks the git primary the new worktree should be created from.
// A selected card whose workspace is not itself a repo (the usual case for
// a Cursor window opened on ~/Documents) used to bail out with
// "no repo could be inferred". Fall back to the agent's latest shell cwd.
func (m *model) inferRepo(s *session.Session) string {
	if s == nil {
		return ""
	}
	candidates := []string{
		scanner.DecodeProjectPath(s.ProjectDir),
		scanner.LatestWorkDir(s.TranscriptPath),
		s.CWDHint,
		scanner.DecodeExistingPath(s.ProjectDir),
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if top := wtbridge.GitPrimary(c); top != "" {
			return top
		}
	}
	return ""
}

// handleNewWtKey routes keys while the new-worktree modal is up.
func (m *model) handleNewWtKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	switch key {
	case "esc", "ctrl+c":
		m.state = stateList
		return m, nil
	case "tab", "down":
		m.cycleNewWtFocus(+1)
		return m, nil
	case "shift+tab", "up":
		m.cycleNewWtFocus(-1)
		return m, nil
	case "enter":
		repo := strings.TrimSpace(m.form.repo.Value())
		branch := strings.TrimSpace(m.form.branch.Value())
		base := strings.TrimSpace(m.form.base.Value())
		prompt := m.form.prompt.Value()
		before := strings.TrimSpace(m.form.before.Value())
		agent := m.form.agent
		approval := m.form.approval
		network := m.form.network
		if repo == "" {
			m.form.err = "repo path is required — this workspace is not a git repo"
			m.focusNewWt(fieldRepo)
			return m, nil
		}
		if branch == "" {
			m.form.err = "branch is required"
			m.focusNewWt(fieldBranch)
			return m, nil
		}
		if !agent.Available() {
			m.form.err = agent.Bin() + " is not on PATH — install it or pick another agent"
			m.focusNewWt(fieldAgent)
			return m, nil
		}
		top := wtbridge.GitPrimary(repo)
		if top == "" {
			m.form.err = "not a git repo: " + repo
			m.focusNewWt(fieldRepo)
			return m, nil
		}
		if base == "" {
			// Empty field: let Create resolve the repo's real default
			// rather than inventing origin/main.
			base = wtbridge.DefaultBase(top)
			if base == "" {
				m.form.err = "could not determine a base branch — type one (e.g. main)"
				m.focusNewWt(fieldBase)
				return m, nil
			}
		}
		m.form.err = ""
		m.state = stateList
		// Codewhale and Claude Code sessions have no Cursor transcript, so
		// the worktree can only surface as a stub card until their own
		// store has a session. Un-hide stubs so the agent the user just
		// launched is actually visible in the list.
		if agent != wtbridge.AgentCursor {
			m.showEmpty = true
		}
		return m, m.runWtCmd(
			fmt.Sprintf("created worktree %s with %s", branch, agent),
			func() error {
				return m.wt.CreateWithOptions(top, branch, base, wtbridge.LaunchOptions{
					Agent:    agent,
					Approval: approval,
					Network:  network,
					Before:   before,
					Prompt:   prompt,
				})
			},
		)
	}
	// The agent, approval and network fields are selectors, not text
	// inputs: ←/→ (or h/l, space) cycle them instead of typing into them.
	if m.form.focused == fieldAgent {
		switch key {
		case "left", "h":
			m.form.agent = m.form.agent.Next(-1)
			m.form.err = ""
		case "right", "l", " ":
			m.form.agent = m.form.agent.Next(1)
			m.form.err = ""
		}
		return m, nil
	}
	if m.form.focused == fieldApproval {
		switch key {
		case "left", "h":
			m.form.approval = m.form.approval.Next(-1)
			m.form.err = ""
		case "right", "l", " ":
			m.form.approval = m.form.approval.Next(1)
			m.form.err = ""
		}
		return m, nil
	}
	if m.form.focused == fieldNetwork {
		switch key {
		case "left", "h":
			m.form.network = m.form.network.Next(-1)
			m.form.err = ""
		case "right", "l", " ":
			m.form.network = m.form.network.Next(1)
			m.form.err = ""
		}
		return m, nil
	}
	// Pass to the focused field.
	m.form.err = ""
	var cmd tea.Cmd
	switch m.form.focused {
	case fieldRepo:
		m.form.repo, cmd = m.form.repo.Update(msg)
	case fieldBranch:
		m.form.branch, cmd = m.form.branch.Update(msg)
	case fieldBase:
		m.form.base, cmd = m.form.base.Update(msg)
	case fieldBefore:
		m.form.before, cmd = m.form.before.Update(msg)
	case fieldPrompt:
		m.form.prompt, cmd = m.form.prompt.Update(msg)
	}
	return m, cmd
}

func (m *model) focusNewWt(idx int) {
	// A hidden row cannot hold focus; step forward to the next visible one
	// so callers can keep naming a field index unconditionally.
	for i := 0; i < newWtFields && !m.newWtVisible(idx); i++ {
		idx = (idx + 1) % newWtFields
	}
	m.form.focused = idx
	m.form.repo.Blur()
	m.form.branch.Blur()
	m.form.base.Blur()
	m.form.prompt.Blur()
	m.form.before.Blur()
	switch idx {
	case fieldRepo:
		m.form.repo.Focus()
	case fieldBranch:
		m.form.branch.Focus()
	case fieldBase:
		m.form.base.Focus()
	case fieldBefore:
		m.form.before.Focus()
	case fieldPrompt:
		m.form.prompt.Focus()
	}
}

// Modal field indexes. They are stable even when a row is hidden, so the
// form's state (approval, network) survives an agent change.
const (
	fieldRepo = iota
	fieldBranch
	fieldBase
	fieldAgent
	fieldApproval
	fieldNetwork
	fieldBefore
	fieldPrompt
)

// newWtFields is the number of focusable fields in the modal:
// repo, branch, base, agent, approval, network, before, prompt.
const newWtFields = 8

// newWtVisible reports whether a row means anything for the agent the
// modal currently has selected. Showing a control that the launch ignores
// is worse than hiding it: the operator sets it, and the agent never
// honours it.
//
//   - asks: cursor-agent and claude take a posture flag. Codewhale's dial
//     lives inside the session and --approval-policy freezes it, so the
//     dashboard does not offer the row.
//   - net: only cursor-agent has a sandbox switch. Codewhale is always
//     launched with danger-full-access and claude has no sandbox flag, so
//     for both the row would change nothing.
//   - before: agent-agnostic setup, so it is always offered.
func (m *model) newWtVisible(idx int) bool {
	switch idx {
	case fieldApproval:
		return m.form.agent != wtbridge.AgentCodewhale
	case fieldNetwork:
		return m.form.agent == wtbridge.AgentCursor
	}
	return true
}

// cycleNewWtFocus moves the cursor delta places among visible rows only,
// so Tab never lands on a hidden one.
func (m *model) cycleNewWtFocus(delta int) {
	idx := m.form.focused
	for i := 0; i < newWtFields; i++ {
		idx = ((idx+delta)%newWtFields + newWtFields) % newWtFields
		if m.newWtVisible(idx) {
			break
		}
	}
	m.focusNewWt(idx)
}

// short returns the first 8 chars of a UUID for compact status messages.
func short(id string) string {
	if len(id) <= 8 {
		return id
	}
	return id[:8]
}

// Compile-time safety: ensure the session import is used (some build
// flag combinations strip references to types we only touch indirectly
// via the classifier).
var _ = session.StateActive
