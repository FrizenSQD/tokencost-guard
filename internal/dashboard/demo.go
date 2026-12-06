package dashboard

import (
	"time"

	"github.com/FrizenSQD/tokencost-guard/internal/budget"
	"github.com/FrizenSQD/tokencost-guard/internal/ledger"
	"github.com/FrizenSQD/tokencost-guard/internal/pricing"
)

// SeedDemoData writes realistic 2026 LLM API usage entries spanning the past 10 days.
// If reset is true, existing ledger entries are cleared first.
// If the budget manager has no limits configured yet, a sensible demo policy is applied.
func SeedDemoData(catalog *pricing.Catalog, l *ledger.Ledger, bm *budget.Manager, reset bool, now time.Time) (int, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	if reset {
		if err := l.Clear(); err != nil {
			return 0, err
		}
	}

	type sampleSpec struct {
		daysAgo    int
		hoursAgo   int
		model      string
		project    string
		endpoint   string
		input      int64
		cached     int64
		output     int64
		latencyMs  int64
	}

	samples := []sampleSpec{
		// Today's active agentic & coding sessions
		{0, 1, "gpt-5", "agent-core", "/v1/responses", 84_000, 52_000, 6_400, 1420},
		{0, 2, "claude-4-sonnet", "code-review", "/v1/messages", 110_000, 70_000, 9_200, 1890},
		{0, 3, "gemini-2.5-flash", "rag-pipeline", "/v1beta/models/gemini-2.5-flash:generateContent", 240_000, 120_000, 18_500, 620},
		{0, 4, "o4-mini", "ci-triage", "/v1/chat/completions", 45_000, 15_000, 12_800, 2340},
		{0, 5, "deepseek-r1", "math-verifier", "/v1/chat/completions", 68_000, 24_000, 22_000, 1750},
		{0, 6, "ollama/llama3.3", "local-eval", "/api/chat", 95_000, 0, 14_200, 410},
		{0, 7, "claude-4-opus", "architecture-rfc", "/v1/messages", 62_000, 38_000, 8_400, 3120},

		// Yesterday & recent days (within same month/window)
		{1, 3, "gpt-5", "agent-core", "/v1/responses", 140_000, 90_000, 11_000, 1580},
		{1, 8, "claude-4-sonnet", "code-review", "/v1/messages", 185_000, 110_000, 14_500, 2050},
		{1, 11, "gemini-3-pro", "multimodal-qa", "/v1beta/models/gemini-3-pro:generateContent", 320_000, 160_000, 16_000, 2410},
		{2, 4, "gpt-4.1", "docs-sync", "/v1/chat/completions", 210_000, 140_000, 12_400, 1340},
		{2, 9, "deepseek-v3", "support-bot", "/v1/chat/completions", 410_000, 260_000, 48_000, 890},
		{3, 2, "claude-4-haiku", "router", "/v1/messages", 520_000, 310_000, 32_000, 310},
		{3, 7, "o3", "security-audit", "/v1/responses", 92_000, 30_000, 19_500, 4210},
		{4, 5, "gemini-2.5-pro", "rag-pipeline", "/v1beta/models/gemini-2.5-pro:generateContent", 275_000, 150_000, 15_200, 1690},
		{5, 6, "gpt-5-mini", "ci-triage", "/v1/chat/completions", 640_000, 400_000, 85_000, 540},
		{6, 4, "claude-4-sonnet", "agent-core", "/v1/messages", 190_000, 120_000, 17_600, 1980},
		{7, 8, "ollama/qwen3", "local-eval", "/api/chat", 160_000, 0, 29_000, 380},
		{8, 5, "gpt-5", "code-review", "/v1/responses", 155_000, 80_000, 13_400, 1620},
		{9, 6, "gemini-2.5-flash", "support-bot", "/v1beta/models/gemini-2.5-flash:generateContent", 480_000, 240_000, 42_000, 590},
	}

	seeded := 0
	for _, s := range samples {
		ts := now.AddDate(0, 0, -s.daysAgo).Add(-time.Duration(s.hoursAgo) * time.Hour)
		// Ensure "today" samples stay inside the same UTC day even right after midnight.
		if s.daysAgo == 0 {
			dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 5, 0, 0, time.UTC)
			if ts.Before(dayStart) {
				ts = dayStart.Add(time.Duration(s.hoursAgo) * time.Minute)
			}
		}

		bd, err := catalog.Calculate(s.model, s.input, s.cached, s.output)
		if err != nil {
			return seeded, err
		}

		entry := ledger.Entry{
			Timestamp:         ts,
			Provider:          bd.Provider,
			Model:             s.model,
			Project:           s.project,
			Endpoint:          s.endpoint,
			InputTokens:       bd.InputTokens,
			CachedInputTokens: bd.CachedInputTokens,
			OutputTokens:      bd.OutputTokens,
			TotalTokens:       bd.TotalTokens,
			InputCostUSD:      bd.InputCostUSD,
			CachedCostUSD:     bd.CachedInputCostUSD,
			OutputCostUSD:     bd.OutputCostUSD,
			TotalCostUSD:      bd.TotalCostUSD,
			LatencyMs:         s.latencyMs,
			StatusCode:        200,
			Source:            "demo",
		}
		if _, err := l.Append(entry); err != nil {
			return seeded, err
		}
		seeded++
	}

	// Set a helpful initial demo budget if none is configured yet.
	if bm != nil {
		cur := bm.Policy()
		if cur.DailyLimitUSD == 0 && cur.MonthlyLimitUSD == 0 {
			_ = bm.SetPolicy(budget.Policy{
				DailyLimitUSD:    5.00,
				MonthlyLimitUSD:  75.00,
				WarningThreshold: budget.DefaultWarningThreshold,
				Strict:           false,
			})
		}
	}

	return seeded, nil
}
