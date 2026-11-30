// Codewhale usage.
//
// Codewhale is the only one of the three whose spend is measured in real money
// rather than a seat: it runs on a bring-your-own provider key, and its own
// `metrics` command reports what that key consumed, including a price when the
// provider quoted one. So the number that matters here is dollars, not tokens.
//
// Both inputs are local: `codewhale metrics --json` reads Codewhale's persisted
// receipts, and `codewhale auth list` prints which provider key is in use
// without revealing it. Neither calls a provider API.
package usage

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/agent-monitor/agent-monitor/internal/session"
)

// gatherCodewhale fills one row from Codewhale's own metrics and auth state.
func (g *Gatherer) gatherCodewhale(ctx context.Context) Agent {
	a := Agent{
		Source:  session.SourceCodewhale,
		Billing: BillingAPIKey,
	}
	bin := g.opts.bin(session.SourceCodewhale, "codewhale")
	if bin == "" {
		a.Err = "codewhale not installed"
		return a
	}

	// Which key pays. This is a local table read; no credential is printed.
	if out, err := g.opts.run(ctx, bin, "auth", "list"); err == nil {
		if prov, route, ok := parseAuthList(string(out)); ok {
			a.Plan = prov
			a.Route = prov + " (" + route + ")"
			a.Notes = append(a.Notes, "bring-your-own provider key, billed per token")
		}
	}

	out, err := g.opts.run(ctx, bin, "metrics", "--json", "--days", strconv.Itoa(g.opts.days()))
	if err != nil {
		a.Err = "metrics: " + err.Error()
		return a
	}
	sum, perr := parseMetrics(out)
	if perr != nil {
		a.Err = "metrics: " + perr.Error()
		return a
	}

	a.UsageKnown = true
	a.Tokens = sum.tokens
	a.CostUSD, a.CostKnown = sum.costUSD, sum.costKnown
	a.CacheHitPct, a.CacheHitKnown = sum.cacheHit, sum.cacheHitKnown
	a.Models = sum.models
	a.Workspaces = sum.workspaces

	if sum.priceUnknown > 0 {
		// A request with no quote is invisible to the dollar total. Saying so
		// keeps the number auditable instead of looking complete.
		a.Notes = append(a.Notes,
			fmt.Sprintf("%d request(s) had no price quote — not included in the $ total", sum.priceUnknown))
	}
	if !a.CostKnown {
		a.Notes = append(a.Notes, "the provider quoted no price for this window")
	}
	return a
}

// metricsSummary is the flattened result of one metrics document.
type metricsSummary struct {
	tokens        Tokens
	costUSD       float64
	costKnown     bool
	cacheHit      float64
	cacheHitKnown bool
	models        []ModelRow
	workspaces    int
	priceUnknown  int
}

// metricsDoc is the subset of `codewhale metrics --json` this package reads.
// Field names are pinned here on purpose: unlike the transcript formats, this
// output is a documented machine contract (`--json` exists to be parsed).
type metricsDoc struct {
	Stats struct {
		WorkspaceIDs []string                     `json:"workspace_ids"`
		Accounting   metricsAccounting            `json:"accounting"`
		Models       map[string]metricsAccounting `json:"models"`
	} `json:"stats"`
}

// metricsAccounting is one accounting block (overall, or per model).
//
// Price and coverage fields are pointers because `null` is meaningful: it
// distinguishes "no price known" from "$0.00 spent".
type metricsAccounting struct {
	Input        int64    `json:"input_tokens_known"`
	Output       int64    `json:"output_tokens_known"`
	CacheRead    int64    `json:"cache_read_tokens_known"`
	CacheMiss    int64    `json:"cache_miss_tokens_known"`
	CacheWrite   *int64   `json:"cache_write_tokens_known"`
	Reasoning    int64    `json:"reasoning_tokens_known"`
	USD          *float64 `json:"known_subtotal_usd"`
	PriceUnknown int      `json:"usd_price_unknown_sources"`
	CacheHit     *float64 `json:"cache_hit_percent_of_reported_subset"`
}

// parseMetrics decodes a metrics document into the summary the strip needs.
func parseMetrics(out []byte) (metricsSummary, error) {
	var doc metricsDoc
	if err := json.Unmarshal(out, &doc); err != nil {
		return metricsSummary{}, err
	}
	acc := doc.Stats.Accounting
	sum := metricsSummary{
		tokens:       tokensFromAccounting(acc),
		workspaces:   len(doc.Stats.WorkspaceIDs),
		priceUnknown: acc.PriceUnknown,
	}
	if acc.USD != nil {
		sum.costUSD, sum.costKnown = *acc.USD, true
	}
	if acc.CacheHit != nil {
		sum.cacheHit, sum.cacheHitKnown = *acc.CacheHit, true
	}
	sum.models = modelRows(doc.Stats.Models)
	return sum, nil
}

// tokensFromAccounting splits fresh input from cache-read input.
//
// Codewhale's `input_tokens_known` is the sum of fresh and cache-read tokens
// (cache_read + cache_miss == input in its own output), so using it directly
// alongside cache_read would count cached tokens twice. Fresh input is taken
// from cache_miss when present, and derived otherwise.
func tokensFromAccounting(m metricsAccounting) Tokens {
	fresh := m.CacheMiss
	if fresh == 0 {
		switch {
		case m.Input >= m.CacheRead:
			fresh = m.Input - m.CacheRead
		default:
			fresh = m.Input
		}
	}
	var cacheWrite int64
	if m.CacheWrite != nil {
		cacheWrite = *m.CacheWrite
	}
	return Tokens{
		Input:      fresh,
		Output:     m.Output,
		CacheRead:  m.CacheRead,
		CacheWrite: cacheWrite,
		Reasoning:  m.Reasoning,
	}
}

// modelRows converts the per-model map into rows, largest first, capped so the
// detail view stays readable.
func modelRows(models map[string]metricsAccounting) []ModelRow {
	rows := make([]ModelRow, 0, len(models))
	for name, acc := range models {
		t := tokensFromAccounting(acc)
		if t.Total() == 0 {
			// A route that was configured but never used shows up with
			// zero tokens; listing it would pad the view with noise.
			continue
		}
		row := ModelRow{Name: shortModel(name), Tokens: t}
		if acc.USD != nil {
			row.CostUSD, row.CostKnown = *acc.USD, true
		}
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		return rows[i].Tokens.Total() > rows[j].Tokens.Total()
	})
	const maxRows = 5
	if len(rows) > maxRows {
		rows = rows[:maxRows]
	}
	return rows
}

// parseAuthList finds the provider whose credential route is configured.
//
// The output is a fixed table:
//
//	provider     config store env  route
//	deepseek      no      yes      no    store
//	anthropic     no      no       no    missing
//
// A row is "in use" when its route is not `missing`. Rows whose note contains
// "missing" are skipped regardless of column count, because that note can be a
// multi-word hint ("missing (run `codewhale auth chatgpt` …)").
func parseAuthList(out string) (provider, route string, ok bool) {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "provider") || strings.Contains(line, "missing") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		return fields[0], fields[len(fields)-1], true
	}
	return "", "", false
}
