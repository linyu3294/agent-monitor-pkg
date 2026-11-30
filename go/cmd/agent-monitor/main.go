// Command agent-monitor is the dashboard binary.
//
// Modes:
//
//	(default)        run the bubbletea TUI
//	--list           plain-text dump of active sessions (for `am list`)
//	--self-test      run an internal scan + classify smoke test, print result + exit
//	--profile        run a 5-tick benchmark, print per-tick latency, exit
//	--version        print version + exit
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/agent-monitor/agent-monitor/internal/classifier"
	"github.com/agent-monitor/agent-monitor/internal/proctable"
	"github.com/agent-monitor/agent-monitor/internal/scanner"
	"github.com/agent-monitor/agent-monitor/internal/tui"
	"github.com/agent-monitor/agent-monitor/internal/usage"
	"github.com/agent-monitor/agent-monitor/internal/wtbridge"
)

// version is overridden at link time via `-ldflags="-X main.version=..."`.
var version = "dev"

func main() {
	listMode := flag.Bool("list", false, "print active sessions as plain text and exit")
	usageMode := flag.Bool("usage", false, "print account and token/cost usage for all three CLIs, then exit")
	explain := flag.String("explain", "", "explain how a Codewhale session's workspace was resolved, then exit")
	selfTest := flag.Bool("self-test", false, "run an internal smoke test and exit")
	profile := flag.Bool("profile", false, "run a 5-tick benchmark and exit")
	versionFlag := flag.Bool("version", false, "print version and exit")
	refreshMs := flag.Int("refresh-ms", envInt("AM_REFRESH_MS", 2000), "refresh interval in ms")
	idleMin := flag.Int("idle-min", envInt("AM_IDLE_THRESHOLD_MIN", 20), "hide sessions idle longer than this (minutes)")
	maxCards := flag.Int("max-cards", envInt("AM_MAX_CARDS", 50), "max sessions to render")
	flag.Parse()

	switch {
	case *versionFlag:
		fmt.Println(version)
		return
	case *usageMode:
		runUsage(envInt("AM_USAGE_DAYS", 7))
		return
	case *explain != "":
		runExplain(*explain)
		return
	case *selfTest:
		runSelfTest(*idleMin, *maxCards)
		return
	case *profile:
		runProfile(*idleMin, *maxCards)
		return
	case *listMode:
		runList(*idleMin, *maxCards)
		return
	}

	opts := tui.Options{
		RefreshInterval: time.Duration(*refreshMs) * time.Millisecond,
		IdleThreshold:   time.Duration(*idleMin) * time.Minute,
		MaxCards:        *maxCards,
		DefaultApproval: envApproval("AM_DEFAULT_APPROVAL", wtbridge.ApprovalOnRequest),
		DefaultNetwork:  envNetwork("AM_DEFAULT_NET", wtbridge.NetworkOn),
		DefaultBefore:   strings.TrimSpace(os.Getenv("AM_DEFAULT_BEFORE")),
		UsageInterval:   time.Duration(envInt("AM_USAGE_REFRESH_SEC", 60)) * time.Second,
		UsageDays:       envInt("AM_USAGE_DAYS", 7),
	}
	prog := tea.NewProgram(tui.New(opts, version), tea.WithAltScreen(), tea.WithMouseCellMotion())
	if _, err := prog.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "agent-monitor:", err)
		os.Exit(1)
	}
}

// resolveSessionLog maps an operator-supplied identifier to a session
// log. Accepts an absolute path, a store-relative filename, a full UUID,
// or the short id that `codewhale sessions` prints — the last is what a
// person actually pastes, so it must work.
func resolveSessionLog(dir, id string) string {
	switch {
	case filepath.IsAbs(id):
		return id
	}
	name := id
	if !strings.HasSuffix(name, ".json") {
		name += ".json"
	}
	exact := filepath.Join(dir, name)
	if _, err := os.Stat(exact); err == nil {
		return exact
	}
	// Short-id form: `caa88777`. Refuse to guess when the prefix is
	// ambiguous rather than silently explaining the wrong log.
	matches, err := filepath.Glob(filepath.Join(dir, strings.TrimSuffix(name, ".json")+"*.json"))
	if err != nil || len(matches) != 1 {
		return exact
	}
	return matches[0]
}

func runExplain(id string) {
	dir := os.Getenv("AM_CODEWHALE_DIR")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".codewhale", "sessions")
	}
	path := resolveSessionLog(dir, id)
	if _, err := os.Stat(path); err != nil {
		fmt.Printf("session:  %s\n", id)
		fmt.Printf("error:    no session log at %s\n", path)
		fmt.Printf("hint:     `codewhale sessions` lists saved ids; pass any prefix of one\n")
		return
	}
	ev := scanner.ExplainCodewhale(path, strings.TrimSuffix(filepath.Base(path), ".json"))
	fmt.Printf("session:  %s\n", ev.ID)
	fmt.Printf("log:      %s\n", ev.Path)
	fmt.Printf("size:     %d bytes\n", ev.Size)
	if ev.Cwd == "" {
		fmt.Printf("workspace: (unresolved) — neither window yielded an existing directory\n")
		return
	}
	fmt.Printf("window:   %s (head=%d KB, tail=%d KB)\n", ev.Window, 512, 64)
	fmt.Printf("signal:   %s\n", ev.Signal)
	if ev.Key != "" {
		fmt.Printf("key:      %s\n", ev.Key)
	}
	fmt.Printf("workspace: %s\n", ev.Cwd)
	fmt.Printf("project:  %s\n", ev.Project)
	if ev.Signal == "frequent path" {
		fmt.Printf("note:     inferred from path frequency, not stated by the log — verify above\n")
	}
	if len(ev.Candidates) > 0 {
		fmt.Printf("candidates:\n")
		for _, c := range ev.Candidates {
			fmt.Printf("  %5d  %s\n", c.Count, c.Path)
		}
	}
	fmt.Printf("last turn:\n")
	fmt.Printf("  role:   %s\n", ev.LastRole)
	if ev.ScannedTail > 0 {
		fmt.Printf("  scanned: %d bytes backwards\n", ev.ScannedTail)
	}
	if ev.LastTool != "" {
		fmt.Printf("  tool:   %s\n", ev.LastTool)
	}
	if ev.LastText != "" {
		fmt.Printf("  text:   %q\n", truncate(ev.LastText, 100))
	}
	if len(ev.Shapes) > 0 {
		fmt.Printf("record shapes (newest first, keys only):\n")
		for _, s := range ev.Shapes {
			fmt.Printf("  %s\n", s)
		}
	}
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// runUsage prints the account and consumption summary as plain text, the same
// data the dashboard's `u` view shows. It is the scriptable form: `am usage`
// and `agent-monitor --usage`.
//
// Everything printed here is read from local state. A CLI that cannot report a
// number says so on its own line rather than leaving the reader to infer that
// zero means free.
func runUsage(days int) {
	rep := usage.Gather(context.Background(), usage.Options{Days: days})
	fmt.Printf("usage  ·  last %d days  ·  %s\n", rep.WindowDays, rep.At.Format("2006-01-02 15:04:05"))
	for _, a := range rep.Agents {
		fmt.Printf("\n%s  ·  %s\n", a.Label(), a.PlanLabel())
		if a.Account != "" {
			fmt.Printf("  account      %s\n", a.Account)
		} else {
			fmt.Printf("  account      (none reported)\n")
		}
		if a.Route != "" {
			fmt.Printf("  route        %s\n", a.Route)
		}
		if a.Err != "" {
			fmt.Printf("  error        %s\n", a.Err)
		}
		if a.UsageKnown {
			fmt.Printf("  tokens       %s in · %s out · %s cache read · %s cache write\n",
				usage.HumanTokens(a.Tokens.Input), usage.HumanTokens(a.Tokens.Output),
				usage.HumanTokens(a.Tokens.CacheRead), usage.HumanTokens(a.Tokens.CacheWrite))
			if a.CacheHitKnown {
				fmt.Printf("  cache hit    %.1f%%\n", a.CacheHitPct)
			}
			if a.CostKnown {
				fmt.Printf("  cost         %s (provider-reported)\n", usage.HumanCost(a.CostUSD))
			} else if a.Billing == usage.BillingAPIKey {
				fmt.Printf("  cost         not quoted by the provider\n")
			}
			for _, m := range a.Models {
				line := fmt.Sprintf("  model        %s  %s", m.Name, usage.HumanTokens(m.Tokens.Total()))
				if m.CostKnown {
					line += "  " + usage.HumanCost(m.CostUSD)
				}
				fmt.Println(line)
			}
		} else {
			fmt.Printf("  tokens       not exposed by this CLI\n")
		}
		for _, n := range a.Notes {
			fmt.Printf("  note         %s\n", n)
		}
	}
}

func runList(idleMin, maxCards int) {
	scn := scanner.New(scanner.Options{
		IdleThreshold: time.Duration(idleMin) * time.Minute,
		MaxCards:      maxCards,
	})
	tbl := proctable.New()
	tbl.Refresh()
	sessions := scn.Scan()
	tbl.BindClaudeSessions(proctable.ClaudeWorkspaceIndex(sessions))
	tui.EnrichStartingCards(sessions, tbl)
	fmt.Printf("%-36s  %-10s  %-7s  %-9s  %-30s  %s\n", "CHAT-ID", "SOURCE", "PID", "STATE", "PROJECT", "WORKTREE")
	fmt.Println("------------------------------------------------------------------------------------------------------------------------")
	for _, s := range sessions {
		// Same rule as the dashboard: a removed worktree stays removed,
		// but a live agent in one is still listed so it can be killed.
		if tui.OrphanedWorktree(s, tbl.IsLive(s.ID)) {
			continue
		}
		if !(s.ID == scanner.NoSessionID && s.PID != 0) {
			s.State = classifier.Classify(s, tbl)
			s.PID = tbl.PID(s.ID)
		}
		wt := s.WorktreeSlug
		if wt == "" {
			wt = "(primary)"
		}
		fmt.Printf("%-36s  %-10s  %-7d  %-9s  %-30s  %s\n", s.ID, s.AgentLabel(), s.PID, s.State, s.Project, wt)
	}
}

func runSelfTest(idleMin, maxCards int) {
	scn := scanner.New(scanner.Options{
		IdleThreshold: time.Duration(idleMin) * time.Minute,
		MaxCards:      maxCards,
	})
	tbl := proctable.New()
	t0 := time.Now()
	tbl.Refresh()
	sessions := scn.Scan()
	tbl.BindClaudeSessions(proctable.ClaudeWorkspaceIndex(sessions))
	dur := time.Since(t0)
	live, paused := 0, 0
	for _, s := range sessions {
		if tbl.IsLive(s.ID) {
			live++
		}
		if tbl.IsPaused(s.ID) {
			paused++
		}
		s.State = classifier.Classify(s, tbl)
		_ = s.State
	}
	fmt.Printf("self-test ok in %v\n", dur)
	fmt.Printf("  sessions:   %d (recent within %d min)\n", len(sessions), idleMin)
	fmt.Printf("  live:       %d\n", live)
	fmt.Printf("  paused:     %d\n", paused)
}

func runProfile(idleMin, maxCards int) {
	scn := scanner.New(scanner.Options{
		IdleThreshold: time.Duration(idleMin) * time.Minute,
		MaxCards:      maxCards,
	})
	tbl := proctable.New()
	const ticks = 5
	totals := make([]time.Duration, ticks)
	for i := 0; i < ticks; i++ {
		t0 := time.Now()
		tbl.Refresh()
		_ = scn.Scan()
		totals[i] = time.Since(t0)
	}
	fmt.Println("profile (5 ticks):")
	var sum time.Duration
	for i, d := range totals {
		sum += d
		fmt.Printf("  tick %d: %v\n", i+1, d)
	}
	fmt.Printf("  avg:    %v\n", sum/time.Duration(ticks))
}

func envInt(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	var n int
	if _, err := fmt.Sscanf(v, "%d", &n); err != nil {
		return def
	}
	return n
}

// envApproval reads a configured approval posture. An unrecognised value warns
// and falls back rather than exiting: this is a convenience default, and a
// monitor that refuses to start because of a typo in a shell profile is worse
// than one that tells you the typo and keeps working.
func envApproval(key string, def wtbridge.Approval) wtbridge.Approval {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	got, ok := wtbridge.ParseApproval(v)
	if !ok {
		fmt.Fprintf(os.Stderr, "agent-monitor: ignoring %s=%q (want on-request, auto, never, or untrusted); using %q\n", key, v, def)
		return def
	}
	return got
}

// envNetwork reads a configured network posture. Same warn-and-continue rule as
// envApproval, for the same reason.
func envNetwork(key string, def wtbridge.Network) wtbridge.Network {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	got, ok := wtbridge.ParseNetwork(v)
	if !ok {
		fmt.Fprintf(os.Stderr, "agent-monitor: ignoring %s=%q (want on or off); using %q\n", key, v, def)
		return def
	}
	return got
}
