package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/FrizenSQD/tokencost-guard/internal/budget"
	"github.com/FrizenSQD/tokencost-guard/internal/dashboard"
	"github.com/FrizenSQD/tokencost-guard/internal/ledger"
	"github.com/FrizenSQD/tokencost-guard/internal/pricing"
	"github.com/FrizenSQD/tokencost-guard/internal/proxy"
)

const Version = "1.0.0"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stdout)
		return 0
	}

	cmd := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]

	var err error
	switch cmd {
	case "models":
		err = cmdModels(rest, stdout, stderr)
	case "estimate":
		err = cmdEstimate(rest, stdout, stderr)
	case "log":
		err = cmdLog(rest, stdout, stderr)
	case "stats":
		err = cmdStats(rest, stdout, stderr)
	case "budget":
		err = cmdBudget(rest, stdout, stderr)
	case "demo":
		err = cmdDemo(rest, stdout, stderr)
	case "serve":
		err = cmdServe(rest, stdout, stderr)
	case "version", "--version", "-v":
		_, _ = fmt.Fprintf(stdout, "tokencost-guard v%s\n", Version)
		return 0
	case "help", "--help", "-h":
		printUsage(stdout)
		return 0
	default:
		_, _ = fmt.Fprintf(stderr, "Error: unknown command %q\n\n", args[0])
		printUsage(stderr)
		return 2
	}

	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		_, _ = fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	return 0
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprintf(w, `tokencost-guard v%s — Local LLM API cost tracker, token estimator, budget-enforcing proxy & dashboard

Usage:
  tokencost-guard <command> [flags]

Commands:
  models      List 2026 LLM model pricing catalog (OpenAI, Anthropic, Google, DeepSeek, Ollama)
  estimate    Calculate exact token cost breakdown (with cached input support)
  log         Manually record an LLM usage entry into the local JSONL ledger
  stats       Show formatted spend report, breakdowns, and budget status
  budget      View or update daily/monthly USD budget limits and strict enforcement
  demo        Seed realistic 2026 sample usage data for instant dashboard exploration
  serve       Start the embedded web dashboard and optional budget-guarding LLM proxy
  version     Print version information

Run "tokencost-guard <command> --help" for command-specific flags.
`, Version)
}

func defaultDataDir() string {
	if env := strings.TrimSpace(os.Getenv("TOKENCOST_DATA_DIR")); env != "" {
		return env
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ".tokencost-guard"
	}
	return filepath.Join(home, ".tokencost-guard")
}

func openStores(dataDir string) (*pricing.Catalog, *ledger.Ledger, *budget.Manager, error) {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = defaultDataDir()
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, nil, nil, fmt.Errorf("create data dir %q: %w", dataDir, err)
	}

	cat := pricing.NewCatalog()
	if err := cat.LoadOverridesFile(filepath.Join(dataDir, "pricing-overrides.json")); err != nil {
		return nil, nil, nil, err
	}

	led, err := ledger.Open(filepath.Join(dataDir, "usage.jsonl"))
	if err != nil {
		return nil, nil, nil, err
	}

	bm, err := budget.Open(filepath.Join(dataDir, "budget.json"))
	if err != nil {
		return nil, nil, nil, err
	}

	return cat, led, bm, nil
}

func cmdModels(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("models", flag.ContinueOnError)
	fs.SetOutput(stderr)

	provider := fs.String("provider", "", "Filter by provider (openai, anthropic, google, deepseek, ollama)")
	asJSON := fs.Bool("json", false, "Output as JSON")
	dataDir := fs.String("data", defaultDataDir(), "Data directory (loads optional pricing-overrides.json)")

	if err := fs.Parse(args); err != nil {
		return err
	}

	cat := pricing.NewCatalog()
	if err := cat.LoadOverridesFile(filepath.Join(*dataDir, "pricing-overrides.json")); err != nil {
		return err
	}
	models := cat.List(*provider)

	if *asJSON {
		return writePrettyJSON(stdout, models)
	}

	if len(models) == 0 {
		_, _ = fmt.Fprintf(stdout, "No models matched provider %q.\n", *provider)
		return nil
	}

	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "PROVIDER\tMODEL ID\tINPUT / 1M\tCACHED / 1M\tOUTPUT / 1M\tCONTEXT\tNOTES")
	_, _ = fmt.Fprintln(tw, "--------\t--------\t----------\t-----------\t-----------\t-------\t-----")
	for _, m := range models {
		inStr := fmt.Sprintf("$%.3f", m.InputPerMillion)
		cacheStr := fmt.Sprintf("$%.4f", m.CachedInputPerMillion)
		outStr := fmt.Sprintf("$%.2f", m.OutputPerMillion)
		if m.LocalFree {
			inStr, cacheStr, outStr = "FREE", "FREE", "FREE"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			m.Provider, m.ID, inStr, cacheStr, outStr, formatContext(m.ContextWindow), m.Notes)
	}
	return tw.Flush()
}

func cmdEstimate(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("estimate", flag.ContinueOnError)
	fs.SetOutput(stderr)

	model := fs.String("model", "", "Model ID (e.g. gpt-5, claude-4-sonnet, gemini-2.5-flash)")
	input := fs.Int64("input", 0, "Total input/prompt tokens")
	cached := fs.Int64("cached", 0, "Cached input tokens (subset of --input)")
	output := fs.Int64("output", 0, "Output/completion tokens")
	text := fs.String("text", "", "Optional raw prompt text to estimate input tokens if --input is 0")
	asJSON := fs.Bool("json", false, "Output as JSON")
	dataDir := fs.String("data", defaultDataDir(), "Data directory (loads optional pricing-overrides.json)")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*model) == "" {
		return errors.New("--model is required (run 'tokencost-guard models' to list supported models)")
	}

	inTokens := *input
	if inTokens == 0 && strings.TrimSpace(*text) != "" {
		inTokens = pricing.EstimateTokensFromText(*text)
	}

	cat := pricing.NewCatalog()
	if err := cat.LoadOverridesFile(filepath.Join(*dataDir, "pricing-overrides.json")); err != nil {
		return err
	}

	bd, err := cat.Calculate(*model, inTokens, *cached, *output)
	if err != nil {
		return err
	}

	if *asJSON {
		return writePrettyJSON(stdout, bd)
	}

	_, _ = fmt.Fprintf(stdout, "Model:          %s (provider: %s)\n", bd.ModelID, bd.Provider)
	if !bd.KnownModel {
		_, _ = fmt.Fprintln(stdout, "Warning:        Model not in 2026 catalog (add override in pricing-overrides.json); cost reported as $0.")
	} else if bd.ResolvedModelID != bd.ModelID {
		_, _ = fmt.Fprintf(stdout, "Resolved Price: %s\n", bd.ResolvedModelID)
	}
	_, _ = fmt.Fprintf(stdout, "Tokens:         input=%d (uncached=%d, cached=%d)  output=%d  total=%d\n",
		bd.InputTokens, bd.UncachedInputTokens, bd.CachedInputTokens, bd.OutputTokens, bd.TotalTokens)
	_, _ = fmt.Fprintf(stdout, "Uncached Input: %s\n", formatUSD(bd.InputCostUSD))
	_, _ = fmt.Fprintf(stdout, "Cached Input:   %s\n", formatUSD(bd.CachedInputCostUSD))
	_, _ = fmt.Fprintf(stdout, "Output:         %s\n", formatUSD(bd.OutputCostUSD))
	if bd.CacheSavingsUSD > 0 {
		_, _ = fmt.Fprintf(stdout, "Cache Savings:  %s\n", formatUSD(bd.CacheSavingsUSD))
	}
	_, _ = fmt.Fprintf(stdout, "Total Cost:     %s\n", formatUSD(bd.TotalCostUSD))
	return nil
}

func cmdLog(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("log", flag.ContinueOnError)
	fs.SetOutput(stderr)

	provider := fs.String("provider", "", "Provider name (auto-inferred from model if omitted)")
	model := fs.String("model", "", "Model ID (required)")
	input := fs.Int64("input", 0, "Total input tokens")
	cached := fs.Int64("cached", 0, "Cached input tokens (subset of --input)")
	output := fs.Int64("output", 0, "Output tokens")
	project := fs.String("project", "default", "Project label")
	latency := fs.Int64("latency", 0, "Optional latency in milliseconds")
	asJSON := fs.Bool("json", false, "Output as JSON")
	dataDir := fs.String("data", defaultDataDir(), "Data directory")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*model) == "" {
		return errors.New("--model is required")
	}

	cat, led, bm, err := openStores(*dataDir)
	if err != nil {
		return err
	}

	bd, err := cat.Calculate(*model, *input, *cached, *output)
	if err != nil {
		return err
	}

	prov := strings.TrimSpace(*provider)
	if prov == "" {
		prov = bd.Provider
	}

	now := time.Now().UTC()
	entry, err := led.Append(ledger.Entry{
		Timestamp:         now,
		Provider:          prov,
		Model:             strings.TrimSpace(*model),
		Project:           *project,
		Endpoint:          "cli-manual",
		InputTokens:       bd.InputTokens,
		CachedInputTokens: bd.CachedInputTokens,
		OutputTokens:      bd.OutputTokens,
		TotalTokens:       bd.TotalTokens,
		InputCostUSD:      bd.InputCostUSD,
		CachedCostUSD:     bd.CachedInputCostUSD,
		OutputCostUSD:     bd.OutputCostUSD,
		TotalCostUSD:      bd.TotalCostUSD,
		LatencyMs:         *latency,
		StatusCode:        200,
		Source:            "cli",
	})
	if err != nil {
		return err
	}

	todayUSD, monthUSD, _ := led.SpendTotals(now)
	bStatus := bm.Evaluate(todayUSD, monthUSD)

	if *asJSON {
		return writePrettyJSON(stdout, map[string]any{
			"entry":  entry,
			"budget": bStatus,
		})
	}

	_, _ = fmt.Fprintf(stdout, "Logged entry %s: %s/%s (%d in, %d cached, %d out) -> %s [project=%s]\n",
		entry.ID, entry.Provider, entry.Model, entry.InputTokens, entry.CachedInputTokens, entry.OutputTokens, formatUSD(entry.TotalCostUSD), entry.Project)
	_, _ = fmt.Fprintf(stdout, "Spend totals: today=%s  month=%s  budget_state=%s\n",
		formatUSD(bStatus.DailySpentUSD), formatUSD(bStatus.MonthlySpentUSD), strings.ToUpper(bStatus.State))
	for _, w := range bStatus.Warnings {
		_, _ = fmt.Fprintf(stdout, "WARNING: %s\n", w)
	}
	return nil
}

func cmdStats(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("stats", flag.ContinueOnError)
	fs.SetOutput(stderr)

	periodRaw := fs.String("period", "all", "Reporting period: today, month, or all")
	asJSON := fs.Bool("json", false, "Output report as JSON")
	asCSV := fs.Bool("csv", false, "Export matching entries as CSV")
	dataDir := fs.String("data", defaultDataDir(), "Data directory")

	if err := fs.Parse(args); err != nil {
		return err
	}
	period, err := ledger.ParsePeriod(*periodRaw)
	if err != nil {
		return err
	}

	_, led, bm, err := openStores(*dataDir)
	if err != nil {
		return err
	}

	now := time.Now().UTC()
	if *asCSV {
		return led.ExportCSV(stdout, period, now)
	}

	stats := led.Summary(period, now)
	bStatus := bm.Evaluate(stats.TodayCostUSD, stats.MonthCostUSD)

	if *asJSON {
		return writePrettyJSON(stdout, map[string]any{
			"stats":  stats,
			"budget": bStatus,
		})
	}

	_, _ = fmt.Fprintf(stdout, "tokencost-guard Spend Report (period: %s)\n", stats.Period)
	_, _ = fmt.Fprintln(stdout, strings.Repeat("=", 54))
	_, _ = fmt.Fprintf(stdout, "Requests:       %d\n", stats.TotalRequests)
	_, _ = fmt.Fprintf(stdout, "Tokens:         %d total (in=%d, cached=%d, out=%d)\n",
		stats.TotalTokens, stats.TotalInputTokens, stats.TotalCachedTokens, stats.TotalOutputTokens)
	_, _ = fmt.Fprintf(stdout, "Period Spend:   %s\n", formatUSD(stats.TotalCostUSD))
	_, _ = fmt.Fprintf(stdout, "Rollups:        today=%s  month=%s  all_time=%s\n",
		formatUSD(stats.TodayCostUSD), formatUSD(stats.MonthCostUSD), formatUSD(stats.AllTimeCostUSD))
	if stats.AvgLatencyMs > 0 {
		_, _ = fmt.Fprintf(stdout, "Avg Latency:    %.1f ms\n", stats.AvgLatencyMs)
	}

	_, _ = fmt.Fprintln(stdout)
	printBudgetSummary(stdout, bStatus)

	if len(stats.ByProvider) > 0 {
		_, _ = fmt.Fprintln(stdout, "\nBy Provider:")
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "  PROVIDER\tREQUESTS\tTOKENS\tCOST USD\tSHARE")
		for _, r := range stats.ByProvider {
			_, _ = fmt.Fprintf(tw, "  %s\t%d\t%d\t%s\t%.1f%%\n",
				r.Key, r.Requests, r.TotalTokens, formatUSD(r.TotalCostUSD), r.SharePercent)
		}
		_ = tw.Flush()
	}

	if len(stats.ByModel) > 0 {
		_, _ = fmt.Fprintln(stdout, "\nBy Model:")
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "  MODEL\tPROVIDER\tREQUESTS\tTOKENS\tCOST USD\tSHARE")
		for _, r := range stats.ByModel {
			_, _ = fmt.Fprintf(tw, "  %s\t%s\t%d\t%d\t%s\t%.1f%%\n",
				r.Key, r.Provider, r.Requests, r.TotalTokens, formatUSD(r.TotalCostUSD), r.SharePercent)
		}
		_ = tw.Flush()
	}

	if len(stats.ByProject) > 0 {
		_, _ = fmt.Fprintln(stdout, "\nBy Project:")
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "  PROJECT\tREQUESTS\tTOKENS\tCOST USD\tSHARE")
		for _, r := range stats.ByProject {
			_, _ = fmt.Fprintf(tw, "  %s\t%d\t%d\t%s\t%.1f%%\n",
				r.Key, r.Requests, r.TotalTokens, formatUSD(r.TotalCostUSD), r.SharePercent)
		}
		_ = tw.Flush()
	}

	return nil
}

func cmdBudget(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("budget", flag.ContinueOnError)
	fs.SetOutput(stderr)

	daily := fs.Float64("daily", 0, "Daily USD budget limit (0 = unlimited)")
	monthly := fs.Float64("monthly", 0, "Monthly USD budget limit (0 = unlimited)")
	warn := fs.Float64("warn", budget.DefaultWarningThreshold, "Soft warning threshold ratio (0.05..1.0, default 0.80)")
	strict := fs.Bool("strict", false, "Enable strict enforcement (proxy returns HTTP 429 when exceeded)")
	soft := fs.Bool("soft", false, "Disable strict enforcement (warn only)")
	asJSON := fs.Bool("json", false, "Output as JSON")
	dataDir := fs.String("data", defaultDataDir(), "Data directory")

	if err := fs.Parse(args); err != nil {
		return err
	}

	_, led, bm, err := openStores(*dataDir)
	if err != nil {
		return err
	}

	visited := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		visited[f.Name] = true
	})

	if *strict && *soft {
		return errors.New("cannot specify both --strict and --soft")
	}

	policy := bm.Policy()
	updated := false
	if visited["daily"] {
		policy.DailyLimitUSD = *daily
		updated = true
	}
	if visited["monthly"] {
		policy.MonthlyLimitUSD = *monthly
		updated = true
	}
	if visited["warn"] {
		policy.WarningThreshold = *warn
		updated = true
	}
	if visited["strict"] {
		policy.Strict = *strict
		updated = true
	}
	if visited["soft"] && *soft {
		policy.Strict = false
		updated = true
	}

	if updated {
		if err := bm.SetPolicy(policy); err != nil {
			return err
		}
	}

	todayUSD, monthUSD, _ := led.SpendTotals(time.Now().UTC())
	status := bm.Evaluate(todayUSD, monthUSD)

	if *asJSON {
		return writePrettyJSON(stdout, status)
	}

	if updated {
		_, _ = fmt.Fprintf(stdout, "Budget policy saved to %s\n\n", bm.Path())
	}
	printBudgetSummary(stdout, status)
	return nil
}

func cmdDemo(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("demo", flag.ContinueOnError)
	fs.SetOutput(stderr)

	reset := fs.Bool("reset", false, "Clear existing ledger entries before seeding demo data")
	dataDir := fs.String("data", defaultDataDir(), "Data directory")

	if err := fs.Parse(args); err != nil {
		return err
	}

	cat, led, bm, err := openStores(*dataDir)
	if err != nil {
		return err
	}

	now := time.Now().UTC()
	seeded, err := dashboard.SeedDemoData(cat, led, bm, *reset, now)
	if err != nil {
		return err
	}

	stats := led.Summary(ledger.PeriodAll, now)
	_, _ = fmt.Fprintf(stdout, "Seeded %d realistic 2026 LLM usage entries into %s\n", seeded, led.Path())
	_, _ = fmt.Fprintf(stdout, "Ledger now contains %d entries totaling %s (%d tokens)\n",
		stats.TotalRequests, formatUSD(stats.TotalCostUSD), stats.TotalTokens)
	_, _ = fmt.Fprintf(stdout, "Explore the dashboard with: tokencost-guard serve --data %q\n", *dataDir)
	return nil
}

func cmdServe(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)

	addr := fs.String("addr", "127.0.0.1:8787", "HTTP listen address")
	upstream := fs.String("upstream", "", "Optional upstream LLM API base URL (e.g. https://api.openai.com)")
	dataDir := fs.String("data", defaultDataDir(), "Data directory")
	daily := fs.Float64("daily", -1, "Optional override for daily USD budget limit")
	monthly := fs.Float64("monthly", -1, "Optional override for monthly USD budget limit")
	strict := fs.Bool("strict", false, "Enable strict HTTP 429 enforcement for this server")

	if err := fs.Parse(args); err != nil {
		return err
	}

	cat, led, bm, err := openStores(*dataDir)
	if err != nil {
		return err
	}

	visited := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		visited[f.Name] = true
	})
	if visited["daily"] || visited["monthly"] || visited["strict"] {
		p := bm.Policy()
		if visited["daily"] && *daily >= 0 {
			p.DailyLimitUSD = *daily
		}
		if visited["monthly"] && *monthly >= 0 {
			p.MonthlyLimitUSD = *monthly
		}
		if visited["strict"] {
			p.Strict = *strict
		}
		if err := bm.SetPolicy(p); err != nil {
			return err
		}
	}

	var gp *proxy.GuardProxy
	if strings.TrimSpace(*upstream) != "" {
		gp, err = proxy.New(proxy.Options{
			UpstreamURL: *upstream,
			Catalog:     cat,
			Ledger:      led,
			Budget:      bm,
		})
		if err != nil {
			return err
		}
	}

	srvHandler, err := dashboard.NewServer(dashboard.Config{
		Catalog: cat,
		Ledger:  led,
		Budget:  bm,
		Proxy:   gp,
		Version: Version,
	})
	if err != nil {
		return err
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", *addr, err)
	}

	httpServer := &http.Server{
		Handler:           srvHandler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	_, _ = fmt.Fprintf(stdout, "tokencost-guard v%s listening on http://%s\n", Version, ln.Addr().String())
	_, _ = fmt.Fprintf(stdout, "  Dashboard: http://%s/\n", ln.Addr().String())
	_, _ = fmt.Fprintf(stdout, "  Data dir:  %s\n", *dataDir)
	if gp != nil {
		_, _ = fmt.Fprintf(stdout, "  Proxy:     http://%s/v1 -> %s\n", ln.Addr().String(), gp.UpstreamURL())
	} else {
		_, _ = fmt.Fprintln(stdout, "  Proxy:     disabled (pass --upstream <url> to enable budget-guarding proxy)")
	}
	p := bm.Policy()
	_, _ = fmt.Fprintf(stdout, "  Budget:    daily=%s  monthly=%s  strict=%v\n",
		formatLimit(p.DailyLimitUSD), formatLimit(p.MonthlyLimitUSD), p.Strict)
	_, _ = fmt.Fprintln(stdout, "Press Ctrl+C to stop.")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		if err := httpServer.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		_, _ = fmt.Fprintln(stdout, "\nShutting down tokencost-guard...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return httpServer.Shutdown(shutdownCtx)
	case serveErr := <-errCh:
		return serveErr
	}
}

func printBudgetSummary(w io.Writer, st budget.Status) {
	mode := "soft (warn only)"
	if st.Policy.Strict {
		mode = "STRICT (HTTP 429 hard-stop)"
	}
	_, _ = fmt.Fprintf(w, "Budget Status:  %s  [mode: %s, warn >= %.0f%%]\n",
		strings.ToUpper(st.State), mode, st.Policy.WarningThreshold*100)
	if st.Policy.DailyLimitUSD > 0 {
		_, _ = fmt.Fprintf(w, "  Daily:        %s / $%.2f (%.1f%% used, %s remaining)\n",
			formatUSD(st.DailySpentUSD), st.Policy.DailyLimitUSD, st.DailyUtilization*100, formatUSD(st.DailyRemainingUSD))
	} else {
		_, _ = fmt.Fprintf(w, "  Daily:        %s / unlimited\n", formatUSD(st.DailySpentUSD))
	}
	if st.Policy.MonthlyLimitUSD > 0 {
		_, _ = fmt.Fprintf(w, "  Monthly:      %s / $%.2f (%.1f%% used, %s remaining)\n",
			formatUSD(st.MonthlySpentUSD), st.Policy.MonthlyLimitUSD, st.MonthlyUtilization*100, formatUSD(st.MonthlyRemainingUSD))
	} else {
		_, _ = fmt.Fprintf(w, "  Monthly:      %s / unlimited\n", formatUSD(st.MonthlySpentUSD))
	}
	for _, warn := range st.Warnings {
		_, _ = fmt.Fprintf(w, "  Alert:        %s\n", warn)
	}
}

func writePrettyJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func formatUSD(v float64) string {
	if v == 0 {
		return "$0.0000"
	}
	if v < 0.01 {
		return fmt.Sprintf("$%.6f", v)
	}
	return fmt.Sprintf("$%.4f", v)
}

func formatLimit(v float64) string {
	if v <= 0 {
		return "unlimited"
	}
	return fmt.Sprintf("$%.2f", v)
}

func formatContext(ctx int) string {
	if ctx <= 0 {
		return "-"
	}
	if ctx >= 1_000_000 {
		return fmt.Sprintf("%.1fM", float64(ctx)/1_000_000.0)
	}
	return fmt.Sprintf("%dk", ctx/1000)
}
