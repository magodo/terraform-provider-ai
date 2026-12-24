package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/magodo/terraform-provider-ai/internal/protocol"
)

func TestPrepareCommand(t *testing.T) {
	bin, args, useStdin, err := (Config{
		Path: "claude",
		Args: []string{"-p", "--model", "sonnet"},
	}).prepareCommand("hello prompt")
	if err != nil {
		t.Fatal(err)
	}
	if bin != "claude" || !useStdin || !slices.Equal(args, []string{"-p", "--model", "sonnet"}) {
		t.Fatalf("unexpected result: bin=%q args=%v useStdin=%v", bin, args, useStdin)
	}

	bin, args, useStdin, err = (Config{
		Path: "copilot",
		Args: []string{"-p", "{{prompt}}"},
	}).prepareCommand("hello prompt")
	if err != nil {
		t.Fatal(err)
	}
	if bin != "copilot" || useStdin || !slices.Equal(args, []string{"-p", "hello prompt"}) {
		t.Fatalf("unexpected {{prompt}} substitution: bin=%q args=%v useStdin=%v", bin, args, useStdin)
	}

	if _, _, _, err := (Config{Path: "   "}).prepareCommand("x"); err == nil {
		t.Fatal("expected error for empty path")
	}
}

func TestBuildPromptFastPathToggle(t *testing.T) {
	base := protocol.Envelope{
		ProtocolVersion: protocol.ProtocolVersion,
		Method:          protocol.MethodReadResource,
		Request:         protocol.ReadResourceRequest{TypeName: "ai_resource", CurrentState: json.RawMessage(`{"id":"1"}`)},
	}

	disabledPrompt, err := BuildPrompt(base)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(disabledPrompt), "fast_path") {
		t.Fatalf("expected fast_path omitted when EnableFastPath=false, got:\n%s", disabledPrompt)
	}

	base.EnableFastPath = true
	enabledPrompt, err := BuildPrompt(base)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(enabledPrompt), "fast_path") {
		t.Fatalf("expected fast_path included when EnableFastPath=true, got:\n%s", enabledPrompt)
	}
	if strings.Contains(string(enabledPrompt), "Flexible properties mode") {
		t.Fatalf("expected flexible properties omitted when FlexibleProperties=false, got:\n%s", enabledPrompt)
	}

	base.FlexibleProperties = true
	flexPrompt, err := BuildPrompt(base)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(flexPrompt), "Flexible properties mode") {
		t.Fatalf("expected flexible properties included when FlexibleProperties=true, got:\n%s", flexPrompt)
	}

	importPrompt, err := BuildPrompt(protocol.Envelope{
		ProtocolVersion: protocol.ProtocolVersion,
		Method:          protocol.MethodImportResourceState,
		Request: protocol.ImportResourceStateRequest{
			TypeName: "ai_resource",
			ID:       "/subscriptions/sub-1/resourceGroups/rg-1",
		},
		EnableFastPath: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(importPrompt), "RPC: ImportResourceState") || !strings.Contains(string(importPrompt), "ambiguous") {
		t.Fatalf("expected ImportResourceState ambiguity instructions, got:\n%s", importPrompt)
	}
	if !strings.Contains(string(importPrompt), "read_command") {
		t.Fatalf("expected fast_path read_command instruction for ImportResourceState, got:\n%s", importPrompt)
	}

	actionPrompt, err := BuildPrompt(protocol.Envelope{
		ProtocolVersion: protocol.ProtocolVersion,
		Method:          protocol.MethodInvokeAction,
		Request: protocol.InvokeActionRequest{
			ActionType: "ai_action",
			Config:     []byte(`{"action":"restart","target_id":"/vm/1"}`),
		},
		EnableFastPath: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(actionPrompt), "RPC: InvokeAction") || !strings.Contains(string(actionPrompt), `{"notes": "..."}`) || strings.Contains(string(actionPrompt), "invoke_command") {
		t.Fatalf("expected InvokeAction instructions asking only for fast_path notes, got:\n%s", actionPrompt)
	}
}

func TestBuildPromptReadOnly(t *testing.T) {
	for method, readOnly := range map[string]bool{
		protocol.MethodPlanResourceChange:  true,
		protocol.MethodReadResource:        true,
		protocol.MethodImportResourceState: true,
		protocol.MethodReadDataSource:      true,
		protocol.MethodApplyResourceChange: false,
		protocol.MethodInvokeAction:        false,
	} {
		prompt, err := BuildPrompt(protocol.Envelope{Method: method})
		if err != nil {
			t.Fatal(err)
		}
		i := strings.Index(string(prompt), "This RPC is READ-ONLY")
		if (i >= 0) != readOnly {
			t.Errorf("%s: read-only instructions present=%v, want %v", method, i >= 0, readOnly)
		}
		// Up front: right after the first line, which states the agent's role.
		if lines := strings.Split(string(prompt), "\n"); readOnly && !strings.HasPrefix(lines[1], "This RPC is READ-ONLY") {
			t.Errorf("%s: read-only instructions must be the second line, got %q", method, lines[1])
		}
	}
}

func TestDecodeResponse(t *testing.T) {
	const resp = `{"new_state":null}`
	tests := []struct {
		name, input       string
		wantErr           string // substring, or "" if valid
		wantText          string
		wantIgnoredFields []string
	}{
		{name: "plain", input: "  " + resp + "  "},
		{name: "json fence", input: "```json\n" + resp + "\n```"},
		{name: "bare fence", input: "```\n" + resp + "\n```"},
		{name: "prose after", input: resp + "\n\nI also checked the object.", wantText: "I also checked the object."},
		{name: "prose before a fence", input: "I deleted it.\n\n```json\n" + resp + "\n```", wantText: "I deleted it."},
		{name: "same line as prose", input: "Here is the result: " + resp, wantText: "Here is the result:"},
		{name: "JSON example in prose", input: "The API returned\n{\"domain\":\"x\"}\nso:\n" + resp, wantText: "The API returned\n{\"domain\":\"x\"}\nso:"},
		{name: "repeated response", input: resp + "\n" + resp, wantText: resp},
		{name: "harmless unknown fields", input: `{"new_state":null,"fast_path_hint":null,"note":"x"}`, wantIgnoredFields: []string{"fast_path_hint", "note"}},
		{name: "empty", input: "   ", wantErr: "empty stdout"},
		{name: "no JSON", input: "I could not find it.", wantErr: "did not contain a JSON response object"},
		{name: "different responses", input: resp + "\n" + `{"new_state":{"id":"a"}}`, wantErr: "more than one different"},
		{name: "no response object", input: "{\"domain\":\"x\"}\n{\"other\":1}", wantErr: "none of them"},
		{name: "misspelled diagnostics", input: `{"new_state":null,"diagnostic":[{"severity":"ERROR","summary":"x"}]}`, wantErr: `"diagnostic", which looks like a misspelling of "diagnostics"`},
		{name: "wrong type", input: `{"new_state":null,"diagnostics":"none"}`, wantErr: "cannot unmarshal"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out protocol.ReadResourceResponse
			got, err := DecodeResponse(protocol.MethodReadResource, []byte(tt.input), &out)
			if tt.wantErr != "" {
				var invalid *InvalidResponseError
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) || !errors.As(err, &invalid) || string(invalid.Output) != tt.input {
					t.Fatalf("expected an InvalidResponseError containing %q, got %v", tt.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !jsonEqual(got.JSON, []byte(resp)) && !strings.Contains(tt.name, "unknown") {
				t.Fatalf("got response %s", got.JSON)
			}
			if got.IgnoredText != tt.wantText || !slices.Equal(got.IgnoredFields, tt.wantIgnoredFields) {
				t.Fatalf("got ignored text %q and fields %v", got.IgnoredText, got.IgnoredFields)
			}
		})
	}
}

func TestReadLineLimitedTruncatesAndContinues(t *testing.T) {
	long := strings.Repeat("x", 100)
	r := bufio.NewReaderSize(strings.NewReader(long+"\nnext\r\nlast"), 16)

	line, truncated, err := readLineLimited(r, 10)
	if err != nil || !truncated || string(line) != strings.Repeat("x", 10) {
		t.Fatalf("overlong line: got %q truncated=%v err=%v", line, truncated, err)
	}
	line, truncated, err = readLineLimited(r, 10)
	if err != nil || truncated || string(line) != "next" {
		t.Fatalf("line after truncated one: got %q truncated=%v err=%v", line, truncated, err)
	}
	line, truncated, err = readLineLimited(r, 10)
	if !errors.Is(err, io.EOF) || truncated || string(line) != "last" {
		t.Fatalf("final unterminated line: got %q truncated=%v err=%v", line, truncated, err)
	}
}

func TestInvoke(t *testing.T) {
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

	t.Run("reads stdin prompt and returns json response", func(t *testing.T) {
		script := writeFakeAgent(t, `cat >/dev/null; printf 'working...\n' >&2; printf '{"new_state":{"id":"1","kind":"demo","output":{"name":"rg"}},"diagnostics":[]}\n'`)
		cfg := Config{Path: script}

		var resp protocol.ReadResourceResponse
		if err := Invoke(t.Context(), cfg, env, &resp); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(string(resp.NewState), `"name":"rg"`) {
			t.Fatalf("unexpected new_state: %s", resp.NewState)
		}
	})

	t.Run("supports {{prompt}} arg placeholder", func(t *testing.T) {
		script := writeFakeAgent(t, `case "$1" in *ReadResource*) printf '{"new_state":null,"diagnostics":[]}\n';; *) exit 2;; esac`)
		cfg := Config{Path: script, Args: []string{"{{prompt}}"}}

		var resp protocol.ReadResourceResponse
		if err := Invoke(t.Context(), cfg, env, &resp); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !protocol.IsExplicitNull(resp.NewState) {
			t.Fatalf("expected null new_state, got: %s", resp.NewState)
		}
	})

	t.Run("includes stderr on non-zero exit", func(t *testing.T) {
		script := writeFakeAgent(t, `printf 'cli failure details\n' >&2; exit 1`)
		cfg := Config{Path: script}

		var resp protocol.ReadResourceResponse
		err := Invoke(t.Context(), cfg, env, &resp)
		if err == nil {
			t.Fatal("expected error on non-zero exit")
		}
		if !strings.Contains(err.Error(), "cli failure details") {
			t.Fatalf("expected stderr details in error, got: %v", err)
		}
	})

	t.Run("rejects misspelled response fields", func(t *testing.T) {
		script := writeFakeAgent(t, `printf '{"newState":null}\n'`)
		cfg := Config{Path: script}

		var resp protocol.ReadResourceResponse
		if err := Invoke(t.Context(), cfg, env, &resp); err == nil || !strings.Contains(err.Error(), "misspelling") {
			t.Fatalf("expected an error for a misspelled JSON field, got %v", err)
		}
	})

	// Regression: a single stderr line longer than maxStderrBytes used to stop
	// stderr draining, blocking the agent on a full pipe until the timeout.
	t.Run("keeps draining stderr after an overlong line", func(t *testing.T) {
		// ~512 KiB single stderr line (8x maxStderrBytes, well beyond the pipe
		// buffer), then a second line, then a valid response on stdout.
		script := writeFakeAgent(t, `cat >/dev/null; head -c 524288 /dev/zero | tr '\0' x >&2; printf '\nafter-long-line\n' >&2; printf '{"new_state":null,"diagnostics":[]}\n'`)
		cfg := Config{Path: script}

		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		start := time.Now()
		var resp protocol.ReadResourceResponse
		if err := Invoke(ctx, cfg, env, &resp); err != nil {
			t.Fatalf("unexpected error after %s: %v", time.Since(start), err)
		}
		if elapsed := time.Since(start); elapsed > 10*time.Second {
			t.Fatalf("agent call took %s; stderr was not drained", elapsed)
		}
		if !protocol.IsExplicitNull(resp.NewState) {
			t.Fatalf("expected null new_state, got: %s", resp.NewState)
		}
	})

	// Regression: stdout beyond maxStdoutBytes used to stop stdout draining,
	// blocking the agent on a full pipe until the timeout.
	t.Run("fails fast when stdout exceeds the cap", func(t *testing.T) {
		script := writeFakeAgent(t, `cat >/dev/null; head -c 8388608 /dev/zero | tr '\0' x`)
		cfg := Config{Path: script}

		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		start := time.Now()
		var resp protocol.ReadResourceResponse
		err := Invoke(ctx, cfg, env, &resp)
		if err == nil {
			t.Fatal("expected error for oversized stdout")
		}
		if elapsed := time.Since(start); elapsed > 10*time.Second {
			t.Fatalf("agent call took %s; stdout was not drained (err: %v)", elapsed, err)
		}
		if !strings.Contains(err.Error(), "exceeded") {
			t.Fatalf("expected output-exceeded error, got: %v", err)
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

// TestInvokeWithRealPi exercises an installed `pi` CLI configured via generic
// path + args against a local mock OpenAI-compatible HTTP server.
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
		Path: "pi",
		Args: []string{"--print", "--no-session", "--model", "localmock/mock-model", "--no-extensions", "--no-mcp", "--no-context-files", "--tools", "read"},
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
