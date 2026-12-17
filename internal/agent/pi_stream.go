package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/hashicorp/terraform-plugin-log/tflog"
)

const maxStreamLineBytes = 16 << 20 // 16 MiB per JSONL event line

type piEvent struct {
	Type          string           `json:"type"`
	ToolCallID    string           `json:"toolCallId,omitempty"`
	ToolName      string           `json:"toolName,omitempty"`
	Args          json.RawMessage  `json:"args,omitempty"`
	PartialResult *piToolResult    `json:"partialResult,omitempty"`
	Result        *piToolResult    `json:"result,omitempty"`
	IsError       bool             `json:"isError,omitempty"`
	DurationMs    *int64           `json:"durationMs,omitempty"`
	Message       *piMessage       `json:"message,omitempty"`
	Aborted       bool             `json:"aborted,omitempty"`
	Attempt       int              `json:"attempt,omitempty"`
	MaxAttempts   int              `json:"maxAttempts,omitempty"`
	ErrorMessage  string           `json:"errorMessage,omitempty"`
	FinalError    string           `json:"finalError,omitempty"`
	Success       bool             `json:"success,omitempty"`
	AssistantEv   *piAssistantDiff `json:"assistantMessageEvent,omitempty"`
}

type piAssistantDiff struct {
	Type    string `json:"type"`
	Content string `json:"content,omitempty"`
}

type piToolResult struct {
	Content []piContentBlock `json:"content"`
}

type piMessage struct {
	Role         string          `json:"role"`
	Model        string          `json:"model,omitempty"`
	StopReason   string          `json:"stopReason,omitempty"`
	ErrorMessage string          `json:"errorMessage,omitempty"`
	Content      json.RawMessage `json:"content"`
	Usage        *piMessageUsage `json:"usage,omitempty"`
}

type piMessageUsage struct {
	Input       int `json:"input"`
	Output      int `json:"output"`
	TotalTokens int `json:"totalTokens"`
}

type piContentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Thinking string `json:"thinking,omitempty"`
}

type assistantOutcome struct {
	Model        string
	StopReason   string
	ErrorMessage string
	Text         string
}

// consumePiJSONStream reads Pi's `--mode json` JSONL event stream line-by-line
// (splitting strictly on LF per Pi's JSON framing spec), emits live tflog
// entries, and returns the final assistant message outcome.
func consumePiJSONStream(ctx context.Context, method string, r io.Reader) (*assistantOutcome, error) {
	reader := bufio.NewReaderSize(r, 64*1024)
	var (
		turn int
		last *assistantOutcome
	)

	for {
		line, err := readLineLimited(reader, maxStreamLineBytes)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("read agent event stream: %w", err)
		}

		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var ev piEvent
			if uerr := json.Unmarshal(trimmed, &ev); uerr != nil {
				tflog.Trace(ctx, "Agent non-JSON stdout line", map[string]any{
					"method": method,
					"line":   string(trimmed),
				})
			} else {
				handlePiEvent(ctx, method, &ev, &turn, &last)
			}
		}

		if errors.Is(err, io.EOF) {
			break
		}
	}

	return last, nil
}

func handlePiEvent(ctx context.Context, method string, ev *piEvent, turn *int, last **assistantOutcome) {
	switch ev.Type {
	case "session":
		tflog.Trace(ctx, "Agent session initialized", map[string]any{
			"method": method,
		})

	case "turn_start":
		*turn++
		tflog.Debug(ctx, "Agent turn started", map[string]any{
			"method": method,
			"turn":   *turn,
		})

	case "tool_execution_start":
		fields := map[string]any{
			"method":       method,
			"tool":         ev.ToolName,
			"tool_call_id": ev.ToolCallID,
		}
		if len(ev.Args) > 0 {
			fields["args"] = string(ev.Args)
		}
		tflog.Debug(ctx, "Agent tool started", fields)

	case "tool_execution_update":
		if ev.PartialResult != nil {
			tflog.Trace(ctx, "Agent tool update", map[string]any{
				"method":       method,
				"tool":         ev.ToolName,
				"tool_call_id": ev.ToolCallID,
				"output":       joinTextBlocks(ev.PartialResult.Content),
			})
		}

	case "tool_execution_end":
		fields := map[string]any{
			"method":       method,
			"tool":         ev.ToolName,
			"tool_call_id": ev.ToolCallID,
			"is_error":     ev.IsError,
		}
		if ev.DurationMs != nil {
			fields["duration_ms"] = *ev.DurationMs
		}
		tflog.Debug(ctx, "Agent tool finished", fields)
		if ev.Result != nil {
			if output := joinTextBlocks(ev.Result.Content); output != "" {
				tflog.Trace(ctx, "Agent tool result", map[string]any{
					"method":       method,
					"tool":         ev.ToolName,
					"tool_call_id": ev.ToolCallID,
					"is_error":     ev.IsError,
					"output":       output,
				})
			}
		}

	case "message_update":
		if ev.AssistantEv != nil && ev.AssistantEv.Type == "thinking_end" && ev.AssistantEv.Content != "" {
			tflog.Trace(ctx, "Agent thinking", map[string]any{
				"method":   method,
				"thinking": ev.AssistantEv.Content,
			})
		}

	case "message_end":
		if ev.Message == nil || ev.Message.Role != "assistant" {
			return
		}
		text, thinking := extractAssistantContent(ev.Message.Content)
		outcome := &assistantOutcome{
			Model:        ev.Message.Model,
			StopReason:   ev.Message.StopReason,
			ErrorMessage: ev.Message.ErrorMessage,
			Text:         text,
		}
		*last = outcome

		fields := map[string]any{
			"method":      method,
			"model":       outcome.Model,
			"stop_reason": outcome.StopReason,
		}
		if ev.Message.Usage != nil && ev.Message.Usage.TotalTokens > 0 {
			fields["total_tokens"] = ev.Message.Usage.TotalTokens
		}
		if outcome.ErrorMessage != "" {
			fields["error"] = outcome.ErrorMessage
		}
		if text != "" {
			fields["text"] = text
		}
		tflog.Debug(ctx, "Agent assistant message", fields)
		if thinking != "" {
			tflog.Trace(ctx, "Agent assistant thinking", map[string]any{
				"method":   method,
				"thinking": thinking,
			})
		}

	case "auto_retry_start":
		tflog.Warn(ctx, "Agent retrying model request", map[string]any{
			"method":       method,
			"attempt":      ev.Attempt,
			"max_attempts": ev.MaxAttempts,
			"error":        ev.ErrorMessage,
		})

	case "auto_retry_end":
		fields := map[string]any{
			"method":  method,
			"attempt": ev.Attempt,
			"success": ev.Success,
		}
		if ev.FinalError != "" {
			fields["error"] = ev.FinalError
		}
		tflog.Debug(ctx, "Agent retry finished", fields)

	case "agent_settled":
		tflog.Debug(ctx, "Agent settled", map[string]any{
			"method":  method,
			"aborted": ev.Aborted,
		})
	}
}

func extractAssistantContent(raw json.RawMessage) (text string, thinking string) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return s, ""
		}
		return "", ""
	}
	var blocks []piContentBlock
	if err := json.Unmarshal(trimmed, &blocks); err != nil {
		return "", ""
	}
	var textParts, thinkParts []string
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if b.Text != "" {
				textParts = append(textParts, b.Text)
			}
		case "thinking":
			if b.Thinking != "" {
				thinkParts = append(thinkParts, b.Thinking)
			}
		}
	}
	return strings.Join(textParts, "\n"), strings.Join(thinkParts, "\n")
}

func joinTextBlocks(blocks []piContentBlock) string {
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// readLineLimited reads until LF ('\n') or EOF while enforcing a maximum line
// size, stripping an optional trailing CR ('\r').
func readLineLimited(r *bufio.Reader, limit int) ([]byte, error) {
	var buf []byte
	for {
		frag, err := r.ReadSlice('\n')
		if len(buf)+len(frag) > limit {
			return nil, fmt.Errorf("line exceeded %d bytes", limit)
		}
		buf = append(buf, frag...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		buf = bytes.TrimSuffix(buf, []byte("\n"))
		buf = bytes.TrimSuffix(buf, []byte("\r"))
		return buf, err
	}
}
