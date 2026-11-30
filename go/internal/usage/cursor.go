// Cursor Agent usage.
//
// Cursor exposes its account and plan locally (`cursor-agent about` and
// `status`), but it exposes no token usage at all: there is no usage
// subcommand, no --json, and its transcripts carry no token counts. So this row
// reports the plan and account honestly and says plainly that usage is not
// measurable locally, rather than estimating a number from chat length.
//
// The missing number is the one thing a provider API could supply. Until that
// is authorized, "not exposed" is the true answer.
package usage

import (
	"context"
	"strings"

	"github.com/agent-monitor/agent-monitor/internal/session"
)

// gatherCursor fills one row from the Cursor CLI's own account output.
func (g *Gatherer) gatherCursor(ctx context.Context) Agent {
	a := Agent{Source: session.SourceCursor, Billing: BillingUnknown}
	bin := g.opts.bin(session.SourceCursor, "cursor-agent")
	if bin == "" {
		a.Err = "cursor-agent not installed"
		return a
	}

	tier, email, model := "", "", ""
	if out, err := g.opts.run(ctx, bin, "about"); err == nil {
		tier, email, model = parseCursorAbout(string(out))
	} else {
		a.Notes = append(a.Notes, "cursor-agent about failed: "+err.Error())
	}
	// `status` is the fallback for the account name when `about` did not
	// print one; the two read the same login from different code paths.
	if email == "" {
		if out, err := g.opts.run(ctx, bin, "status"); err == nil {
			email = parseCursorStatusEmail(string(out))
		}
	}

	a.Account = email
	a.Plan = tier
	a.Billing = cursorBilling(tier)
	if model != "" {
		// The model is not a credential route, so it does not belong in
		// Route. It is still worth knowing which model a seat plan is
		// spending its quota on.
		a.Notes = append(a.Notes, "active model: "+model)
	}

	// State the gap instead of filling it. This is the whole reason a
	// provider API would be needed, and pretending otherwise would make the
	// panel look complete while hiding the one number Cursor users want.
	a.Notes = append(a.Notes,
		"token usage is not exposed by the Cursor CLI or stored in its transcripts")
	return a
}

// parseCursorAbout reads the aligned "Label   value" table `cursor-agent about`
// prints. Labels are matched as prefixes and the value is whatever follows.
func parseCursorAbout(out string) (tier, email, model string) {
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimRight(raw, " \t")
		switch {
		case hasLabel(line, "Subscription Tier"):
			tier = labelValue(line, "Subscription Tier")
		case hasLabel(line, "User Email"):
			email = labelValue(line, "User Email")
		case hasLabel(line, "Model"):
			model = labelValue(line, "Model")
		}
	}
	return tier, email, model
}

// hasLabel reports whether line begins with label (after left trim).
func hasLabel(line, label string) bool {
	return strings.HasPrefix(strings.TrimLeft(line, " "), label)
}

// labelValue returns the trimmed text after label on a line.
func labelValue(line, label string) string {
	rest := strings.TrimLeft(line, " ")
	if !strings.HasPrefix(rest, label) {
		return ""
	}
	return strings.TrimSpace(rest[len(label):])
}

// parseCursorStatusEmail extracts the address from "✓ Logged in as <email>".
func parseCursorStatusEmail(out string) string {
	const marker = "Logged in as "
	if i := strings.Index(out, marker); i >= 0 {
		rest := out[i+len(marker):]
		if nl := strings.IndexAny(rest, "\r\n"); nl >= 0 {
			rest = rest[:nl]
		}
		return strings.TrimSpace(rest)
	}
	return ""
}

// cursorBilling maps a plan name onto a billing model. Every paid Cursor plan is
// a seat subscription, so the honest signal is the tier, not a token bill.
func cursorBilling(tier string) Billing {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case "":
		return BillingUnknown
	case "free", "hobby", "none":
		return BillingFree
	}
	if strings.Contains(strings.ToLower(tier), "pro") ||
		strings.Contains(strings.ToLower(tier), "business") ||
		strings.Contains(strings.ToLower(tier), "team") ||
		strings.Contains(strings.ToLower(tier), "enterprise") ||
		strings.Contains(strings.ToLower(tier), "ultra") {
		return BillingSubscription
	}
	return BillingUnknown
}
