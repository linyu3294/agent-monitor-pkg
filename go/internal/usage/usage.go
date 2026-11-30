// Package usage summarises how much each agent CLI has consumed and which
// account or plan is paying for it.
//
// The three CLIs bill in three different ways, so one shared "cost" column
// would be a lie. Codewhale runs on a bring-your-own provider key and its own
// metrics report real money. Claude Code and Cursor are flat-rate
// subscriptions, where the honest signal is token volume and plan tier — a
// dollar figure there would describe a bill the user never receives.
//
// Everything here is read from local state only: the CLIs' own status
// commands and their transcript stores. No credential is read, no provider API
// is called, and nothing here can spend money. A value that cannot be known
// locally is reported as unknown rather than estimated, because a plausible
// guess about somebody's bill is worse than an honest blank.
package usage

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/agent-monitor/agent-monitor/internal/session"
)

// Billing is how a CLI turns work into a bill. It decides which number on the
// card matters: dollars for a per-token API, token volume for a flat rate.
type Billing int

const (
	// BillingUnknown means the CLI's own status did not say. Report it as
	// unknown rather than assuming the most common case.
	BillingUnknown Billing = iota
	// BillingSubscription is a flat rate or seat: the bill does not move with
	// token count, so volume is the signal and money is not.
	BillingSubscription
	// BillingAPIKey is pay-per-token: the provider-reported dollars are real.
	BillingAPIKey
	// BillingFree is a free tier with no per-token bill.
	BillingFree
)

func (b Billing) String() string {
	switch b {
	case BillingSubscription:
		return "flat-rate subscription"
	case BillingAPIKey:
		return "per-token API"
	case BillingFree:
		return "free tier"
	}
	return "unknown billing"
}

// Short is the one-word form used in the compact strip.
func (b Billing) Short() string {
	switch b {
	case BillingSubscription:
		return "flat rate"
	case BillingAPIKey:
		return "per token"
	case BillingFree:
		return "free"
	}
	return "unknown"
}

// Tokens is a token breakdown.
//
// Reasoning is deliberately NOT part of Total: both providers report it as a
// subset of output, so adding it would count those tokens twice.
type Tokens struct {
	Input      int64
	Output     int64
	CacheRead  int64
	CacheWrite int64
	Reasoning  int64
}

// Add accumulates o into t.
func (t *Tokens) Add(o Tokens) {
	t.Input += o.Input
	t.Output += o.Output
	t.CacheRead += o.CacheRead
	t.CacheWrite += o.CacheWrite
	t.Reasoning += o.Reasoning
}

// Total is the token count that was actually billed or context-limited,
// excluding reasoning (a subset of output) to avoid double counting.
func (t Tokens) Total() int64 {
	return t.Input + t.Output + t.CacheRead + t.CacheWrite
}

// ModelRow is one model's share of an agent's usage.
type ModelRow struct {
	Name      string
	Tokens    Tokens
	CostUSD   float64
	CostKnown bool
}

// Agent is one CLI's usage and account state for the window.
type Agent struct {
	Source  session.Source
	Account string // email or account id, "" when the CLI did not say
	Plan    string // "pro", "Pro+", or the provider name for a BYO key
	Billing Billing
	// Route names where the credentials come from — "claude.ai", "deepseek
	// (store)", etc. It answers "which account is this actually spending?".
	Route string

	Tokens Tokens
	// CostUSD is set only when the provider itself reported a price. A zero
	// with CostKnown=false is unknown, not free.
	CostUSD   float64
	CostKnown bool

	CacheHitPct   float64
	CacheHitKnown bool

	// UsageKnown is true when this CLI or its store could report tokens at
	// all. Cursor cannot, so its row says so instead of showing a zero that
	// would read as "spent nothing".
	UsageKnown bool

	Models     []ModelRow
	Workspaces int

	// Notes are the caveats that make the numbers readable: what was not
	// measurable, and why. They are shown verbatim, so they must be true.
	Notes []string
	// Err is set when this agent could not be measured at all.
	Err string
}

// Label is the short CLI name, matching the card badge.
func (a Agent) Label() string {
	switch a.Source {
	case session.SourceCodewhale:
		return "codewhale"
	case session.SourceClaude:
		return "claude"
	}
	return "cursor"
}

// PlanLabel is the plan plus its billing model, for the strip's middle column:
// "pro · flat rate", "deepseek · per token".
func (a Agent) PlanLabel() string {
	plan := a.Plan
	if plan == "" {
		plan = "unknown plan"
	}
	if a.Billing == BillingUnknown {
		return plan
	}
	return plan + " · " + a.Billing.Short()
}

// Headline is the single most informative number for this agent, chosen by how
// it bills:
//
//   - per-token: dollars and total tokens, because that is the bill.
//   - flat rate: output and cache-read tokens, because the bill does not move
//     and context volume is what strains the plan.
//   - not measured: say so, rather than print a zero.
func (a Agent) Headline() string {
	if a.Err != "" {
		return "unavailable"
	}
	if !a.UsageKnown {
		return "usage not exposed by CLI"
	}
	switch a.Billing {
	case BillingAPIKey:
		if a.CostKnown {
			return HumanCost(a.CostUSD) + " · " + HumanTokens(a.Tokens.Total()) + " tok"
		}
		return HumanTokens(a.Tokens.Total()) + " tok"
	case BillingSubscription, BillingFree:
		return HumanTokens(a.Tokens.Output) + " out · " + HumanTokens(a.Tokens.CacheRead) + " cache"
	}
	return HumanTokens(a.Tokens.Total()) + " tok"
}

// Report is one gather pass across all three CLIs.
type Report struct {
	Agents     []Agent
	WindowDays int
	At         time.Time
}

// Agent returns the row for src, if this report has one.
func (r Report) Agent(src session.Source) (Agent, bool) {
	for _, a := range r.Agents {
		if a.Source == src {
			return a, true
		}
	}
	return Agent{}, false
}

// Options controls one gather pass.
type Options struct {
	// ClaudeDir is the Claude Code transcript store. Empty means the scanner
	// default (~/.claude/projects).
	ClaudeDir string
	// Days is the usage window. Zero means 7.
	Days int
	// Timeout bounds each external command. Zero means 20s.
	Timeout time.Duration
	// Bins override binary discovery. Tests set these; the dashboard leaves
	// them empty so the real CLIs on PATH are used.
	Bins map[session.Source]string
}

func (o Options) days() int {
	if o.Days <= 0 {
		return 7
	}
	return o.Days
}

func (o Options) timeout() time.Duration {
	if o.Timeout <= 0 {
		return 20 * time.Second
	}
	return o.Timeout
}

// Gatherer gathers usage and remembers per-file work between calls.
//
// The Claude transcript store is re-scanned on every pass, so its per-file
// parse is cached by (size, mtime): on a quiet machine a gather re-reads
// nothing, and a live session re-reads only the one file that grew. Without
// that cache a 60-second refresh would re-parse the entire history every
// minute, which is exactly the kind of blocking I/O this dashboard forbids.
//
// A Gatherer is not safe for concurrent use. The dashboard calls it from one
// goroutine at a time and drops a tick while a gather is still running.
type Gatherer struct {
	opts        Options
	claudeCache map[string]claudeFile
}

// New returns a Gatherer with an empty cache. The first gather is the
// expensive one; later passes reuse it.
func New(opts Options) *Gatherer {
	return &Gatherer{opts: opts, claudeCache: map[string]claudeFile{}}
}

// Gather reads all three CLIs concurrently and returns one report.
//
// Concurrency is safe here because the three gathers share no state: each
// writes only its own slot. It matters for latency, since Codewhale's metrics
// pass alone takes seconds.
//
// Gather never returns a partial-as-complete result: an agent that could not be
// measured keeps its row with Err set, so the strip shows "unavailable"
// instead of quietly omitting a CLI the user is paying for.
func (g *Gatherer) Gather(ctx context.Context) Report {
	rep := Report{
		WindowDays: g.opts.days(),
		At:         time.Now(),
		Agents:     make([]Agent, 3),
	}
	var wg sync.WaitGroup
	wg.Add(3)
	go func() { defer wg.Done(); rep.Agents[0] = g.gatherCursor(ctx) }()
	go func() { defer wg.Done(); rep.Agents[1] = g.gatherClaude(ctx) }()
	go func() { defer wg.Done(); rep.Agents[2] = g.gatherCodewhale(ctx) }()
	wg.Wait()

	// Stable display order: cursor, claude, codewhale — the same cycle order
	// the new-worktree modal uses.
	sort.SliceStable(rep.Agents, func(i, j int) bool {
		return sourceRank(rep.Agents[i].Source) < sourceRank(rep.Agents[j].Source)
	})
	return rep
}

// Gather is the one-shot form for callers that measure once (agent-monitor
// --usage). The dashboard uses a Gatherer so its cache survives between ticks.
func Gather(ctx context.Context, opts Options) Report {
	return New(opts).Gather(ctx)
}

func sourceRank(s session.Source) int {
	switch s {
	case session.SourceCursor:
		return 0
	case session.SourceClaude:
		return 1
	case session.SourceCodewhale:
		return 2
	}
	return 3
}

// HumanTokens renders a token count compactly: 221.6M, 455.5K, 1.2B.
func HumanTokens(n int64) string {
	switch {
	case n >= 1_000_000_000:
		return fmt.Sprintf("%.1fB", float64(n)/1e9)
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%.1fK", float64(n)/1e3)
	}
	return fmt.Sprintf("%d", n)
}

// HumanCost renders a provider-reported dollar amount. Small amounts keep
// enough precision to be useful; a "free" agent never reaches here.
func HumanCost(usd float64) string {
	switch {
	case usd >= 100:
		return fmt.Sprintf("$%.0f", usd)
	case usd >= 1:
		return fmt.Sprintf("$%.2f", usd)
	}
	return fmt.Sprintf("$%.3f", usd)
}

// shortModel trims the opaque hash Codewhale appends to model ids
// ("deepseek/deepseek-flash @ 812b1f…" → "deepseek/deepseek-flash").
func shortModel(name string) string {
	if i := strings.LastIndex(name, " @ "); i > 0 {
		return name[:i]
	}
	return name
}
