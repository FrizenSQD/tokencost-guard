package ledger

import (
	"bufio"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Period defines an aggregation time window.
type Period string

const (
	PeriodToday Period = "today"
	PeriodMonth Period = "month"
	PeriodAll   Period = "all"
)

// ParsePeriod validates and normalizes a period string.
func ParsePeriod(raw string) (Period, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "all":
		return PeriodAll, nil
	case "today", "day", "daily":
		return PeriodToday, nil
	case "month", "monthly":
		return PeriodMonth, nil
	default:
		return "", fmt.Errorf("ledger: unsupported period %q (use today, month, or all)", raw)
	}
}

// Entry represents a single recorded LLM API call or manually logged token usage event.
type Entry struct {
	ID                string    `json:"id"`
	Timestamp         time.Time `json:"timestamp"`
	Provider          string    `json:"provider"`
	Model             string    `json:"model"`
	Project           string    `json:"project"`
	Endpoint          string    `json:"endpoint,omitempty"`
	InputTokens       int64     `json:"input_tokens"`
	CachedInputTokens int64     `json:"cached_input_tokens"`
	OutputTokens      int64     `json:"output_tokens"`
	TotalTokens       int64     `json:"total_tokens"`
	InputCostUSD      float64   `json:"input_cost_usd"`
	CachedCostUSD     float64   `json:"cached_cost_usd"`
	OutputCostUSD     float64   `json:"output_cost_usd"`
	TotalCostUSD      float64   `json:"total_cost_usd"`
	LatencyMs         int64     `json:"latency_ms,omitempty"`
	StatusCode        int       `json:"status_code,omitempty"`
	Source            string    `json:"source"`
}

// Filter controls querying ledger entries.
type Filter struct {
	Period   Period
	Provider string
	Model    string
	Project  string
	Limit    int
	Now      time.Time
}

// BreakdownRow holds aggregated metrics for a single provider, model, or project.
type BreakdownRow struct {
	Key               string  `json:"key"`
	Provider          string  `json:"provider,omitempty"`
	Requests          int     `json:"requests"`
	InputTokens       int64   `json:"input_tokens"`
	CachedInputTokens int64   `json:"cached_input_tokens"`
	OutputTokens      int64   `json:"output_tokens"`
	TotalTokens       int64   `json:"total_tokens"`
	TotalCostUSD      float64 `json:"total_cost_usd"`
	SharePercent      float64 `json:"share_percent"`
}

// DailyPoint holds spend and request count for a calendar day (UTC YYYY-MM-DD).
type DailyPoint struct {
	Date         string  `json:"date"`
	Requests     int     `json:"requests"`
	TotalTokens  int64   `json:"total_tokens"`
	TotalCostUSD float64 `json:"total_cost_usd"`
}

// Stats aggregates spend and token metrics for a period.
type Stats struct {
	Period            Period         `json:"period"`
	TotalRequests     int            `json:"total_requests"`
	TotalInputTokens  int64          `json:"total_input_tokens"`
	TotalCachedTokens int64          `json:"total_cached_tokens"`
	TotalOutputTokens int64          `json:"total_output_tokens"`
	TotalTokens       int64          `json:"total_tokens"`
	TotalCostUSD      float64        `json:"total_cost_usd"`
	TodayCostUSD      float64        `json:"today_cost_usd"`
	MonthCostUSD      float64        `json:"month_cost_usd"`
	AllTimeCostUSD    float64        `json:"all_time_cost_usd"`
	AvgLatencyMs      float64        `json:"avg_latency_ms"`
	ByProvider        []BreakdownRow `json:"by_provider"`
	ByModel           []BreakdownRow `json:"by_model"`
	ByProject         []BreakdownRow `json:"by_project"`
	DailySeries       []DailyPoint   `json:"daily_series"`
}

// Ledger is a thread-safe append-only JSONL usage store.
type Ledger struct {
	mu      sync.RWMutex
	path    string
	entries []Entry
	seq     atomic.Uint64
}

// Open opens or initializes a JSONL usage ledger at path.
func Open(path string) (*Ledger, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("ledger: file path is required")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("ledger: create directory %q: %w", dir, err)
	}

	l := &Ledger{
		path:    path,
		entries: make([]Entry, 0, 64),
	}

	if err := l.load(); err != nil {
		return nil, err
	}
	return l, nil
}

// Path returns the underlying JSONL file path.
func (l *Ledger) Path() string {
	return l.path
}

func (l *Ledger) load() error {
	f, err := os.Open(l.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("ledger: open %q: %w", l.path, err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	// Support large lines up to 4 MB.
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var e Entry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			return fmt.Errorf("ledger: parse line %d in %q: %w", lineNo, l.path, err)
		}
		l.entries = append(l.entries, e)
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("ledger: scan %q: %w", l.path, err)
	}
	return nil
}

// Append validates, persists, and indexes a new usage entry.
func (l *Ledger) Append(e Entry) (Entry, error) {
	if strings.TrimSpace(e.Model) == "" {
		return Entry{}, errors.New("ledger: entry model is required")
	}
	if e.InputTokens < 0 || e.CachedInputTokens < 0 || e.OutputTokens < 0 {
		return Entry{}, errors.New("ledger: token counts cannot be negative")
	}
	if e.TotalCostUSD < 0 {
		return Entry{}, errors.New("ledger: total cost cannot be negative")
	}

	if e.Timestamp.IsZero() {
		e.Timestamp = time.Now().UTC()
	} else {
		e.Timestamp = e.Timestamp.UTC()
	}
	if strings.TrimSpace(e.ID) == "" {
		n := l.seq.Add(1)
		e.ID = fmt.Sprintf("evt_%d_%d", e.Timestamp.UnixNano(), n)
	}
	if strings.TrimSpace(e.Provider) == "" {
		e.Provider = "unknown"
	} else {
		e.Provider = strings.ToLower(strings.TrimSpace(e.Provider))
	}
	if strings.TrimSpace(e.Project) == "" {
		e.Project = "default"
	} else {
		e.Project = strings.TrimSpace(e.Project)
	}
	if strings.TrimSpace(e.Source) == "" {
		e.Source = "cli"
	}
	if e.TotalTokens == 0 {
		e.TotalTokens = e.InputTokens + e.OutputTokens
	}
	if e.TotalCostUSD == 0 && (e.InputCostUSD > 0 || e.CachedCostUSD > 0 || e.OutputCostUSD > 0) {
		e.TotalCostUSD = roundUSD(e.InputCostUSD + e.CachedCostUSD + e.OutputCostUSD)
	}

	raw, err := json.Marshal(e)
	if err != nil {
		return Entry{}, fmt.Errorf("ledger: marshal entry: %w", err)
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return Entry{}, fmt.Errorf("ledger: open for append: %w", err)
	}
	_, writeErr := f.Write(append(raw, '\n'))
	syncErr := f.Sync()
	closeErr := f.Close()
	if writeErr != nil {
		return Entry{}, fmt.Errorf("ledger: write entry: %w", writeErr)
	}
	if syncErr != nil {
		return Entry{}, fmt.Errorf("ledger: sync file: %w", syncErr)
	}
	if closeErr != nil {
		return Entry{}, fmt.Errorf("ledger: close file: %w", closeErr)
	}

	l.entries = append(l.entries, e)
	return e, nil
}

// Clear truncates the ledger file and clears in-memory entries.
func (l *Ledger) Clear() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if err := os.WriteFile(l.path, []byte{}, 0o644); err != nil {
		return fmt.Errorf("ledger: clear %q: %w", l.path, err)
	}
	l.entries = l.entries[:0]
	return nil
}

// Count returns total number of recorded entries.
func (l *Ledger) Count() int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return len(l.entries)
}

// Entries returns filtered entries ordered newest-first.
func (l *Ledger) Entries(filter Filter) []Entry {
	now := filter.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	period := filter.Period
	if period == "" {
		period = PeriodAll
	}
	provFilter := strings.ToLower(strings.TrimSpace(filter.Provider))
	modelFilter := strings.ToLower(strings.TrimSpace(filter.Model))
	projectFilter := strings.ToLower(strings.TrimSpace(filter.Project))

	l.mu.RLock()
	defer l.mu.RUnlock()

	out := make([]Entry, 0, len(l.entries))
	for _, e := range l.entries {
		if !matchesPeriod(e.Timestamp, period, now) {
			continue
		}
		if provFilter != "" && strings.ToLower(e.Provider) != provFilter {
			continue
		}
		if modelFilter != "" && !strings.Contains(strings.ToLower(e.Model), modelFilter) {
			continue
		}
		if projectFilter != "" && strings.ToLower(e.Project) != projectFilter {
			continue
		}
		out = append(out, e)
	}

	slices.SortFunc(out, func(a, b Entry) int {
		if a.Timestamp.Equal(b.Timestamp) {
			return strings.Compare(b.ID, a.ID)
		}
		if b.Timestamp.After(a.Timestamp) {
			return 1
		}
		return -1
	})

	if filter.Limit > 0 && len(out) > filter.Limit {
		out = out[:filter.Limit]
	}
	return out
}

// SpendTotals returns today's, this month's, and all-time USD spend (UTC calendar boundaries).
func (l *Ledger) SpendTotals(now time.Time) (todayUSD, monthUSD, allTimeUSD float64) {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	l.mu.RLock()
	defer l.mu.RUnlock()

	for _, e := range l.entries {
		allTimeUSD += e.TotalCostUSD
		if matchesPeriod(e.Timestamp, PeriodMonth, now) {
			monthUSD += e.TotalCostUSD
		}
		if matchesPeriod(e.Timestamp, PeriodToday, now) {
			todayUSD += e.TotalCostUSD
		}
	}
	return roundUSD(todayUSD), roundUSD(monthUSD), roundUSD(allTimeUSD)
}

// Summary computes aggregated statistics and breakdowns for the selected period.
func (l *Ledger) Summary(period Period, now time.Time) Stats {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	if period == "" {
		period = PeriodAll
	}

	l.mu.RLock()
	defer l.mu.RUnlock()

	stats := Stats{
		Period: period,
	}

	byProvider := make(map[string]*BreakdownRow)
	byModel := make(map[string]*BreakdownRow)
	byProject := make(map[string]*BreakdownRow)
	dailyMap := make(map[string]*DailyPoint)

	// Pre-seed last 14 UTC calendar days so charts always show a clean continuous timeline.
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	dayKeys := make([]string, 0, 14)
	for i := 13; i >= 0; i-- {
		d := todayStart.AddDate(0, 0, -i).Format("2006-01-02")
		dayKeys = append(dayKeys, d)
		dailyMap[d] = &DailyPoint{Date: d}
	}

	var latencySum int64
	var latencyCount int

	for _, e := range l.entries {
		stats.AllTimeCostUSD += e.TotalCostUSD
		if matchesPeriod(e.Timestamp, PeriodMonth, now) {
			stats.MonthCostUSD += e.TotalCostUSD
		}
		if matchesPeriod(e.Timestamp, PeriodToday, now) {
			stats.TodayCostUSD += e.TotalCostUSD
		}

		dayKey := e.Timestamp.UTC().Format("2006-01-02")
		if pt, ok := dailyMap[dayKey]; ok {
			pt.Requests++
			pt.TotalTokens += e.TotalTokens
			pt.TotalCostUSD += e.TotalCostUSD
		}

		if !matchesPeriod(e.Timestamp, period, now) {
			continue
		}

		stats.TotalRequests++
		stats.TotalInputTokens += e.InputTokens
		stats.TotalCachedTokens += e.CachedInputTokens
		stats.TotalOutputTokens += e.OutputTokens
		stats.TotalTokens += e.TotalTokens
		stats.TotalCostUSD += e.TotalCostUSD

		if e.LatencyMs > 0 {
			latencySum += e.LatencyMs
			latencyCount++
		}

		addBreakdown(byProvider, e.Provider, e.Provider, e)
		addBreakdown(byModel, e.Model, e.Provider, e)
		addBreakdown(byProject, e.Project, "", e)
	}

	stats.TotalCostUSD = roundUSD(stats.TotalCostUSD)
	stats.TodayCostUSD = roundUSD(stats.TodayCostUSD)
	stats.MonthCostUSD = roundUSD(stats.MonthCostUSD)
	stats.AllTimeCostUSD = roundUSD(stats.AllTimeCostUSD)
	if latencyCount > 0 {
		stats.AvgLatencyMs = math.Round((float64(latencySum)/float64(latencyCount))*10) / 10
	}

	stats.ByProvider = finalizeBreakdown(byProvider, stats.TotalCostUSD)
	stats.ByModel = finalizeBreakdown(byModel, stats.TotalCostUSD)
	stats.ByProject = finalizeBreakdown(byProject, stats.TotalCostUSD)

	stats.DailySeries = make([]DailyPoint, 0, len(dayKeys))
	for _, k := range dayKeys {
		pt := dailyMap[k]
		pt.TotalCostUSD = roundUSD(pt.TotalCostUSD)
		stats.DailySeries = append(stats.DailySeries, *pt)
	}

	return stats
}

// ExportCSV writes entries for the period in RFC 4180 CSV format.
func (l *Ledger) ExportCSV(w io.Writer, period Period, now time.Time) error {
	entries := l.Entries(Filter{Period: period, Now: now})
	cw := csv.NewWriter(w)

	header := []string{
		"id", "timestamp", "provider", "model", "project", "endpoint",
		"input_tokens", "cached_input_tokens", "output_tokens", "total_tokens",
		"input_cost_usd", "cached_cost_usd", "output_cost_usd", "total_cost_usd",
		"latency_ms", "status_code", "source",
	}
	if err := cw.Write(header); err != nil {
		return err
	}

	for _, e := range entries {
		row := []string{
			e.ID,
			e.Timestamp.UTC().Format(time.RFC3339),
			e.Provider,
			e.Model,
			e.Project,
			e.Endpoint,
			strconv.FormatInt(e.InputTokens, 10),
			strconv.FormatInt(e.CachedInputTokens, 10),
			strconv.FormatInt(e.OutputTokens, 10),
			strconv.FormatInt(e.TotalTokens, 10),
			strconv.FormatFloat(e.InputCostUSD, 'f', 6, 64),
			strconv.FormatFloat(e.CachedCostUSD, 'f', 6, 64),
			strconv.FormatFloat(e.OutputCostUSD, 'f', 6, 64),
			strconv.FormatFloat(e.TotalCostUSD, 'f', 6, 64),
			strconv.FormatInt(e.LatencyMs, 10),
			strconv.Itoa(e.StatusCode),
			e.Source,
		}
		if err := cw.Write(row); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

// ExportJSON writes entries for the period as pretty-printed JSON.
func (l *Ledger) ExportJSON(w io.Writer, period Period, now time.Time) error {
	entries := l.Entries(Filter{Period: period, Now: now})
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(entries)
}

func addBreakdown(m map[string]*BreakdownRow, key, provider string, e Entry) {
	row, ok := m[key]
	if !ok {
		row = &BreakdownRow{
			Key:      key,
			Provider: provider,
		}
		m[key] = row
	}
	row.Requests++
	row.InputTokens += e.InputTokens
	row.CachedInputTokens += e.CachedInputTokens
	row.OutputTokens += e.OutputTokens
	row.TotalTokens += e.TotalTokens
	row.TotalCostUSD += e.TotalCostUSD
}

func finalizeBreakdown(m map[string]*BreakdownRow, totalCost float64) []BreakdownRow {
	rows := make([]BreakdownRow, 0, len(m))
	for _, r := range m {
		r.TotalCostUSD = roundUSD(r.TotalCostUSD)
		if totalCost > 0 {
			r.SharePercent = math.Round((r.TotalCostUSD/totalCost)*1000) / 10
		}
		rows = append(rows, *r)
	}
	slices.SortFunc(rows, func(a, b BreakdownRow) int {
		if a.TotalCostUSD != b.TotalCostUSD {
			if b.TotalCostUSD > a.TotalCostUSD {
				return 1
			}
			return -1
		}
		if a.TotalTokens != b.TotalTokens {
			if b.TotalTokens > a.TotalTokens {
				return 1
			}
			return -1
		}
		return strings.Compare(a.Key, b.Key)
	})
	return rows
}

func matchesPeriod(ts time.Time, period Period, now time.Time) bool {
	utcTS := ts.UTC()
	utcNow := now.UTC()
	switch period {
	case PeriodToday:
		return utcTS.Year() == utcNow.Year() && utcTS.YearDay() == utcNow.YearDay()
	case PeriodMonth:
		return utcTS.Year() == utcNow.Year() && utcTS.Month() == utcNow.Month()
	case PeriodAll, "":
		return true
	default:
		return true
	}
}

func roundUSD(v float64) float64 {
	const precision = 1e8
	return math.Round(v*precision) / precision
}
