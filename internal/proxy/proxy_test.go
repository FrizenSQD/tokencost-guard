package proxy

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FrizenSQD/tokencost-guard/internal/budget"
	"github.com/FrizenSQD/tokencost-guard/internal/ledger"
	"github.com/FrizenSQD/tokencost-guard/internal/pricing"
)

func newTestProxySetup(t *testing.T, upstreamURL string, now time.Time) (*GuardProxy, *ledger.Ledger, *budget.Manager) {
	t.Helper()
	dir := t.TempDir()
	led, err := ledger.Open(filepath.Join(dir, "usage.jsonl"))
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	bm, err := budget.Open(filepath.Join(dir, "budget.json"))
	if err != nil {
		t.Fatalf("open budget: %v", err)
	}
	gp, err := New(Options{
		UpstreamURL: upstreamURL,
		Catalog:     pricing.NewCatalog(),
		Ledger:      led,
		Budget:      bm,
		NowFunc:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("new proxy: %v", err)
	}
	return gp, led, bm
}

func TestProxyRecordsOpenAIUsageAndCachedTokens(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("upstream path = %q, want /v1/chat/completions", r.URL.Path)
		}
		if r.Header.Get("X-TokenCost-Project") != "" {
			t.Errorf("internal header X-TokenCost-Project should be stripped before upstream")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id": "chatcmpl-123",
			"model": "gpt-5",
			"choices": [{"message": {"role": "assistant", "content": "ok"}}],
			"usage": {
				"prompt_tokens": 100000,
				"completion_tokens": 20000,
				"prompt_tokens_details": {"cached_tokens": 60000}
			}
		}`)
	}))
	defer upstream.Close()

	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	gp, led, _ := newTestProxySetup(t, upstream.URL, now)
	proxySrv := httptest.NewServer(gp)
	defer proxySrv.Close()

	req, _ := http.NewRequest(http.MethodPost, proxySrv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"gpt-5","messages":[]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-TokenCost-Project", "agent-core")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("proxy request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if resp.Header.Get("X-TokenCost-Guard") != "active" {
		t.Errorf("missing X-TokenCost-Guard header")
	}
	if resp.Header.Get("X-TokenCost-Model") != "gpt-5" {
		t.Errorf("X-TokenCost-Model = %q, want gpt-5", resp.Header.Get("X-TokenCost-Model"))
	}

	entries := led.Entries(ledger.Filter{Period: ledger.PeriodAll, Now: now})
	if len(entries) != 1 {
		t.Fatalf("recorded entries = %d, want 1", len(entries))
	}
	e := entries[0]
	// GPT-5: 40k uncached ($0.05) + 60k cached ($0.0075) + 20k out ($0.20) = $0.2575
	if e.Provider != "openai" || e.Project != "agent-core" || e.CachedInputTokens != 60_000 {
		t.Errorf("unexpected entry metadata: %+v", e)
	}
	if math.Abs(e.TotalCostUSD-0.2575) > 1e-6 {
		t.Errorf("recorded cost = %v, want 0.2575", e.TotalCostUSD)
	}
}

func TestProxyRecordsAnthropicAndGeminiUsage(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/messages" {
			// Anthropic: 20k uncached + 80k cache_read = 100k input, 10k output
			_, _ = io.WriteString(w, `{
				"id": "msg_01",
				"type": "message",
				"model": "claude-4-sonnet",
				"usage": {
					"input_tokens": 20000,
					"cache_read_input_tokens": 80000,
					"output_tokens": 10000
				}
			}`)
			return
		}
		// Gemini: 100k prompt (50k cached), 10k candidates + 5k thoughts = 15k output
		_, _ = io.WriteString(w, `{
			"modelVersion": "gemini-2.5-flash",
			"usageMetadata": {
				"promptTokenCount": 100000,
				"cachedContentTokenCount": 50000,
				"candidatesTokenCount": 10000,
				"thoughtsTokenCount": 5000
			}
		}`)
	}))
	defer upstream.Close()

	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	gp, led, _ := newTestProxySetup(t, upstream.URL, now)
	proxySrv := httptest.NewServer(gp)
	defer proxySrv.Close()

	// 1. Anthropic call
	r1, err := http.Post(proxySrv.URL+"/v1/messages", "application/json", strings.NewReader(`{"model":"claude-4-sonnet"}`))
	if err != nil {
		t.Fatalf("anthropic post: %v", err)
	}
	_ = r1.Body.Close()

	// 2. Gemini call
	r2, err := http.Post(proxySrv.URL+"/v1beta/models/gemini-2.5-flash:generateContent", "application/json", strings.NewReader(`{"contents":[]}`))
	if err != nil {
		t.Fatalf("gemini post: %v", err)
	}
	_ = r2.Body.Close()

	entries := led.Entries(ledger.Filter{Period: ledger.PeriodAll, Now: now})
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}

	// Verify Anthropic math: 20k*$3/1M ($0.06) + 80k*$0.30/1M ($0.024) + 10k*$15/1M ($0.15) = $0.234
	var foundAnth, foundGem bool
	for _, e := range entries {
		if e.Provider == "anthropic" {
			foundAnth = true
			if e.InputTokens != 100_000 || e.CachedInputTokens != 80_000 || math.Abs(e.TotalCostUSD-0.234) > 1e-6 {
				t.Errorf("unexpected anthropic entry: %+v", e)
			}
		}
		if e.Provider == "google" {
			foundGem = true
			// Gemini 2.5 Flash: 50k*$0.30/1M ($0.015) + 50k*$0.075/1M ($0.00375) + 15k*$2.50/1M ($0.0375) = $0.05625
			if e.OutputTokens != 15_000 || math.Abs(e.TotalCostUSD-0.05625) > 1e-6 {
				t.Errorf("unexpected gemini entry: %+v", e)
			}
		}
	}
	if !foundAnth || !foundGem {
		t.Fatalf("expected both anthropic and google entries, got %+v", entries)
	}
}

func TestProxyRecordsSSEStreamingUsage(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"model\":\"gpt-5-mini\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"model\":\"gpt-5-mini\",\"usage\":{\"prompt_tokens\":10000,\"completion_tokens\":2000}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	gp, led, _ := newTestProxySetup(t, upstream.URL, now)
	proxySrv := httptest.NewServer(gp)
	defer proxySrv.Close()

	resp, err := http.Post(proxySrv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"gpt-5-mini","stream":true}`))
	if err != nil {
		t.Fatalf("sse post: %v", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "[DONE]") {
		t.Errorf("expected SSE payload forwarded intact, got %q", string(body))
	}
	if led.Count() != 1 {
		t.Fatalf("expected 1 logged SSE entry, got %d", led.Count())
	}
}

func TestProxyEnforcesStrictBudgetWith429(t *testing.T) {
	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"gpt-5","usage":{"prompt_tokens":1000,"completion_tokens":100}}`)
	}))
	defer upstream.Close()

	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	gp, led, bm := newTestProxySetup(t, upstream.URL, now)

	// Set strict $1.00 daily limit and record $1.25 spend today.
	if err := bm.SetPolicy(budget.Policy{
		DailyLimitUSD:    1.00,
		MonthlyLimitUSD:  50.00,
		WarningThreshold: 0.80,
		Strict:           true,
	}); err != nil {
		t.Fatalf("set policy: %v", err)
	}
	_, _ = led.Append(ledger.Entry{
		Timestamp:    now,
		Provider:     "openai",
		Model:        "gpt-5",
		InputTokens:  100_000,
		OutputTokens: 100_000,
		TotalCostUSD: 1.25,
	})

	proxySrv := httptest.NewServer(gp)
	defer proxySrv.Close()

	resp, err := http.Post(proxySrv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"gpt-5"}`))
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429 Too Many Requests", resp.StatusCode)
	}
	if upstreamHits.Load() != 0 {
		t.Errorf("upstream should NOT be called when strict budget blocks; hits = %d", upstreamHits.Load())
	}

	var violation budget.ViolationResponse
	if err := json.NewDecoder(resp.Body).Decode(&violation); err != nil {
		t.Fatalf("decode 429 body: %v", err)
	}
	if violation.Error.Code != "budget_exceeded" || violation.Error.Scope != "daily" {
		t.Errorf("unexpected violation payload: %+v", violation)
	}
}

func TestProxySoftBudgetAllowsWithWarningHeader(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"gpt-5","usage":{"prompt_tokens":10000,"completion_tokens":1000}}`)
	}))
	defer upstream.Close()

	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	gp, led, bm := newTestProxySetup(t, upstream.URL, now)
	_ = bm.SetPolicy(budget.Policy{DailyLimitUSD: 1.00, Strict: false})
	_, _ = led.Append(ledger.Entry{Timestamp: now, Provider: "openai", Model: "gpt-5", TotalCostUSD: 0.90})

	proxySrv := httptest.NewServer(gp)
	defer proxySrv.Close()

	resp, err := http.Post(proxySrv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"gpt-5"}`))
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("soft mode status = %d, want 200", resp.StatusCode)
	}
	if resp.Header.Get("X-TokenCost-Budget-Status") != budget.StateWarning {
		t.Errorf("expected warning header, got %q", resp.Header.Get("X-TokenCost-Budget-Status"))
	}
	if resp.Header.Get("X-TokenCost-Budget-Warning") == "" {
		t.Errorf("expected non-empty X-TokenCost-Budget-Warning header")
	}
}

func TestProxyHandlesGzipAndUpstreamErrors(t *testing.T) {
	// Gzipped JSON upstream response.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var buf bytes.Buffer
		gw := gzip.NewWriter(&buf)
		_, _ = gw.Write([]byte(`{"model":"deepseek-r1","usage":{"prompt_tokens":10000,"completion_tokens":5000}}`))
		_ = gw.Close()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(buf.Bytes())
	}))
	defer upstream.Close()

	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	gp, led, _ := newTestProxySetup(t, upstream.URL, now)
	proxySrv := httptest.NewServer(gp)
	defer proxySrv.Close()

	resp, err := http.Post(proxySrv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"deepseek-r1"}`))
	if err != nil {
		t.Fatalf("gzip request failed: %v", err)
	}
	_ = resp.Body.Close()
	if led.Count() != 1 {
		t.Fatalf("expected 1 entry from gzipped upstream response, got %d", led.Count())
	}

	// Now shut down upstream to verify clean 502 JSON response.
	upstream.Close()
	resp2, err := http.Post(proxySrv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"deepseek-r1"}`))
	if err != nil {
		t.Fatalf("post to dead upstream: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadGateway {
		t.Errorf("status on dead upstream = %d, want 502", resp2.StatusCode)
	}
}

func TestProxySSEStreamsImmediatelyAndRecordsUsageOnce(t *testing.T) {
	releaseSecond := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("upstream ResponseWriter is not http.Flusher")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		_, _ = io.WriteString(w, "data: {\"model\":\"gpt-4o\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		flusher.Flush()

		// Block until client confirms receipt of first SSE event.
		select {
		case <-releaseSecond:
		case <-time.After(3 * time.Second):
			return
		}

		_, _ = io.WriteString(w, "data: {\"model\":\"gpt-4o\",\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":50}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	gp, led, _ := newTestProxySetup(t, upstream.URL, now)
	proxySrv := httptest.NewServer(gp)
	defer proxySrv.Close()

	resp, err := http.Post(proxySrv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"gpt-4o","stream":true}`))
	if err != nil {
		t.Fatalf("SSE request failed: %v", err)
	}
	defer resp.Body.Close()

	reader := bufio.NewReader(resp.Body)
	firstLineCh := make(chan string, 1)
	go func() {
		line, _ := reader.ReadString('\n')
		firstLineCh <- line
	}()

	select {
	case line := <-firstLineCh:
		if !strings.Contains(line, `"content":"hi"`) {
			t.Fatalf("unexpected first SSE line: %q", line)
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("timed out waiting for first SSE event before second event was sent (proxy buffered stream)")
	}

	// Now allow upstream to send the second event with usage and finish.
	close(releaseSecond)
	_, _ = io.ReadAll(reader)
	_ = resp.Body.Close()

	if led.Count() != 1 {
		t.Fatalf("expected exactly 1 ledger entry after SSE stream completion, got %d", led.Count())
	}
}
