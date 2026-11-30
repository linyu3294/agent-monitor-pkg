package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"

	"github.com/agent-monitor/agent-monitor/internal/scanner"
	"github.com/agent-monitor/agent-monitor/internal/session"
	"github.com/agent-monitor/agent-monitor/internal/usage"
	"github.com/agent-monitor/agent-monitor/internal/wtbridge"
)

// Dracula-inspired accent palette. Centralized so re-theming is one
// edit away. Hex literals degrade gracefully on 256-color terminals
// via lipgloss's color profile detection (same mechanism that already
// lets `colorPink` work as the modal border).
var (
	colorPink      = lipgloss.Color("#FF10F0") // neon pink — modal frame, header title, ▶ caret
	colorPinkSoft  = lipgloss.Color("#FF79C6") // softer pink — paused state
	colorPurple    = lipgloss.Color("#BD93F9") // bright purple — accent borders, thinking state, footer
	colorPurpleDim = lipgloss.Color("#6272A4") // dim purple — card content border, secondary chrome
	colorGreen     = lipgloss.Color("#7FE3C4") // mint — active state, chat ids (matches tmux status bar)
	colorYellow    = lipgloss.Color("#F1FA8C") // sand yellow — confirm bar (warning, not danger)
	colorRed       = lipgloss.Color("#FF5555") // soft red — confirm bar errors
	colorGrey      = lipgloss.Color("245")     // unchanged neutral grey for idle
	colorGreyDim   = lipgloss.Color("8")       // unchanged terminal-default dim
)

// styleTable holds every reusable lipgloss style. Initialized once;
// lipgloss caches rendering internally so style reuse is essentially
// free.
var (
	styleHeader   = lipgloss.NewStyle().Bold(true).Foreground(colorPink)
	styleHeaderHR = lipgloss.NewStyle().Foreground(colorPurple)
	styleDim      = lipgloss.NewStyle().Foreground(colorGreyDim)
	styleSel      = lipgloss.NewStyle().Foreground(colorPink).Bold(true)

	styleStateActive   = lipgloss.NewStyle().Foreground(colorGreen).Bold(true)    // neon green
	styleStateThinking = lipgloss.NewStyle().Foreground(colorPurple).Bold(true)   // purple (was yellow)
	styleStateIdle     = lipgloss.NewStyle().Foreground(colorGrey)                // grey, unchanged
	styleStateStarting = lipgloss.NewStyle().Foreground(colorYellow).Bold(true)   // live, no transcript yet
	stylePaused        = lipgloss.NewStyle().Foreground(colorPinkSoft).Bold(true) // soft pink

	// Card borders: title row gets the brighter accent so each card's
	// header pops; the content rows use a dimmer purple so the values
	// stay the visual focus.
	styleCardBorderTop = lipgloss.NewStyle().Foreground(colorPurple)
	styleCardBorder    = lipgloss.NewStyle().Foreground(colorPurpleDim)
	styleLabel         = lipgloss.NewStyle().Foreground(colorGreyDim)
	styleValue         = lipgloss.NewStyle()
	styleValueBold     = lipgloss.NewStyle().Bold(true)
	styleValueId       = lipgloss.NewStyle().Foreground(colorGreen).Bold(true) // chat-id row pops
	// styleAgent marks non-default agent sources on the card title so a
	// Codewhale session is never mistaken for a Cursor one.
	styleAgent = lipgloss.NewStyle().Foreground(colorGreen)

	styleConfirm    = lipgloss.NewStyle().Foreground(colorYellow).Bold(true)
	styleConfirmErr = lipgloss.NewStyle().Foreground(colorRed).Bold(true)

	styleFooter    = lipgloss.NewStyle().Foreground(colorPurple)
	styleHelpTitle = lipgloss.NewStyle().Bold(true).Foreground(colorPink)
	// styleHelpBody is the modal body text. Bold but uncolored so the
	// long help text stays readable; the colored bits (the modal frame
	// and any embedded titles) provide all the accent we need.
	styleHelpBody = lipgloss.NewStyle().Bold(true)

	// Neon-pink rounded border used to frame full-screen modals (help,
	// new-worktree). Same hex as the header title for visual consistency.
	styleModalBorder = colorPink
	styleModal       = lipgloss.NewStyle().
				Border(lipgloss.RoundedBorder()).
				BorderForeground(styleModalBorder).
				Padding(1, 2)
)

func styleForState(state session.State) lipgloss.Style {
	switch state {
	case session.StateActive:
		return styleStateActive
	case session.StateThinking:
		return styleStateThinking
	case session.StateIdle:
		return styleStateIdle
	case session.StatePaused:
		return stylePaused
	case session.StateStarting:
		return styleStateStarting
	}
	return styleDim
}

// View is the bubbletea entry point for rendering.
func (m *model) View() string {
	if m.width == 0 {
		// Pre-WindowSizeMsg: emit a single space so bubbletea doesn't
		// blank the screen with no measurement available.
		return " "
	}
	switch m.state {
	case stateHelp:
		return m.viewHelp()
	case stateUsage:
		return m.viewUsage()
	case stateNewWt:
		return m.viewNewWt()
	}
	return m.viewList()
}

func (m *model) viewList() string {
	var b strings.Builder

	// The account/consumption strip is computed first: its height is
	// chrome the card viewport must reserve, or the last card is pushed
	// off the bottom.
	strip := m.usageStrip()

	// Header. 2-col left + 2-col right margin so the title and timestamp
	// line up with the card content (cards render with a 2-col selmark
	// margin) and the right-aligned chrome doesn't kiss the terminal
	// edge. The horizontal rule below stays full-width on purpose so
	// the dashboard reads as one continuous frame.
	const headerLeftPad = "  "
	const headerRightPad = "  "
	left := styleHeader.Render("agent-monitor")
	right := fmt.Sprintf("%s  ·  %d sessions", time.Now().Format("15:04:05"), len(m.sessions))
	if m.hiddenEmpty > 0 {
		right += fmt.Sprintf("  ·  %d empty worktrees hidden [e]", m.hiddenEmpty)
	}
	if m.paused {
		right = "[PAUSED]  " + right
	}
	avail := m.width - lipgloss.Width(headerLeftPad) - lipgloss.Width(headerRightPad)
	gap := avail - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 0 {
		gap = 0
	}
	b.WriteString(headerLeftPad + left + strings.Repeat(" ", gap) + styleDim.Render(right) + headerRightPad)
	b.WriteString("\n")
	b.WriteString(styleHeaderHR.Render(strings.Repeat("─", m.width)))
	b.WriteString("\n")

	// Cards (viewport-scrolled).
	//
	// Each card occupies a deterministic number of terminal rows
	// (cardHeight) — 6 normally, 7 when the card has a `last:` row
	// for the agent's last text reply. We compute the per-card heights
	// once, decide which slice fits in the available vertical space,
	// and adjust m.scrollOffset so the selected card is always visible.
	if len(m.sessions) == 0 {
		b.WriteString("\n  ")
		b.WriteString(styleDim.Render("no active sessions (set AM_IDLE_THRESHOLD_MIN higher to surface older ones)"))
		b.WriteString("\n")
	} else {
		heights := make([]int, len(m.sessions))
		for i, s := range m.sessions {
			heights[i] = cardHeight(s)
		}

		// Chrome rows reserved outside the card area: header (1) +
		// header rule (1) + blank-before-footer (1) + footer (1) = 4,
		// plus the usage strip, which is always visible.
		// The confirm bar adds 1-2 more lines when active.
		chromeH := 4 + len(strip)
		if m.confirm.title != "" {
			chromeH++
			if m.confirm.subtitle != "" {
				chromeH++
			}
			chromeH++ // trailing blank line below the bar
		}
		// Reserve 2 lines for the "▲ N more above" / "▼ N more below"
		// indicators so they never push a card off the bottom.
		viewport := m.height - chromeH - 2
		if viewport < cardHeightMin {
			viewport = cardHeightMin
		}

		// First, ensure scrollOffset doesn't sit above the selection.
		if m.scrollOffset > m.selected {
			m.scrollOffset = m.selected
		}
		if m.scrollOffset < 0 {
			m.scrollOffset = 0
		}
		// Walk forward from scrollOffset and find the last visible
		// index that still fits in the viewport. If the selected card
		// is past that point, advance scrollOffset one card at a time
		// until it comes into view.
		lastVis := lastVisibleIdx(heights, m.scrollOffset, viewport)
		for lastVis < m.selected && m.scrollOffset < m.selected {
			m.scrollOffset++
			lastVis = lastVisibleIdx(heights, m.scrollOffset, viewport)
		}
		if lastVis < m.scrollOffset {
			// Viewport is too small for even one card — show at least
			// the selected one (will overflow but gracefully).
			lastVis = m.scrollOffset
		}

		hiddenAbove := m.scrollOffset
		hiddenBelow := len(m.sessions) - 1 - lastVis

		if hiddenAbove > 0 {
			b.WriteString(styleDim.Render(fmt.Sprintf("  ▲ %d more above\n", hiddenAbove)))
		} else {
			b.WriteString("\n")
		}
		for i := m.scrollOffset; i <= lastVis && i < len(m.sessions); i++ {
			b.WriteString(m.renderCard(m.sessions[i], i == m.selected))
		}
		if hiddenBelow > 0 {
			b.WriteString(styleDim.Render(fmt.Sprintf("  ▼ %d more below\n", hiddenBelow)))
		} else {
			b.WriteString("\n")
		}
	}

	// Usage / account strip. It sits where the wt-manager pane used to be:
	// the bottom of the window, but showing what each CLI costs instead of
	// hosting an agent.
	for _, line := range strip {
		b.WriteString(line)
		b.WriteString("\n")
	}

	// Confirm bar.
	if m.confirm.title != "" {
		stl := styleConfirm
		if strings.Contains(strings.ToLower(m.confirm.title), "fail") {
			stl = styleConfirmErr
		}
		b.WriteString("  " + stl.Render(m.confirm.title))
		if m.confirm.subtitle != "" {
			b.WriteString("\n  " + styleDim.Render(m.confirm.subtitle))
		}
		b.WriteString("\n")
	}

	// Footer (full-width). Drop sections gracefully on narrow terminals.
	footer := m.renderFooter()
	b.WriteString(footer)
	return b.String()
}

// cardHeightMin is the minimum height of any card (the no-`last:` form).
const cardHeightMin = 6

// cardHeight returns the number of terminal rows renderCard will emit
// for this session. Must stay in sync with renderCard's row count:
// 1 (top border) + N content rows + 1 (bottom border) where N is 4
// (project, tool, id, cmd) or 5 (with `last:`). The trailing newline
// in renderCard moves to the next row but doesn't add a blank line.
func cardHeight(s session.Session) int {
	if s.LastText != "" {
		return 7
	}
	return 6
}

// lastVisibleIdx returns the largest index i >= start such that the sum
// of heights[start..=i] fits within `cap`. Returns start-1 when no card
// fits (caller treats this as "viewport too small, show selected anyway").
func lastVisibleIdx(heights []int, start, cap int) int {
	cum := 0
	last := start - 1
	for i := start; i < len(heights); i++ {
		if cum+heights[i] > cap {
			break
		}
		cum += heights[i]
		last = i
	}
	return last
}

func (m *model) renderCard(s session.Session, selected bool) string {
	totalW := m.width - 2
	if totalW < 50 {
		totalW = 50
	}
	state := s.State
	stl := styleForState(state)

	selmark := "  "
	if selected {
		selmark = styleSel.Render("▶ ")
	}

	ago := agoString(s.Mtime)
	wt := s.WorktreeSlug
	if wt == "" {
		wt = "(primary)"
	}

	stateText := stl.Render(string(state))
	// Every card names its agent. Leaving the label off Cursor cards made
	// the dashboard look like it only tracked codewhale.
	agent := "  ·  " + styleAgent.Render(s.AgentLabel())
	title := fmt.Sprintf(" %s%s  ·  %s ", styleValueBold.Render(s.Project), agent, stateText)
	rightLabel := fmt.Sprintf(" %s ", styleDim.Render(ago))
	dashCount := totalW - lipgloss.Width(title) - lipgloss.Width(rightLabel) - 4
	if dashCount < 2 {
		dashCount = 2
	}
	// Card title row uses the brighter purple accent so each card's
	// header pops; the content rows below stay on the dimmer border
	// style so the values remain the visual focus.
	dashes := styleCardBorderTop.Render(strings.Repeat("─", dashCount))
	top := selmark +
		styleCardBorderTop.Render("┌─") +
		title +
		dashes +
		rightLabel +
		styleCardBorderTop.Render("─┐")

	contentW := totalW - 4
	rows := []string{
		renderRow(contentW, "project:", fmt.Sprintf("%s   worktree: %s", s.Project, wt), styleValue),
		renderRow(contentW, "tool:", toolOrPending(s), styleValue),
	}
	if s.LastText != "" {
		quoted := `"` + s.LastText + `"`
		rows = append(rows, renderRow(contentW, "last:", quoted, styleValue))
	}
	// A card with no session yet has no resume command; printing
	// "claude --resume (no session)" would advertise something that cannot
	// work.
	cmdText := s.ResumeCommand()
	if s.ID == scanner.NoSessionID {
		cmdText = "(waiting for the first turn)"
	}
	rows = append(rows,
		renderRow(contentW, "id:", s.ID, styleValueId),
		renderRow(contentW, "cmd:", cmdText, styleDim),
	)

	bot := "  " + styleCardBorder.Render("└"+strings.Repeat("─", totalW-2)+"┘")

	return top + "\n" + strings.Join(rows, "\n") + "\n" + bot + "\n"
}

func renderRow(contentW int, label, value string, valStyle lipgloss.Style) string {
	labelW := 9
	valW := contentW - labelW - 1
	if valW < 1 {
		valW = 1
	}
	if lipgloss.Width(value) > valW {
		// Truncate to fit, leaving room for ellipsis.
		value = truncateRunes(value, valW-1) + "…"
	}
	pad := valW - lipgloss.Width(value)
	if pad < 0 {
		pad = 0
	}
	return fmt.Sprintf("  %s %s %s%s %s",
		styleCardBorder.Render("│"),
		styleLabel.Render(padRight(label, labelW)),
		valStyle.Render(value), strings.Repeat(" ", pad),
		styleCardBorder.Render("│"),
	)
}

func padRight(s string, w int) string {
	pad := w - lipgloss.Width(s)
	if pad <= 0 {
		return s
	}
	return s + strings.Repeat(" ", pad)
}

func truncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// toolOrPending names the tool row. A stub card has no turn to report, so
// claiming "(thinking)" would describe work that has not started.
func toolOrPending(s session.Session) string {
	if s.LastTool != "" {
		return s.LastTool
	}
	if s.ID == scanner.NoSessionID {
		return "(no turn yet)"
	}
	return "(thinking)"
}

func emptyOr(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

func agoString(mtime int64) string {
	d := time.Now().Unix() - mtime
	switch {
	case d < 60:
		return fmt.Sprintf("%ds", d)
	case d < 3600:
		return fmt.Sprintf("%dm", d/60)
	default:
		return fmt.Sprintf("%dh", d/3600)
	}
}

func (m *model) renderFooter() string {
	full := "[j/k] move  [f] follow  [a] attach  [t] tab  [n] new  [i] ide  [u] usage  [x] pause-agent  [r] remove  [?] help"
	mid := "[j/k] move  [a] attach  [t] tab  [n] new  [u] usage  [?] help"
	short := "[j/k] move  [a] attach  [n] new  [u] usage"
	rhs := fmt.Sprintf("%d sessions", len(m.sessions))

	// Match the card content's 2-col left margin (cards render with
	// `"  "` selmark or `"▶ "`) and a symmetric 2-col right margin so
	// the right-aligned session count doesn't kiss the terminal edge.
	const leftPad = "  "
	const rightPad = "  "
	avail := m.width - lipgloss.Width(leftPad) - lipgloss.Width(rightPad)

	candidates := []string{full, mid, short}
	for _, lhs := range candidates {
		gap := avail - lipgloss.Width(lhs) - lipgloss.Width(rhs)
		if gap >= 1 {
			return leftPad + styleFooter.Render(lhs+strings.Repeat(" ", gap)+rhs) + rightPad + "\n"
		}
	}
	return leftPad + styleFooter.Render(short) + "\n"
}

func (m *model) viewHelp() string {
	body := `agent-monitor — keyboard reference

Navigation
  j/↓  k/↑        next / previous card
  g / G            first / last card

Multi-agent
  f    follow (live transcript tail)
  a    attach a paused agent in a new iTerm tab
  y    copy chat id to clipboard
  t    focus the agent's iTerm tab
  o    open in Cursor
  i    open nvim + Diffview (worktree only)

Usage & accounts
  u    plan · tokens · cost for all three CLIs
       local data only — no credentials read, no provider API called

Worktree lifecycle
  n    new worktree (repo / branch / base / agent / approval / net / before / prompt)
       agent: cursor-agent · claude · codewhale
       approval: on-request (default) · auto · never · untrusted
       net: on (full access, no sandbox, default) · off (workspace-write)
       before: optional shell command run before the agent starts
  r    remove selected (y/N confirm)
  s    sync (rebase onto base)

Agent control
  x    pause: stop the agent and close its iTerm tab

Dashboard
  p    pause / resume auto-refresh
  e    show / hide worktrees with no chat
  q/D  detach tmux
  Q    kill session
  ?    this help

Press any key to close.`
	return m.centerInModal(styleHelpBody.Render(body))
}

// modalMaxWidth caps the modal's content width in cells. A modal sized by
// its longest sentence stretches across a wide terminal, which leaves the
// labels hugging the left edge and every value drifting away from them.
const modalMaxWidth = 88

// modalContentWidth is the usable width inside the modal frame: terminal
// width minus the border and the two-cell padding on each side, capped so
// the form stays a readable column on a large screen.
func (m *model) modalContentWidth() int {
	w := m.width - 8
	if w > modalMaxWidth {
		w = modalMaxWidth
	}
	if w < 40 {
		w = 40
	}
	return w
}

// wrapPlain word-wraps unstyled text to width. Styling happens after this,
// so the escape sequences never affect where a line breaks. A single word
// longer than the limit is left intact rather than split.
func wrapPlain(s string, width int) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	if width < 1 {
		return []string{s}
	}
	var out []string
	var line strings.Builder
	lineW := 0
	for _, word := range strings.Fields(s) {
		w := lipgloss.Width(word)
		switch {
		case lineW == 0:
			line.WriteString(word)
			lineW = w
		case lineW+1+w <= width:
			line.WriteString(" ")
			line.WriteString(word)
			lineW += 1 + w
		default:
			out = append(out, line.String())
			line.Reset()
			line.WriteString(word)
			lineW = w
		}
	}
	if line.Len() > 0 {
		out = append(out, line.String())
	}
	return out
}

func (m *model) viewNewWt() string {
	contentW := m.modalContentWidth()

	var b strings.Builder
	b.WriteString(styleHelpTitle.Render("new worktree"))
	b.WriteString("\n")
	b.WriteString(styleDim.Render("Esc to cancel · Tab to cycle · Enter to confirm"))
	b.WriteString("\n\n")
	b.WriteString("repo:   " + m.form.repo.View() + "\n")
	b.WriteString("branch: " + m.form.branch.View() + "\n")
	b.WriteString("base:   " + m.form.base.View() + "\n")
	b.WriteString("agent:  " + m.viewAgentField() + "\n")
	// Rows appear only where the selected agent can act on them: an inert
	// row is a promise the launch cannot keep.
	if m.newWtVisible(fieldApproval) {
		b.WriteString("asks:   " + m.viewApprovalField() + "\n")
	}
	if m.newWtVisible(fieldNetwork) {
		b.WriteString("net:    " + m.viewNetworkField() + "\n")
	}
	b.WriteString("before: " + m.form.before.View() + "\n")
	b.WriteString("prompt: " + m.form.prompt.View() + "\n")
	if m.form.err != "" {
		b.WriteString("\n")
		b.WriteString(styleConfirmErr.Render(m.form.err))
		b.WriteString("\n")
	}

	// Hints are collected as plain text and wrapped to the modal width, so
	// one long sentence cannot widen the frame.
	var hints []string
	add := func(style lipgloss.Style, text string) {
		for _, line := range wrapPlain(text, contentW) {
			hints = append(hints, style.Render(line))
		}
	}
	add(styleDim, "repo is the git checkout · base comes from the repo · agent is the CLI the tab runs")
	switch {
	case m.form.agent == wtbridge.AgentCodewhale:
		add(styleDim, "no asks/net rows: the dial lives inside the session (Shift+Tab)")
		add(styleDim, "always unsandboxed — danger-full-access on every launch")
	case m.form.agent == wtbridge.AgentClaude:
		add(styleDim, "asks → --permission-mode manual / auto / dontAsk, or --dangerously-skip-permissions")
		add(styleDim, "no net row: claude has no sandbox switch, so every launch is already unsandboxed")
		if m.form.approval == wtbridge.ApprovalNever {
			add(styleConfirm, "unattended: the agent will not stop to ask you before it acts")
		} else if m.form.approval == wtbridge.ApprovalAuto {
			add(styleDim, "auto: claude's own classifier clears routine calls · risky ones still prompt")
		}
	case m.form.approval == wtbridge.ApprovalNever:
		add(styleConfirm, "unattended: the agent will not stop to ask you before it acts")
	case m.form.approval == wtbridge.ApprovalAuto:
		add(styleDim, "auto: the agent applies its own approval policy · on-request asks every time")
	}
	if m.form.network == wtbridge.NetworkOn && m.form.agent == wtbridge.AgentCursor {
		add(styleConfirm, "net on: the sandbox is off — the agent reaches the network and the whole filesystem")
		add(styleDim, "any credential this shell holds is reachable — AWS session, SSH agent, env token")
	}
	if strings.TrimSpace(m.form.before.Value()) != "" {
		add(styleDim, "before runs in the new worktree first · if it fails, the agent does not start")
	}
	if len(hints) > 0 {
		b.WriteString("\n")
		b.WriteString(strings.Join(hints, "\n"))
	}
	return m.centerInModal(b.String())
}

// viewAgentField renders the launcher selector. It cycles in place
// rather than opening a list, so the chevrons carry the affordance and
// the focused value brightens the way a text cursor would.
func (m *model) viewAgentField() string {
	value := m.form.agent.String()
	styled := styleValue.Render(value)
	hint := ""
	if m.form.focused == fieldAgent {
		styled = styleSel.Render(value)
		hint = "  " + styleDim.Render("←/→")
	}
	return styleDim.Render("‹") + " " + styled + " " + styleDim.Render("›") + hint
}

// viewApprovalField renders the approval selector. It is a first-class
// field rather than a hidden constant so the person creating the
// worktree decides whether the agent may act without asking.
func (m *model) viewApprovalField() string {
	value := m.form.approval.String()
	styled := styleValue.Render(value)
	hint := ""
	if m.form.focused == fieldApproval {
		styled = styleSel.Render(value)
		hint = "  " + styleDim.Render("←/→")
	}
	return styleDim.Render("‹") + " " + styled + " " + styleDim.Render("›") + hint
}

// viewNetworkField renders the egress selector. It is a separate row from
// approval because the two are separate decisions, and it is a first-class
// field for the same reason: whether an agent may reach the internet is the
// human's call, not the dashboard's default.
func (m *model) viewNetworkField() string {
	value := m.form.network.String()
	styled := styleValue.Render(value)
	hint := ""
	if m.form.focused == fieldNetwork {
		styled = styleSel.Render(value)
		hint = "  " + styleDim.Render("←/→")
	}
	if m.form.network == wtbridge.NetworkOn {
		styled = styleConfirm.Render(value)
	}
	return styleDim.Render("‹") + " " + styled + " " + styleDim.Render("›") + hint
}

// usageNameW and usagePlanW are the two fixed columns in the usage strip.
const (
	usageNameW = 10
	usagePlanW = 22
)

// usageStrip renders the compact account/consumption summary shown above the
// footer.
//
// It takes the place the wt-manager pane used to occupy — the bottom of the
// window — but answers "what am I spending, on which account, and how does each
// CLI bill" instead of hosting an agent nobody used. The header stays visible on
// a short terminal even when the per-agent rows are dropped, so the feature
// stays discoverable.
func (m *model) usageStrip() []string {
	if m.usageGatherer == nil {
		return nil
	}

	header := "usage"
	if m.usageReport.WindowDays > 0 {
		header += fmt.Sprintf(" · %dd", m.usageReport.WindowDays)
	}
	switch {
	case !m.usageAt.IsZero():
		header += " · updated " + agoString(m.usageAt.Unix())
	case m.usageBusy:
		header += " · measuring…"
	}
	if m.usageErr != "" {
		header += " · " + m.usageErr
	}
	header += "   [u] details"
	if m.width > 4 {
		header = truncateRunes(header, m.width-4)
	}
	lines := []string{"  " + styleFooter.Render(header)}

	// Four strip rows on a 15-row terminal would leave no card viewport at all.
	if m.height > 0 && m.height < 18 {
		return lines
	}
	if len(m.usageReport.Agents) == 0 {
		if m.usageBusy {
			lines = append(lines, "  "+styleDim.Render("measuring each CLI…"))
		}
		return lines
	}

	for _, a := range m.usageReport.Agents {
		avail := 60
		if m.width > 0 {
			avail = m.width - 2 - usageNameW - usagePlanW - 4
			if avail < 16 {
				avail = 16
			}
		}
		name := padRight(truncateRunes(a.Label(), usageNameW), usageNameW)
		plan := padRight(truncateRunes(a.PlanLabel(), usagePlanW), usagePlanW)
		head := truncateRunes(a.Headline(), avail)
		lines = append(lines, "  "+styleAgent.Render(name)+"  "+styleValue.Render(plan)+"  "+head)
	}
	return lines
}

// viewUsage is the detail screen behind `u`: per-CLI account, plan, billing
// model, tokens and cost, plus the caveats that make the numbers honest.
func (m *model) viewUsage() string {
	contentW := m.modalContentWidth()

	var b strings.Builder
	b.WriteString(styleHelpTitle.Render("usage & accounts"))
	b.WriteString("\n")
	sub := "no measurement yet"
	if m.usageReport.WindowDays > 0 {
		sub = fmt.Sprintf("last %d days", m.usageReport.WindowDays)
	}
	if !m.usageAt.IsZero() {
		sub += " · updated " + agoString(m.usageAt.Unix()) + " ago"
	} else if m.usageBusy {
		sub += " · measuring…"
	}
	b.WriteString(styleDim.Render(sub))
	b.WriteString("\n")
	b.WriteString(styleDim.Render("local data only · no credentials read · no provider API called"))
	b.WriteString("\n")

	if len(m.usageReport.Agents) == 0 {
		b.WriteString("\n")
		b.WriteString(styleDim.Render("collecting account and usage data…"))
		b.WriteString("\n")
	} else {
		for _, a := range m.usageReport.Agents {
			b.WriteString("\n")
			b.WriteString(usageBlock(a, contentW))
		}
	}
	b.WriteString("\n")
	b.WriteString(styleDim.Render("any key closes · usage refreshes on its own timer"))
	return m.centerInModal(b.String())
}

// usageBlock renders one agent's detail. Values are wrapped rather than
// clipped so a long model list or note stays readable.
func usageBlock(a usage.Agent, width int) string {
	var b strings.Builder
	b.WriteString(styleValueBold.Render(a.Label()))
	b.WriteString(styleDim.Render("  ·  " + a.PlanLabel()))
	b.WriteString("\n")

	row := func(label, value string) {
		label = padRight(label, 12)
		lines := wrapPlain(value, width-16)
		if len(lines) == 0 {
			lines = []string{""}
		}
		b.WriteString("  " + styleLabel.Render(label) + " " + lines[0] + "\n")
		for _, cont := range lines[1:] {
			b.WriteString("  " + strings.Repeat(" ", 12) + " " + cont + "\n")
		}
	}

	if a.Account != "" {
		row("account", a.Account)
	} else {
		row("account", "(none reported)")
	}
	if a.Route != "" {
		row("route", a.Route)
	}
	row("billing", a.Billing.String())
	if a.Err != "" {
		row("error", a.Err)
	}

	if a.UsageKnown {
		row("tokens", fmt.Sprintf("%s in · %s out · %s cache read · %s cache write",
			usage.HumanTokens(a.Tokens.Input), usage.HumanTokens(a.Tokens.Output),
			usage.HumanTokens(a.Tokens.CacheRead), usage.HumanTokens(a.Tokens.CacheWrite)))
		if a.Tokens.Reasoning > 0 {
			row("reasoning", usage.HumanTokens(a.Tokens.Reasoning)+" (part of output)")
		}
		if a.CacheHitKnown {
			row("cache hit", fmt.Sprintf("%.1f%%", a.CacheHitPct))
		}
		if a.CostKnown {
			row("cost", usage.HumanCost(a.CostUSD)+"  (provider-reported)")
		} else if a.Billing == usage.BillingAPIKey {
			row("cost", "not quoted by the provider")
		}
	} else {
		row("tokens", "not exposed by this CLI")
	}
	if a.Workspaces > 0 {
		row("workspaces", fmt.Sprintf("%d", a.Workspaces))
	}
	if len(a.Models) > 0 {
		parts := make([]string, 0, len(a.Models))
		for _, mr := range a.Models {
			p := mr.Name + " " + usage.HumanTokens(mr.Tokens.Total())
			if mr.CostKnown {
				p += " " + usage.HumanCost(mr.CostUSD)
			}
			parts = append(parts, p)
		}
		row("models", strings.Join(parts, " · "))
	}
	for _, note := range a.Notes {
		for _, line := range wrapPlain("· "+note, width-2) {
			b.WriteString("  " + styleDim.Render(line) + "\n")
		}
	}
	return b.String()
}

// centerInModal wraps content in the neon-pink modal frame and centers
// the whole thing on the available terminal viewport. Falls back to a
// left-aligned modal if we don't have a height yet (pre-WindowSizeMsg
// edge case).
func (m *model) centerInModal(content string) string {
	framed := styleModal.Render(content)
	if m.height <= 0 || m.width <= 0 {
		return framed
	}
	return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, framed)
}
