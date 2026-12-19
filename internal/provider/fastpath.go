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
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/magodo/terraform-plugin-framework-helper/dynamic"
	"github.com/magodo/terraform-provider-ai/internal/protocol"
)

const (
	fastPathCacheEnv      = "TF_AI_CACHE_DIR"
	fastPathReadTimeout   = 30 * time.Second
	fastPathWriteTimeout  = 120 * time.Second
	fastPathDeleteTimeout = 120 * time.Second
	fastPathMaxStdout     = 4 << 20 // 4 MiB
	fastPathMaxStderr     = 64 << 10
	fastPathMaxNotesBytes = 8 << 10
)

var (
	placeholderPattern = regexp.MustCompile(`\{\{([A-Za-z0-9_.-]+)\}\}`)
	idPathPattern      = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

	disallowedFastPathShells = map[string]struct{}{
		"sh": {}, "bash": {}, "zsh": {}, "dash": {}, "ksh": {}, "fish": {},
		"cmd": {}, "cmd.exe": {}, "powershell": {}, "powershell.exe": {}, "pwsh": {}, "pwsh.exe": {},
	}

	fastPathKeyLocks sync.Map // map[string]*sync.Mutex

	// Backoff delays used to confirm absence via read_command after delete_command
	// exits 0. Immediate check runs first, then these delays on retries.
	fastPathDeletePollDelays = []time.Duration{
		500 * time.Millisecond,
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
		4 * time.Second,
		4 * time.Second,
	}
)

type fastPathCacheFile struct {
	Kind   string `json:"kind"`
	Scope  string `json:"scope,omitempty"`
	Prompt string `json:"prompt,omitempty"`
	protocol.FastPath
}

// fastPathScope identifies a cache entry within a provider context.
// The resulting directory layout is:
//
//	<cacheDir>/<settings_prefix>-<provider_hash>/<kind>/<other>.json
//
// Prompt is stored inside the JSON file (not in the filename) so a single file
// per (kind, scope) is invalidated and replaced when prompt changes.
type fastPathScope struct {
	Kind         string
	Prompt       string
	IsDataSource bool
	IsList       bool
	IsAction     bool
	Action       string
	HasID        bool
	HasParentID  bool
	HasTargetID  bool
	QueryShape   string
	ParamShape   string
}

func resourceFastPathScope(kind, prompt string) fastPathScope {
	return fastPathScope{
		Kind:   kind,
		Prompt: strings.TrimSpace(prompt),
	}
}

func keyMutex(key string) *sync.Mutex {
	v, _ := fastPathKeyLocks.LoadOrStore(key, &sync.Mutex{})
	return v.(*sync.Mutex)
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

// providerContextDirName returns a deterministic directory name composed of a
// sanitized prefix derived from provider settings and a SHA-256 hash suffix of
// the full provider context (settings + prompt).
func providerContextDirName(pctx protocol.ProviderContext) (string, error) {
	raw, err := json.Marshal(struct {
		Settings json.RawMessage `json:"settings,omitempty"`
		Prompt   string          `json:"prompt,omitempty"`
	}{
		Settings: pctx.Settings,
		Prompt:   pctx.Prompt,
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	hashSuffix := hex.EncodeToString(sum[:8]) // 16 hex chars

	prefix := settingsPrefix(pctx.Settings, 48)
	return prefix + "-" + hashSuffix, nil
}

func settingsPrefix(settings json.RawMessage, maxLen int) string {
	trimmed := bytes.TrimSpace(settings)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "default"
	}

	var decoded any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&decoded); err != nil {
		return "default"
	}

	var rawPrefix string
	switch v := decoded.(type) {
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			switch val := v[k].(type) {
			case string:
				parts = append(parts, k+"_"+val)
			case json.Number:
				parts = append(parts, k+"_"+val.String())
			case bool:
				parts = append(parts, k+"_"+strconv.FormatBool(val))
			default:
				parts = append(parts, k)
			}
		}
		rawPrefix = strings.Join(parts, "-")
	case string:
		rawPrefix = v
	case json.Number:
		rawPrefix = v.String()
	case bool:
		rawPrefix = strconv.FormatBool(v)
	default:
		rawPrefix = "settings"
	}

	s := sanitizePathSegment(rawPrefix)
	if len(s) > maxLen {
		s = strings.TrimRight(s[:maxLen], "-_.")
	}
	if s == "" {
		return "default"
	}
	return s
}

func sanitizePathSegment(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	prevSep := false
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-':
			b.WriteRune(r)
			prevSep = false
		default:
			if !prevSep && b.Len() > 0 {
				b.WriteByte('_')
				prevSep = true
			}
		}
	}
	out := strings.Trim(b.String(), "._-")
	if out == "" || out == "." || out == ".." {
		return "unknown"
	}
	return out
}

func (s fastPathScope) fileBaseName() string {
	if s.IsAction {
		canonical := fmt.Sprintf("type=action|action=%s|target=%t|p=%s", s.Action, s.HasTargetID, s.ParamShape)
		sum := sha256.Sum256([]byte(canonical))
		hashSuffix := hex.EncodeToString(sum[:6]) // 12 hex chars

		parts := []string{"action", sanitizePathSegment(s.Action)}
		if s.HasTargetID {
			parts = append(parts, "target")
		}
		if s.ParamShape != "" {
			pKeys := queryShapeTopKeys(s.ParamShape)
			if len(pKeys) > 0 {
				parts = append(parts, "p-"+strings.Join(pKeys, "-"))
			} else {
				parts = append(parts, "p")
			}
		}
		label := sanitizePathSegment(strings.Join(parts, "_"))
		if len(label) > 48 {
			label = strings.TrimRight(label[:48], "-_.")
		}
		return label + "-" + hashSuffix
	}
	if !s.IsDataSource {
		return "resource"
	}

	prefix := "data"
	if s.IsList {
		prefix = "list"
	}
	canonical := fmt.Sprintf("type=%s|id=%t|parent=%t|q=%s", prefix, s.HasID, s.HasParentID, s.QueryShape)
	sum := sha256.Sum256([]byte(canonical))
	hashSuffix := hex.EncodeToString(sum[:6]) // 12 hex chars

	parts := []string{prefix}
	if s.HasID {
		parts = append(parts, "id")
	}
	if s.HasParentID {
		parts = append(parts, "parent")
	}
	if s.QueryShape != "" {
		qKeys := queryShapeTopKeys(s.QueryShape)
		if len(qKeys) > 0 {
			parts = append(parts, "q-"+strings.Join(qKeys, "-"))
		} else {
			parts = append(parts, "q")
		}
	}
	if len(parts) == 1 {
		if s.IsList {
			parts = append(parts, "all")
		} else {
			parts = append(parts, "singleton")
		}
	}

	label := sanitizePathSegment(strings.Join(parts, "_"))
	if len(label) > 48 {
		label = strings.TrimRight(label[:48], "-_.")
	}
	return label + "-" + hashSuffix
}

func queryShapeTopKeys(queryShape string) []string {
	var obj map[string]any
	if err := json.Unmarshal([]byte(queryShape), &obj); err != nil || len(obj) == 0 {
		return nil
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, sanitizePathSegment(k))
	}
	slices.Sort(keys)
	return keys
}

// fastPathFileLocation returns the parent directory, file base name, and full
// JSON path for (pctx, scope):
//
//	<cacheDir>/<settings_prefix>-<provider_hash>/<kind>/<other>.json
func fastPathFileLocation(pctx protocol.ProviderContext, scope fastPathScope) (dir, fileBase, fullPath string, ok bool) {
	root, enabled := fastPathCacheDir()
	if !enabled {
		return "", "", "", false
	}
	pctxDir, err := providerContextDirName(pctx)
	if err != nil {
		return "", "", "", false
	}
	kindDir := sanitizePathSegment(scope.Kind)
	if scope.IsAction && strings.TrimSpace(scope.Kind) == "" {
		kindDir = "_actions"
	}
	fileBase = scope.fileBaseName()
	dir = filepath.Join(root, pctxDir, kindDir)
	fullPath = filepath.Join(dir, fileBase+".json")
	return dir, fileBase, fullPath, true
}

type commandKind int

const (
	cmdKindReadOrDelete commandKind = iota
	cmdKindDataRead
	cmdKindCreate
	cmdKindUpdate
	cmdKindActionInvoke
)

// validateCommandTemplate ensures a cached command template is a direct,
// shell-free argv parameterized appropriately for its operation.
func validateCommandTemplate(cmd []string) error {
	return validateCommandTemplateFor(cmd, cmdKindReadOrDelete)
}

func validateCommandTemplateFor(cmd []string, ck commandKind) error {
	minLen := 2
	if ck == cmdKindDataRead || ck == cmdKindActionInvoke {
		minLen = 1
	}
	if len(cmd) < minLen {
		return errors.New("command must include an executable and required arguments")
	}
	exe := strings.TrimSpace(cmd[0])
	if exe == "" {
		return errors.New("command executable must not be empty")
	}
	base := strings.ToLower(filepath.Base(exe))
	if _, forbidden := disallowedFastPathShells[base]; forbidden {
		return fmt.Errorf("command must not invoke a shell (%q)", base)
	}

	hasInstanceRef := false
	hasPayloadRef := false
	for i, arg := range cmd {
		if strings.ContainsRune(arg, 0) {
			return errors.New("command must not contain NUL bytes")
		}
		if i == 0 {
			continue
		}
		for _, m := range placeholderPattern.FindAllStringSubmatch(arg, -1) {
			name := m[1]
			if ck == cmdKindActionInvoke {
				switch {
				case name == "action", name == "target_id", name == "kind", name == "parameters_json",
					strings.HasPrefix(name, "parameters."), strings.HasPrefix(name, "settings."):
				default:
					return fmt.Errorf("unsupported action command placeholder %q", m[0])
				}
				continue
			}
			switch {
			case name == "id", strings.HasPrefix(name, "output."), strings.HasPrefix(name, "query."):
				hasInstanceRef = true
			case strings.HasPrefix(name, "properties."):
				hasInstanceRef = true
				hasPayloadRef = true
			case name == "properties_json", name == "body_json", name == "patch_json", name == "merged_json":
				if ck == cmdKindReadOrDelete || ck == cmdKindDataRead {
					return fmt.Errorf("payload placeholder %q is not allowed in read/delete command", m[0])
				}
				hasPayloadRef = true
			case name == "kind", name == "parent_id", strings.HasPrefix(name, "settings."):
				// Allowed scope/context placeholders, but not sufficient on their own.
			default:
				return fmt.Errorf("unsupported command placeholder %q", m[0])
			}
		}
	}

	switch ck {
	case cmdKindReadOrDelete:
		if !hasInstanceRef {
			return errors.New("command arguments must reference {{id}}, {{properties.<key>}}, or {{output.<key>}}")
		}
	case cmdKindDataRead, cmdKindActionInvoke:
		// Singleton data sources and actions may have no instance placeholder.
	case cmdKindCreate:
		if !hasPayloadRef {
			return errors.New("create_command must reference {{properties_json}}, {{body_json}}, or {{properties.<key>}}")
		}
	case cmdKindUpdate:
		if !hasInstanceRef || !hasPayloadRef {
			return errors.New("update_command must reference an instance placeholder and a payload placeholder")
		}
	}
	return nil
}

func validatePropertyPath(p protocol.AttributePath) bool {
	if len(p) < 2 || p[0] != "properties" {
		return false
	}
	for _, seg := range p {
		if strings.TrimSpace(seg) == "" {
			return false
		}
	}
	return true
}

func sanitizeFastPathFor(fp *protocol.FastPath, isDataSource bool) (*protocol.FastPath, bool) {
	return sanitizeFastPathForScope(fp, fastPathScope{IsDataSource: isDataSource})
}

func sanitizeFastPathForScope(fp *protocol.FastPath, scope fastPathScope) (*protocol.FastPath, bool) {
	if fp == nil {
		return nil, false
	}
	out := &protocol.FastPath{}
	hasAny := false

	if scope.IsAction {
		if len(fp.InvokeCommand) > 0 && validateCommandTemplateFor(fp.InvokeCommand, cmdKindActionInvoke) == nil {
			out.InvokeCommand = slices.Clone(fp.InvokeCommand)
			hasAny = true
		}
		if notes := strings.TrimSpace(fp.Notes); notes != "" {
			if len(notes) > fastPathMaxNotesBytes {
				notes = notes[:fastPathMaxNotesBytes]
			}
			out.Notes = notes
			hasAny = true
		}
		return out, hasAny
	}

	readKind := cmdKindReadOrDelete
	if scope.IsDataSource {
		readKind = cmdKindDataRead
	}
	if len(fp.ReadCommand) > 0 && validateCommandTemplateFor(fp.ReadCommand, readKind) == nil {
		out.ReadCommand = slices.Clone(fp.ReadCommand)
		hasAny = true
	}
	if !scope.IsDataSource && len(fp.CreateCommand) > 0 && validateCommandTemplateFor(fp.CreateCommand, cmdKindCreate) == nil {
		out.CreateCommand = slices.Clone(fp.CreateCommand)
		hasAny = true
	}
	if !scope.IsDataSource && len(fp.UpdateCommand) > 0 && validateCommandTemplateFor(fp.UpdateCommand, cmdKindUpdate) == nil {
		out.UpdateCommand = slices.Clone(fp.UpdateCommand)
		hasAny = true
	}
	if !scope.IsDataSource && len(fp.DeleteCommand) > 0 && validateCommandTemplateFor(fp.DeleteCommand, cmdKindReadOrDelete) == nil {
		out.DeleteCommand = slices.Clone(fp.DeleteCommand)
		hasAny = true
	}
	if idPath := strings.TrimSpace(fp.IDPath); idPath != "" && idPathPattern.MatchString(idPath) {
		out.IDPath = idPath
		hasAny = true
	}
	for _, p := range fp.ImmutablePaths {
		if validatePropertyPath(p) {
			out.ImmutablePaths = appendUniquePath(out.ImmutablePaths, p)
			hasAny = true
		}
	}
	for _, p := range fp.KnownKeys {
		if validatePropertyPath(p) {
			out.KnownKeys = appendUniquePath(out.KnownKeys, p)
			hasAny = true
		}
	}
	if notes := strings.TrimSpace(fp.Notes); notes != "" {
		if len(notes) > fastPathMaxNotesBytes {
			notes = notes[:fastPathMaxNotesBytes]
		}
		out.Notes = notes
		hasAny = true
	}
	return out, hasAny
}

func sanitizeFastPath(fp *protocol.FastPath) (*protocol.FastPath, bool) {
	return sanitizeFastPathFor(fp, false)
}

func appendUniquePath(dst []protocol.AttributePath, p protocol.AttributePath) []protocol.AttributePath {
	for _, existing := range dst {
		if slices.Equal(existing, p) {
			return dst
		}
	}
	return append(dst, slices.Clone(p))
}

func mergeFastPathData(base, incoming *protocol.FastPath) *protocol.FastPath {
	merged := &protocol.FastPath{}
	if base != nil {
		merged.ReadCommand = slices.Clone(base.ReadCommand)
		merged.CreateCommand = slices.Clone(base.CreateCommand)
		merged.UpdateCommand = slices.Clone(base.UpdateCommand)
		merged.DeleteCommand = slices.Clone(base.DeleteCommand)
		merged.InvokeCommand = slices.Clone(base.InvokeCommand)
		merged.IDPath = base.IDPath
		for _, p := range base.ImmutablePaths {
			merged.ImmutablePaths = appendUniquePath(merged.ImmutablePaths, p)
		}
		for _, p := range base.KnownKeys {
			merged.KnownKeys = appendUniquePath(merged.KnownKeys, p)
		}
		merged.Notes = base.Notes
	}
	if incoming == nil {
		return merged
	}
	if len(incoming.ReadCommand) > 0 {
		merged.ReadCommand = slices.Clone(incoming.ReadCommand)
	}
	if len(incoming.CreateCommand) > 0 {
		merged.CreateCommand = slices.Clone(incoming.CreateCommand)
	}
	if len(incoming.UpdateCommand) > 0 {
		merged.UpdateCommand = slices.Clone(incoming.UpdateCommand)
	}
	if len(incoming.DeleteCommand) > 0 {
		merged.DeleteCommand = slices.Clone(incoming.DeleteCommand)
	}
	if len(incoming.InvokeCommand) > 0 {
		merged.InvokeCommand = slices.Clone(incoming.InvokeCommand)
	}
	if incoming.IDPath != "" {
		merged.IDPath = incoming.IDPath
	}
	for _, p := range incoming.ImmutablePaths {
		merged.ImmutablePaths = appendUniquePath(merged.ImmutablePaths, p)
		merged.KnownKeys = appendUniquePath(merged.KnownKeys, p)
	}
	for _, p := range incoming.KnownKeys {
		merged.KnownKeys = appendUniquePath(merged.KnownKeys, p)
	}
	if incoming.Notes != "" {
		merged.Notes = incoming.Notes
	}
	return merged
}

func loadFastPathEntry(pctx protocol.ProviderContext, scope fastPathScope) (*protocol.FastPath, bool) {
	_, fileBase, cachePath, ok := fastPathFileLocation(pctx, scope)
	if !ok {
		return nil, false
	}
	raw, err := os.ReadFile(cachePath)
	if err != nil {
		return nil, false
	}
	var entry fastPathCacheFile
	if err := json.Unmarshal(raw, &entry); err != nil {
		return nil, false
	}
	if entry.Kind != scope.Kind || (entry.Scope != "" && entry.Scope != fileBase) {
		return nil, false
	}
	if strings.TrimSpace(entry.Prompt) != strings.TrimSpace(scope.Prompt) {
		return nil, false
	}
	return sanitizeFastPathForScope(&entry.FastPath, scope)
}

// saveFastPathEntry merges valid fields from fp (and optional validated
// property keys) into the cached entry for (pctx, scope) under a per-path mutex
// and cross-process file lock, then atomically renames the cache file. If the
// stored prompt differs from scope.Prompt, the prior entry is invalidated and
// replaced in-place.
func saveFastPathEntry(ctx context.Context, pctx protocol.ProviderContext, scope fastPathScope, fp *protocol.FastPath, validatedPropsJSON json.RawMessage) {
	sanitized, hasIncoming := sanitizeFastPathForScope(fp, scope)
	if !hasIncoming {
		return
	}

	// Only auto-augment KnownKeys with the validated properties when the agent
	// supplied plan/apply fast-path metadata (immutable_paths or known_keys).
	if (len(sanitized.ImmutablePaths) > 0 || len(sanitized.KnownKeys) > 0) && len(validatedPropsJSON) > 0 {
		for _, p := range extractPropertyLeafPaths(validatedPropsJSON) {
			if validatePropertyPath(p) {
				sanitized.KnownKeys = appendUniquePath(sanitized.KnownKeys, p)
			}
		}
	}

	dir, fileBase, cachePath, ok := fastPathFileLocation(pctx, scope)
	if !ok {
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}

	mu := keyMutex(cachePath)
	mu.Lock()
	defer mu.Unlock()

	unlock, err := lockFile(filepath.Join(dir, fileBase+".lock"))
	if err != nil {
		return
	}
	defer unlock()

	wantPrompt := strings.TrimSpace(scope.Prompt)
	var existing *protocol.FastPath
	if raw, err := os.ReadFile(cachePath); err == nil {
		var prev fastPathCacheFile
		if json.Unmarshal(raw, &prev) == nil &&
			prev.Kind == scope.Kind &&
			(prev.Scope == "" || prev.Scope == fileBase) &&
			strings.TrimSpace(prev.Prompt) == wantPrompt {
			existing, _ = sanitizeFastPathFor(&prev.FastPath, scope.IsDataSource)
		}
	}

	merged := mergeFastPathData(existing, sanitized)
	payload, err := json.MarshalIndent(fastPathCacheFile{
		Kind:     scope.Kind,
		Scope:    fileBase,
		Prompt:   wantPrompt,
		FastPath: *merged,
	}, "", "  ")
	if err != nil {
		return
	}

	tmp, err := os.CreateTemp(dir, fileBase+".*.tmp")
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
	if err := os.Rename(tmpPath, cachePath); err != nil {
		_ = os.Remove(tmpPath)
		return
	}

	tflog.Debug(ctx, "Updated fast-path cache", map[string]any{
		"kind":               scope.Kind,
		"path":               cachePath,
		"has_read_command":   len(merged.ReadCommand) > 0,
		"has_create_command": len(merged.CreateCommand) > 0,
		"has_update_command": len(merged.UpdateCommand) > 0,
		"has_delete_command": len(merged.DeleteCommand) > 0,
		"immutable_paths":    len(merged.ImmutablePaths),
		"known_keys":         len(merged.KnownKeys),
		"has_notes":          merged.Notes != "",
	})
}

// fastPathVars provides the values available for {{...}} substitution in a
// fast-path command template.
type fastPathVars struct {
	ID              string
	ParentID        string
	TargetID        string
	Action          string
	Kind            string
	Properties      json.RawMessage
	PriorProperties json.RawMessage
	Parameters      json.RawMessage
	Query           json.RawMessage
	Output          json.RawMessage
	Settings        json.RawMessage
}

func resolveFastPathArgs(template []string, vars fastPathVars) ([]string, error) {
	return resolveFastPathArgsFor(template, cmdKindReadOrDelete, vars)
}

func resolveFastPathArgsFor(template []string, ck commandKind, vars fastPathVars) ([]string, error) {
	if err := validateCommandTemplateFor(template, ck); err != nil {
		return nil, err
	}

	// Collect top-level property keys referenced via {{properties.<key>}} so
	// {{body_json}} can omit keys already encoded in URL/flag placeholders.
	referencedTopKeys := map[string]struct{}{}
	for _, arg := range template[1:] {
		for _, m := range placeholderPattern.FindAllStringSubmatch(arg, -1) {
			if rest, ok := strings.CutPrefix(m[1], "properties."); ok {
				top, _, _ := strings.Cut(rest, ".")
				if top != "" {
					referencedTopKeys[top] = struct{}{}
				}
			}
		}
	}

	args := make([]string, len(template)-1)
	for i, arg := range template[1:] {
		var resolveErr error
		resolved := placeholderPattern.ReplaceAllStringFunc(arg, func(token string) string {
			if resolveErr != nil {
				return token
			}
			name := token[2 : len(token)-2]
			val, err := lookupPlaceholder(name, vars, referencedTopKeys)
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

func lookupPlaceholder(name string, vars fastPathVars, referencedTopKeys map[string]struct{}) (string, error) {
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
	case name == "target_id":
		if vars.TargetID == "" {
			return "", errors.New("placeholder {{target_id}} is empty")
		}
		return vars.TargetID, nil
	case name == "action":
		if vars.Action == "" {
			return "", errors.New("placeholder {{action}} is empty")
		}
		return vars.Action, nil
	case name == "kind":
		if vars.Kind == "" {
			return "", errors.New("placeholder {{kind}} is empty")
		}
		return vars.Kind, nil
	case name == "parameters_json":
		trimmed := bytes.TrimSpace(vars.Parameters)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			return "", errors.New("placeholder {{parameters_json}} is empty")
		}
		var buf bytes.Buffer
		if err := json.Compact(&buf, trimmed); err != nil {
			return "", fmt.Errorf("placeholder {{parameters_json}} is not valid JSON: %w", err)
		}
		return buf.String(), nil
	case strings.HasPrefix(name, "parameters."):
		return lookupJSONScalar(vars.Parameters, strings.TrimPrefix(name, "parameters."))
	case name == "properties_json":
		return compactJSONObject(vars.Properties, "{{properties_json}}")
	case name == "body_json":
		return buildBodyJSON(vars.Properties, referencedTopKeys)
	case name == "patch_json":
		return buildPatchJSON(vars.PriorProperties, vars.Output, vars.Properties)
	case name == "merged_json":
		return buildMergedJSON(vars.Output, vars.Properties)
	case strings.HasPrefix(name, "properties."):
		return lookupJSONScalar(vars.Properties, strings.TrimPrefix(name, "properties."))
	case strings.HasPrefix(name, "query."):
		return lookupJSONScalar(vars.Query, strings.TrimPrefix(name, "query."))
	case strings.HasPrefix(name, "output."):
		return lookupJSONScalar(vars.Output, strings.TrimPrefix(name, "output."))
	case strings.HasPrefix(name, "settings."):
		return lookupJSONScalar(vars.Settings, strings.TrimPrefix(name, "settings."))
	default:
		return "", fmt.Errorf("unsupported placeholder {{%s}}", name)
	}
}

func compactJSONObject(raw json.RawMessage, label string) (string, error) {
	if !protocol.IsJSONObject(raw) {
		return "", fmt.Errorf("placeholder %s requires a JSON object", label)
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return "", fmt.Errorf("compact %s: %w", label, err)
	}
	return buf.String(), nil
}

func buildBodyJSON(propsJSON json.RawMessage, omitKeys map[string]struct{}) (string, error) {
	if !protocol.IsJSONObject(propsJSON) {
		return "", errors.New("placeholder {{body_json}} requires a JSON object")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(propsJSON, &obj); err != nil {
		return "", err
	}
	filtered := make(map[string]json.RawMessage, len(obj))
	for k, v := range obj {
		if _, omit := omitKeys[k]; omit {
			continue
		}
		filtered[k] = v
	}
	out, err := json.Marshal(filtered)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func buildPatchJSON(priorPropsJSON, priorOutputJSON, planPropsJSON json.RawMessage) (string, error) {
	planObj, err := decodeJSONMap(planPropsJSON)
	if err != nil {
		return "", fmt.Errorf("{{patch_json}} plan properties: %w", err)
	}
	baseObj, err := decodeJSONMap(priorPropsJSON)
	if err != nil {
		baseObj, _ = decodeJSONMap(priorOutputJSON)
	}
	diff := diffJSONObjects(baseObj, planObj)
	out, err := json.Marshal(diff)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func buildMergedJSON(liveOutputJSON, planPropsJSON json.RawMessage) (string, error) {
	planObj, err := decodeJSONMap(planPropsJSON)
	if err != nil {
		return "", fmt.Errorf("{{merged_json}} plan properties: %w", err)
	}
	baseObj, err := decodeJSONMap(liveOutputJSON)
	if err != nil {
		return "", fmt.Errorf("{{merged_json}} live output: %w", err)
	}
	merged := deepMergeObjects(baseObj, planObj)
	out, err := json.Marshal(merged)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func decodeJSONMap(raw json.RawMessage) (map[string]any, error) {
	if !protocol.IsJSONObject(raw) {
		return nil, errors.New("expected a JSON object")
	}
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	return m, nil
}

func diffJSONObjects(prior, planned map[string]any) map[string]any {
	patch := make(map[string]any)
	for k, newVal := range planned {
		oldVal, existed := prior[k]
		if !existed {
			patch[k] = newVal
			continue
		}
		oldSub, oldIsObj := oldVal.(map[string]any)
		newSub, newIsObj := newVal.(map[string]any)
		if oldIsObj && newIsObj {
			subDiff := diffJSONObjects(oldSub, newSub)
			if len(subDiff) > 0 {
				patch[k] = subDiff
			}
			continue
		}
		if !reflect.DeepEqual(oldVal, newVal) {
			patch[k] = newVal
		}
	}
	return patch
}

func deepMergeObjects(base, overlay map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(overlay))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range overlay {
		baseSub, baseIsObj := out[k].(map[string]any)
		overSub, overIsObj := v.(map[string]any)
		if baseIsObj && overIsObj {
			out[k] = deepMergeObjects(baseSub, overSub)
		} else {
			out[k] = v
		}
	}
	return out
}

func templateUsesPlaceholder(template []string, name string) bool {
	target := "{{" + name + "}}"
	for _, arg := range template[1:] {
		if strings.Contains(arg, target) {
			return true
		}
	}
	return false
}

func lookupJSONScalar(raw json.RawMessage, dotPath string) (string, error) {
	val, ok := lookupJSONValue(raw, strings.Split(dotPath, "."))
	if !ok || val == nil {
		return "", fmt.Errorf("path %q is missing or null", dotPath)
	}
	switch v := val.(type) {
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

func lookupJSONValue(raw json.RawMessage, segments []string) (any, bool) {
	if len(raw) == 0 || len(segments) == 0 {
		return nil, false
	}
	var cur any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&cur); err != nil {
		return nil, false
	}
	for _, seg := range segments {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		next, exists := obj[seg]
		if !exists {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

func runFastPathCommandFor(ctx context.Context, template []string, ck commandKind, vars fastPathVars, timeout time.Duration) ([]byte, error) {
	args, err := resolveFastPathArgsFor(template, ck, vars)
	if err != nil {
		return nil, err
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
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
	return bytes.TrimSpace(stdout.buf.Bytes()), nil
}

// runFastPathRead executes a cached read_command template and returns the raw
// JSON object printed to stdout on exit 0. Any error signals the caller to
// fall back to the agent.
func runFastPathRead(ctx context.Context, template []string, vars fastPathVars) (json.RawMessage, error) {
	raw, err := runFastPathCommandFor(ctx, template, cmdKindReadOrDelete, vars, fastPathReadTimeout)
	if err != nil {
		return nil, err
	}
	if !protocol.IsJSONObject(raw) {
		return nil, errors.New("fast-path stdout was not a JSON object")
	}
	return json.RawMessage(raw), nil
}

// runFastPathDataRead executes a cached data-source read_command template and
// returns the raw JSON object (when expectArray is false) or JSON array (when
// expectArray is true) printed to stdout on exit 0.
func runFastPathDataRead(ctx context.Context, template []string, vars fastPathVars, expectArray bool) (json.RawMessage, error) {
	raw, err := runFastPathCommandFor(ctx, template, cmdKindDataRead, vars, fastPathReadTimeout)
	if err != nil {
		return nil, err
	}
	if expectArray {
		if !protocol.IsJSONArray(raw) {
			return nil, errors.New("fast-path stdout was not a JSON array")
		}
	} else {
		if !protocol.IsJSONObject(raw) {
			return nil, errors.New("fast-path stdout was not a JSON object")
		}
	}
	return json.RawMessage(raw), nil
}

// runFastPathCreate executes a cached create_command template and returns the
// created object's ID and JSON representation.
func runFastPathCreate(ctx context.Context, entry *protocol.FastPath, vars fastPathVars) (id string, outputJSON json.RawMessage, err error) {
	// If read_command does not require {{id}} or {{output.*}}, verify the target
	// does not already exist before creating so we never overwrite an existing object.
	if len(entry.ReadCommand) > 0 && !templateUsesPlaceholder(entry.ReadCommand, "id") && !strings.Contains(strings.Join(entry.ReadCommand[1:], " "), "{{output.") {
		if _, rerr := runFastPathRead(ctx, entry.ReadCommand, vars); rerr == nil {
			return "", nil, errors.New("pre-create read_command succeeded; refusing to overwrite existing resource")
		}
	}

	raw, err := runFastPathCommandFor(ctx, entry.CreateCommand, cmdKindCreate, vars, fastPathWriteTimeout)
	if err != nil {
		return "", nil, fmt.Errorf("create_command failed: %w", err)
	}
	if !protocol.IsJSONObject(raw) {
		return "", nil, errors.New("create_command stdout was not a JSON object")
	}

	idPath := entry.IDPath
	if idPath == "" {
		idPath = "id"
	}
	id, err = lookupJSONScalar(json.RawMessage(raw), idPath)
	if err != nil || strings.TrimSpace(id) == "" {
		return "", nil, fmt.Errorf("create_command output missing non-empty id at %q", idPath)
	}
	return id, json.RawMessage(raw), nil
}

// runFastPathUpdate executes a cached update_command template. When the
// template references {{merged_json}} and read_command is available, it
// refreshes live output first so unmanaged remote fields are preserved.
func runFastPathUpdate(ctx context.Context, entry *protocol.FastPath, vars fastPathVars) (json.RawMessage, error) {
	if templateUsesPlaceholder(entry.UpdateCommand, "merged_json") && len(entry.ReadCommand) > 0 {
		if live, err := runFastPathRead(ctx, entry.ReadCommand, vars); err == nil {
			vars.Output = live
		}
	}

	raw, err := runFastPathCommandFor(ctx, entry.UpdateCommand, cmdKindUpdate, vars, fastPathWriteTimeout)
	if err != nil {
		return nil, fmt.Errorf("update_command failed: %w", err)
	}
	if protocol.IsJSONObject(raw) {
		return json.RawMessage(raw), nil
	}
	if len(entry.ReadCommand) > 0 {
		return runFastPathRead(ctx, entry.ReadCommand, vars)
	}
	return nil, errors.New("update_command stdout was not a JSON object and no read_command is cached")
}

// runFastPathDelete executes a cached delete_command template. If a cached
// read_command is also available, it polls briefly to confirm absence and falls
// back to the agent if the object still exists after polling.
func runFastPathDelete(ctx context.Context, deleteTemplate, readTemplate []string, vars fastPathVars) error {
	if _, err := runFastPathCommandFor(ctx, deleteTemplate, cmdKindReadOrDelete, vars, fastPathDeleteTimeout); err != nil {
		return fmt.Errorf("delete_command failed: %w", err)
	}
	if len(readTemplate) == 0 {
		return nil
	}

	if _, err := runFastPathRead(ctx, readTemplate, vars); err != nil {
		return nil
	}
	for _, delay := range fastPathDeletePollDelays {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		if _, err := runFastPathRead(ctx, readTemplate, vars); err != nil {
			return nil
		}
	}
	return errors.New("delete_command exited 0 but read_command still observed the resource")
}

// evaluateFastPathPlan checks whether a PlanResourceChange can be answered
// deterministically from cached immutable_paths and known_keys.
//
// Returns (requiresReplace, handled). When handled is false, the caller must
// fall back to the LLM agent.
func evaluateFastPathPlan(entry *protocol.FastPath, hasPrior bool, priorPropsJSON, priorOutputJSON, planPropsJSON json.RawMessage) (requiresReplace bool, handled bool) {
	if entry == nil || (len(entry.KnownKeys) == 0 && len(entry.ImmutablePaths) == 0) {
		return false, false
	}
	if !protocol.IsJSONObject(planPropsJSON) {
		return false, false
	}

	leafPaths := extractPropertyLeafPaths(planPropsJSON)
	if len(leafPaths) == 0 {
		return false, false
	}
	for _, lp := range leafPaths {
		if !isPathCovered(lp, entry.KnownKeys) && !isPathCovered(lp, entry.ImmutablePaths) {
			return false, false
		}
	}

	if !hasPrior {
		return false, true
	}

	for _, imm := range entry.ImmutablePaths {
		if !validatePropertyPath(imm) {
			continue
		}
		segs := []string(imm)[1:]
		newVal, inPlan := lookupJSONValue(planPropsJSON, segs)
		if !inPlan {
			// Removing a key from properties relinquishes ownership; not a replacement.
			continue
		}
		oldVal, inPrior := lookupJSONValue(priorPropsJSON, segs)
		if !inPrior {
			oldVal, inPrior = lookupJSONValue(priorOutputJSON, segs)
		}
		if !inPrior || !reflect.DeepEqual(oldVal, newVal) {
			return true, true
		}
	}

	return false, true
}

func extractPropertyLeafPaths(propsJSON json.RawMessage) []protocol.AttributePath {
	var root any
	dec := json.NewDecoder(bytes.NewReader(propsJSON))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		return nil
	}
	var out []protocol.AttributePath
	walkJSONLeafPaths([]string{"properties"}, root, &out)
	return out
}

func walkJSONLeafPaths(prefix []string, val any, out *[]protocol.AttributePath) {
	obj, ok := val.(map[string]any)
	if !ok || len(obj) == 0 {
		if len(prefix) >= 2 {
			*out = append(*out, protocol.AttributePath(slices.Clone(prefix)))
		}
		return
	}
	for k, v := range obj {
		walkJSONLeafPaths(append(prefix, k), v, out)
	}
}

// isPathCovered reports whether candidate matches any path in allowed either
// exactly or as a descendant of an allowed prefix (for example, allowed
// ["properties", "tags"] covers ["properties", "tags", "env"]).
func isPathCovered(candidate protocol.AttributePath, allowed []protocol.AttributePath) bool {
	for _, a := range allowed {
		if len(a) < 2 || len(candidate) < len(a) {
			continue
		}
		if slices.Equal(candidate[:len(a)], a) {
			return true
		}
	}
	return false
}

// queryLeavesReferenced reports whether every leaf key in queryJSON is
// referenced via {{query.<dot.path>}} in template[1:]. When queryJSON is empty
// or null, returns true.
func queryLeavesReferenced(template []string, queryJSON json.RawMessage) bool {
	if len(queryJSON) == 0 || bytes.Equal(bytes.TrimSpace(queryJSON), []byte("null")) {
		return true
	}
	if !protocol.IsJSONObject(queryJSON) {
		return false
	}
	var root any
	dec := json.NewDecoder(bytes.NewReader(queryJSON))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		return false
	}
	var leaves []protocol.AttributePath
	walkJSONLeafPaths([]string{"query"}, root, &leaves)
	if len(leaves) == 0 {
		return true
	}
	for _, leaf := range leaves {
		placeholder := "{{" + strings.Join(leaf, ".") + "}}"
		found := false
		for _, arg := range template[1:] {
			if strings.Contains(arg, placeholder) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// runFastPathAction executes a cached invoke_command template and returns any
// trimmed stdout output on exit 0.
func runFastPathAction(ctx context.Context, template []string, vars fastPathVars) (string, error) {
	raw, err := runFastPathCommandFor(ctx, template, cmdKindActionInvoke, vars, fastPathWriteTimeout)
	if err != nil {
		return "", fmt.Errorf("invoke_command failed: %w", err)
	}
	return strings.TrimSpace(string(raw)), nil
}

// actionInputsReferenced reports whether a cached invoke_command honors
// target_id (when configured) and every leaf key of parameters (either via
// {{parameters_json}} or explicit {{parameters.<path>}} placeholders).
func actionInputsReferenced(template []string, hasTargetID bool, paramsJSON json.RawMessage) bool {
	if hasTargetID && !templateUsesPlaceholder(template, "target_id") {
		return false
	}
	trimmed := bytes.TrimSpace(paramsJSON)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return true
	}
	if templateUsesPlaceholder(template, "parameters_json") {
		return true
	}
	if !protocol.IsJSONObject(trimmed) {
		return false
	}
	var root any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		return false
	}
	var leaves []protocol.AttributePath
	walkJSONLeafPaths([]string{"parameters"}, root, &leaves)
	if len(leaves) == 0 {
		return true
	}
	for _, leaf := range leaves {
		placeholder := "{{" + strings.Join(leaf, ".") + "}}"
		found := false
		for _, arg := range template[1:] {
			if strings.Contains(arg, placeholder) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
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
