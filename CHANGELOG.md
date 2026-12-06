# Changelog

All notable changes to `tokencost-guard` are documented in this file.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and [Semantic Versioning](https://semver.org/).

## [1.0.0] - 2026-12-06

### Added
- **Zero-dependency Go single binary** built exclusively with the Go 1.27 standard library (`net/http`, `net/http/httputil`, `embed`, `encoding/json`, `encoding/csv`, `sync`).
- **2026 LLM Pricing Catalog (`internal/pricing`)** covering OpenAI (`gpt-5`, `gpt-5-mini`, `gpt-4.1`, `gpt-4.1-mini`, `o3`, `o4-mini`), Anthropic (`claude-4-opus`, `claude-4-sonnet`, `claude-4-haiku`), Google (`gemini-3-pro`, `gemini-2.5-pro`, `gemini-2.5-flash`), DeepSeek (`deepseek-r1`, `deepseek-v3`), and free local Ollama models (`ollama/llama3.3`, `ollama/qwen3`, `ollama/deepseek-r1`), with prompt-cache pricing, versioned model ID matching, and JSON overrides (`pricing-overrides.json`).
- **Thread-safe Append-Only JSONL Usage Ledger (`internal/ledger`)** supporting daily/monthly/all-time rollups, per-provider, per-model, and per-project breakdowns, 14-day spend series, and CSV/JSON exports.
- **Budget Enforcement Engine (`internal/budget`)** supporting daily and monthly USD limits, 80% soft warning thresholds, and strict hard-stop enforcement returning OpenAI-compatible HTTP `429 Too Many Requests` JSON responses.
- **Cost-Guarding HTTP Reverse Proxy (`internal/proxy`)** inspecting OpenAI Chat Completions, OpenAI Responses, Anthropic Messages, Google Gemini, DeepSeek, Ollama, gzip-compressed payloads, and SSE streams to record actual token usage automatically.
- **Embedded Dark Web Dashboard (`internal/dashboard`)** bundled via `//go:embed` with live KPIs, budget progress bars, SVG model-breakdown and 14-day trend charts, an interactive 2026 cost calculator with quick-log, and a filterable recent API calls table.
- **Full CLI Suite (`cmd/tokencost-guard`)**: `models`, `estimate`, `log`, `stats`, `budget`, `demo`, `serve`, and `version`.
- **Automated Test Suite & CI**: comprehensive unit and `httptest` integration tests across all packages plus cross-platform GitHub Actions workflow.
