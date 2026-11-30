package tui

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/agent-monitor/agent-monitor/internal/session"
	"github.com/agent-monitor/agent-monitor/internal/usage"
)

// usageTestModel is a terminal-sized model with a realistic usage report: one
// flat-rate agent with no usage source (Cursor), one flat-rate agent measured
// from transcripts (Claude), and one per-token agent with a real cost
// (Codewhale).
func usageTestModel() *model {
	m := New(Options{
		RefreshInterval: time.Second,
		IdleThreshold:   time.Hour,
		MaxCards:        10,
		UsageDays:       7,
	}, "test")
	m.width, m.height = 140, 40
	m.usageAt = time.Now()
	m.usageReport = usage.Report{
		WindowDays: 7,
		At:         time.Now(),
		Agents: []usage.Agent{
			{
				Source:     session.SourceCursor,
				Account:    "me@example.com",
				Plan:       "Pro+",
				Billing:    usage.BillingSubscription,
				UsageKnown: false,
				Notes:      []string{"token usage is not exposed by the Cursor CLI"},
			},
			{
				Source:     session.SourceClaude,
				Account:    "me@example.com",
				Plan:       "pro",
				Route:      "claude.ai",
				Billing:    usage.BillingSubscription,
				UsageKnown: true,
				Tokens:     usage.Tokens{Input: 1000, Output: 682400, CacheRead: 78_700_000},
			},
			{
				Source:        session.SourceCodewhale,
				Plan:          "deepseek",
				Route:         "deepseek (store)",
				Billing:       usage.BillingAPIKey,
				UsageKnown:    true,
				CostKnown:     true,
				CostUSD:       2.0,
				CacheHitKnown: true,
				CacheHitPct:   98.2,
				Tokens:        usage.Tokens{Input: 4_100_000, Output: 528_500, CacheRead: 227_000_000},
				Models: []usage.ModelRow{{
					Name:      "deepseek/deepseek-flash",
					Tokens:    usage.Tokens{Input: 4_000_000},
					CostKnown: true,
					CostUSD:   2.0,
				}},
			},
		},
	}
	return m
}

func TestUsageStripShowsEveryAgent(t *testing.T) {
	m := usageTestModel()
	strip := m.usageStrip()
	if len(strip) != 4 { // header + one row per CLI
		t.Fatalf("strip lines = %d, want 4:\n%s", len(strip), strings.Join(strip, "\n"))
	}
	joined := strings.Join(strip, "\n")
	for _, want := range []string{
		"usage", "7d", "cursor", "claude", "codewhale",
		"flat rate", "$2.00", "not exposed",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("strip missing %q:\n%s", want, joined)
		}
	}
}

// A short terminal must keep the header (so the feature is discoverable) and
// drop the rows (so the cards still render).
func TestUsageStripCollapsesOnShortTerminal(t *testing.T) {
	m := usageTestModel()
	m.height = 15
	if got := len(m.usageStrip()); got != 1 {
		t.Fatalf("short terminal kept %d strip lines, want only the header", got)
	}
}

func TestUsageModalRendersNumbersAndDisclaimers(t *testing.T) {
	m := usageTestModel()
	m.state = stateUsage
	out := m.View()

	for _, want := range []string{
		"usage & accounts",
		"local data only",   // the read-only promise
		"682.4K",            // Claude output tokens
		"provider-reported", // Codewhale's real cost
		"98.2%",             // cache hit
		"flat-rate subscription",
		"per-token API",
		"not exposed by this CLI",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("usage modal missing %q", want)
		}
	}
}

// `u` must open the modal and any key must close it; there is no pane to focus
// any more, so Enter must do nothing rather than signal a dead pane.
func TestUsageKeyOpensAndCloses(t *testing.T) {
	m := usageTestModel()
	m.state = stateList

	next, _ := m.handleKey(runeKey('u'))
	if next.(*model).state != stateUsage {
		t.Fatal("u did not open the usage modal")
	}
	next, _ = next.(*model).handleKey(runeKey('x'))
	if next.(*model).state != stateList {
		t.Fatal("a key did not close the usage modal")
	}
}

// runeKey builds the key message a rune press produces.
func runeKey(r rune) tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}}
}
