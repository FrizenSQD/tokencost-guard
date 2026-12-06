package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestCLIWorkflowEndToEnd(t *testing.T) {
	dataDir := t.TempDir()

	// 1. version
	var out, errBuf bytes.Buffer
	if code := run([]string{"version"}, &out, &errBuf); code != 0 {
		t.Fatalf("version exit = %d, stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), Version) {
		t.Errorf("version output = %q", out.String())
	}

	// 2. models
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"models", "--data", dataDir}, &out, &errBuf); code != 0 {
		t.Fatalf("models exit = %d, stderr=%s", code, errBuf.String())
	}
	for _, want := range []string{"gpt-5", "claude-4-sonnet", "gemini-2.5-flash", "deepseek-r1", "ollama/llama3.3"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("models output missing %q", want)
		}
	}

	// 3. estimate --json
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"estimate", "--model", "gpt-5", "--input", "100000", "--cached", "40000", "--output", "10000", "--json", "--data", dataDir}, &out, &errBuf); code != 0 {
		t.Fatalf("estimate exit = %d, stderr=%s", code, errBuf.String())
	}
	var est map[string]any
	if err := json.Unmarshal(out.Bytes(), &est); err != nil {
		t.Fatalf("decode estimate json: %v", err)
	}
	if est["provider"] != "openai" {
		t.Errorf("unexpected estimate json: %+v", est)
	}

	// 4. budget --daily 5 --monthly 100 --strict
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"budget", "--daily", "5", "--monthly", "100", "--strict", "--data", dataDir}, &out, &errBuf); code != 0 {
		t.Fatalf("budget exit = %d, stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "STRICT") {
		t.Errorf("expected STRICT in budget output: %s", out.String())
	}

	// 5. log
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"log", "--provider", "openai", "--model", "gpt-5", "--input", "50000", "--output", "5000", "--project", "cli-smoke", "--data", dataDir}, &out, &errBuf); code != 0 {
		t.Fatalf("log exit = %d, stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "cli-smoke") {
		t.Errorf("expected project in log output: %s", out.String())
	}

	// 6. stats --period today --json
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"stats", "--period", "today", "--json", "--data", dataDir}, &out, &errBuf); code != 0 {
		t.Fatalf("stats exit = %d, stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), `"total_requests": 1`) {
		t.Errorf("expected 1 request in stats json: %s", out.String())
	}

	// 7. demo
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"demo", "--data", dataDir}, &out, &errBuf); code != 0 {
		t.Fatalf("demo exit = %d, stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Seeded") {
		t.Errorf("unexpected demo output: %s", out.String())
	}

	// 8. unknown command -> exit 2
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"nonexistent"}, &out, &errBuf); code != 2 {
		t.Errorf("unknown command exit = %d, want 2", code)
	}
}
