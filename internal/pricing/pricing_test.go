package pricing

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

func almostEqual(a, b, tol float64) bool {
	return math.Abs(a-b) <= tol
}

func TestCalculateStandardModels(t *testing.T) {
	cat := NewCatalog()

	// GPT-5: $1.25 / 1M input, $10.00 / 1M output
	bd, err := cat.Calculate("gpt-5", 100_000, 0, 20_000)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !bd.KnownModel || bd.Provider != "openai" {
		t.Fatalf("unexpected model resolution: %+v", bd)
	}
	// 0.1 * 1.25 = 0.125; 0.02 * 10 = 0.20 => 0.325
	if !almostEqual(bd.TotalCostUSD, 0.325, 1e-8) {
		t.Errorf("gpt-5 cost = %v, want 0.325", bd.TotalCostUSD)
	}

	// Claude 4 Sonnet: $3.00 / 1M input, $15.00 / 1M output
	bd2, err := cat.Calculate("claude-4-sonnet", 50_000, 0, 10_000)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// 0.05 * 3 = 0.15; 0.01 * 15 = 0.15 => 0.30
	if !almostEqual(bd2.TotalCostUSD, 0.30, 1e-8) {
		t.Errorf("claude-4-sonnet cost = %v, want 0.30", bd2.TotalCostUSD)
	}
}

func TestCalculateWithCachedTokensAndSavings(t *testing.T) {
	cat := NewCatalog()

	// Claude 4 Opus: $15 input, $1.50 cached, $75 output
	// Input 100k total with 80k cached => 20k uncached ($0.30) + 80k cached ($0.12) + 10k output ($0.75) = $1.17
	// Cache savings: 80k * ($15 - $1.50) / 1M = $1.08
	bd, err := cat.Calculate("claude-4-opus", 100_000, 80_000, 10_000)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if bd.UncachedInputTokens != 20_000 || bd.CachedInputTokens != 80_000 {
		t.Errorf("unexpected token split: %+v", bd)
	}
	if !almostEqual(bd.InputCostUSD, 0.30, 1e-8) {
		t.Errorf("input cost = %v, want 0.30", bd.InputCostUSD)
	}
	if !almostEqual(bd.CachedInputCostUSD, 0.12, 1e-8) {
		t.Errorf("cached cost = %v, want 0.12", bd.CachedInputCostUSD)
	}
	if !almostEqual(bd.OutputCostUSD, 0.75, 1e-8) {
		t.Errorf("output cost = %v, want 0.75", bd.OutputCostUSD)
	}
	if !almostEqual(bd.TotalCostUSD, 1.17, 1e-8) {
		t.Errorf("total cost = %v, want 1.17", bd.TotalCostUSD)
	}
	if !almostEqual(bd.CacheSavingsUSD, 1.08, 1e-8) {
		t.Errorf("cache savings = %v, want 1.08", bd.CacheSavingsUSD)
	}

	// Cached exceeding input should clamp safely to input.
	clamped, err := cat.Calculate("gpt-5", 1_000, 5_000, 500)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if clamped.CachedInputTokens != 1_000 || clamped.UncachedInputTokens != 0 {
		t.Errorf("expected cached tokens clamped to 1000, got %+v", clamped)
	}
}

func TestLocalOllamaFreeModels(t *testing.T) {
	cat := NewCatalog()

	for _, id := range []string{"ollama/llama3.3", "ollama/custom-dev-model", "local/qwen3-32b"} {
		bd, err := cat.Calculate(id, 500_000, 0, 100_000)
		if err != nil {
			t.Fatalf("model %s error: %v", id, err)
		}
		if !bd.KnownModel || bd.Provider != "ollama" || bd.TotalCostUSD != 0 {
			t.Errorf("expected free local ollama model for %s, got %+v", id, bd)
		}
	}
}

func TestAliasesAndVersionedPrefixes(t *testing.T) {
	cat := NewCatalog()

	cases := []struct {
		input string
		want  string
	}{
		{"gpt-5-2026-01-15", "gpt-5"},
		{"gpt-5-mini-2026-03-01", "gpt-5-mini"},
		{"claude-sonnet-4-20260219", "claude-4-sonnet"},
		{"models/gemini-2.5-flash", "gemini-2.5-flash"},
		{"deepseek-reasoner", "deepseek-r1"},
		{"openai/o4-mini-2026-04-16", "o4-mini"},
	}

	for _, tc := range cases {
		m, ok := cat.Lookup(tc.input)
		if !ok {
			t.Errorf("Lookup(%q) failed", tc.input)
			continue
		}
		if m.ID != tc.want {
			t.Errorf("Lookup(%q) = %q, want %q", tc.input, m.ID, tc.want)
		}
	}
}

func TestCustomOverridesAndFile(t *testing.T) {
	cat := NewCatalog()
	dir := t.TempDir()
	path := filepath.Join(dir, "pricing-overrides.json")

	content := `{
		"my-enterprise-llm": {
			"provider": "custom",
			"display_name": "Enterprise LLM",
			"input_per_million": 5.0,
			"cached_input_per_million": 1.0,
			"output_per_million": 20.0,
			"context_window": 128000
		}
	}`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write override file: %v", err)
	}

	if err := cat.LoadOverridesFile(path); err != nil {
		t.Fatalf("load overrides: %v", err)
	}

	bd, err := cat.Calculate("my-enterprise-llm", 200_000, 100_000, 50_000)
	if err != nil {
		t.Fatalf("calculate override: %v", err)
	}
	// 100k * 5/1M = 0.50; 100k * 1/1M = 0.10; 50k * 20/1M = 1.00 => 1.60
	if !bd.KnownModel || !almostEqual(bd.TotalCostUSD, 1.60, 1e-8) {
		t.Errorf("override cost = %+v, want 1.60", bd)
	}
}

func TestValidationAndTokenHeuristic(t *testing.T) {
	cat := NewCatalog()
	if _, err := cat.Calculate("gpt-5", -1, 0, 10); err == nil {
		t.Error("expected error for negative input tokens")
	}
	if err := cat.SetOverride(ModelPrice{ID: "bad", InputPerMillion: -1}); err == nil {
		t.Error("expected error for negative override price")
	}

	if got := EstimateTokensFromText(""); got != 0 {
		t.Errorf("empty text tokens = %d, want 0", got)
	}
	if got := EstimateTokensFromText("Hello world from tokencost-guard!"); got < 5 {
		t.Errorf("expected reasonable token heuristic >= 5, got %d", got)
	}
}
