package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type accActionCall struct {
	TargetID   string         `json:"target_id"`
	Action     string         `json:"action"`
	Parameters map[string]any `json:"parameters,omitempty"`
}

type accDelayedRule struct {
	field     string
	staleVal  any
	remaining int
}

type accFailureRule struct {
	method     string
	pathPrefix string
	statusCode int
}

type accDelayRule struct {
	method     string
	pathPrefix string
	delay      time.Duration
}

// accBackend is an in-process, deterministic REST platform for terraform-plugin-testing
// acceptance tests. It models hierarchical resources (/scopes/<scope>/<kind>/<name>),
// server-computed unmanaged fields, immutable fields, query/list filtering,
// imperative actions, and fault/drift injection hooks.
type accBackend struct {
	srv *httptest.Server

	mu          sync.Mutex
	items       map[string]map[string]any // id -> full remote object
	actionCalls []accActionCall
	delayed     map[string]*accDelayedRule
	failures    []accFailureRule
	delays      []accDelayRule
	reqCount    int
}

func newAccBackend(t *testing.T) *accBackend {
	t.Helper()
	b := &accBackend{
		items:   make(map[string]map[string]any),
		delayed: make(map[string]*accDelayedRule),
	}
	b.srv = httptest.NewServer(http.HandlerFunc(b.serveHTTP))
	t.Cleanup(b.srv.Close)
	return b
}

func (b *accBackend) URL() string {
	return b.srv.URL
}

func (b *accBackend) SeedItem(parentID, kind, name string, fields map[string]any) string {
	b.mu.Lock()
	defer b.mu.Unlock()

	scope := scopeFromParentID(parentID)
	id := fmt.Sprintf("/scopes/%s/%s/%s", scope, kind, name)
	obj := cloneJSONMap(fields)
	obj["id"] = id
	obj["parentId"] = "/scopes/" + scope
	obj["kind"] = kind
	obj["name"] = name
	obj["revision"] = float64(1)
	obj["etag"] = "etag-1"
	obj["serverNote"] = "unmanaged-server-field"
	b.items[id] = obj
	return id
}

func (b *accBackend) GetItem(id string) (map[string]any, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	obj, ok := b.items[id]
	if !ok {
		return nil, false
	}
	return cloneJSONMap(obj), true
}

func (b *accBackend) ItemCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.items)
}

func (b *accBackend) MutateOutOfBand(id string, patch map[string]any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	obj, ok := b.items[id]
	if !ok {
		return
	}
	merged := deepMergeObjects(obj, patch)
	rev := intFromAny(merged["revision"]) + 1
	merged["revision"] = float64(rev)
	merged["etag"] = fmt.Sprintf("etag-%d", rev)
	b.items[id] = merged
}

func (b *accBackend) DeleteOutOfBand(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.items, id)
}

func (b *accBackend) SetDelayedConvergence(id, field string, staleVal any, reads int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.delayed[id] = &accDelayedRule{
		field:     field,
		staleVal:  staleVal,
		remaining: reads,
	}
}

func (b *accBackend) FailNextRequest(method, pathPrefix string, statusCode int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures = append(b.failures, accFailureRule{
		method:     strings.ToUpper(method),
		pathPrefix: pathPrefix,
		statusCode: statusCode,
	})
}

// DelayNextRequest stalls the next matching request by d before handling it.
// If the client disconnects while stalled (e.g. the agent was killed by a
// timeout), the request is abandoned without side effects.
func (b *accBackend) DelayNextRequest(method, pathPrefix string, d time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.delays = append(b.delays, accDelayRule{
		method:     strings.ToUpper(method),
		pathPrefix: pathPrefix,
		delay:      d,
	})
}

func (b *accBackend) ActionCalls() []accActionCall {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]accActionCall, len(b.actionCalls))
	copy(out, b.actionCalls)
	return out
}

func (b *accBackend) RequestCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.reqCount
}

func (b *accBackend) serveHTTP(w http.ResponseWriter, r *http.Request) {
	// Apply one-shot delays outside the lock so other requests keep flowing.
	b.mu.Lock()
	var delay time.Duration
	for i, d := range b.delays {
		if (d.method == "" || d.method == r.Method) && strings.HasPrefix(r.URL.Path, d.pathPrefix) {
			b.delays = append(b.delays[:i], b.delays[i+1:]...)
			delay = d.delay
			break
		}
	}
	b.mu.Unlock()
	if delay > 0 {
		// Consume the body first: net/http only detects a client disconnect
		// (cancelling r.Context) once the request body has been fully read.
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return // client gone: abandon without side effects
		}
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	b.reqCount++

	// Inject one-shot failures if configured.
	for i, f := range b.failures {
		if (f.method == "" || f.method == r.Method) && strings.HasPrefix(r.URL.Path, f.pathPrefix) {
			b.failures = append(b.failures[:i], b.failures[i+1:]...)
			writeJSON(w, f.statusCode, map[string]any{"error": fmt.Sprintf("injected %d failure", f.statusCode)})
			return
		}
	}

	path := r.URL.Path

	// API summary endpoint (also useful for real-agent smoke testing).
	if r.Method == http.MethodGet && path == "/" {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "Mock Platform API:\n"+
			"PUT    /scopes/{scope}/{kind}/{name}  (create)\n"+
			"GET    /scopes/{scope}/{kind}/{name}  (read)\n"+
			"PATCH  /scopes/{scope}/{kind}/{name}  (update)\n"+
			"DELETE /scopes/{scope}/{kind}/{name}  (delete)\n"+
			"GET    /query?kind=...&parent_id=...&prefix=...&<k>=<v>\n"+
			"POST   /scopes/{scope}/{kind}/{name}/actions/{action}\n"+
			"POST   /actions/{action}\n")
		return
	}

	// Query/list endpoint: GET /query?...
	if r.Method == http.MethodGet && path == "/query" {
		b.handleQuery(w, r)
		return
	}

	// Targetless action: POST /actions/{action}
	if r.Method == http.MethodPost && strings.HasPrefix(path, "/actions/") {
		act := strings.TrimPrefix(path, "/actions/")
		b.handleAction(w, r, "", act)
		return
	}

	// Targeted action: POST /scopes/{scope}/{kind}/{name}/actions/{action}
	if r.Method == http.MethodPost && strings.HasPrefix(path, "/scopes/") && strings.Contains(path, "/actions/") {
		idx := strings.Index(path, "/actions/")
		targetID := path[:idx]
		act := path[idx+len("/actions/"):]
		b.handleAction(w, r, targetID, act)
		return
	}

	// Resource CRUD: POST /scopes/{scope}/{kind} (create) or
	// GET|PUT|PATCH|DELETE /scopes/{scope}/{kind}/{name}.
	if strings.HasPrefix(path, "/scopes/") {
		parts := strings.Split(strings.TrimPrefix(path, "/scopes/"), "/")
		if r.Method == http.MethodPost && len(parts) == 2 && parts[0] != "" && parts[1] != "" {
			body, err := readJSONBody(r)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
				return
			}
			name, _ := body["name"].(string)
			if strings.TrimSpace(name) == "" {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "body must include non-empty name"})
				return
			}
			scope, kind := parts[0], parts[1]
			id := fmt.Sprintf("/scopes/%s/%s/%s", scope, kind, name)
			if r.Header.Get("If-None-Match") == "*" {
				if _, exists := b.items[id]; exists {
					writeJSON(w, http.StatusConflict, map[string]any{"error": "already exists"})
					return
				}
			}
			obj := cloneJSONMap(body)
			obj["id"] = id
			obj["parentId"] = "/scopes/" + scope
			obj["kind"] = kind
			obj["name"] = name
			obj["revision"] = float64(1)
			obj["etag"] = "etag-1"
			obj["serverNote"] = "unmanaged-server-field"
			b.items[id] = obj
			writeJSON(w, http.StatusCreated, b.applyDelayedView(id, obj))
			return
		}
		if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "expected /scopes/{scope}/{kind}/{name}"})
			return
		}
		scope, kind, name := parts[0], parts[1], parts[2]
		id := path

		switch r.Method {
		case http.MethodGet:
			obj, ok := b.items[id]
			if !ok {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
				return
			}
			view := b.applyDelayedView(id, obj)
			// Writes echo the submitted password, but it is never readable later.
			if profile, ok := view["profile"].(map[string]any); ok {
				delete(profile, "password")
			}
			writeJSON(w, http.StatusOK, view)

		case http.MethodPut:
			if r.Header.Get("If-None-Match") == "*" {
				if _, exists := b.items[id]; exists {
					writeJSON(w, http.StatusConflict, map[string]any{"error": "already exists"})
					return
				}
			}
			body, err := readJSONBody(r)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
				return
			}
			obj := cloneJSONMap(body)
			obj["id"] = id
			obj["parentId"] = "/scopes/" + scope
			obj["kind"] = kind
			obj["name"] = name
			obj["revision"] = float64(1)
			obj["etag"] = "etag-1"
			obj["serverNote"] = "unmanaged-server-field"
			b.items[id] = obj
			writeJSON(w, http.StatusCreated, b.applyDelayedView(id, obj))

		case http.MethodPatch:
			existing, ok := b.items[id]
			if !ok {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
				return
			}
			patch, err := readJSONBody(r)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
				return
			}
			for _, imm := range []string{"name", "region"} {
				if newVal, has := patch[imm]; has {
					if oldVal, had := existing[imm]; had && fmt.Sprint(oldVal) != fmt.Sprint(newVal) {
						writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("field %q is immutable", imm)})
						return
					}
				}
			}
			merged := deepMergeObjects(existing, patch)
			merged["id"] = id
			merged["parentId"] = "/scopes/" + scope
			merged["kind"] = kind
			merged["name"] = name
			rev := intFromAny(existing["revision"]) + 1
			merged["revision"] = float64(rev)
			merged["etag"] = fmt.Sprintf("etag-%d", rev)
			b.items[id] = merged
			writeJSON(w, http.StatusOK, b.applyDelayedView(id, merged))

		case http.MethodDelete:
			if _, ok := b.items[id]; !ok {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
				return
			}
			delete(b.items, id)
			delete(b.delayed, id)
			w.WriteHeader(http.StatusNoContent)

		default:
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		}
		return
	}

	writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown endpoint"})
}

func (b *accBackend) applyDelayedView(id string, obj map[string]any) map[string]any {
	view := cloneJSONMap(obj)
	if rule, ok := b.delayed[id]; ok && rule.remaining > 0 {
		rule.remaining--
		view[rule.field] = rule.staleVal
		if rule.remaining == 0 {
			delete(b.delayed, id)
		}
	}
	return view
}

func (b *accBackend) handleQuery(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	wantKind := q.Get("kind")
	wantParent := q.Get("parent_id")
	wantPrefix := q.Get("prefix")

	extraFilters := map[string]string{}
	for k, vals := range q {
		if k == "kind" || k == "parent_id" || k == "prefix" || len(vals) == 0 {
			continue
		}
		extraFilters[k] = vals[0]
	}

	ids := make([]string, 0, len(b.items))
	for id := range b.items {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	matches := make([]map[string]any, 0)
	for _, id := range ids {
		obj := b.items[id]
		if wantKind != "" && fmt.Sprint(obj["kind"]) != wantKind {
			continue
		}
		if wantParent != "" && fmt.Sprint(obj["parentId"]) != wantParent {
			continue
		}
		if wantPrefix != "" && !strings.HasPrefix(fmt.Sprint(obj["name"]), wantPrefix) {
			continue
		}
		matched := true
		for k, want := range extraFilters {
			got, ok := lookupDotPath(obj, k)
			if !ok || fmt.Sprint(got) != want {
				matched = false
				break
			}
		}
		if matched {
			matches = append(matches, cloneJSONMap(obj))
		}
	}
	writeJSON(w, http.StatusOK, matches)
}

func (b *accBackend) handleAction(w http.ResponseWriter, r *http.Request, targetID, actionName string) {
	if targetID != "" {
		if _, ok := b.items[targetID]; !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "target not found"})
			return
		}
	}
	if actionName == "fail" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "action rejected by backend"})
		return
	}
	body, err := readJSONBody(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	b.actionCalls = append(b.actionCalls, accActionCall{
		TargetID:   targetID,
		Action:     actionName,
		Parameters: body,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "ok",
		"action":     actionName,
		"target_id":  targetID,
		"parameters": body,
	})
}

func scopeFromParentID(parentID string) string {
	trimmed := strings.TrimSpace(parentID)
	if trimmed == "" {
		return "default"
	}
	trimmed = strings.TrimPrefix(trimmed, "/scopes/")
	trimmed = strings.Trim(trimmed, "/")
	if trimmed == "" {
		return "default"
	}
	return trimmed
}

func lookupDotPath(obj map[string]any, dotPath string) (any, bool) {
	var cur any = obj
	for _, seg := range strings.Split(dotPath, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		v, exists := m[seg]
		if !exists {
			return nil, false
		}
		cur = v
	}
	return cur, true
}

func readJSONBody(r *http.Request) (map[string]any, error) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return map[string]any{}, nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if m == nil {
		return map[string]any{}, nil
	}
	return m, nil
}

func cloneJSONMap(in map[string]any) map[string]any {
	if in == nil {
		return map[string]any{}
	}
	raw, err := json.Marshal(in)
	if err != nil {
		out := make(map[string]any, len(in))
		maps.Copy(out, in)
		return out
	}
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	if out == nil {
		return map[string]any{}
	}
	return out
}

func intFromAny(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	default:
		return 0
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
