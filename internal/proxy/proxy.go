package proxy

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/FrizenSQD/tokencost-guard/internal/budget"
	"github.com/FrizenSQD/tokencost-guard/internal/ledger"
	"github.com/FrizenSQD/tokencost-guard/internal/pricing"
)

const (
	maxRequestInspectBytes  = 16 << 20 // 16 MiB
	maxResponseInspectBytes = 32 << 20 // 32 MiB
)

type ctxKey struct{}

type callMeta struct {
	StartedAt       time.Time
	RequestModel    string
	RequestProvider string
	Project         string
	Endpoint        string
}

// UsageRecord represents token metrics extracted from an upstream LLM response.
type UsageRecord struct {
	Model             string
	Provider          string
	InputTokens       int64
	CachedInputTokens int64
	OutputTokens      int64
	Found             bool
}

// Options configures the LLM cost-guarding reverse proxy.
type Options struct {
	UpstreamURL string
	Catalog     *pricing.Catalog
	Ledger      *ledger.Ledger
	Budget      *budget.Manager
	Transport   http.RoundTripper
	NowFunc     func() time.Time
	StripPrefix string
}

// GuardProxy is an HTTP reverse proxy that enforces USD budgets and records token costs.
type GuardProxy struct {
	upstream    *url.URL
	catalog     *pricing.Catalog
	ledger      *ledger.Ledger
	budget      *budget.Manager
	now         func() time.Time
	stripPrefix string
	rp          *httputil.ReverseProxy
}

// New creates a configured GuardProxy.
func New(opts Options) (*GuardProxy, error) {
	if strings.TrimSpace(opts.UpstreamURL) == "" {
		return nil, errors.New("proxy: upstream URL is required")
	}
	parsed, err := url.Parse(strings.TrimSpace(opts.UpstreamURL))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, fmt.Errorf("proxy: invalid upstream URL %q", opts.UpstreamURL)
	}
	if opts.Catalog == nil {
		opts.Catalog = pricing.NewCatalog()
	}
	if opts.Ledger == nil {
		return nil, errors.New("proxy: ledger is required")
	}
	if opts.Budget == nil {
		return nil, errors.New("proxy: budget manager is required")
	}
	nowFn := opts.NowFunc
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	gp := &GuardProxy{
		upstream:    parsed,
		catalog:     opts.Catalog,
		ledger:      opts.Ledger,
		budget:      opts.Budget,
		now:         nowFn,
		stripPrefix: strings.TrimRight(opts.StripPrefix, "/"),
	}

	gp.rp = &httputil.ReverseProxy{
		Transport:     opts.Transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(gp.upstream)
			pr.Out.Host = gp.upstream.Host
			// Request uncompressed payloads so usage JSON inspection avoids decompression overhead.
			pr.Out.Header.Del("Accept-Encoding")
			// Strip internal tokencost headers before forwarding upstream.
			pr.Out.Header.Del("X-TokenCost-Project")
			pr.Out.Header.Del("X-TokenCost-Provider")
		},
		ModifyResponse: gp.modifyResponse,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-TokenCost-Guard", "upstream-error")
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"code":    "upstream_error",
					"type":    "tokencost_guard_proxy_error",
					"message": fmt.Sprintf("Failed to reach upstream LLM endpoint %s: %v", gp.upstream.Host, err),
				},
			})
		},
	}

	return gp, nil
}

// UpstreamURL returns the resolved upstream base URL.
func (p *GuardProxy) UpstreamURL() string {
	return p.upstream.String()
}

// ServeHTTP enforces budget policy, inspects request metadata, forwards upstream, and logs usage.
func (p *GuardProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	now := p.now()
	dailySpent, monthlySpent, _ := p.ledger.SpendTotals(now)
	status := p.budget.Evaluate(dailySpent, monthlySpent)

	if status.Blocked {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-TokenCost-Guard", "blocked")
		w.Header().Set("X-TokenCost-Budget-Status", status.State)
		w.Header().Set("X-TokenCost-Daily-Spent", strconv.FormatFloat(status.DailySpentUSD, 'f', 6, 64))
		w.Header().Set("X-TokenCost-Monthly-Spent", strconv.FormatFloat(status.MonthlySpentUSD, 'f', 6, 64))
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(budget.BuildViolationResponse(status))
		return
	}

	reqClone := r
	if p.stripPrefix != "" && strings.HasPrefix(r.URL.Path, p.stripPrefix) {
		trimmed := strings.TrimPrefix(r.URL.Path, p.stripPrefix)
		if trimmed == "" {
			trimmed = "/"
		}
		clonedURL := *r.URL
		clonedURL.Path = trimmed
		clonedURL.RawPath = ""
		reqClone = r.Clone(r.Context())
		reqClone.URL = &clonedURL
	}

	meta := callMeta{
		StartedAt:       now,
		RequestProvider: strings.ToLower(strings.TrimSpace(r.Header.Get("X-TokenCost-Provider"))),
		Project:         strings.TrimSpace(r.Header.Get("X-TokenCost-Project")),
		Endpoint:        reqClone.URL.Path,
	}
	if meta.Project == "" {
		meta.Project = "default"
	}

	// Inspect JSON request body to capture requested model before forwarding.
	if reqClone.Body != nil && reqClone.Method != http.MethodGet && reqClone.Method != http.MethodHead {
		bodyBytes, err := io.ReadAll(io.LimitReader(reqClone.Body, maxRequestInspectBytes+1))
		_ = reqClone.Body.Close()
		if err == nil {
			reqClone.Body = io.NopCloser(bytes.NewReader(bodyBytes))
			reqClone.ContentLength = int64(len(bodyBytes))
			if len(bodyBytes) <= maxRequestInspectBytes {
				meta.RequestModel = extractModelFromRequest(bodyBytes, reqClone.URL.Path)
			}
		}
	} else {
		meta.RequestModel = extractModelFromPath(reqClone.URL.Path)
	}

	if meta.RequestProvider == "" {
		meta.RequestProvider = inferProviderFromRequest(meta.RequestModel, reqClone.URL.Path, p.upstream.Host)
	}

	ctx := context.WithValue(reqClone.Context(), ctxKey{}, meta)
	p.rp.ServeHTTP(w, reqClone.WithContext(ctx))
}

func (p *GuardProxy) recordUsage(resp *http.Response, meta callMeta, finishedAt time.Time, latencyMs int64, usage UsageRecord, setHeaders bool) {
	if !usage.Found {
		return
	}
	model := usage.Model
	if model == "" {
		model = meta.RequestModel
	}
	if model == "" {
		model = "unknown"
	}

	breakdown, err := p.catalog.Calculate(model, usage.InputTokens, usage.CachedInputTokens, usage.OutputTokens)
	if err != nil {
		return
	}

	provider := usage.Provider
	if provider == "" || provider == "custom" || provider == "unknown" {
		if breakdown.Provider != "" && breakdown.Provider != "custom" {
			provider = breakdown.Provider
		} else if meta.RequestProvider != "" {
			provider = meta.RequestProvider
		} else {
			provider = pricing.InferProvider(model)
		}
	}

	entry := ledger.Entry{
		Timestamp:         finishedAt,
		Provider:          provider,
		Model:             model,
		Project:           meta.Project,
		Endpoint:          meta.Endpoint,
		InputTokens:       breakdown.InputTokens,
		CachedInputTokens: breakdown.CachedInputTokens,
		OutputTokens:      breakdown.OutputTokens,
		TotalTokens:       breakdown.TotalTokens,
		InputCostUSD:      breakdown.InputCostUSD,
		CachedCostUSD:     breakdown.CachedInputCostUSD,
		OutputCostUSD:     breakdown.OutputCostUSD,
		TotalCostUSD:      breakdown.TotalCostUSD,
		LatencyMs:         latencyMs,
		StatusCode:        resp.StatusCode,
		Source:            "proxy",
	}
	if _, appendErr := p.ledger.Append(entry); appendErr == nil && setHeaders {
		resp.Header.Set("X-TokenCost-Model", model)
		resp.Header.Set("X-TokenCost-USD", strconv.FormatFloat(breakdown.TotalCostUSD, 'f', 6, 64))
		resp.Header.Set("X-TokenCost-Tokens", strconv.FormatInt(breakdown.TotalTokens, 10))
	}
}

type sseInspectReadCloser struct {
	rc       io.ReadCloser
	buf      bytes.Buffer
	maxBytes int
	once     sync.Once
	onDone   func([]byte)
}

func (s *sseInspectReadCloser) Read(p []byte) (int, error) {
	n, err := s.rc.Read(p)
	if n > 0 && s.buf.Len() < s.maxBytes {
		remain := s.maxBytes - s.buf.Len()
		if n < remain {
			remain = n
		}
		_, _ = s.buf.Write(p[:remain])
	}
	if errors.Is(err, io.EOF) {
		s.finalize()
	}
	return n, err
}

func (s *sseInspectReadCloser) Close() error {
	err := s.rc.Close()
	s.finalize()
	return err
}

func (s *sseInspectReadCloser) finalize() {
	s.once.Do(func() {
		if s.onDone != nil {
			s.onDone(s.buf.Bytes())
		}
	})
}

func (p *GuardProxy) modifyResponse(resp *http.Response) error {
	meta, _ := resp.Request.Context().Value(ctxKey{}).(callMeta)
	finishedAt := p.now()
	latencyMs := finishedAt.Sub(meta.StartedAt).Milliseconds()
	if latencyMs < 0 {
		latencyMs = 0
	}

	resp.Header.Set("X-TokenCost-Guard", "active")

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") && resp.Body != nil {
		// Stream SSE chunks to client immediately (via ReverseProxy FlushInterval: -1)
		// while capturing up to maxResponseInspectBytes to record usage once on stream completion.
		resp.Body = &sseInspectReadCloser{
			rc:       resp.Body,
			maxBytes: maxResponseInspectBytes,
			onDone: func(captured []byte) {
				if resp.StatusCode >= 200 && resp.StatusCode < 300 && len(captured) > 0 {
					endTime := p.now()
					totalLatency := endTime.Sub(meta.StartedAt).Milliseconds()
					if totalLatency < 0 {
						totalLatency = 0
					}
					usage := ExtractUsageFromSSE(captured, meta.RequestModel, meta.RequestProvider)
					p.recordUsage(resp, meta, endTime, totalLatency, usage, false)
				}
			},
		}
		p.attachBudgetHeaders(resp.Header, finishedAt)
		return nil
	}

	var rawBody []byte
	if resp.Body != nil {
		limited, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseInspectBytes+1))
		if err != nil {
			return err
		}
		if len(limited) > maxResponseInspectBytes {
			// Payload exceeds inspection ceiling; pass through transparently without buffering further.
			resp.Body = struct {
				io.Reader
				io.Closer
			}{
				Reader: io.MultiReader(bytes.NewReader(limited), resp.Body),
				Closer: resp.Body,
			}
			p.attachBudgetHeaders(resp.Header, finishedAt)
			return nil
		}
		_ = resp.Body.Close()
		rawBody = limited
		resp.Body = io.NopCloser(bytes.NewReader(rawBody))
		resp.ContentLength = int64(len(rawBody))
		resp.Header.Set("Content-Length", strconv.Itoa(len(rawBody)))
	}

	inspectBody := rawBody
	if strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") && len(rawBody) > 0 {
		if gr, err := gzip.NewReader(bytes.NewReader(rawBody)); err == nil {
			if decoded, derr := io.ReadAll(io.LimitReader(gr, maxResponseInspectBytes)); derr == nil {
				inspectBody = decoded
			}
			_ = gr.Close()
		}
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 && len(inspectBody) > 0 {
		usage := ExtractUsageFromJSON(inspectBody, meta.RequestModel, meta.RequestProvider)
		p.recordUsage(resp, meta, finishedAt, latencyMs, usage, true)
	}

	p.attachBudgetHeaders(resp.Header, finishedAt)
	return nil
}

func (p *GuardProxy) attachBudgetHeaders(h http.Header, now time.Time) {
	dailySpent, monthlySpent, _ := p.ledger.SpendTotals(now)
	status := p.budget.Evaluate(dailySpent, monthlySpent)
	h.Set("X-TokenCost-Budget-Status", status.State)
	h.Set("X-TokenCost-Daily-Spent", strconv.FormatFloat(status.DailySpentUSD, 'f', 6, 64))
	h.Set("X-TokenCost-Monthly-Spent", strconv.FormatFloat(status.MonthlySpentUSD, 'f', 6, 64))
	if len(status.Warnings) > 0 {
		h.Set("X-TokenCost-Budget-Warning", strings.Join(status.Warnings, "; "))
	}
}

// ExtractUsageFromJSON parses token usage from OpenAI, Anthropic, Google Gemini, DeepSeek, or Ollama JSON payloads.
func ExtractUsageFromJSON(body []byte, fallbackModel, fallbackProvider string) UsageRecord {
	var envelope struct {
		Type         string `json:"type"`
		Model        string `json:"model"`
		ModelVersion string `json:"modelVersion"`
		Usage        *struct {
			PromptTokens        int64 `json:"prompt_tokens"`
			CompletionTokens    int64 `json:"completion_tokens"`
			InputTokens         int64 `json:"input_tokens"`
			OutputTokens        int64 `json:"output_tokens"`
			PromptCacheHit      int64 `json:"prompt_cache_hit_tokens"`
			CacheReadInput      int64 `json:"cache_read_input_tokens"`
			CacheCreationInput  int64 `json:"cache_creation_input_tokens"`
			PromptTokensDetails *struct {
				CachedTokens int64 `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
			InputTokensDetails *struct {
				CachedTokens int64 `json:"cached_tokens"`
			} `json:"input_tokens_details"`
		} `json:"usage"`
		UsageMetadata *struct {
			PromptTokenCount        int64 `json:"promptTokenCount"`
			CandidatesTokenCount    int64 `json:"candidatesTokenCount"`
			ThoughtsTokenCount      int64 `json:"thoughtsTokenCount"`
			CachedContentTokenCount int64 `json:"cachedContentTokenCount"`
		} `json:"usageMetadata"`
		// Ollama native /api/chat and /api/generate fields
		PromptEvalCount int64 `json:"prompt_eval_count"`
		EvalCount       int64 `json:"eval_count"`
	}

	if err := json.Unmarshal(body, &envelope); err != nil {
		return UsageRecord{}
	}

	model := strings.TrimSpace(envelope.Model)
	if model == "" {
		model = strings.TrimSpace(envelope.ModelVersion)
	}
	if model == "" {
		model = strings.TrimSpace(fallbackModel)
	}

	provider := strings.ToLower(strings.TrimSpace(fallbackProvider))

	// 1. OpenAI / Anthropic / DeepSeek / OpenAI-compatible usage block
	if u := envelope.Usage; u != nil {
		// OpenAI Chat Completions & DeepSeek format
		if u.PromptTokens > 0 || u.CompletionTokens > 0 {
			cached := u.PromptCacheHit
			if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > cached {
				cached = u.PromptTokensDetails.CachedTokens
			}
			return UsageRecord{
				Model:             model,
				Provider:          provider,
				InputTokens:       u.PromptTokens,
				CachedInputTokens: cached,
				OutputTokens:      u.CompletionTokens,
				Found:             true,
			}
		}

		// Anthropic Messages API vs OpenAI Responses API
		if u.InputTokens > 0 || u.OutputTokens > 0 || u.CacheReadInput > 0 || u.CacheCreationInput > 0 {
			isAnthropic := envelope.Type == "message" ||
				provider == "anthropic" ||
				u.CacheReadInput > 0 ||
				u.CacheCreationInput > 0 ||
				strings.HasPrefix(strings.ToLower(model), "claude")

			if isAnthropic {
				totalIn := u.InputTokens + u.CacheReadInput + u.CacheCreationInput
				return UsageRecord{
					Model:             model,
					Provider:          "anthropic",
					InputTokens:       totalIn,
					CachedInputTokens: u.CacheReadInput,
					OutputTokens:      u.OutputTokens,
					Found:             true,
				}
			}

			var cached int64
			if u.InputTokensDetails != nil {
				cached = u.InputTokensDetails.CachedTokens
			}
			return UsageRecord{
				Model:             model,
				Provider:          provider,
				InputTokens:       u.InputTokens,
				CachedInputTokens: cached,
				OutputTokens:      u.OutputTokens,
				Found:             true,
			}
		}
	}

	// 2. Google Gemini API format
	if gm := envelope.UsageMetadata; gm != nil {
		if gm.PromptTokenCount > 0 || gm.CandidatesTokenCount > 0 || gm.ThoughtsTokenCount > 0 {
			if provider == "" {
				provider = "google"
			}
			return UsageRecord{
				Model:             model,
				Provider:          provider,
				InputTokens:       gm.PromptTokenCount,
				CachedInputTokens: gm.CachedContentTokenCount,
				OutputTokens:      gm.CandidatesTokenCount + gm.ThoughtsTokenCount,
				Found:             true,
			}
		}
	}

	// 3. Ollama native API format (/api/chat, /api/generate)
	if envelope.PromptEvalCount > 0 || envelope.EvalCount > 0 {
		if provider == "" {
			provider = "ollama"
		}
		if model != "" && !strings.HasPrefix(strings.ToLower(model), "ollama/") {
			model = "ollama/" + model
		}
		return UsageRecord{
			Model:        model,
			Provider:     provider,
			InputTokens:  envelope.PromptEvalCount,
			OutputTokens: envelope.EvalCount,
			Found:        true,
		}
	}

	return UsageRecord{}
}

// ExtractUsageFromSSE scans Server-Sent Events chunks (OpenAI/Anthropic/Gemini streaming) for usage totals.
func ExtractUsageFromSSE(body []byte, fallbackModel, fallbackProvider string) UsageRecord {
	var best UsageRecord
	var anthropicIn, anthropicCached, anthropicOut int64
	anthropicModel := fallbackModel

	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}

		// Check Anthropic streaming events (message_start + message_delta)
		var sseEvent struct {
			Type    string `json:"type"`
			Message *struct {
				Model string `json:"model"`
				Usage *struct {
					InputTokens        int64 `json:"input_tokens"`
					CacheReadInput     int64 `json:"cache_read_input_tokens"`
					CacheCreationInput int64 `json:"cache_creation_input_tokens"`
					OutputTokens       int64 `json:"output_tokens"`
				} `json:"usage"`
			} `json:"message"`
			Usage *struct {
				OutputTokens int64 `json:"output_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal([]byte(payload), &sseEvent); err == nil {
			if sseEvent.Type == "message_start" && sseEvent.Message != nil {
				if sseEvent.Message.Model != "" {
					anthropicModel = sseEvent.Message.Model
				}
				if sseEvent.Message.Usage != nil {
					anthropicIn = sseEvent.Message.Usage.InputTokens + sseEvent.Message.Usage.CacheReadInput + sseEvent.Message.Usage.CacheCreationInput
					anthropicCached = sseEvent.Message.Usage.CacheReadInput
					if sseEvent.Message.Usage.OutputTokens > anthropicOut {
						anthropicOut = sseEvent.Message.Usage.OutputTokens
					}
				}
				continue
			}
			if sseEvent.Type == "message_delta" && sseEvent.Usage != nil {
				if sseEvent.Usage.OutputTokens > anthropicOut {
					anthropicOut = sseEvent.Usage.OutputTokens
				}
				continue
			}
		}

		if rec := ExtractUsageFromJSON([]byte(payload), fallbackModel, fallbackProvider); rec.Found {
			best = rec
		}
	}

	if !best.Found && (anthropicIn > 0 || anthropicOut > 0) {
		return UsageRecord{
			Model:             anthropicModel,
			Provider:          "anthropic",
			InputTokens:       anthropicIn,
			CachedInputTokens: anthropicCached,
			OutputTokens:      anthropicOut,
			Found:             true,
		}
	}
	return best
}

func extractModelFromRequest(body []byte, path string) string {
	var req struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &req); err == nil && strings.TrimSpace(req.Model) != "" {
		return strings.TrimSpace(req.Model)
	}
	return extractModelFromPath(path)
}

func extractModelFromPath(path string) string {
	// Support Google Gemini URLs like /v1beta/models/gemini-2.5-flash:generateContent
	idx := strings.Index(path, "/models/")
	if idx == -1 {
		return ""
	}
	rest := path[idx+len("/models/"):]
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		rest = rest[:slash]
	}
	if colon := strings.IndexByte(rest, ':'); colon >= 0 {
		rest = rest[:colon]
	}
	return strings.TrimSpace(rest)
}

func inferProviderFromRequest(model, path, host string) string {
	lowerHost := strings.ToLower(host)
	lowerPath := strings.ToLower(path)

	switch {
	case strings.Contains(lowerHost, "anthropic"):
		return "anthropic"
	case strings.Contains(lowerHost, "openai"):
		return "openai"
	case strings.Contains(lowerHost, "generativelanguage.googleapis.com") || strings.Contains(lowerPath, "/v1beta/models/"):
		return "google"
	case strings.Contains(lowerHost, "deepseek"):
		return "deepseek"
	case strings.Contains(lowerHost, "11434") || strings.Contains(lowerHost, "ollama"):
		return "ollama"
	case strings.Contains(lowerPath, "/v1/messages"):
		return "anthropic"
	}

	if model != "" {
		return pricing.InferProvider(model)
	}
	return "openai"
}
