package agent

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/magodo/terraform-provider-ai/internal/protocol"
)

func TestConfigCommand(t *testing.T) {
	bin, args, err := (Config{
		Driver: DriverPi,
		Model:  "sonnet",
		Args:   []string{"--thinking", "low"},
	}).Command()
	if err != nil {
		t.Fatal(err)
	}
	if bin != "pi" {
		t.Fatalf("got bin %q, want pi", bin)
	}
	want := "--mode json --no-session --model sonnet --thinking low"
	if got := strings.Join(args, " "); got != want {
		t.Fatalf("got args %q, want %q", got, want)
	}

	if _, _, err := (Config{Driver: "unknown"}).Command(); err == nil {
		t.Fatal("expected error for unsupported driver")
	}
}

func TestExtractJSONObject(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{
			name:  "plain json",
			input: `  {"diagnostics": []}  `,
			want:  `{"diagnostics": []}`,
		},
		{
			name:  "markdown json fence",
			input: "```json\n{\"new_state\": null}\n```",
			want:  `{"new_state": null}`,
		},
		{
			name:  "markdown bare fence",
			input: "```\n{\"new_state\": null}\n```",
			want:  `{"new_state": null}`,
		},
		{
			name:    "empty",
			input:   "   ",
			wantErr: true,
		},
		{
			name:    "prose",
			input:   "Here is your result: {}",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := extractJSONObject([]byte(tt.input))
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if string(got) != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestInvokeErrorHandling(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("requires sh")
	}

	env := protocol.Envelope{
		ProtocolVersion: protocol.ProtocolVersion,
		Method:          protocol.MethodReadResource,
		Request: protocol.ReadResourceRequest{
			TypeName:     "ai_resource",
			CurrentState: json.RawMessage(`{"id":"1","kind":"demo"}`),
		},
	}

	t.Run("includes stderr on non-zero exit", func(t *testing.T) {
		script := writeFakeAgent(t, `printf 'cli failure details\n' >&2; exit 1`)
		cfg := Config{Driver: DriverPi, Binary: script}

		var resp protocol.ReadResourceResponse
		err := Invoke(t.Context(), cfg, env, &resp)
		if err == nil {
			t.Fatal("expected error on non-zero exit")
		}
		if !strings.Contains(err.Error(), "cli failure details") {
			t.Fatalf("expected stderr details in error, got: %v", err)
		}
	})

	t.Run("rejects unknown response fields", func(t *testing.T) {
		script := writeFakeAgent(t, `printf '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\"unexpected\":true}"}]}}\n'`)
		cfg := Config{Driver: DriverPi, Binary: script}

		var resp protocol.ReadResourceResponse
		if err := Invoke(t.Context(), cfg, env, &resp); err == nil {
			t.Fatal("expected error for unknown JSON field")
		}
	})

	t.Run("fails on assistant error stopReason", func(t *testing.T) {
		script := writeFakeAgent(t, `printf '{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"rate limited","content":[]}}\n'`)
		cfg := Config{Driver: DriverPi, Binary: script}

		var resp protocol.ReadResourceResponse
		err := Invoke(t.Context(), cfg, env, &resp)
		if err == nil || !strings.Contains(err.Error(), "rate limited") {
			t.Fatalf("expected error with stopReason details, got: %v", err)
		}
	})

	t.Run("parses multi-turn stream with tool events", func(t *testing.T) {
		script := writeFakeAgent(t, `cat <<'EOF'
{"type":"session","version":3,"id":"s1"}
{"type":"turn_start"}
{"type":"tool_execution_start","toolCallId":"c1","toolName":"bash","args":{"command":"az group show"}}
{"type":"tool_execution_end","toolCallId":"c1","toolName":"bash","isError":false,"durationMs":42,"result":{"content":[{"type":"text","text":"{\"name\":\"rg\"}"}]}}
{"type":"message_end","message":{"role":"assistant","model":"test","stopReason":"toolUse","content":[{"type":"text","text":"Checking resource group..."}]}}
{"type":"turn_start"}
{"type":"message_end","message":{"role":"assistant","model":"test","stopReason":"stop","content":[{"type":"text","text":"{\"new_state\":{\"id\":\"1\",\"kind\":\"demo\",\"output\":{\"name\":\"rg\"}},\"diagnostics\":[]}"}]}}
{"type":"agent_settled","aborted":false}
EOF`)
		cfg := Config{Driver: DriverPi, Binary: script}

		var resp protocol.ReadResourceResponse
		if err := Invoke(t.Context(), cfg, env, &resp); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(string(resp.NewState), `"name":"rg"`) {
			t.Fatalf("unexpected new_state: %s", resp.NewState)
		}
	})
}

func writeFakeAgent(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fake-agent")
	content := "#!/bin/sh\n" + body + "\n"
	if err := os.WriteFile(p, []byte(content), 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestInvokeWithRealPi exercises the real installed `pi` CLI against a local
// mock OpenAI-compatible HTTP server (no external network or model login).
// Run with: TEST_REAL_PI=1 go test -v ./internal/agent
func TestInvokeWithRealPi(t *testing.T) {
	if os.Getenv("TEST_REAL_PI") == "" {
		t.Skip("set TEST_REAL_PI=1 with pi on PATH to run")
	}
	if _, err := exec.LookPath("pi"); err != nil {
		t.Fatalf("pi not found on PATH: %v", err)
	}

	home := t.TempDir()
	agentDir := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", agentDir)
	t.Setenv("PI_OFFLINE", "1")

	dataFile := filepath.Join(agentDir, "object.json")
	if err := os.WriteFile(dataFile, []byte(`{"name":"docs","visibility":"private","html_url":"https://example.test/docs"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode model request: %v", err)
			return
		}
		rawReq, _ := json.Marshal(req)

		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		var delta any
		finish := "stop"
		if n == 1 {
			delta = map[string]any{
				"role": "assistant",
				"tool_calls": []any{
					map[string]any{
						"index": 0,
						"id":    "call_read_1",
						"type":  "function",
						"function": map[string]string{
							"name":      "read",
							"arguments": fmt.Sprintf(`{"path":%q}`, dataFile),
						},
					},
				},
			}
			finish = "tool_calls"
		} else {
			if !strings.Contains(string(rawReq), "https://example.test/docs") {
				t.Error("expected pi tool result to be fed back to model")
			}
			delta = map[string]string{
				"role":    "assistant",
				"content": `{"new_state":{"id":"repo/1","kind":"demo/repo","output":{"name":"docs","visibility":"private","html_url":"https://example.test/docs"}},"diagnostics":[]}`,
			}
		}

		for _, choice := range []any{
			map[string]any{"index": 0, "delta": delta, "finish_reason": nil},
			map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": finish},
		} {
			chunk, _ := json.Marshal(map[string]any{
				"id":      "cmpl_test",
				"object":  "chat.completion.chunk",
				"created": 1,
				"model":   "mock-model",
				"choices": []any{choice},
			})
			fmt.Fprintf(w, "data: %s\n\n", chunk)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	modelsJSON := fmt.Sprintf(`{
		"providers": {
			"localmock": {
				"baseUrl": %q,
				"api": "openai-completions",
				"apiKey": "mock-key",
				"models": [{
					"id": "mock-model",
					"name": "Mock Model",
					"reasoning": false,
					"input": ["text"],
					"contextWindow": 64000,
					"maxTokens": 1024
				}]
			}
		}
	}`, srv.URL+"/v1")
	if err := os.WriteFile(filepath.Join(agentDir, "models.json"), []byte(modelsJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := Config{
		Driver: DriverPi,
		Model:  "localmock/mock-model",
		Args:   []string{"--no-extensions", "--no-mcp", "--no-context-files", "--tools", "read"},
	}
	env := protocol.Envelope{
		ProtocolVersion: protocol.ProtocolVersion,
		Method:          protocol.MethodReadResource,
		ProviderContext: protocol.ProviderContext{
			Settings: json.RawMessage(`{"platform":"demo"}`),
		},
		Request: protocol.ReadResourceRequest{
			TypeName:     "ai_resource",
			CurrentState: json.RawMessage(`{"id":"repo/1","kind":"demo/repo","properties":{"name":"docs"}}`),
		},
	}

	var resp protocol.ReadResourceResponse
	if err := Invoke(t.Context(), cfg, env, &resp); err != nil {
		t.Fatalf("Invoke failed after %d model calls: %v", calls.Load(), err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 model turns (tool call + final response), got %d", calls.Load())
	}
	if !strings.Contains(string(resp.NewState), "https://example.test/docs") {
		t.Fatalf("unexpected new_state: %s", resp.NewState)
	}
}
