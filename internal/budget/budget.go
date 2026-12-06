package budget

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const DefaultWarningThreshold = 0.80

const (
	StateOK       = "ok"
	StateWarning  = "warning"
	StateExceeded = "exceeded"
)

// Policy defines daily and monthly spend limits and enforcement mode.
type Policy struct {
	DailyLimitUSD    float64   `json:"daily_limit_usd"`
	MonthlyLimitUSD  float64   `json:"monthly_limit_usd"`
	WarningThreshold float64   `json:"warning_threshold"`
	Strict           bool      `json:"strict"`
	UpdatedAt        time.Time `json:"updated_at,omitempty"`
}

// Status represents a real-time evaluation of spend against the active budget policy.
type Status struct {
	Policy             Policy   `json:"policy"`
	DailySpentUSD      float64  `json:"daily_spent_usd"`
	MonthlySpentUSD    float64  `json:"monthly_spent_usd"`
	DailyUtilization   float64  `json:"daily_utilization"`
	MonthlyUtilization float64  `json:"monthly_utilization"`
	DailyRemainingUSD  float64  `json:"daily_remaining_usd"`
	MonthlyRemainingUSD float64 `json:"monthly_remaining_usd"`
	State              string   `json:"state"`
	ExceededScope      string   `json:"exceeded_scope,omitempty"`
	Blocked            bool     `json:"blocked"`
	Warnings           []string `json:"warnings,omitempty"`
}

// ViolationResponse is the structured JSON body returned with HTTP 429 when strict mode blocks a call.
type ViolationResponse struct {
	Error ViolationDetail `json:"error"`
}

// ViolationDetail mirrors standard OpenAI-compatible error objects while adding budget telemetry.
type ViolationDetail struct {
	Code            string  `json:"code"`
	Type            string  `json:"type"`
	Message         string  `json:"message"`
	Scope           string  `json:"scope"`
	DailySpentUSD   float64 `json:"daily_spent_usd"`
	DailyLimitUSD   float64 `json:"daily_limit_usd"`
	MonthlySpentUSD float64 `json:"monthly_spent_usd"`
	MonthlyLimitUSD float64 `json:"monthly_limit_usd"`
}

// Manager persists and evaluates budget policies in a thread-safe manner.
type Manager struct {
	mu     sync.RWMutex
	path   string
	policy Policy
}

// Open loads an existing budget policy from path, or initializes default policy if missing.
func Open(path string) (*Manager, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("budget: file path is required")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("budget: create directory %q: %w", dir, err)
	}

	m := &Manager{
		path: path,
		policy: Policy{
			WarningThreshold: DefaultWarningThreshold,
		},
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return m, nil
		}
		return nil, fmt.Errorf("budget: read policy %q: %w", path, err)
	}

	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return m, nil
	}

	var loaded Policy
	if err := json.Unmarshal(data, &loaded); err != nil {
		return nil, fmt.Errorf("budget: parse policy %q: %w", path, err)
	}
	if loaded.WarningThreshold <= 0 || loaded.WarningThreshold > 1 {
		loaded.WarningThreshold = DefaultWarningThreshold
	}
	m.policy = loaded
	return m, nil
}

// Path returns the budget configuration file path.
func (m *Manager) Path() string {
	return m.path
}

// Policy returns a copy of the active budget policy.
func (m *Manager) Policy() Policy {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.policy
}

// SetPolicy validates and persists a new budget policy atomically.
func (m *Manager) SetPolicy(p Policy) error {
	if p.DailyLimitUSD < 0 || p.MonthlyLimitUSD < 0 {
		return errors.New("budget: daily and monthly limits cannot be negative")
	}
	if p.WarningThreshold == 0 {
		p.WarningThreshold = DefaultWarningThreshold
	}
	if p.WarningThreshold < 0.05 || p.WarningThreshold > 1.0 {
		return errors.New("budget: warning threshold must be between 0.05 and 1.0")
	}
	if p.DailyLimitUSD > 0 && p.MonthlyLimitUSD > 0 && p.DailyLimitUSD > p.MonthlyLimitUSD {
		return errors.New("budget: daily limit cannot exceed monthly limit")
	}

	p.UpdatedAt = time.Now().UTC()

	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return fmt.Errorf("budget: marshal policy: %w", err)
	}
	raw = append(raw, '\n')

	m.mu.Lock()
	defer m.mu.Unlock()

	tmpPath := m.path + ".tmp"
	if err := os.WriteFile(tmpPath, raw, 0o644); err != nil {
		return fmt.Errorf("budget: write temp policy: %w", err)
	}
	if err := os.Rename(tmpPath, m.path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("budget: commit policy file: %w", err)
	}

	m.policy = p
	return nil
}

// Evaluate checks current daily and monthly spend against the configured policy.
func (m *Manager) Evaluate(dailySpentUSD, monthlySpentUSD float64) Status {
	policy := m.Policy()
	return EvaluatePolicy(policy, dailySpentUSD, monthlySpentUSD)
}

// EvaluatePolicy evaluates spend values against an explicit Policy without file state.
func EvaluatePolicy(policy Policy, dailySpentUSD, monthlySpentUSD float64) Status {
	threshold := policy.WarningThreshold
	if threshold <= 0 || threshold > 1 {
		threshold = DefaultWarningThreshold
	}
	policy.WarningThreshold = threshold

	st := Status{
		Policy:          policy,
		DailySpentUSD:   roundUSD(dailySpentUSD),
		MonthlySpentUSD: roundUSD(monthlySpentUSD),
		State:           StateOK,
	}

	var dailyExceeded, monthlyExceeded bool
	var dailyWarn, monthlyWarn bool

	if policy.DailyLimitUSD > 0 {
		st.DailyUtilization = roundRatio(dailySpentUSD / policy.DailyLimitUSD)
		st.DailyRemainingUSD = roundUSD(math.Max(0, policy.DailyLimitUSD-dailySpentUSD))
		if dailySpentUSD >= policy.DailyLimitUSD {
			dailyExceeded = true
			st.Warnings = append(st.Warnings,
				fmt.Sprintf("Daily budget exceeded: $%.4f / $%.2f (%.1f%%)", dailySpentUSD, policy.DailyLimitUSD, st.DailyUtilization*100))
		} else if st.DailyUtilization >= threshold {
			dailyWarn = true
			st.Warnings = append(st.Warnings,
				fmt.Sprintf("Daily budget warning: $%.4f / $%.2f (%.1f%% >= %.0f%% threshold)", dailySpentUSD, policy.DailyLimitUSD, st.DailyUtilization*100, threshold*100))
		}
	}

	if policy.MonthlyLimitUSD > 0 {
		st.MonthlyUtilization = roundRatio(monthlySpentUSD / policy.MonthlyLimitUSD)
		st.MonthlyRemainingUSD = roundUSD(math.Max(0, policy.MonthlyLimitUSD-monthlySpentUSD))
		if monthlySpentUSD >= policy.MonthlyLimitUSD {
			monthlyExceeded = true
			st.Warnings = append(st.Warnings,
				fmt.Sprintf("Monthly budget exceeded: $%.4f / $%.2f (%.1f%%)", monthlySpentUSD, policy.MonthlyLimitUSD, st.MonthlyUtilization*100))
		} else if st.MonthlyUtilization >= threshold {
			monthlyWarn = true
			st.Warnings = append(st.Warnings,
				fmt.Sprintf("Monthly budget warning: $%.4f / $%.2f (%.1f%% >= %.0f%% threshold)", monthlySpentUSD, policy.MonthlyLimitUSD, st.MonthlyUtilization*100, threshold*100))
		}
	}

	switch {
	case dailyExceeded && monthlyExceeded:
		st.State = StateExceeded
		st.ExceededScope = "daily+monthly"
	case dailyExceeded:
		st.State = StateExceeded
		st.ExceededScope = "daily"
	case monthlyExceeded:
		st.State = StateExceeded
		st.ExceededScope = "monthly"
	case dailyWarn || monthlyWarn:
		st.State = StateWarning
	default:
		st.State = StateOK
	}

	st.Blocked = st.State == StateExceeded && policy.Strict
	return st
}

// BuildViolationResponse builds an HTTP 429 JSON error object for a blocked budget status.
func BuildViolationResponse(st Status) ViolationResponse {
	scope := st.ExceededScope
	if scope == "" {
		scope = "budget"
	}

	var msg string
	switch scope {
	case "daily":
		msg = fmt.Sprintf("Strict daily LLM budget exceeded ($%.4f / $%.2f). Request blocked by tokencost-guard.", st.DailySpentUSD, st.Policy.DailyLimitUSD)
	case "monthly":
		msg = fmt.Sprintf("Strict monthly LLM budget exceeded ($%.4f / $%.2f). Request blocked by tokencost-guard.", st.MonthlySpentUSD, st.Policy.MonthlyLimitUSD)
	case "daily+monthly":
		msg = fmt.Sprintf("Strict daily ($%.4f/$%.2f) and monthly ($%.4f/$%.2f) LLM budgets exceeded. Request blocked by tokencost-guard.",
			st.DailySpentUSD, st.Policy.DailyLimitUSD, st.MonthlySpentUSD, st.Policy.MonthlyLimitUSD)
	default:
		msg = "Strict LLM budget exceeded. Request blocked by tokencost-guard."
	}

	return ViolationResponse{
		Error: ViolationDetail{
			Code:            "budget_exceeded",
			Type:            "tokencost_guard_budget_error",
			Message:         msg,
			Scope:           scope,
			DailySpentUSD:   st.DailySpentUSD,
			DailyLimitUSD:   st.Policy.DailyLimitUSD,
			MonthlySpentUSD: st.MonthlySpentUSD,
			MonthlyLimitUSD: st.Policy.MonthlyLimitUSD,
		},
	}
}

func roundUSD(v float64) float64 {
	const precision = 1e8
	return math.Round(v*precision) / precision
}

func roundRatio(v float64) float64 {
	const precision = 1e4
	return math.Round(v*precision) / precision
}
