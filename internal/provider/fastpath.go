package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/magodo/terraform-plugin-framework-helper/dynamic"
	"github.com/magodo/terraform-provider-ai/internal/protocol"
)

const (
	fastPathCacheEnv    = "TF_AI_CACHE_DIR"
	fastPathReadTimeout = 30 * time.Second
	fastPathMaxStdout   = 4 << 20 // 4 MiB
	fastPathMaxStderr   = 64 << 10
)

var placeholderPattern = regexp.MustCompile(`\{\{([A-Za-z0-9_.-]+)\}\}`)

var disallowedFastPathShells = map[string]struct{}{
	"sh": {}, "bash": {}, "zsh": {}, "dash": {}, "ksh": {}, "fish": {},
	"cmd": {}, "cmd.exe": {}, "powershell": {}, "powershell.exe": {}, "pwsh": {}, "pwsh.exe": {},
}

type fastPathEntry struct {
	Kind        string   `json:"kind"`
	ReadCommand []string `json:"read_command"`
}

func fastPathCacheDir() (string, bool) {
	if env := strings.TrimSpace(os.Getenv(fastPathCacheEnv)); env != "" {
		switch strings.ToLower(env) {
		case "off", "none", "false", "0":
			return "", false
		default:
			return env, true
		}
	}
	base, err := os.UserCacheDir()
	if err != nil || strings.TrimSpace(base) == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "terraform-provider-ai", "fastpath"), true
}

func fastPathKey(pctx protocol.ProviderContext, kind string) (string, error) {
	raw, err := json.Marshal(struct {
		Settings     json.RawMessage `json:"settings,omitempty"`
		Instructions string          `json:"instructions,omitempty"`
		Kind         string          `json:"kind"`
	}{
		Settings:     pctx.Settings,
		Instructions: pctx.Instructions,
		Kind:         kind,
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// validateReadCommand ensures a cached read_command is a direct, shell-free
// argv template parameterized by at least one instance placeholder
// ({{id}}, {{properties.<path>}}, or {{output.<path>}}).
func validateReadCommand(cmd []string) error {
	if len(cmd) < 2 {
		return errors.New("read_command must include an executable and at least one argument")
	}
	exe := strings.TrimSpace(cmd[0])
	if exe == "" {
		return errors.New("read_command executable must not be empty")
	}
	base := strings.ToLower(filepath.Base(exe))
	if _, forbidden := disallowedFastPathShells[base]; forbidden {
		return fmt.Errorf("read_command must not invoke a shell (%q)", base)
	}

	hasInstanceRef := false
	for i, arg := range cmd {
		if strings.ContainsRune(arg, 0) {
			return errors.New("read_command must not contain NUL bytes")
		}
		if i == 0 {
			continue
		}
		for _, m := range placeholderPattern.FindAllStringSubmatch(arg, -1) {
			name := m[1]
			switch {
			case name == "id", strings.HasPrefix(name, "properties."), strings.HasPrefix(name, "output."):
				hasInstanceRef = true
			case name == "kind", name == "parent_id", strings.HasPrefix(name, "settings."):
				// Allowed context placeholders, but not sufficient on their own.
			default:
				return fmt.Errorf("unsupported read_command placeholder %q", m[0])
			}
		}
	}
	if !hasInstanceRef {
		return errors.New("read_command arguments must reference {{id}}, {{properties.<key>}}, or {{output.<key>}}")
	}
	return nil
}

func loadFastPathReadCommand(pctx protocol.ProviderContext, kind string) ([]string, bool) {
	dir, ok := fastPathCacheDir()
	if !ok {
		return nil, false
	}
	key, err := fastPathKey(pctx, kind)
	if err != nil {
		return nil, false
	}
	raw, err := os.ReadFile(filepath.Join(dir, key+".json"))
	if err != nil {
		return nil, false
	}
	var entry fastPathEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		return nil, false
	}
	if entry.Kind != kind || validateReadCommand(entry.ReadCommand) != nil {
		return nil, false
	}
	return entry.ReadCommand, true
}

func saveFastPathReadCommand(ctx context.Context, pctx protocol.ProviderContext, kind string, fp *protocol.FastPath) {
	if fp == nil || len(fp.ReadCommand) == 0 {
		return
	}
	if err := validateReadCommand(fp.ReadCommand); err != nil {
		tflog.Debug(ctx, "Ignoring invalid fast-path read_command from agent", map[string]any{
			"kind":   kind,
			"reason": err.Error(),
		})
		return
	}
	dir, ok := fastPathCacheDir()
	if !ok {
		return
	}
	key, err := fastPathKey(pctx, kind)
	if err != nil {
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	payload, err := json.MarshalIndent(fastPathEntry{
		Kind:        kind,
		ReadCommand: fp.ReadCommand,
	}, "", "  ")
	if err != nil {
		return
	}

	tmp, err := os.CreateTemp(dir, key+".*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if err := os.Rename(tmpPath, filepath.Join(dir, key+".json")); err != nil {
		_ = os.Remove(tmpPath)
		return
	}

	tflog.Debug(ctx, "Cached fast-path read_command", map[string]any{
		"kind":    kind,
		"command": fp.ReadCommand,
	})
}

// fastPathVars provides the values available for {{...}} substitution in a
// fast-path read_command.
type fastPathVars struct {
	ID         string
	ParentID   string
	Kind       string
	Properties json.RawMessage
	Output     json.RawMessage
	Settings   json.RawMessage
}

func resolveFastPathArgs(template []string, vars fastPathVars) ([]string, error) {
	if err := validateReadCommand(template); err != nil {
		return nil, err
	}
	args := make([]string, len(template)-1)
	for i, arg := range template[1:] {
		var resolveErr error
		resolved := placeholderPattern.ReplaceAllStringFunc(arg, func(token string) string {
			if resolveErr != nil {
				return token
			}
			name := token[2 : len(token)-2]
			val, err := lookupPlaceholder(name, vars)
			if err != nil {
				resolveErr = err
				return token
			}
			return val
		})
		if resolveErr != nil {
			return nil, resolveErr
		}
		args[i] = resolved
	}
	return args, nil
}

func lookupPlaceholder(name string, vars fastPathVars) (string, error) {
	switch {
	case name == "id":
		if vars.ID == "" {
			return "", errors.New("placeholder {{id}} is empty")
		}
		return vars.ID, nil
	case name == "parent_id":
		if vars.ParentID == "" {
			return "", errors.New("placeholder {{parent_id}} is empty")
		}
		return vars.ParentID, nil
	case name == "kind":
		if vars.Kind == "" {
			return "", errors.New("placeholder {{kind}} is empty")
		}
		return vars.Kind, nil
	case strings.HasPrefix(name, "properties."):
		return lookupJSONScalar(vars.Properties, strings.TrimPrefix(name, "properties."))
	case strings.HasPrefix(name, "output."):
		return lookupJSONScalar(vars.Output, strings.TrimPrefix(name, "output."))
	case strings.HasPrefix(name, "settings."):
		return lookupJSONScalar(vars.Settings, strings.TrimPrefix(name, "settings."))
	default:
		return "", fmt.Errorf("unsupported placeholder {{%s}}", name)
	}
}

func lookupJSONScalar(raw json.RawMessage, dotPath string) (string, error) {
	if len(raw) == 0 {
		return "", fmt.Errorf("path %q not available", dotPath)
	}
	var cur any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&cur); err != nil {
		return "", fmt.Errorf("decode JSON for %q: %w", dotPath, err)
	}
	for _, segment := range strings.Split(dotPath, ".") {
		obj, ok := cur.(map[string]any)
		if !ok {
			return "", fmt.Errorf("path %q not found", dotPath)
		}
		next, exists := obj[segment]
		if !exists || next == nil {
			return "", fmt.Errorf("path %q is missing or null", dotPath)
		}
		cur = next
	}
	switch v := cur.(type) {
	case string:
		return v, nil
	case json.Number:
		return v.String(), nil
	case bool:
		return strconv.FormatBool(v), nil
	default:
		return "", fmt.Errorf("path %q is not a scalar value", dotPath)
	}
}

// runFastPathRead executes a cached read_command template and returns the raw
// JSON object printed to stdout on exit 0. Any error signals the caller to
// fall back to the agent.
func runFastPathRead(ctx context.Context, template []string, vars fastPathVars) (json.RawMessage, error) {
	args, err := resolveFastPathArgs(template, vars)
	if err != nil {
		return nil, err
	}

	runCtx, cancel := context.WithTimeout(ctx, fastPathReadTimeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, template[0], args...)
	cmd.Env = filterTFEnv(os.Environ())

	var stdout, stderr limitedBuf
	stdout.limit = fastPathMaxStdout
	stderr.limit = fastPathMaxStderr
	stderr.dropOverflow = true
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		errText := strings.TrimSpace(stderr.buf.String())
		if errText != "" {
			return nil, fmt.Errorf("%w: %s", err, errText)
		}
		return nil, err
	}

	raw := bytes.TrimSpace(stdout.buf.Bytes())
	if !protocol.IsJSONObject(raw) {
		return nil, errors.New("fast-path stdout was not a JSON object")
	}
	return json.RawMessage(raw), nil
}

func buildFastPathVars(state *resourceModel, pctx protocol.ProviderContext) fastPathVars {
	propsJSON, _ := dynamic.ToJSON(state.Properties)
	outJSON, _ := dynamic.ToJSON(state.Output)
	return fastPathVars{
		ID:         state.ID.ValueString(),
		ParentID:   state.ParentID.ValueString(),
		Kind:       state.Kind.ValueString(),
		Properties: propsJSON,
		Output:     outJSON,
		Settings:   pctx.Settings,
	}
}

func filterTFEnv(base []string) []string {
	env := make([]string, 0, len(base))
	for _, entry := range base {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "TF_") {
			continue
		}
		env = append(env, entry)
	}
	return env
}

type limitedBuf struct {
	buf          bytes.Buffer
	limit        int
	dropOverflow bool
}

func (l *limitedBuf) Write(p []byte) (int, error) {
	rem := l.limit - l.buf.Len()
	if rem <= 0 {
		if l.dropOverflow {
			return len(p), nil
		}
		return 0, fmt.Errorf("output exceeded %d bytes", l.limit)
	}
	if len(p) > rem {
		if l.dropOverflow {
			_, _ = l.buf.Write(p[:rem])
			return len(p), nil
		}
		return 0, fmt.Errorf("output exceeded %d bytes", l.limit)
	}
	return l.buf.Write(p)
}
