package dashboard

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FrizenSQD/tokencost-guard/internal/budget"
	"github.com/FrizenSQD/tokencost-guard/internal/ledger"
	"github.com/FrizenSQD/tokencost-guard/internal/pricing"
	"github.com/FrizenSQD/tokencost-guard/internal/proxy"
)

func newTestDashboard(t *testing.T, upstreamURL string) (*Server, *ledger.Ledger, *budget.Manager) {
	t.Helper()
	dir := t.TempDir()
	cat := pricing.NewCatalog()
	led, err := ledger.Open(filepath.Join(dir, "usage.jsonl"))
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	bm, err := budget.Open(filepath.Join(dir, "budget.json"))
	if err != nil {
		t.Fatalf("open budget: %v", err)
	}
	now := time.Date(2026, 8, 10, 15, 0, 0, 0, time.UTC)

	var gp *proxy.GuardProxy
	if upstreamURL != "" {
		gp, err = proxy.New(proxy.Options{
			UpstreamURL: upstreamURL,
			Catalog:     cat,
			Ledger:      led,
			Budget:      bm,
			NowFunc:     func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("new proxy: %v", err)
		}
	}

	srv, err := NewServer(Config{
		Catalog: cat,
		Ledger:  led,
		Budget:  bm,
		Proxy:   gp,
		Version: "1.0.0-test",
		NowFunc: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	return srv, led, bm
}

func TestDashboardServesEmbeddedHTMLAndHealth(t *testing.T) {
	srv, _, _ := newTestDashboard(t, "")

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "tokencost-guard") {
		t.Errorf("embedded HTML missing app title")
	}

	recH := httptest.NewRecorder()
	srv.ServeHTTP(recH, httptest.NewRequest(http.MethodGet, "/health", nil))
	if recH.Code != http.StatusOK {
		t.Fatalf("GET /health status = %d, want 200", recH.Code)
	}
	var health map[string]any
	if err := json.Unmarshal(recH.Body.Bytes(), &health); err != nil {
		t.Fatalf("decode health: %v", err)
	}
	if health["status"] != "ok" || health["version"] != "1.0.0-test" {
		t.Errorf("unexpected health payload: %+v", health)
	}
}

func TestDashboardModelsAndEstimateAPI(t *testing.T) {
	srv, _, _ := newTestDashboard(t, "")

	recM := httptest.NewRecorder()
	srv.ServeHTTP(recM, httptest.NewRequest(http.MethodGet, "/api/models", nil))
	if recM.Code != http.StatusOK {
		t.Fatalf("GET /api/models status = %d", recM.Code)
	}
	var modelsResp struct {
		Count  int                  `json:"count"`
		Models []pricing.ModelPrice `json:"models"`
	}
	if err := json.Unmarshal(recM.Body.Bytes(), &modelsResp); err != nil {
		t.Fatalf("decode models: %v", err)
	}
	if modelsResp.Count < 14 {
		t.Errorf("expected at least 14 models in 2026 catalog, got %d", modelsResp.Count)
	}

	recE := httptest.NewRecorder()
	srv.ServeHTTP(recE, httptest.NewRequest(http.MethodGet, "/api/estimate?model=gpt-5&input=100000&cached=50000&output=10000", nil))
	if recE.Code != http.StatusOK {
		t.Fatalf("GET /api/estimate status = %d, body=%s", recE.Code, recE.Body.String())
	}
	var bd pricing.CostBreakdown
	if err := json.Unmarshal(recE.Body.Bytes(), &bd); err != nil {
		t.Fatalf("decode estimate: %v", err)
	}
	if !bd.KnownModel || bd.TotalCostUSD <= 0 || bd.CacheSavingsUSD <= 0 {
		t.Errorf("unexpected estimate breakdown: %+v", bd)
	}
}

func TestDashboardLogStatsEntriesAndExportAPI(t *testing.T) {
	srv, _, _ := newTestDashboard(t, "")

	// POST /api/log
	payload := `{"model":"claude-4-sonnet","input_tokens":50000,"cached_input_tokens":20000,"output_tokens":5000,"project":"ci-bot"}`
	recLog := httptest.NewRecorder()
	srv.ServeHTTP(recLog, httptest.NewRequest(http.MethodPost, "/api/log", strings.NewReader(payload)))
	if recLog.Code != http.StatusCreated {
		t.Fatalf("POST /api/log status = %d, body=%s", recLog.Code, recLog.Body.String())
	}

	// GET /api/stats?period=today
	recStats := httptest.NewRecorder()
	srv.ServeHTTP(recStats, httptest.NewRequest(http.MethodGet, "/api/stats?period=today", nil))
	if recStats.Code != http.StatusOK {
		t.Fatalf("GET /api/stats status = %d", recStats.Code)
	}
	var statsResp struct {
		Stats  ledger.Stats  `json:"stats"`
		Budget budget.Status `json:"budget"`
	}
	if err := json.Unmarshal(recStats.Body.Bytes(), &statsResp); err != nil {
		t.Fatalf("decode stats: %v", err)
	}
	if statsResp.Stats.TotalRequests != 1 || statsResp.Stats.TotalCostUSD <= 0 {
		t.Errorf("unexpected stats: %+v", statsResp.Stats)
	}

	// GET /api/entries?provider=anthropic
	recEntries := httptest.NewRecorder()
	srv.ServeHTTP(recEntries, httptest.NewRequest(http.MethodGet, "/api/entries?provider=anthropic", nil))
	if recEntries.Code != http.StatusOK {
		t.Fatalf("GET /api/entries status = %d", recEntries.Code)
	}
	var entriesResp struct {
		Count   int            `json:"count"`
		Entries []ledger.Entry `json:"entries"`
	}
	if err := json.Unmarshal(recEntries.Body.Bytes(), &entriesResp); err != nil {
		t.Fatalf("decode entries: %v", err)
	}
	if entriesResp.Count != 1 || entriesResp.Entries[0].Project != "ci-bot" {
		t.Errorf("unexpected entries: %+v", entriesResp)
	}

	// GET /api/export?format=csv
	recCSV := httptest.NewRecorder()
	srv.ServeHTTP(recCSV, httptest.NewRequest(http.MethodGet, "/api/export?format=csv&period=all", nil))
	if recCSV.Code != http.StatusOK || !strings.Contains(recCSV.Body.String(), "claude-4-sonnet") {
		t.Errorf("unexpected CSV export: code=%d body=%s", recCSV.Code, recCSV.Body.String())
	}
}

func TestDashboardBudgetAndDemoAPI(t *testing.T) {
	srv, led, _ := newTestDashboard(t, "")

	// POST /api/budget
	body := bytes.NewBufferString(`{"daily_limit_usd":15,"monthly_limit_usd":150,"warning_threshold":0.8,"strict":true}`)
	recSet := httptest.NewRecorder()
	srv.ServeHTTP(recSet, httptest.NewRequest(http.MethodPost, "/api/budget", body))
	if recSet.Code != http.StatusOK {
		t.Fatalf("POST /api/budget status = %d, body=%s", recSet.Code, recSet.Body.String())
	}

	// GET /api/budget
	recGet := httptest.NewRecorder()
	srv.ServeHTTP(recGet, httptest.NewRequest(http.MethodGet, "/api/budget", nil))
	var st budget.Status
	if err := json.Unmarshal(recGet.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode budget: %v", err)
	}
	if st.Policy.DailyLimitUSD != 15 || !st.Policy.Strict {
		t.Errorf("unexpected saved budget: %+v", st.Policy)
	}

	// POST /api/demo
	recDemo := httptest.NewRecorder()
	srv.ServeHTTP(recDemo, httptest.NewRequest(http.MethodPost, "/api/demo", nil))
	if recDemo.Code != http.StatusOK {
		t.Fatalf("POST /api/demo status = %d, body=%s", recDemo.Code, recDemo.Body.String())
	}
	if led.Count() < 15 {
		t.Errorf("expected demo seed to write >= 15 entries, got %d", led.Count())
	}
}

func TestDashboardMountedProxyRoutes(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"gpt-5","usage":{"prompt_tokens":2000,"completion_tokens":500}}`)
	}))
	defer upstream.Close()

	srv, led, _ := newTestDashboard(t, upstream.URL)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	resp, err := http.Post(ts.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"gpt-5"}`))
	if err != nil {
		t.Fatalf("proxy via dashboard failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || led.Count() != 1 {
		t.Fatalf("expected proxied call logged via /v1/, status=%d count=%d", resp.StatusCode, led.Count())
	}

	resp2, err := http.Post(ts.URL+"/proxy/v1/chat/completions", "application/json", strings.NewReader(`{"model":"gpt-5"}`))
	if err != nil {
		t.Fatalf("proxy via /proxy/ prefix failed: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || led.Count() != 2 {
		t.Fatalf("expected proxied call logged via /proxy/, status=%d count=%d", resp2.StatusCode, led.Count())
	}
}
