package usage

import (
	"testing"

	"github.com/agent-monitor/agent-monitor/internal/session"
)

// metricsFixture is a trimmed capture of real `codewhale metrics --json` output.
// The numbers are the ones the CLI actually printed; the shape is the contract.
const metricsFixture = `{
  "stats": {
    "since": "2026-11-23T01:28:25Z",
    "workspace_ids": ["/Users/me/repo", "/Users/me/repo/.worktrees/a"],
    "accounting": {
      "input_tokens_known": 221375788,
      "output_tokens_known": 451648,
      "cache_read_tokens_known": 217440128,
      "cache_miss_tokens_known": 3935660,
      "cache_write_tokens_known": null,
      "reasoning_tokens_known": 204479,
      "known_subtotal_usd": 1.813474344,
      "usd_price_unknown_sources": 4,
      "cache_hit_percent_of_reported_subset": 98.22
    },
    "models": {
      "deepseek/deepseek-flash @ 812b1f7c4a8b": {
        "input_tokens_known": 200000000,
        "output_tokens_known": 400000,
        "cache_read_tokens_known": 196000000,
        "cache_miss_tokens_known": 4000000,
        "known_subtotal_usd": 1.5
      },
      "deepseek/deepseek-v4-pro @ 812b1f7c4a8b": {
        "input_tokens_known": 21375788,
        "output_tokens_known": 51648,
        "cache_read_tokens_known": 21440128,
        "cache_miss_tokens_known": 35660,
        "known_subtotal_usd": 0.31
      }
    }
  }
}`

func TestParseMetrics(t *testing.T) {
	sum, err := parseMetrics([]byte(metricsFixture))
	if err != nil {
		t.Fatalf("parseMetrics: %v", err)
	}

	// Fresh input is cache_miss, NOT input_tokens_known, which already
	// includes the cache-read tokens.
	if sum.tokens.Input != 3935660 {
		t.Errorf("Input = %d, want 3935660 (cache_miss, not total input)", sum.tokens.Input)
	}
	if sum.tokens.CacheRead != 217440128 {
		t.Errorf("CacheRead = %d, want 217440128", sum.tokens.CacheRead)
	}
	if sum.tokens.Output != 451648 {
		t.Errorf("Output = %d, want 451648", sum.tokens.Output)
	}
	// Total excludes reasoning (a subset of output) to avoid double counting.
	wantTotal := int64(3935660 + 217440128 + 451648)
	if got := sum.tokens.Total(); got != wantTotal {
		t.Errorf("Total = %d, want %d", got, wantTotal)
	}
	if !sum.costKnown || sum.costUSD != 1.813474344 {
		t.Errorf("cost = %v (known=%v), want 1.813474344 (known)", sum.costUSD, sum.costKnown)
	}
	if !sum.cacheHitKnown || sum.cacheHit != 98.22 {
		t.Errorf("cacheHit = %v, want 98.22", sum.cacheHit)
	}
	if sum.workspaces != 2 {
		t.Errorf("workspaces = %d, want 2", sum.workspaces)
	}
	if len(sum.models) != 2 {
		t.Fatalf("models = %d, want 2", len(sum.models))
	}
	// Largest first, and the opaque hash stripped.
	if sum.models[0].Name != "deepseek/deepseek-flash" {
		t.Errorf("models[0] = %q, want the hash stripped", sum.models[0].Name)
	}
	if !sum.models[0].CostKnown {
		t.Errorf("models[0] cost should be known")
	}
}

func TestParseMetricsNullPriceIsUnknown(t *testing.T) {
	const doc = `{"stats":{"accounting":{"input_tokens_known":10,"output_tokens_known":5,"known_subtotal_usd":null}}}`
	sum, err := parseMetrics([]byte(doc))
	if err != nil {
		t.Fatalf("parseMetrics: %v", err)
	}
	if sum.costKnown {
		t.Errorf("a null price must be unknown, not $0")
	}
	if sum.tokens.Input != 10 {
		t.Errorf("Input = %d, want 10", sum.tokens.Input)
	}
}

func TestTokensFromAccountingDerivesFreshInput(t *testing.T) {
	cases := []struct {
		name string
		in   metricsAccounting
		want int64
	}{
		{
			name: "cache_miss present wins",
			in:   metricsAccounting{Input: 100, CacheRead: 90, CacheMiss: 10},
			want: 10,
		},
		{
			name: "no cache_miss, derive by subtraction",
			in:   metricsAccounting{Input: 100, CacheRead: 90},
			want: 10,
		},
		{
			name: "no cache at all",
			in:   metricsAccounting{Input: 100},
			want: 100,
		},
		{
			name: "cache_read exceeds input (malformed) keeps input",
			in:   metricsAccounting{Input: 10, CacheRead: 90},
			want: 10,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := tokensFromAccounting(c.in).Input; got != c.want {
				t.Errorf("fresh input = %d, want %d", got, c.want)
			}
		})
	}
}

// authListFixture is real `codewhale auth list` output: one configured
// provider, everything else missing.
const authListFixture = `provider     config store env  route
deepseek      no      yes      no    store
nvidia-nim    no      no       no    missing
openai-codex  no      no       no    missing (run ` + "`codewhale auth chatgpt`" + ` to register an official grant)
anthropic     no      no       no    missing
`

func TestParseAuthList(t *testing.T) {
	prov, route, ok := parseAuthList(authListFixture)
	if !ok {
		t.Fatal("no provider found")
	}
	if prov != "deepseek" || route != "store" {
		t.Errorf("got %q/%q, want deepseek/store", prov, route)
	}
}

func TestParseAuthListAllMissing(t *testing.T) {
	const all = "provider     config store env  route\nanthropic     no      no       no    missing\n"
	if _, _, ok := parseAuthList(all); ok {
		t.Error("a store with no configured provider must report none")
	}
}

func TestHumanTokens(t *testing.T) {
	cases := []struct {
		in   int64
		want string
	}{
		{999, "999"},
		{1500, "1.5K"},
		{221_375_788, "221.4M"},
		{2_500_000_000, "2.5B"},
	}
	for _, c := range cases {
		if got := HumanTokens(c.in); got != c.want {
			t.Errorf("HumanTokens(%d) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestReportAgentLookup(t *testing.T) {
	rep := Report{Agents: []Agent{{Source: session.SourceClaude, Plan: "pro"}}}
	got, ok := rep.Agent(session.SourceClaude)
	if !ok || got.Plan != "pro" {
		t.Fatal("Agent lookup failed")
	}
	if _, ok := rep.Agent(session.SourceCursor); ok {
		t.Error("a missing source must report not-found")
	}
}
