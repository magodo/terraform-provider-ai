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
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/magodo/terraform-plugin-framework-helper/dynamic"
	"github.com/magodo/terraform-provider-ai/internal/protocol"
)

const (
	fastPathCacheEnv      = "TF_AI_CACHE_DIR"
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
)

type fastPathCacheFile struct {
	Kind   string `json:"kind"`
	Scope  string `json:"scope,omitempty"`
	Prompt string `json:"prompt,omitempty"`
	protocol.FastPath
}

// UnmarshalJSON decodes the file's own fields as well, which the promoted
// FastPath.UnmarshalJSON would otherwise skip.
func (f *fastPathCacheFile) UnmarshalJSON(data []byte) error {
	var meta struct {
		Kind   string `json:"kind"`
		Scope  string `json:"scope"`
		Prompt string `json:"prompt"`
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return err
	}
	f.Kind, f.Scope, f.Prompt = meta.Kind, meta.Scope, meta.Prompt
	return json.Unmarshal(data, &f.FastPath)
}

// fastPathScope identifies a cache entry within a provider context.
// The resulting directory layout is:
//
//	<cacheDir>/<settings_keys>-<provider_hash>/<kind>/<other>.json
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
// sanitized, value-free prefix derived from provider settings keys and a
// SHA-256 hash suffix of the full provider context (settings + prompt).
// Setting values never appear in the path so secrets cannot leak to disk paths;
// the hash suffix distinguishes contexts that share the same keys.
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

// settingsPrefix builds a human-readable directory label from the sorted
// top-level settings key names only (never their values, which may hold
// secrets such as passwords or connection strings). Non-object settings fall
// back to a constant label.
func settingsPrefix(settings json.RawMessage, maxLen int) string {
	trimmed := bytes.TrimSpace(settings)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "default"
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return "settings"
	}
	if len(obj) == 0 {
		return "default"
	}

	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	s := sanitizePathSegment(strings.Join(keys, "-"))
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
//	<cacheDir>/<settings_keys>-<provider_hash>/<kind>/<other>.json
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
	cmdKindRead commandKind = iota
	cmdKindDataRead
)

// validateCommandTemplate ensures a cached command template is a direct,
// shell-free argv parameterized appropriately for its operation.
func validateCommandTemplate(cmd []string) error {
	return validateCommandTemplateFor(cmd, cmdKindRead)
}

func validateCommandTemplateFor(cmd []string, ck commandKind) error {
	minLen := 2
	if ck == cmdKindDataRead {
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
	for i, arg := range cmd {
		if strings.ContainsRune(arg, 0) {
			return errors.New("command must not contain NUL bytes")
		}
		if i == 0 {
			continue
		}
		for _, m := range placeholderPattern.FindAllStringSubmatch(arg, -1) {
			name := m[1]
			switch {
			case name == "id", strings.HasPrefix(name, "output."):
				hasInstanceRef = true
			case strings.HasPrefix(name, "query."):
				if ck != cmdKindDataRead {
					return fmt.Errorf("placeholder %q is only allowed in data source read_command", m[0])
				}
				hasInstanceRef = true
			case name == "kind", name == "parent_id", strings.HasPrefix(name, "settings."):
				// Allowed scope/context placeholders, but not sufficient on their own.
			default:
				return fmt.Errorf("unsupported command placeholder %q", m[0])
			}
		}
	}

	// Singleton data sources may have no instance placeholder.
	if ck == cmdKindRead && !hasInstanceRef {
		return errors.New("command arguments must reference {{id}} or {{output.<key>}}")
	}
	return nil
}

func sanitizeFastPathForScope(fp *protocol.FastPath, scope fastPathScope) (*protocol.FastPath, bool) {
	if fp == nil {
		return nil, false
	}
	out := &protocol.FastPath{}
	hasAny := false

	if !scope.IsAction {
		readKind := cmdKindRead
		if scope.IsDataSource {
			readKind = cmdKindDataRead
		}
		if len(fp.ReadCommand) > 0 && validateCommandTemplateFor(fp.ReadCommand, readKind) == nil {
			out.ReadCommand = slices.Clone(fp.ReadCommand)
			hasAny = true
		}
	}
	if idPath := strings.TrimSpace(fp.IDPath); scope.IsDataSource && idPath != "" && idPathPattern.MatchString(idPath) {
		out.IDPath = idPath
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

func mergeFastPathData(base, incoming *protocol.FastPath) *protocol.FastPath {
	merged := &protocol.FastPath{}
	if base != nil {
		*merged = *base
		merged.ReadCommand = slices.Clone(base.ReadCommand)
	}
	if incoming == nil {
		return merged
	}
	if len(incoming.ReadCommand) > 0 {
		merged.ReadCommand = slices.Clone(incoming.ReadCommand)
	}
	if incoming.IDPath != "" {
		merged.IDPath = incoming.IDPath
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

// saveFastPathEntry merges valid fields from fp into the cached entry for
// (pctx, scope) under a per-path mutex and cross-process file lock, then
// atomically renames the cache file. If the stored prompt differs from
// scope.Prompt, the prior entry is invalidated and replaced in-place.
func saveFastPathEntry(ctx context.Context, pctx protocol.ProviderContext, scope fastPathScope, fp *protocol.FastPath) {
	sanitized, hasIncoming := sanitizeFastPathForScope(fp, scope)
	if !hasIncoming {
		return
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
			existing, _ = sanitizeFastPathForScope(&prev.FastPath, scope)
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
		"kind":             scope.Kind,
		"path":             cachePath,
		"has_read_command": len(merged.ReadCommand) > 0,
		"has_notes":        merged.Notes != "",
	})
}

// fastPathVars provides the values available for {{...}} substitution in a
// fast-path command template.
type fastPathVars struct {
	ID       string
	ParentID string
	Kind     string
	Query    json.RawMessage
	Output   json.RawMessage
	Settings json.RawMessage
}

func resolveFastPathArgs(template []string, vars fastPathVars) ([]string, error) {
	return resolveFastPathArgsFor(template, cmdKindRead, vars)
}

func resolveFastPathArgsFor(template []string, ck commandKind, vars fastPathVars) ([]string, error) {
	if err := validateCommandTemplateFor(template, ck); err != nil {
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

// runFastPathCommandFor runs a cached command bounded only by ctx, i.e. by the
// enclosing resource/data source/action operation timeout.
func runFastPathCommandFor(ctx context.Context, template []string, ck commandKind, vars fastPathVars) ([]byte, error) {
	args, err := resolveFastPathArgsFor(template, ck, vars)
	if err != nil {
		return nil, err
	}

	cmd := exec.CommandContext(ctx, template[0], args...)
	cmd.Env = filterTFEnv(os.Environ())

	var stdout, stderr limitedBuf
	stdout.limit = fastPathMaxStdout
	stderr.limit = fastPathMaxStderr
	stderr.dropOverflow = true
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("fast-path command %q stopped: operation timeout reached: %w", template[0], ctxErr)
		}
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
	raw, err := runFastPathCommandFor(ctx, template, cmdKindRead, vars)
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
	raw, err := runFastPathCommandFor(ctx, template, cmdKindDataRead, vars)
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

func buildFastPathVars(state *resourceModel, pctx protocol.ProviderContext) fastPathVars {
	outJSON, _ := dynamic.ToJSON(state.Output)
	return fastPathVars{
		ID:       state.ID.ValueString(),
		ParentID: state.ParentID.ValueString(),
		Kind:     state.Kind.ValueString(),
		Output:   outJSON,
		Settings: pctx.Settings,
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
