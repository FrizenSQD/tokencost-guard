package dashboard

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/FrizenSQD/tokencost-guard/internal/budget"
	"github.com/FrizenSQD/tokencost-guard/internal/ledger"
	"github.com/FrizenSQD/tokencost-guard/internal/pricing"
	"github.com/FrizenSQD/tokencost-guard/internal/proxy"
)

//go:embed web/*
var embeddedWebFS embed.FS

// Config configures the embedded dashboard HTTP server.
type Config struct {
	Catalog *pricing.Catalog
	Ledger  *ledger.Ledger
	Budget  *budget.Manager
	Proxy   *proxy.GuardProxy
	Version string
	NowFunc func() time.Time
}

// Server serves the embedded Web UI, REST APIs, and optional LLM cost-guarding proxy routes.
type Server struct {
	catalog *pricing.Catalog
	ledger  *ledger.Ledger
	budget  *budget.Manager
	proxy   *proxy.GuardProxy
	version string
	now     func() time.Time
	mux     *http.ServeMux
	webFS   fs.FS
}

// NewServer constructs a Dashboard HTTP handler.
func NewServer(cfg Config) (*Server, error) {
	if cfg.Catalog == nil {
		cfg.Catalog = pricing.NewCatalog()
	}
	if cfg.Ledger == nil {
		return nil, fmt.Errorf("dashboard: ledger is required")
	}
	if cfg.Budget == nil {
		return nil, fmt.Errorf("dashboard: budget manager is required")
	}
	if cfg.Version == "" {
		cfg.Version = "1.0.0"
	}
	nowFn := cfg.NowFunc
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	subWeb, err := fs.Sub(embeddedWebFS, "web")
	if err != nil {
		return nil, fmt.Errorf("dashboard: embed web fs: %w", err)
	}

	s := &Server{
		catalog: cfg.Catalog,
		ledger:  cfg.Ledger,
		budget:  cfg.Budget,
		proxy:   cfg.Proxy,
		version: cfg.Version,
		now:     nowFn,
		mux:     http.NewServeMux(),
		webFS:   subWeb,
	}

	s.registerRoutes()
	return s, nil
}

// ServeHTTP dispatches HTTP requests.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /{$}", s.handleIndex)
	s.mux.HandleFunc("GET /health", s.handleHealth)
	s.mux.HandleFunc("GET /api/stats", s.handleStats)
	s.mux.HandleFunc("GET /api/entries", s.handleEntries)
	s.mux.HandleFunc("GET /api/export", s.handleExport)
	s.mux.HandleFunc("GET /api/models", s.handleModels)
	s.mux.HandleFunc("GET /api/estimate", s.handleEstimate)
	s.mux.HandleFunc("GET /api/budget", s.handleGetBudget)
	s.mux.HandleFunc("POST /api/budget", s.handleSetBudget)
	s.mux.HandleFunc("POST /api/log", s.handleLog)
	s.mux.HandleFunc("POST /api/demo", s.handleDemo)

	if s.proxy != nil {
		s.mux.Handle("/v1/", s.proxy)
		s.mux.Handle("/v1beta/", s.proxy)
		s.mux.Handle("/proxy/", http.StripPrefix("/proxy", s.proxy))
	}
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	data, err := fs.ReadFile(s.webFS, "index.html")
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "embedded dashboard asset missing")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	upstream := ""
	if s.proxy != nil {
		upstream = s.proxy.UpstreamURL()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":        "ok",
		"version":       s.version,
		"proxy_enabled": s.proxy != nil,
		"upstream_url":  upstream,
		"entries":       s.ledger.Count(),
		"timestamp":     s.now().Format(time.RFC3339),
	})
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	period, err := ledger.ParsePeriod(r.URL.Query().Get("period"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	now := s.now()
	stats := s.ledger.Summary(period, now)
	bStatus := s.budget.Evaluate(stats.TodayCostUSD, stats.MonthCostUSD)

	upstream := ""
	if s.proxy != nil {
		upstream = s.proxy.UpstreamURL()
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"version":       s.version,
		"proxy_enabled": s.proxy != nil,
		"upstream_url":  upstream,
		"stats":         stats,
		"budget":        bStatus,
	})
}

func (s *Server) handleEntries(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	period, err := ledger.ParsePeriod(q.Get("period"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	limit := 50
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed < 0 || parsed > 1000 {
			writeJSONError(w, http.StatusBadRequest, "limit must be an integer between 0 and 1000")
			return
		}
		limit = parsed
	}

	entries := s.ledger.Entries(ledger.Filter{
		Period:   period,
		Provider: q.Get("provider"),
		Model:    q.Get("model"),
		Project:  q.Get("project"),
		Limit:    limit,
		Now:      s.now(),
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"count":   len(entries),
		"entries": entries,
	})
}

func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	period, err := ledger.ParsePeriod(q.Get("period"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	format := strings.ToLower(strings.TrimSpace(q.Get("format")))
	if format == "" {
		format = "json"
	}

	now := s.now()
	dateTag := now.Format("2006-01-02")

	switch format {
	case "csv":
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="tokencost-%s-%s.csv"`, period, dateTag))
		if err := s.ledger.ExportCSV(w, period, now); err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
		}
	case "json":
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="tokencost-%s-%s.json"`, period, dateTag))
		if err := s.ledger.ExportJSON(w, period, now); err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
		}
	default:
		writeJSONError(w, http.StatusBadRequest, "format must be csv or json")
	}
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	provider := r.URL.Query().Get("provider")
	models := s.catalog.List(provider)
	writeJSON(w, http.StatusOK, map[string]any{
		"count":  len(models),
		"models": models,
	})
}

func (s *Server) handleEstimate(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	model := strings.TrimSpace(q.Get("model"))
	if model == "" {
		writeJSONError(w, http.StatusBadRequest, "query parameter 'model' is required")
		return
	}

	inputTokens, err := parseNonNegInt64(q.Get("input"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid 'input' token count")
		return
	}
	cachedTokens, err := parseNonNegInt64(q.Get("cached"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid 'cached' token count")
		return
	}
	outputTokens, err := parseNonNegInt64(q.Get("output"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid 'output' token count")
		return
	}

	bd, err := s.catalog.Calculate(model, inputTokens, cachedTokens, outputTokens)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, bd)
}

func (s *Server) handleGetBudget(w http.ResponseWriter, r *http.Request) {
	todayUSD, monthUSD, _ := s.ledger.SpendTotals(s.now())
	status := s.budget.Evaluate(todayUSD, monthUSD)
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleSetBudget(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req budget.Policy
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	if req.WarningThreshold == 0 {
		req.WarningThreshold = budget.DefaultWarningThreshold
	}
	if err := s.budget.SetPolicy(req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	todayUSD, monthUSD, _ := s.ledger.SpendTotals(s.now())
	status := s.budget.Evaluate(todayUSD, monthUSD)
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleLog(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req struct {
		Provider          string `json:"provider"`
		Model             string `json:"model"`
		Project           string `json:"project"`
		Endpoint          string `json:"endpoint"`
		InputTokens       int64  `json:"input_tokens"`
		CachedInputTokens int64  `json:"cached_input_tokens"`
		OutputTokens      int64  `json:"output_tokens"`
		LatencyMs         int64  `json:"latency_ms"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	if strings.TrimSpace(req.Model) == "" {
		writeJSONError(w, http.StatusBadRequest, "field 'model' is required")
		return
	}
	if req.InputTokens < 0 || req.CachedInputTokens < 0 || req.OutputTokens < 0 {
		writeJSONError(w, http.StatusBadRequest, "token counts cannot be negative")
		return
	}

	bd, err := s.catalog.Calculate(req.Model, req.InputTokens, req.CachedInputTokens, req.OutputTokens)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	provider := strings.TrimSpace(req.Provider)
	if provider == "" {
		provider = bd.Provider
	}
	endpoint := strings.TrimSpace(req.Endpoint)
	if endpoint == "" {
		endpoint = "/api/log"
	}

	saved, err := s.ledger.Append(ledger.Entry{
		Timestamp:         s.now(),
		Provider:          provider,
		Model:             strings.TrimSpace(req.Model),
		Project:           req.Project,
		Endpoint:          endpoint,
		InputTokens:       bd.InputTokens,
		CachedInputTokens: bd.CachedInputTokens,
		OutputTokens:      bd.OutputTokens,
		TotalTokens:       bd.TotalTokens,
		InputCostUSD:      bd.InputCostUSD,
		CachedCostUSD:     bd.CachedInputCostUSD,
		OutputCostUSD:     bd.OutputCostUSD,
		TotalCostUSD:      bd.TotalCostUSD,
		LatencyMs:         req.LatencyMs,
		StatusCode:        200,
		Source:            "api",
	})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	todayUSD, monthUSD, _ := s.ledger.SpendTotals(s.now())
	bStatus := s.budget.Evaluate(todayUSD, monthUSD)

	writeJSON(w, http.StatusCreated, map[string]any{
		"entry":  saved,
		"budget": bStatus,
	})
}

func (s *Server) handleDemo(w http.ResponseWriter, r *http.Request) {
	reset := strings.EqualFold(r.URL.Query().Get("reset"), "true")
	seeded, err := SeedDemoData(s.catalog, s.ledger, s.budget, reset, s.now())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"seeded":  seeded,
		"entries": s.ledger.Count(),
	})
}

func parseNonNegInt64(raw string) (int64, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, nil
	}
	v, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("invalid non-negative integer %q", raw)
	}
	return v, nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{
		"error": msg,
	})
}
