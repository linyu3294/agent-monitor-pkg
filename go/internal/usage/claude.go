// Claude Code usage.
//
// Claude Code exposes no usage command, but it does expose two local facts:
//
//  1. `claude auth status` prints the account and plan as JSON — email,
//     planTier, authMethod — which is what distinguishes a flat-rate
//     subscription from a pay-per-token API key.
//  2. Every assistant record in a transcript carries `message.usage` with the
//     exact token counts the API reported.
//
// So the account comes from the CLI and the volume comes from the transcripts.
// Nothing is estimated: a record without a usage block contributes nothing,
// and the window is filtered on each record's own `timestamp` rather than on
// file mtime, so a long session that spans the boundary is counted correctly.
package usage

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/agent-monitor/agent-monitor/internal/session"
)

// defaultClaudeDir resolves the Claude Code transcript store the same way the
// scanner does, so the two never disagree about which files exist.
func defaultClaudeDir() string {
	if dir := os.Getenv("AM_CLAUDE_DIR"); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".claude", "projects")
}

// gatherClaude fills one row from the CLI's account state and its transcripts.
func (g *Gatherer) gatherClaude(ctx context.Context) Agent {
	a := Agent{Source: session.SourceClaude, Billing: BillingUnknown}

	// Account and plan. A missing binary is not an error: the transcripts
	// still give an honest token count without it.
	if bin := g.opts.bin(session.SourceClaude, "claude"); bin != "" {
		if out, err := g.opts.run(ctx, bin, "auth", "status"); err == nil {
			applyClaudeAuth(&a, out)
		} else {
			a.Notes = append(a.Notes, "claude auth status failed: "+err.Error())
		}
	} else {
		a.Notes = append(a.Notes, "claude not installed — account unknown")
	}

	dir := g.opts.ClaudeDir
	if dir == "" {
		dir = defaultClaudeDir()
	}
	tokens, err := g.sumClaudeUsage(dir, g.opts.days())
	if err != nil {
		a.Err = "transcripts: " + err.Error()
		return a
	}
	a.UsageKnown = true
	a.Tokens = tokens
	if tokens.Total() == 0 {
		a.Notes = append(a.Notes,
			"No usage records in the last "+strconv.Itoa(g.opts.days())+" days.")
	}
	if a.Billing == BillingSubscription {
		// The single most important caveat for a flat-rate plan: volume is
		// the signal, money is not, and the provider is not the one billing
		// per token here.
		a.Notes = append(a.Notes, "flat rate — token volume is the signal, not a dollar bill")
	}
	return a
}

// claudeAuthStatus is the JSON `claude auth status` prints.
type claudeAuthStatus struct {
	LoggedIn         bool   `json:"loggedIn"`
	AuthMethod       string `json:"authMethod"`
	Email            string `json:"email"`
	PlanTier         string `json:"planTier"`
	SubscriptionType string `json:"subscriptionType"`
	APIProvider      string `json:"apiProvider"`
	LoginExpiresAt   string `json:"loginExpiresAt"`
}

// applyClaudeAuth copies account and plan fields onto a and infers billing.
func applyClaudeAuth(a *Agent, out []byte) {
	var st claudeAuthStatus
	if err := json.Unmarshal(out, &st); err != nil {
		a.Notes = append(a.Notes, "claude auth status was not JSON")
		return
	}
	if !st.LoggedIn {
		a.Notes = append(a.Notes, "not logged in")
		return
	}
	a.Account = st.Email
	a.Plan = st.PlanTier
	if a.Plan == "" {
		a.Plan = st.SubscriptionType
	}
	a.Route = st.AuthMethod
	a.Billing = claudeBilling(st)
	if st.LoginExpiresAt != "" {
		if exp, err := time.Parse(time.RFC3339, st.LoginExpiresAt); err == nil {
			if days := int(time.Until(exp).Hours() / 24); days >= 0 && days <= 14 {
				a.Notes = append(a.Notes, "login expires in "+strconv.Itoa(days)+" days")
			}
		}
	}
}

// claudeBilling maps the CLI's own account state onto a billing model.
//
// A subscription tier is decisive: someone on pro/max is not paying per token
// even if an API provider is also configured. Otherwise the auth method says
// whether this is a stored subscription login or a raw API key.
func claudeBilling(st claudeAuthStatus) Billing {
	switch strings.ToLower(strings.TrimSpace(st.PlanTier)) {
	case "pro", "max", "team", "enterprise":
		return BillingSubscription
	}
	m := strings.ToLower(st.AuthMethod)
	switch {
	case strings.Contains(m, "claude.ai"), m == "oauth":
		return BillingSubscription
	case strings.Contains(m, "apikey"), strings.Contains(m, "api-key"),
		strings.Contains(m, "console"), m == "api":
		return BillingAPIKey
	}
	switch strings.ToLower(st.APIProvider) {
	case "bedrock", "vertex":
		return BillingAPIKey
	}
	return BillingUnknown
}

// claudeUsageRecord is the subset of a transcript line this package reads.
type claudeUsageRecord struct {
	Timestamp string `json:"timestamp"`
	Message   struct {
		Usage *struct {
			InputTokens        int64 `json:"input_tokens"`
			OutputTokens       int64 `json:"output_tokens"`
			CacheRead          int64 `json:"cache_read_input_tokens"`
			CacheCreation      int64 `json:"cache_creation_input_tokens"`
			OutputTokensDetail struct {
				Thinking int64 `json:"thinking_tokens"`
			} `json:"output_tokens_details"`
		} `json:"usage"`
	} `json:"message"`
}

// claudeFile is the cached parse of one transcript, bucketed by local date so
// a shifting window costs a map walk rather than a re-read.
type claudeFile struct {
	size  int64
	mtime int64
	daily map[string]Tokens
}

// sumClaudeUsage totals token usage across every transcript in dir for the last
// days days. The per-file parse is cached by (size, mtime).
func (g *Gatherer) sumClaudeUsage(dir string, days int) (Tokens, error) {
	if dir == "" {
		return Tokens{}, nil
	}
	projects, err := os.ReadDir(dir)
	if err != nil {
		// A missing store means Claude Code is not installed or never ran.
		if os.IsNotExist(err) {
			return Tokens{}, nil
		}
		return Tokens{}, err
	}

	cutoff := time.Now().AddDate(0, 0, -days).Format("2006-01-02")
	touched := make(map[string]bool, len(g.claudeCache))

	var total Tokens
	for _, pe := range projects {
		if !pe.IsDir() {
			continue
		}
		projDir := filepath.Join(dir, pe.Name())
		entries, err := os.ReadDir(projDir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
				continue
			}
			path := filepath.Join(projDir, e.Name())
			info, err := e.Info()
			if err != nil {
				continue
			}
			touched[path] = true
			entry, ok := g.claudeCache[path]
			if !ok || entry.size != info.Size() || entry.mtime != info.ModTime().UnixNano() {
				entry = claudeFile{
					size:  info.Size(),
					mtime: info.ModTime().UnixNano(),
					daily: parseClaudeFile(path),
				}
				g.claudeCache[path] = entry
			}
			for date, t := range entry.daily {
				if date >= cutoff {
					total.Add(t)
				}
			}
		}
	}

	// Drop cached parses for files that no longer exist, so a long-lived
	// dashboard does not hold a growing map of dead paths.
	for path := range g.claudeCache {
		if !touched[path] {
			delete(g.claudeCache, path)
		}
	}
	return total, nil
}

// parseClaudeFile reads one transcript and buckets its usage by local date.
//
// Only lines that mention "usage" are unmarshalled — the majority of a
// transcript is prompts, tool payloads and bookkeeping, and parsing all of it
// would make the first gather needlessly slow.
func parseClaudeFile(path string) map[string]Tokens {
	daily := map[string]Tokens{}
	f, err := os.Open(path)
	if err != nil {
		return daily
	}
	defer f.Close()

	scn := bufio.NewScanner(f)
	scn.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scn.Scan() {
		line := scn.Bytes()
		if !bytes.Contains(line, []byte(`"usage"`)) {
			continue
		}
		var rec claudeUsageRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			continue
		}
		u := rec.Message.Usage
		if u == nil {
			continue
		}
		date := claudeRecordDate(rec.Timestamp)
		cur := daily[date]
		cur.Add(Tokens{
			Input:      u.InputTokens,
			Output:     u.OutputTokens,
			CacheRead:  u.CacheRead,
			CacheWrite: u.CacheCreation,
			Reasoning:  u.OutputTokensDetail.Thinking,
		})
		daily[date] = cur
	}
	return daily
}

// claudeRecordDate returns the local calendar date of a record, or "" when the
// timestamp is missing. Records without a date are bucketed under "" and
// therefore fall outside every window; they are rare enough that dropping them
// beats inventing a date for them.
func claudeRecordDate(ts string) string {
	if ts == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return ""
	}
	return t.Local().Format("2006-01-02")
}
