package usage

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// claudeAuthFixture is real `claude auth status` output.
const claudeAuthFixture = `{
  "loggedIn": true,
  "authMethod": "claude.ai",
  "apiProvider": "firstParty",
  "email": "me@example.com",
  "planTier": "pro",
  "subscriptionType": "pro",
  "loginExpiresAt": "2099-12-27T05:13:13.233Z"
}`

func TestApplyClaudeAuthSubscription(t *testing.T) {
	a := Agent{}
	applyClaudeAuth(&a, []byte(claudeAuthFixture))
	if a.Account != "me@example.com" {
		t.Errorf("Account = %q", a.Account)
	}
	if a.Plan != "pro" {
		t.Errorf("Plan = %q, want pro", a.Plan)
	}
	if a.Billing != BillingSubscription {
		t.Errorf("Billing = %v, want subscription", a.Billing)
	}
	if a.Route != "claude.ai" {
		t.Errorf("Route = %q, want claude.ai", a.Route)
	}
}

func TestApplyClaudeAuthNotLoggedIn(t *testing.T) {
	a := Agent{}
	applyClaudeAuth(&a, []byte(`{"loggedIn":false}`))
	if a.Account != "" || a.Plan != "" {
		t.Errorf("a logged-out account must not report an identity: %+v", a)
	}
}

func TestClaudeBilling(t *testing.T) {
	cases := []struct {
		name string
		st   claudeAuthStatus
		want Billing
	}{
		{"pro plan wins over method", claudeAuthStatus{PlanTier: "pro", AuthMethod: "apiKey"}, BillingSubscription},
		{"max plan", claudeAuthStatus{PlanTier: "max"}, BillingSubscription},
		{"claude.ai login", claudeAuthStatus{AuthMethod: "claude.ai"}, BillingSubscription},
		{"raw api key", claudeAuthStatus{AuthMethod: "apiKey"}, BillingAPIKey},
		{"console key", claudeAuthStatus{AuthMethod: "console"}, BillingAPIKey},
		{"bedrock", claudeAuthStatus{APIProvider: "bedrock"}, BillingAPIKey},
		{"nothing said", claudeAuthStatus{}, BillingUnknown},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := claudeBilling(c.st); got != c.want {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

// TestSumClaudeUsageWindowsOnRecordTimestamp proves the window is filtered on
// each record's own timestamp, not on the file's mtime: one file holds a recent
// turn and a month-old one, and only the recent one may count.
func TestSumClaudeUsageWindowsOnRecordTimestamp(t *testing.T) {
	dir := t.TempDir()
	proj := filepath.Join(dir, "-Users-me-repo")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	recent := time.Now().AddDate(0, 0, -1).UTC().Format(time.RFC3339)
	old := time.Now().AddDate(0, 0, -40).UTC().Format(time.RFC3339)

	rec := func(ts string, in, out, cr, cw int) string {
		return `{"type":"assistant","timestamp":"` + ts + `","message":{"usage":{"input_tokens":` +
			strconv.Itoa(in) + `,"output_tokens":` + strconv.Itoa(out) +
			`,"cache_read_input_tokens":` + strconv.Itoa(cr) +
			`,"cache_creation_input_tokens":` + strconv.Itoa(cw) + `}}}`
	}
	body := rec(recent, 10, 100, 1000, 200) + "\n" +
		`{"type":"user","message":{"content":"hi"}}` + "\n" +
		rec(old, 999, 999, 999, 999) + "\n"

	path := filepath.Join(proj, "s1.jsonl")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	g := New(Options{ClaudeDir: dir, Days: 7})
	got, err := g.sumClaudeUsage(dir, 7)
	if err != nil {
		t.Fatalf("sumClaudeUsage: %v", err)
	}
	want := Tokens{Input: 10, Output: 100, CacheRead: 1000, CacheWrite: 200}
	if got != want {
		t.Errorf("got %+v, want %+v (the 40-day-old record must be excluded)", got, want)
	}

	// A second call must reuse the cache and produce the same answer.
	again, err := g.sumClaudeUsage(dir, 7)
	if err != nil {
		t.Fatalf("second sumClaudeUsage: %v", err)
	}
	if again != want {
		t.Errorf("cached pass = %+v, want %+v", again, want)
	}
}

func TestSumClaudeUsageMissingStoreIsNotAnError(t *testing.T) {
	g := New(Options{ClaudeDir: filepath.Join(t.TempDir(), "nope")})
	got, err := g.sumClaudeUsage(filepath.Join(t.TempDir(), "nope"), 7)
	if err != nil {
		t.Fatalf("a missing store must not be an error: %v", err)
	}
	if got.Total() != 0 {
		t.Errorf("got %+v, want zero", got)
	}
}

func TestParseCursorAbout(t *testing.T) {
	const about = `About Cursor CLI

CLI Version         2026.11.22-e9042b2
Latest              2026.11.22-e9042b2 (up to date)
Model               Claude Opus 5.5 300K Medium
Subscription Tier   Pro+
OS                  darwin (arm64)
Terminal            iterm2
Shell               bash
User Email          me@example.com
`
	tier, email, model := parseCursorAbout(about)
	if tier != "Pro+" {
		t.Errorf("tier = %q, want Pro+", tier)
	}
	if email != "me@example.com" {
		t.Errorf("email = %q", email)
	}
	if model != "Claude Opus 5.5 300K Medium" {
		t.Errorf("model = %q", model)
	}
}

func TestParseCursorStatusEmail(t *testing.T) {
	got := parseCursorStatusEmail("✓ Logged in as me@example.com\n")
	if got != "me@example.com" {
		t.Errorf("got %q", got)
	}
	if parseCursorStatusEmail("not logged in") != "" {
		t.Error("an unparsed status must yield empty, not a guess")
	}
}

func TestCursorBilling(t *testing.T) {
	cases := map[string]Billing{
		"":      BillingUnknown,
		"Free":  BillingFree,
		"Hobby": BillingFree,
		"Pro":   BillingSubscription,
		"Pro+":  BillingSubscription,
		"Ultra": BillingSubscription,
		"Teams": BillingSubscription,
	}
	for tier, want := range cases {
		if got := cursorBilling(tier); got != want {
			t.Errorf("cursorBilling(%q) = %v, want %v", tier, got, want)
		}
	}
}
