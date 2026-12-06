# tokencost-guard

[![Go Version](https://img.shields.io/badge/Go-1.27-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![Zero Dependencies](https://img.shields.io/badge/dependencies-zero%20(stdlib%20only)-10b981)](#architecture)
[![CI](https://github.com/FrizenSQD/tokencost-guard/actions/workflows/ci.yml/badge.svg)](https://github.com/FrizenSQD/tokencost-guard/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

**Local LLM API cost tracker, token estimator, budget-enforcing reverse proxy, and embedded dark web dashboard — shipped as a single zero-dependency Go binary.**

---

## Why `tokencost-guard` in 2026?

In 2026, engineering teams routinely mix frontier models (`gpt-5`, `claude-4-opus`, `claude-4-sonnet`, `gemini-3-pro`, `o3`), fast reasoning models (`o4-mini`, `deepseek-r1`, `gemini-2.5-flash`), and local Ollama models inside autonomous coding agents and CI pipelines. One runaway agent retry loop with a 200k-token context window can burn hundreds of dollars before a cloud billing dashboard even refreshes.

`tokencost-guard` runs **100% locally** on your machine or build host:
- Intercepts real API traffic from OpenAI, Anthropic, Google Gemini, DeepSeek, or Ollama via a drop-in local reverse proxy.
- Parses actual returned `usage` / `usageMetadata` token counts (including **cached input tokens** and SSE streams) and calculates exact USD cost immediately.
- Enforces **daily and monthly USD budgets** locally — emitting 80% warning headers in soft mode or immediately returning an OpenAI-compatible **HTTP `429 Too Many Requests`** JSON error in strict mode before another paid upstream call goes out.
- Stores everything in a human-inspectable, append-only **JSONL ledger** with an embedded dark web UI for live telemetry.

---

## Key Features

- **Zero External Dependencies** — Built purely on the Go 1.27 standard library (`net/http`, `net/http/httputil`, `embed`, `encoding/json`, `encoding/csv`, `sync`). Fast compile times, tiny self-contained binary, offline-ready.
- **2026 Multi-Provider Pricing Catalog** — Up-to-date pricing for OpenAI (`gpt-5`, `gpt-5-mini`, `gpt-4.1`, `gpt-4.1-mini`, `o3`, `o4-mini`), Anthropic (`claude-4-opus`, `claude-4-sonnet`, `claude-4-haiku`), Google (`gemini-3-pro`, `gemini-2.5-pro`, `gemini-2.5-flash`), DeepSeek (`deepseek-r1`, `deepseek-v3`), and local free Ollama models (`ollama/llama3.3`, `ollama/qwen3`, `ollama/deepseek-r1`). Supports cached prompt tokens, versioned model snapshot matching, and custom `pricing-overrides.json`.
- **Budget Firewall (Soft & Strict)** — Configure daily and monthly USD limits, 80% warning thresholds, and hard-stop HTTP `429` enforcement when exceeded.
- **Protocol-Aware Reverse Proxy** — Understands OpenAI Chat Completions, OpenAI Responses API, Anthropic Messages API, Google Gemini `generateContent`, DeepSeek, Ollama native API, gzip responses, and Server-Sent Events (`text/event-stream`).
- **Embedded Web Dashboard** — Bundled directly inside the binary via `//go:embed web/*` (zero CDN requests): live KPI cards, daily/monthly budget progress bars with inline policy editor, SVG model spend breakdown, 14-day spend chart, interactive 2026 cost calculator with one-click logging, CSV/JSON export, and filterable API call history.
- **Rich CLI** — Inspect pricing (`models`), estimate call costs (`estimate`), record manual usage (`log`), view spend rollups (`stats`), configure limits (`budget`), seed realistic sample data (`demo`), and start the proxy + dashboard (`serve`).

---

## Installation

### Download Prebuilt Binary
Download the latest release binary from the [GitHub Releases](https://github.com/FrizenSQD/tokencost-guard/releases) page (e.g., `tokencost-guard-v1.0.0-windows-x64.exe`).

### Build from Source (Go 1.27+)
```bash
git clone https://github.com/FrizenSQD/tokencost-guard.git
cd tokencost-guard
go build -ldflags="-s -w" -o tokencost-guard ./cmd/tokencost-guard
```

On Windows PowerShell:
```powershell
go build -ldflags="-s -w" -o tokencost-guard.exe ./cmd/tokencost-guard
```

---

## Quick Start & Usage Examples

### 1. Inspect the 2026 Model Pricing Catalog
```bash
tokencost-guard models
tokencost-guard models --provider anthropic
```

### 2. Estimate Token Costs (with Prompt Caching)
```bash
tokencost-guard estimate --model claude-4-sonnet --input 120000 --cached 80000 --output 8000
tokencost-guard estimate --model gpt-5 --input 50000 --cached 30000 --output 4000 --json
```

### 3. Configure Daily & Monthly Budget Policies
```bash
# Warn at 80% and strictly block upstream proxy calls with HTTP 429 on breach
tokencost-guard budget --daily 10 --monthly 150 --strict

# View current budget policy and utilization
tokencost-guard budget
```

### 4. Manually Log Usage & Inspect Reports
```bash
tokencost-guard log --provider openai --model gpt-5 --input 42000 --cached 20000 --output 3500 --project agent-core
tokencost-guard stats --period today
tokencost-guard stats --period month --json
tokencost-guard stats --period all --csv > usage.csv
```

### 5. Seed Demo Data & Launch the Embedded Web Dashboard
```bash
tokencost-guard demo
tokencost-guard serve --addr 127.0.0.1:8787
# Open http://127.0.0.1:8787 in your browser
```

### 6. Run as a Budget-Guarding Reverse Proxy
Point `tokencost-guard serve` at any OpenAI-, Anthropic-, Gemini-, DeepSeek-, or Ollama-compatible endpoint:

```bash
tokencost-guard serve \
  --addr 127.0.0.1:8787 \
  --upstream https://api.openai.com \
  --daily 15 \
  --monthly 250 \
  --strict
```

Then configure your SDK or CLI agent to route through `tokencost-guard`:
```bash
export OPENAI_BASE_URL="http://127.0.0.1:8787/v1"
```

Optional request headers for fine-grained attribution (automatically stripped before forwarding upstream):
- `X-TokenCost-Project: my-agent` — tags the call under a specific project.
- `X-TokenCost-Provider: deepseek` — overrides automatic provider detection.

Every proxied response includes telemetry headers:
- `X-TokenCost-Guard: active` (or `blocked`)
- `X-TokenCost-Model`, `X-TokenCost-USD`, `X-TokenCost-Tokens`
- `X-TokenCost-Budget-Status: ok | warning | exceeded`
- `X-TokenCost-Daily-Spent`, `X-TokenCost-Monthly-Spent`

### Custom Pricing Overrides
Place a `pricing-overrides.json` file inside your data directory (default `~/.tokencost-guard`, override via `--data` or `TOKENCOST_DATA_DIR`):

```json
{
  "my-finetuned-gpt-5": {
    "provider": "openai",
    "display_name": "Fine-tuned GPT-5",
    "input_per_million": 2.50,
    "cached_input_per_million": 0.25,
    "output_per_million": 15.00,
    "context_window": 400000
  }
}
```

---

## Dashboard REST API

| Method | Endpoint | Description |
| --- | --- | --- |
| `GET` | `/` | Embedded dark Web UI (`//go:embed web/*`) |
| `GET` | `/health` | Service status, version, proxy status, entry count |
| `GET` | `/api/stats?period=today\|month\|all` | Aggregated spend KPIs, breakdowns, 14-day trend, and budget status |
| `GET` | `/api/entries?period=...&provider=...&model=...&limit=50` | Filtered newest-first ledger entries |
| `GET` | `/api/export?format=csv\|json&period=all` | Download usage ledger as CSV or JSON |
| `GET` | `/api/models?provider=...` | Full 2026 model pricing catalog |
| `GET` | `/api/estimate?model=...&input=...&cached=...&output=...` | Itemized USD cost calculation |
| `GET` / `POST` | `/api/budget` | Read or update daily/monthly USD budget policy |
| `POST` | `/api/log` | Record a manual usage entry |
| `POST` | `/api/demo` | Seed realistic 2026 demo entries |
| `ANY` | `/v1/*`, `/v1beta/*`, `/proxy/*` | Cost-guarding reverse proxy (enabled when `--upstream` is set) |

---

## Architecture

```text
tokencost-guard/
├── cmd/tokencost-guard/
│   ├── main.go                 # CLI entrypoint (models, estimate, log, stats, budget, demo, serve)
│   └── main_test.go            # End-to-end CLI workflow tests
├── internal/
│   ├── pricing/
│   │   ├── pricing.go          # 2026 catalog, cache pricing, snapshot resolution & overrides
│   │   └── pricing_test.go
│   ├── ledger/
│   │   ├── ledger.go           # Thread-safe append-only JSONL ledger, rollups, CSV/JSON export
│   │   └── ledger_test.go
│   ├── budget/
│   │   ├── budget.go           # Daily/monthly policy persistence, 80% warnings & 429 builder
│   │   └── budget_test.go
│   ├── proxy/
│   │   ├── proxy.go            # Reverse proxy, JSON/SSE/gzip usage extraction, budget firewall
│   │   └── proxy_test.go
│   └── dashboard/
│       ├── dashboard.go        # Embedded HTTP API & optional proxy route mounting
│       ├── demo.go             # Realistic 2026 multi-provider demo dataset generator
│       ├── dashboard_test.go
│       └── web/index.html      # Self-contained dark dashboard UI (zero external assets)
└── .github/workflows/ci.yml    # Automated vet, test, and build CI
```

---

## Running Tests

```bash
go vet ./...
go test -v ./...
```

On Linux/macOS with race detection enabled:
```bash
go test -race -v ./...
```

---

## License

MIT License — Copyright (c) 2026 Timur Tugarin. See [LICENSE](LICENSE) for details.
