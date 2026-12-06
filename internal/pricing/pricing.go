package pricing

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
)

const tokensPerMillion = 1_000_000.0

// ModelPrice describes per-million-token USD pricing for an LLM model.
type ModelPrice struct {
	ID                    string  `json:"id"`
	Provider              string  `json:"provider"`
	DisplayName           string  `json:"display_name"`
	InputPerMillion       float64 `json:"input_per_million"`
	CachedInputPerMillion float64 `json:"cached_input_per_million"`
	OutputPerMillion      float64 `json:"output_per_million"`
	ContextWindow         int     `json:"context_window"`
	LocalFree             bool    `json:"local_free"`
	Notes                 string  `json:"notes,omitempty"`
}

// CostBreakdown contains itemized USD costs for a single LLM interaction.
type CostBreakdown struct {
	ModelID              string  `json:"model_id"`
	ResolvedModelID      string  `json:"resolved_model_id"`
	Provider             string  `json:"provider"`
	InputTokens          int64   `json:"input_tokens"`
	CachedInputTokens    int64   `json:"cached_input_tokens"`
	UncachedInputTokens  int64   `json:"uncached_input_tokens"`
	OutputTokens         int64   `json:"output_tokens"`
	TotalTokens          int64   `json:"total_tokens"`
	InputCostUSD         float64 `json:"input_cost_usd"`
	CachedInputCostUSD   float64 `json:"cached_input_cost_usd"`
	OutputCostUSD        float64 `json:"output_cost_usd"`
	TotalCostUSD         float64 `json:"total_cost_usd"`
	CacheSavingsUSD      float64 `json:"cache_savings_usd"`
	KnownModel           bool    `json:"known_model"`
}

// Catalog holds built-in 2026 model pricing and optional custom overrides.
type Catalog struct {
	mu      sync.RWMutex
	models  map[string]ModelPrice
	aliases map[string]string
}

// NewCatalog creates a Catalog pre-populated with 2026 pricing data.
func NewCatalog() *Catalog {
	c := &Catalog{
		models:  make(map[string]ModelPrice),
		aliases: make(map[string]string),
	}
	for _, m := range defaultModels2026() {
		c.models[strings.ToLower(m.ID)] = m
	}

	// Common API model ID aliases across OpenAI, Anthropic, Google, DeepSeek, and Ollama.
	c.aliases = map[string]string{
		"gpt-5-latest":             "gpt-5",
		"gpt-5-chat-latest":        "gpt-5",
		"gpt-4.1-latest":           "gpt-4.1",
		"claude-opus-4":            "claude-4-opus",
		"claude-opus-4-0":          "claude-4-opus",
		"claude-sonnet-4":          "claude-4-sonnet",
		"claude-sonnet-4-0":        "claude-4-sonnet",
		"claude-haiku-4":           "claude-4-haiku",
		"claude-haiku-4-0":         "claude-4-haiku",
		"claude-4-opus-latest":     "claude-4-opus",
		"claude-4-sonnet-latest":   "claude-4-sonnet",
		"claude-4-haiku-latest":    "claude-4-haiku",
		"gemini-3.0-pro":           "gemini-3-pro",
		"gemini-3-pro-preview":     "gemini-3-pro",
		"gemini-2.5-pro-preview":   "gemini-2.5-pro",
		"gemini-2.5-flash-preview": "gemini-2.5-flash",
		"deepseek-reasoner":        "deepseek-r1",
		"deepseek-chat":            "deepseek-v3",
		"llama3.3":                 "ollama/llama3.3",
		"qwen3":                    "ollama/qwen3",
	}

	return c
}

func defaultModels2026() []ModelPrice {
	return []ModelPrice{
		// OpenAI (2026 lineup)
		{
			ID:                    "gpt-5",
			Provider:              "openai",
			DisplayName:           "OpenAI GPT-5",
			InputPerMillion:       1.25,
			CachedInputPerMillion: 0.125,
			OutputPerMillion:      10.00,
			ContextWindow:         400_000,
			Notes:                 "Flagship frontier coding & agentic model",
		},
		{
			ID:                    "gpt-5-mini",
			Provider:              "openai",
			DisplayName:           "OpenAI GPT-5 mini",
			InputPerMillion:       0.25,
			CachedInputPerMillion: 0.025,
			OutputPerMillion:      2.00,
			ContextWindow:         400_000,
			Notes:                 "Fast low-cost general purpose model",
		},
		{
			ID:                    "gpt-4.1",
			Provider:              "openai",
			DisplayName:           "OpenAI GPT-4.1",
			InputPerMillion:       2.00,
			CachedInputPerMillion: 0.50,
			OutputPerMillion:      8.00,
			ContextWindow:         1_047_576,
			Notes:                 "1M context instruction-following model",
		},
		{
			ID:                    "gpt-4.1-mini",
			Provider:              "openai",
			DisplayName:           "OpenAI GPT-4.1 mini",
			InputPerMillion:       0.40,
			CachedInputPerMillion: 0.10,
			OutputPerMillion:      1.60,
			ContextWindow:         1_047_576,
			Notes:                 "1M context cost-optimized workhorse",
		},
		{
			ID:                    "o3",
			Provider:              "openai",
			DisplayName:           "OpenAI o3",
			InputPerMillion:       2.00,
			CachedInputPerMillion: 0.50,
			OutputPerMillion:      8.00,
			ContextWindow:         200_000,
			Notes:                 "Deep reasoning model",
		},
		{
			ID:                    "o4-mini",
			Provider:              "openai",
			DisplayName:           "OpenAI o4-mini",
			InputPerMillion:       1.10,
			CachedInputPerMillion: 0.275,
			OutputPerMillion:      4.40,
			ContextWindow:         200_000,
			Notes:                 "Fast stem & tool-use reasoning model",
		},

		// Anthropic (Claude 4 family)
		{
			ID:                    "claude-4-opus",
			Provider:              "anthropic",
			DisplayName:           "Anthropic Claude 4 Opus",
			InputPerMillion:       15.00,
			CachedInputPerMillion: 1.50,
			OutputPerMillion:      75.00,
			ContextWindow:         200_000,
			Notes:                 "Maximum capability architecture & research model",
		},
		{
			ID:                    "claude-4-sonnet",
			Provider:              "anthropic",
			DisplayName:           "Anthropic Claude 4 Sonnet",
			InputPerMillion:       3.00,
			CachedInputPerMillion: 0.30,
			OutputPerMillion:      15.00,
			ContextWindow:         200_000,
			Notes:                 "Balanced high-throughput coding & agent model",
		},
		{
			ID:                    "claude-4-haiku",
			Provider:              "anthropic",
			DisplayName:           "Anthropic Claude 4 Haiku",
			InputPerMillion:       0.80,
			CachedInputPerMillion: 0.08,
			OutputPerMillion:      4.00,
			ContextWindow:         200_000,
			Notes:                 "Sub-second classification & lightweight tasks",
		},

		// Google (Gemini 2.5 & 3)
		{
			ID:                    "gemini-3-pro",
			Provider:              "google",
			DisplayName:           "Google Gemini 3 Pro",
			InputPerMillion:       2.00,
			CachedInputPerMillion: 0.20,
			OutputPerMillion:      12.00,
			ContextWindow:         2_000_000,
			Notes:                 "Next-gen multimodal 2M context flagship",
		},
		{
			ID:                    "gemini-2.5-pro",
			Provider:              "google",
			DisplayName:           "Google Gemini 2.5 Pro",
			InputPerMillion:       1.25,
			CachedInputPerMillion: 0.3125,
			OutputPerMillion:      10.00,
			ContextWindow:         1_048_576,
			Notes:                 "1M context coding & reasoning model",
		},
		{
			ID:                    "gemini-2.5-flash",
			Provider:              "google",
			DisplayName:           "Google Gemini 2.5 Flash",
			InputPerMillion:       0.30,
			CachedInputPerMillion: 0.075,
			OutputPerMillion:      2.50,
			ContextWindow:         1_048_576,
			Notes:                 "High-speed price/performance leader",
		},

		// DeepSeek
		{
			ID:                    "deepseek-r1",
			Provider:              "deepseek",
			DisplayName:           "DeepSeek R1",
			InputPerMillion:       0.55,
			CachedInputPerMillion: 0.14,
			OutputPerMillion:      2.19,
			ContextWindow:         128_000,
			Notes:                 "Open-weight reasoning API model",
		},
		{
			ID:                    "deepseek-v3",
			Provider:              "deepseek",
			DisplayName:           "DeepSeek V3",
			InputPerMillion:       0.27,
			CachedInputPerMillion: 0.07,
			OutputPerMillion:      1.10,
			ContextWindow:         128_000,
			Notes:                 "High-efficiency MoE general chat model",
		},

		// Local Ollama (free)
		{
			ID:                    "ollama/llama3.3",
			Provider:              "ollama",
			DisplayName:           "Ollama Llama 3.3 (Local)",
			InputPerMillion:       0,
			CachedInputPerMillion: 0,
			OutputPerMillion:      0,
			ContextWindow:         128_000,
			LocalFree:             true,
			Notes:                 "Local inference — $0 API cost",
		},
		{
			ID:                    "ollama/qwen3",
			Provider:              "ollama",
			DisplayName:           "Ollama Qwen 3 (Local)",
			InputPerMillion:       0,
			CachedInputPerMillion: 0,
			OutputPerMillion:      0,
			ContextWindow:         128_000,
			LocalFree:             true,
			Notes:                 "Local inference — $0 API cost",
		},
		{
			ID:                    "ollama/deepseek-r1",
			Provider:              "ollama",
			DisplayName:           "Ollama DeepSeek R1 (Local)",
			InputPerMillion:       0,
			CachedInputPerMillion: 0,
			OutputPerMillion:      0,
			ContextWindow:         128_000,
			LocalFree:             true,
			Notes:                 "Local inference — $0 API cost",
		},
	}
}

// SetOverride inserts or replaces a model price entry at runtime.
func (c *Catalog) SetOverride(price ModelPrice) error {
	id := strings.TrimSpace(price.ID)
	if id == "" {
		return errors.New("pricing: model id is required")
	}
	if price.InputPerMillion < 0 || price.CachedInputPerMillion < 0 || price.OutputPerMillion < 0 {
		return errors.New("pricing: token prices cannot be negative")
	}
	price.ID = id
	if price.Provider == "" {
		price.Provider = InferProvider(id)
	}
	if price.DisplayName == "" {
		price.DisplayName = id
	}
	if price.InputPerMillion == 0 && price.OutputPerMillion == 0 && price.CachedInputPerMillion == 0 {
		price.LocalFree = true
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.models[strings.ToLower(id)] = price
	return nil
}

// LoadOverridesFile loads custom model prices from a JSON file if it exists.
// The JSON file may contain either an array of ModelPrice or an object mapping model ID -> ModelPrice.
func (c *Catalog) LoadOverridesFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("pricing: read overrides file: %w", err)
	}

	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return nil
	}

	if strings.HasPrefix(trimmed, "[") {
		var list []ModelPrice
		if err := json.Unmarshal(data, &list); err != nil {
			return fmt.Errorf("pricing: parse overrides array: %w", err)
		}
		for _, item := range list {
			if err := c.SetOverride(item); err != nil {
				return err
			}
		}
		return nil
	}

	var byID map[string]ModelPrice
	if err := json.Unmarshal(data, &byID); err != nil {
		return fmt.Errorf("pricing: parse overrides map: %w", err)
	}
	for id, item := range byID {
		if item.ID == "" {
			item.ID = id
		}
		if err := c.SetOverride(item); err != nil {
			return err
		}
	}
	return nil
}

// Lookup resolves a model ID (exact, alias, versioned prefix, or local ollama/ prefix).
func (c *Catalog) Lookup(modelID string) (ModelPrice, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	normalized := normalizeModelID(modelID)
	if normalized == "" {
		return ModelPrice{}, false
	}

	if m, ok := c.models[normalized]; ok {
		return m, true
	}

	if target, ok := c.aliases[normalized]; ok {
		if m, exists := c.models[target]; exists {
			return m, true
		}
	}

	// Handle versioned snapshots like "gpt-5-2026-01-15", "claude-sonnet-4-20260219",
	// "gpt-4.1-mini-2026-04-14", or "gemini-2.5-flash-002".
	if resolved, ok := c.matchPrefixLocked(normalized); ok {
		return resolved, true
	}

	// Any ollama/* or local/* model is treated as local free ($0).
	if strings.HasPrefix(normalized, "ollama/") || strings.HasPrefix(normalized, "local/") {
		return ModelPrice{
			ID:          strings.TrimSpace(modelID),
			Provider:    "ollama",
			DisplayName: strings.TrimSpace(modelID) + " (Local)",
			LocalFree:   true,
			Notes:       "Local inference — $0 API cost",
		}, true
	}

	return ModelPrice{}, false
}

func (c *Catalog) matchPrefixLocked(normalized string) (ModelPrice, bool) {
	// Check longer IDs first so "gpt-5-mini-2026" matches "gpt-5-mini" instead of "gpt-5".
	keys := make([]string, 0, len(c.models)+len(c.aliases))
	for k := range c.models {
		keys = append(keys, k)
	}
	for k := range c.aliases {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})

	for _, key := range keys {
		if strings.HasPrefix(normalized, key+"-") || strings.HasPrefix(normalized, key+":") || strings.HasPrefix(normalized, key+"@") {
			if m, ok := c.models[key]; ok {
				return m, true
			}
			if target, ok := c.aliases[key]; ok {
				if m, exists := c.models[target]; exists {
					return m, true
				}
			}
		}
	}
	return ModelPrice{}, false
}

// List returns all catalog models sorted by provider and model ID.
func (c *Catalog) List(providerFilter string) []ModelPrice {
	c.mu.RLock()
	defer c.mu.RUnlock()

	filter := strings.ToLower(strings.TrimSpace(providerFilter))
	out := make([]ModelPrice, 0, len(c.models))
	for _, m := range c.models {
		if filter != "" && strings.ToLower(m.Provider) != filter {
			continue
		}
		out = append(out, m)
	}

	providerOrder := map[string]int{
		"openai":    1,
		"anthropic": 2,
		"google":    3,
		"deepseek":  4,
		"ollama":    5,
	}

	slices.SortFunc(out, func(a, b ModelPrice) int {
		pa := providerOrder[strings.ToLower(a.Provider)]
		pb := providerOrder[strings.ToLower(b.Provider)]
		if pa == 0 {
			pa = 99
		}
		if pb == 0 {
			pb = 99
		}
		if pa != pb {
			return pa - pb
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

// Calculate computes itemized USD costs for the given model and token counts.
// inputTokens represents total prompt/input tokens; cachedInputTokens is the subset
// served from prompt cache (clamped to [0, inputTokens]).
func (c *Catalog) Calculate(modelID string, inputTokens, cachedInputTokens, outputTokens int64) (CostBreakdown, error) {
	if inputTokens < 0 || cachedInputTokens < 0 || outputTokens < 0 {
		return CostBreakdown{}, errors.New("pricing: token counts cannot be negative")
	}

	if cachedInputTokens > inputTokens {
		cachedInputTokens = inputTokens
	}
	uncached := inputTokens - cachedInputTokens

	breakdown := CostBreakdown{
		ModelID:             strings.TrimSpace(modelID),
		InputTokens:         inputTokens,
		CachedInputTokens:   cachedInputTokens,
		UncachedInputTokens: uncached,
		OutputTokens:        outputTokens,
		TotalTokens:         inputTokens + outputTokens,
	}

	price, ok := c.Lookup(modelID)
	if !ok {
		breakdown.Provider = InferProvider(modelID)
		breakdown.ResolvedModelID = breakdown.ModelID
		breakdown.KnownModel = false
		return breakdown, nil
	}

	inputCost := (float64(uncached) / tokensPerMillion) * price.InputPerMillion
	cachedCost := (float64(cachedInputTokens) / tokensPerMillion) * price.CachedInputPerMillion
	outputCost := (float64(outputTokens) / tokensPerMillion) * price.OutputPerMillion
	fullPriceCached := (float64(cachedInputTokens) / tokensPerMillion) * price.InputPerMillion
	savings := math.Max(0, fullPriceCached-cachedCost)

	breakdown.ResolvedModelID = price.ID
	breakdown.Provider = price.Provider
	breakdown.InputCostUSD = roundUSD(inputCost)
	breakdown.CachedInputCostUSD = roundUSD(cachedCost)
	breakdown.OutputCostUSD = roundUSD(outputCost)
	breakdown.TotalCostUSD = roundUSD(inputCost + cachedCost + outputCost)
	breakdown.CacheSavingsUSD = roundUSD(savings)
	breakdown.KnownModel = true
	return breakdown, nil
}

// EstimateTokensFromText provides a fast local token count heuristic (~4 chars/token).
func EstimateTokensFromText(text string) int64 {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return 0
	}
	runes := int64(len([]rune(trimmed)))
	tokens := (runes + 3) / 4
	if tokens < 1 {
		return 1
	}
	return tokens
}

// InferProvider guesses the provider name from a model identifier.
func InferProvider(modelID string) string {
	m := normalizeModelID(modelID)
	switch {
	case strings.HasPrefix(m, "gpt-"), strings.HasPrefix(m, "o1"), strings.HasPrefix(m, "o3"), strings.HasPrefix(m, "o4"), strings.HasPrefix(m, "chatgpt-"):
		return "openai"
	case strings.HasPrefix(m, "claude"):
		return "anthropic"
	case strings.HasPrefix(m, "gemini"), strings.HasPrefix(m, "gemma"):
		return "google"
	case strings.HasPrefix(m, "deepseek"):
		return "deepseek"
	case strings.HasPrefix(m, "ollama/"), strings.HasPrefix(m, "local/"), strings.HasPrefix(m, "llama"), strings.HasPrefix(m, "qwen"), strings.HasPrefix(m, "mistral"):
		return "ollama"
	default:
		return "custom"
	}
}

func normalizeModelID(modelID string) string {
	m := strings.ToLower(strings.TrimSpace(modelID))
	// Strip Google Gemini API prefix "models/" if present.
	m = strings.TrimPrefix(m, "models/")
	// Strip provider prefix like "openai/gpt-5" or "anthropic/claude-4-sonnet",
	// while keeping "ollama/" and "local/" explicit.
	for _, prefix := range []string{"openai/", "anthropic/", "google/", "deepseek/"} {
		if strings.HasPrefix(m, prefix) {
			m = strings.TrimPrefix(m, prefix)
			break
		}
	}
	return m
}

func roundUSD(v float64) float64 {
	const precision = 1e8
	return math.Round(v*precision) / precision
}
