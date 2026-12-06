package ledger

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"math"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestAppendReloadAndConcurrency(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.jsonl")
	l, err := Open(path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}

	const workers = 10
	const perWorker = 5
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				_, err := l.Append(Entry{
					Provider:     "openai",
					Model:        "gpt-5",
					Project:      "concurrency-test",
					InputTokens:  1000,
					OutputTokens: 200,
					TotalCostUSD: 0.00325,
					Source:       "proxy",
				})
				if err != nil {
					t.Errorf("concurrent append error: %v", err)
				}
			}
		}(w)
	}
	wg.Wait()

	if l.Count() != workers*perWorker {
		t.Fatalf("count = %d, want %d", l.Count(), workers*perWorker)
	}

	// Re-open from disk and verify persistence.
	reloaded, err := Open(path)
	if err != nil {
		t.Fatalf("reopen ledger: %v", err)
	}
	if reloaded.Count() != workers*perWorker {
		t.Fatalf("reloaded count = %d, want %d", reloaded.Count(), workers*perWorker)
	}
}

func TestSummaryPeriodsAndBreakdowns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.jsonl")
	l, err := Open(path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}

	now := time.Date(2026, 6, 15, 14, 0, 0, 0, time.UTC)

	entries := []Entry{
		// Today
		{Timestamp: now.Add(-1 * time.Hour), Provider: "openai", Model: "gpt-5", Project: "agent", InputTokens: 10_000, CachedInputTokens: 4_000, OutputTokens: 2_000, TotalCostUSD: 1.50, LatencyMs: 1200, Source: "proxy"},
		{Timestamp: now.Add(-2 * time.Hour), Provider: "anthropic", Model: "claude-4-sonnet", Project: "review", InputTokens: 8_000, OutputTokens: 1_000, TotalCostUSD: 0.50, LatencyMs: 800, Source: "proxy"},
		// Earlier this month (not today)
		{Timestamp: now.AddDate(0, 0, -5), Provider: "google", Model: "gemini-2.5-flash", Project: "agent", InputTokens: 50_000, OutputTokens: 5_000, TotalCostUSD: 2.00, LatencyMs: 400, Source: "cli"},
		// Previous month
		{Timestamp: now.AddDate(0, -1, -2), Provider: "deepseek", Model: "deepseek-r1", Project: "legacy", InputTokens: 20_000, OutputTokens: 4_000, TotalCostUSD: 5.00, LatencyMs: 1000, Source: "cli"},
	}

	for _, e := range entries {
		if _, err := l.Append(e); err != nil {
			t.Fatalf("append: %v", err)
		}
	}

	today, month, all := l.SpendTotals(now)
	if math.Abs(today-2.00) > 1e-6 {
		t.Errorf("today = %v, want 2.00", today)
	}
	if math.Abs(month-4.00) > 1e-6 {
		t.Errorf("month = %v, want 4.00", month)
	}
	if math.Abs(all-9.00) > 1e-6 {
		t.Errorf("all = %v, want 9.00", all)
	}

	stToday := l.Summary(PeriodToday, now)
	if stToday.TotalRequests != 2 || math.Abs(stToday.TotalCostUSD-2.00) > 1e-6 {
		t.Errorf("unexpected today summary: %+v", stToday)
	}
	if stToday.AvgLatencyMs != 1000 {
		t.Errorf("avg latency = %v, want 1000", stToday.AvgLatencyMs)
	}
	if len(stToday.ByProvider) != 2 || stToday.ByProvider[0].Key != "openai" || stToday.ByProvider[0].SharePercent != 75.0 {
		t.Errorf("unexpected provider breakdown: %+v", stToday.ByProvider)
	}
	if len(stToday.DailySeries) != 14 {
		t.Errorf("daily series len = %d, want 14", len(stToday.DailySeries))
	}

	stMonth := l.Summary(PeriodMonth, now)
	if stMonth.TotalRequests != 3 || math.Abs(stMonth.TotalCostUSD-4.00) > 1e-6 {
		t.Errorf("unexpected month summary: %+v", stMonth)
	}
}

func TestFilteringAndExportCSVJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.jsonl")
	l, err := Open(path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}

	now := time.Date(2026, 6, 15, 14, 0, 0, 0, time.UTC)
	_, _ = l.Append(Entry{Timestamp: now.Add(-2 * time.Minute), Provider: "openai", Model: "gpt-5", Project: "alpha", InputTokens: 500, OutputTokens: 100, TotalCostUSD: 0.01})
	_, _ = l.Append(Entry{Timestamp: now.Add(-1 * time.Minute), Provider: "anthropic", Model: "claude-4-sonnet", Project: "beta", InputTokens: 600, OutputTokens: 200, TotalCostUSD: 0.02})

	filtered := l.Entries(Filter{Period: PeriodToday, Provider: "anthropic", Now: now})
	if len(filtered) != 1 || filtered[0].Model != "claude-4-sonnet" {
		t.Fatalf("unexpected filtered result: %+v", filtered)
	}

	var csvBuf bytes.Buffer
	if err := l.ExportCSV(&csvBuf, PeriodAll, now); err != nil {
		t.Fatalf("export csv: %v", err)
	}
	records, err := csv.NewReader(&csvBuf).ReadAll()
	if err != nil {
		t.Fatalf("parse exported csv: %v", err)
	}
	if len(records) != 3 { // header + 2 rows
		t.Errorf("csv rows = %d, want 3", len(records))
	}

	var jsonBuf bytes.Buffer
	if err := l.ExportJSON(&jsonBuf, PeriodAll, now); err != nil {
		t.Fatalf("export json: %v", err)
	}
	var decoded []Entry
	if err := json.Unmarshal(jsonBuf.Bytes(), &decoded); err != nil {
		t.Fatalf("parse exported json: %v", err)
	}
	if len(decoded) != 2 || decoded[0].Model != "claude-4-sonnet" {
		t.Errorf("expected newest-first JSON export, got %+v", decoded)
	}
}
