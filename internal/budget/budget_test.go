package budget

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestPolicyPersistenceAndValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "budget.json")
	m, err := Open(path)
	if err != nil {
		t.Fatalf("open budget: %v", err)
	}

	// Reject invalid policies.
	if err := m.SetPolicy(Policy{DailyLimitUSD: -5}); err == nil {
		t.Error("expected error for negative daily limit")
	}
	if err := m.SetPolicy(Policy{DailyLimitUSD: 100, MonthlyLimitUSD: 50}); err == nil {
		t.Error("expected error when daily limit exceeds monthly limit")
	}
	if err := m.SetPolicy(Policy{DailyLimitUSD: 10, WarningThreshold: 1.5}); err == nil {
		t.Error("expected error for warning threshold > 1.0")
	}

	// Save valid policy and reload.
	want := Policy{
		DailyLimitUSD:    12.50,
		MonthlyLimitUSD:  200.00,
		WarningThreshold: 0.80,
		Strict:           true,
	}
	if err := m.SetPolicy(want); err != nil {
		t.Fatalf("set policy: %v", err)
	}

	reloaded, err := Open(path)
	if err != nil {
		t.Fatalf("reopen budget: %v", err)
	}
	got := reloaded.Policy()
	if got.DailyLimitUSD != want.DailyLimitUSD || got.MonthlyLimitUSD != want.MonthlyLimitUSD || !got.Strict {
		t.Fatalf("reloaded policy mismatch: got %+v, want %+v", got, want)
	}
}

func TestEvaluateSoftWarningAndHardStop(t *testing.T) {
	p := Policy{
		DailyLimitUSD:    10.00,
		MonthlyLimitUSD:  100.00,
		WarningThreshold: 0.80,
		Strict:           false,
	}

	// Under 80%: OK
	stOK := EvaluatePolicy(p, 5.00, 30.00)
	if stOK.State != StateOK || stOK.Blocked || len(stOK.Warnings) != 0 {
		t.Errorf("expected OK state, got %+v", stOK)
	}

	// At 80% daily: Warning
	stWarn := EvaluatePolicy(p, 8.20, 40.00)
	if stWarn.State != StateWarning || stWarn.Blocked || len(stWarn.Warnings) != 1 {
		t.Errorf("expected Warning state, got %+v", stWarn)
	}

	// Exceeded in soft mode: Exceeded but NOT blocked
	stSoftEx := EvaluatePolicy(p, 11.00, 40.00)
	if stSoftEx.State != StateExceeded || stSoftEx.ExceededScope != "daily" || stSoftEx.Blocked {
		t.Errorf("expected soft exceeded (not blocked), got %+v", stSoftEx)
	}

	// Exceeded in strict mode: Blocked = true
	p.Strict = true
	stHard := EvaluatePolicy(p, 11.00, 105.00)
	if stHard.State != StateExceeded || stHard.ExceededScope != "daily+monthly" || !stHard.Blocked {
		t.Errorf("expected strict blocked daily+monthly, got %+v", stHard)
	}
}

func TestViolationResponseFormat(t *testing.T) {
	st := EvaluatePolicy(Policy{
		DailyLimitUSD:   10.0,
		MonthlyLimitUSD: 100.0,
		Strict:          true,
	}, 10.50, 42.0)

	resp := BuildViolationResponse(st)
	if resp.Error.Code != "budget_exceeded" {
		t.Errorf("code = %q, want budget_exceeded", resp.Error.Code)
	}
	if resp.Error.Scope != "daily" {
		t.Errorf("scope = %q, want daily", resp.Error.Scope)
	}
	if !strings.Contains(resp.Error.Message, "Strict daily LLM budget exceeded") {
		t.Errorf("unexpected message: %q", resp.Error.Message)
	}
}
