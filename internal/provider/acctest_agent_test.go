package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/magodo/terraform-provider-ai/internal/protocol"
)

var (
	mockHTTPClient = &http.Client{Timeout: 10 * time.Second}
	mockFlexMap    = map[string][]string{
		"min_tls_version": {"minimumTlsVersion"},
		"https_only":      {"httpsOnly"},
		"tier":            {"sku", "tier"},
	}
)

// runMockHTTP implements the `--mock-http` subcommand used inside cached
// fast_path templates so acceptance/unit tests need neither python3 nor curl.
//
// Usage: <self> --mock-http <METHOD> <URL> [--header K:V]... [--body JSON]
func runMockHTTP(args []string) int {
	if len(args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: --mock-http <METHOD> <URL> [--header K:V]... [--body JSON]")
		return 2
	}
	method, targetURL := args[0], args[1]
	headers := http.Header{}
	var bodyStr string
	hasBody := false

	for i := 2; i < len(args); i++ {
		switch args[i] {
		case "--header":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "missing value for --header")
				return 2
			}
			i++
			k, v, ok := strings.Cut(args[i], ":")
			if ok {
				headers.Add(strings.TrimSpace(k), strings.TrimSpace(v))
			}
		case "--body":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "missing value for --body")
				return 2
			}
			i++
			bodyStr = args[i]
			hasBody = true
		default:
			fmt.Fprintf(os.Stderr, "unexpected flag %q\n", args[i])
			return 2
		}
	}

	var bodyReader io.Reader
	if hasBody {
		bodyReader = strings.NewReader(bodyStr)
		if headers.Get("Content-Type") == "" {
			headers.Set("Content-Type", "application/json")
		}
	}

	req, err := http.NewRequest(method, targetURL, bodyReader)
	if err != nil {
		fmt.Fprintf(os.Stderr, "build request: %v\n", err)
		return 1
	}
	req.Header = headers

	resp, err := mockHTTPClient.Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "http error: %v\n", err)
		return 1
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read body: %v\n", err)
		return 1
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		fmt.Fprintf(os.Stderr, "HTTP %d: %s\n", resp.StatusCode, strings.TrimSpace(string(raw)))
		return 1
	}
	_, _ = os.Stdout.Write(raw)
	return 0
}

type mockAgentEnvelope struct {
	Method          string                    `json:"method"`
	ProviderContext protocol.ProviderContext  `json:"provider_context"`
	FastPathContext *protocol.FastPathContext `json:"fast_path_context,omitempty"`
	Feedback        string                    `json:"feedback,omitempty"`
	Request         json.RawMessage           `json:"request"`
}

// runMockAgent implements the `--mock-agent` subcommand invoked by the provider
// during Go protocol tests. It speaks the exact Protocol v6 JSON contract over
// stdin/stdout against the in-process httptest.Server (`settings.base_url`).
func runMockAgent(args []string) int {
	var logPath, misspellMarker string
	var sloppy bool
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--log" && i+1 < len(args):
			i++
			logPath = args[i]
		case args[i] == "--sloppy":
			sloppy = true
		case args[i] == "--misspell-create-once" && i+1 < len(args):
			i++
			misspellMarker = args[i]
		}
	}

	rawStdin, err := io.ReadAll(os.Stdin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read stdin: %v\n", err)
		return 1
	}
	promptText, payload, ok := strings.Cut(string(rawStdin), "\nInput:\n")
	if !ok {
		fmt.Fprintln(os.Stderr, "missing Input section in prompt")
		return 1
	}

	var env mockAgentEnvelope
	if err := json.Unmarshal([]byte(payload), &env); err != nil {
		fmt.Fprintf(os.Stderr, "unmarshal envelope: %v\n", err)
		return 1
	}

	if logPath != "" {
		entry := accAgentLogEntry{
			Method:      env.Method,
			HasFallback: env.FastPathContext != nil && env.FastPathContext.FallbackError != "",
			HasFeedback: env.Feedback != "",
			HasNotes:    env.FastPathContext != nil && env.FastPathContext.Cached != nil && env.FastPathContext.Cached.Notes != "",
		}
		if line, err := json.Marshal(entry); err == nil {
			if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
				_, _ = f.Write(append(line, '\n'))
				_ = f.Close()
			}
		}
	}

	var settings map[string]any
	_ = json.Unmarshal(env.ProviderContext.Settings, &settings)
	baseURL := strings.TrimRight(fmt.Sprint(settings["base_url"]), "/")
	enableFP := strings.Contains(promptText, "fast_path")
	flexible := strings.Contains(promptText, "Flexible properties mode is enabled")
	selfExe, _ := os.Executable()

	var out any
	switch env.Method {
	case protocol.MethodPlanResourceChange:
		out = mockHandlePlan(env.Request, enableFP, flexible)
	case protocol.MethodReadResource:
		out = mockHandleRead(env.Request, baseURL, selfExe, enableFP, flexible)
	case protocol.MethodApplyResourceChange:
		out = mockHandleApply(env.Request, baseURL, selfExe, enableFP, flexible)
	case protocol.MethodImportResourceState:
		out = mockHandleImport(env.Request, baseURL, selfExe, enableFP)
	case protocol.MethodReadDataSource:
		out = mockHandleReadDataSource(env.Request, baseURL, selfExe, enableFP)
	case protocol.MethodInvokeAction:
		out = mockHandleInvokeAction(env.Request, baseURL, selfExe, enableFP)
	default:
		out = map[string]any{
			"diagnostics": []protocol.Diagnostic{{
				Severity: "ERROR",
				Summary:  fmt.Sprintf("Unsupported method %q", env.Method),
			}},
		}
	}

	if sloppy || misspellMarker != "" {
		return mockPrintSloppyResponse(env, out, sloppy, misspellMarker)
	}

	enc := json.NewEncoder(os.Stdout)
	if err := enc.Encode(out); err != nil {
		fmt.Fprintf(os.Stderr, "encode response: %v\n", err)
		return 1
	}
	return 0
}

func mockHTTPJSON(method, targetURL string, body any, headers map[string]string) (int, any, error) {
	var bodyReader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, targetURL, bodyReader)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := mockHTTPClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return resp.StatusCode, nil, nil
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return resp.StatusCode, string(raw), nil
	}
	return resp.StatusCode, decoded, nil
}

func mockScopePath(parentID string) string {
	p := strings.TrimSpace(parentID)
	if p == "" {
		return "/scopes/default"
	}
	if !strings.HasPrefix(p, "/scopes/") {
		return "/scopes/" + strings.Trim(p, "/")
	}
	return strings.TrimRight(p, "/")
}

func mockToRemotePayload(props map[string]any, flexible bool) map[string]any {
	if !flexible {
		return cloneJSONMap(props)
	}
	out := map[string]any{}
	for k, v := range props {
		if path, ok := mockFlexMap[k]; ok {
			cur := out
			for _, seg := range path[:len(path)-1] {
				sub, ok := cur[seg].(map[string]any)
				if !ok {
					sub = map[string]any{}
					cur[seg] = sub
				}
				cur = sub
			}
			cur[path[len(path)-1]] = v
		} else {
			out[k] = v
		}
	}
	return out
}

func mockFromRemoteToFlexProps(output, templateProps map[string]any) map[string]any {
	out := map[string]any{}
	for k := range templateProps {
		if path, ok := mockFlexMap[k]; ok {
			var cur any = output
			for _, seg := range path {
				m, ok := cur.(map[string]any)
				if !ok {
					cur = nil
					break
				}
				cur = m[seg]
			}
			out[k] = cur
		} else {
			out[k] = output[k]
		}
	}
	return out
}

func mockAsMap(raw json.RawMessage) map[string]any {
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return m
}

func mockHandlePlan(rawReq json.RawMessage, enableFP, flexible bool) protocol.PlanResourceChangeResponse {
	var req protocol.PlanResourceChangeRequest
	_ = json.Unmarshal(rawReq, &req)

	prior := mockAsMap(req.PriorState)
	proposed := mockAsMap(req.ProposedNewState)
	props, _ := proposed["properties"].(map[string]any)

	if rep, ok := props["replicas"].(float64); ok && rep < 0 {
		return protocol.PlanResourceChangeResponse{
			Diagnostics: []protocol.Diagnostic{{
				Severity:  "ERROR",
				Summary:   "Invalid replicas",
				Detail:    "properties.replicas must be >= 0",
				Attribute: protocol.AttributePath{"properties", "replicas"},
			}},
		}
	}

	var reqReplace []protocol.AttributePath
	if prior != nil {
		priorProps, _ := prior["properties"].(map[string]any)
		priorOut, _ := prior["output"].(map[string]any)
		for _, k := range []string{"name", "region"} {
			if newVal, has := props[k]; has {
				oldVal, had := priorProps[k]
				if !had {
					oldVal, had = priorOut[k]
				}
				if had && oldVal != nil && fmt.Sprint(oldVal) != fmt.Sprint(newVal) {
					reqReplace = append(reqReplace, protocol.AttributePath{"properties", k})
				}
			}
		}
	}

	resp := protocol.PlanResourceChangeResponse{RequiresReplace: reqReplace}
	// In flexible mode, the mock treats values that differ only in letter
	// case as semantically equivalent.
	if flexible && prior != nil && len(reqReplace) == 0 {
		priorProps, _ := prior["properties"].(map[string]any)
		resp.Unchanged = reflect.DeepEqual(mockFoldCase(priorProps), mockFoldCase(props))
	}
	if enableFP {
		resp.FastPath = &protocol.FastPath{Notes: "name and region are immutable"}
	}
	return resp
}

func mockHandleRead(rawReq json.RawMessage, baseURL, selfExe string, enableFP, flexible bool) protocol.ReadResourceResponse {
	var req protocol.ReadResourceRequest
	_ = json.Unmarshal(rawReq, &req)
	cs := mockAsMap(req.CurrentState)
	rid := fmt.Sprint(cs["id"])

	status, data, err := mockHTTPJSON(http.MethodGet, baseURL+rid, nil, nil)
	if err != nil {
		return protocol.ReadResourceResponse{
			NewState:    json.RawMessage("null"),
			Diagnostics: []protocol.Diagnostic{{Severity: "ERROR", Summary: "Read error", Detail: err.Error()}},
		}
	}
	if status == http.StatusNotFound {
		return protocol.ReadResourceResponse{NewState: json.RawMessage("null")}
	}
	if status != http.StatusOK {
		return protocol.ReadResourceResponse{
			NewState:    json.RawMessage("null"),
			Diagnostics: []protocol.Diagnostic{{Severity: "ERROR", Summary: fmt.Sprintf("Read failed (%d)", status), Detail: fmt.Sprint(data)}},
		}
	}

	outMap, _ := data.(map[string]any)
	outJSON, _ := json.Marshal(outMap)
	rs := protocol.ResourceState{
		ID:     rid,
		Kind:   fmt.Sprint(cs["kind"]),
		Output: outJSON,
	}
	if pid, ok := cs["parent_id"].(string); ok && pid != "" {
		rs.ParentID = pid
	}
	if flexible {
		curProps, _ := cs["properties"].(map[string]any)
		rs.Properties, _ = json.Marshal(mockFromRemoteToFlexProps(outMap, curProps))
	}
	rsJSON, _ := json.Marshal(rs)

	resp := protocol.ReadResourceResponse{NewState: rsJSON}
	if enableFP {
		resp.FastPath = &protocol.FastPath{
			ReadCommand: []string{selfExe, "--mock-http", "GET", "{{settings.base_url}}{{id}}"},
			Notes:       "GET {{settings.base_url}}{{id}}",
		}
	}
	return resp
}

func mockHandleApply(rawReq json.RawMessage, baseURL, selfExe string, enableFP, flexible bool) protocol.ApplyResourceChangeResponse {
	var req protocol.ApplyResourceChangeRequest
	_ = json.Unmarshal(rawReq, &req)
	prior := mockAsMap(req.PriorState)
	planned := mockAsMap(req.PlannedState)

	// DELETE
	if prior != nil && planned == nil {
		rid := fmt.Sprint(prior["id"])
		status, data, err := mockHTTPJSON(http.MethodDelete, baseURL+rid, nil, nil)
		if err != nil {
			return protocol.ApplyResourceChangeResponse{
				NewState:    json.RawMessage("null"),
				Diagnostics: []protocol.Diagnostic{{Severity: "ERROR", Summary: "Delete error", Detail: err.Error()}},
			}
		}
		if status != http.StatusOK && status != http.StatusNoContent && status != http.StatusNotFound {
			return protocol.ApplyResourceChangeResponse{
				NewState:    json.RawMessage("null"),
				Diagnostics: []protocol.Diagnostic{{Severity: "ERROR", Summary: fmt.Sprintf("Delete failed (%d)", status), Detail: fmt.Sprint(data)}},
			}
		}
		return protocol.ApplyResourceChangeResponse{NewState: json.RawMessage("null")}
	}

	props, _ := planned["properties"].(map[string]any)
	kind := fmt.Sprint(planned["kind"])
	parentID, _ := planned["parent_id"].(string)
	remoteBody := mockToRemotePayload(props, flexible)
	if wo, ok := mockAsMap(req.Config)["properties_wo"].(map[string]any); ok {
		remoteBody = mockDeepMerge(remoteBody, wo)
	}

	// CREATE
	if prior == nil {
		name := fmt.Sprint(props["name"])
		targetURL := fmt.Sprintf("%s%s/%s/%s", baseURL, mockScopePath(parentID), kind, url.PathEscape(name))
		status, data, err := mockHTTPJSON(http.MethodPut, targetURL, remoteBody, map[string]string{"If-None-Match": "*"})
		if err != nil || (status != http.StatusOK && status != http.StatusCreated) {
			return protocol.ApplyResourceChangeResponse{
				NewState:    json.RawMessage("null"),
				Diagnostics: []protocol.Diagnostic{{Severity: "ERROR", Summary: fmt.Sprintf("Create failed (%d)", status), Detail: fmt.Sprintf("%v %v", err, data)}},
			}
		}
		outMap, _ := data.(map[string]any)
		outJSON, _ := json.Marshal(outMap)
		rs := protocol.ResourceState{
			ID:       fmt.Sprint(outMap["id"]),
			ParentID: parentID,
			Kind:     kind,
			Output:   outJSON,
		}
		if flexible {
			rs.Properties, _ = json.Marshal(mockFromRemoteToFlexProps(outMap, props))
		}
		rsJSON, _ := json.Marshal(rs)
		resp := protocol.ApplyResourceChangeResponse{NewState: rsJSON}
		if enableFP && !flexible {
			resp.FastPath = mockApplyFastPath(selfExe)
		}
		return resp
	}

	// UPDATE (or reconciliation retry)
	rid := fmt.Sprint(prior["id"])
	status, data, err := mockHTTPJSON(http.MethodPatch, baseURL+rid, remoteBody, nil)
	if err != nil || status != http.StatusOK {
		return protocol.ApplyResourceChangeResponse{
			NewState:    json.RawMessage("null"),
			Diagnostics: []protocol.Diagnostic{{Severity: "ERROR", Summary: fmt.Sprintf("Update failed (%d)", status), Detail: fmt.Sprintf("%v %v", err, data)}},
		}
	}
	outMap, _ := data.(map[string]any)
	outJSON, _ := json.Marshal(outMap)
	rs := protocol.ResourceState{
		ID:       rid,
		ParentID: parentID,
		Kind:     kind,
		Output:   outJSON,
	}
	if flexible {
		rs.Properties, _ = json.Marshal(mockFromRemoteToFlexProps(outMap, props))
	}
	rsJSON, _ := json.Marshal(rs)
	resp := protocol.ApplyResourceChangeResponse{NewState: rsJSON}
	if enableFP && !flexible {
		resp.FastPath = mockApplyFastPath(selfExe)
	}
	return resp
}

// mockApplyFastPath is what the mock agent learns from a create or update:
// a read_command and notes, as writes are never cached.
func mockApplyFastPath(selfExe string) *protocol.FastPath {
	return &protocol.FastPath{
		ReadCommand: []string{selfExe, "--mock-http", "GET", "{{settings.base_url}}{{id}}"},
		Notes:       "PUT {scope}/{kind}/{name} to create, PATCH {id} to update",
	}
}

func mockDeepMerge(base, overlay map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(overlay))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range overlay {
		baseSub, baseIsObj := out[k].(map[string]any)
		overSub, overIsObj := v.(map[string]any)
		if baseIsObj && overIsObj {
			out[k] = mockDeepMerge(baseSub, overSub)
		} else {
			out[k] = v
		}
	}
	return out
}

func mockHandleImport(rawReq json.RawMessage, baseURL, selfExe string, enableFP bool) protocol.ImportResourceStateResponse {
	var req protocol.ImportResourceStateRequest
	_ = json.Unmarshal(rawReq, &req)

	var matches []map[string]any
	if req.ID != "" {
		if strings.HasPrefix(req.ID, "/scopes/") {
			status, data, err := mockHTTPJSON(http.MethodGet, baseURL+req.ID, nil, nil)
			if err != nil || status == http.StatusNotFound {
				return protocol.ImportResourceStateResponse{
					NewState:    json.RawMessage("null"),
					Diagnostics: []protocol.Diagnostic{{Severity: "ERROR", Summary: "Not found", Detail: fmt.Sprintf("No object with id %q", req.ID)}},
				}
			}
			if status != http.StatusOK {
				return protocol.ImportResourceStateResponse{
					NewState:    json.RawMessage("null"),
					Diagnostics: []protocol.Diagnostic{{Severity: "ERROR", Summary: fmt.Sprintf("Import lookup failed (%d)", status)}},
				}
			}
			matches = []map[string]any{data.(map[string]any)}
		} else {
			status, data, err := mockHTTPJSON(http.MethodGet, baseURL+"/query?name="+url.QueryEscape(req.ID), nil, nil)
			if err != nil || status != http.StatusOK {
				return protocol.ImportResourceStateResponse{
					NewState:    json.RawMessage("null"),
					Diagnostics: []protocol.Diagnostic{{Severity: "ERROR", Summary: "Query failed"}},
				}
			}
			matches = mockSliceOfMaps(data)
			if len(matches) == 0 {
				return protocol.ImportResourceStateResponse{
					NewState:    json.RawMessage("null"),
					Diagnostics: []protocol.Diagnostic{{Severity: "ERROR", Summary: "Not found", Detail: fmt.Sprintf("No object matches id %q", req.ID)}},
				}
			}
			if len(matches) > 1 {
				return protocol.ImportResourceStateResponse{
					NewState: json.RawMessage("null"),
					Diagnostics: []protocol.Diagnostic{{
						Severity: "ERROR",
						Summary:  "Ambiguous import ID",
						Detail:   fmt.Sprintf("ID %q matched %d objects", req.ID, len(matches)),
					}},
				}
			}
		}
	} else if req.Identity != nil {
		ident := req.Identity
		if ident.ID != "" {
			status, data, err := mockHTTPJSON(http.MethodGet, baseURL+ident.ID, nil, nil)
			if err != nil || status != http.StatusOK {
				return protocol.ImportResourceStateResponse{
					NewState:    json.RawMessage("null"),
					Diagnostics: []protocol.Diagnostic{{Severity: "ERROR", Summary: "Not found", Detail: fmt.Sprintf("No object with id %q", ident.ID)}},
				}
			}
			matches = []map[string]any{data.(map[string]any)}
		} else {
			vals := url.Values{}
			if ident.Kind != "" {
				vals.Set("kind", ident.Kind)
			}
			if ident.ParentID != "" {
				vals.Set("parent_id", ident.ParentID)
			}
			for k, v := range ident.Attributes {
				vals.Set(k, v)
			}
			status, data, err := mockHTTPJSON(http.MethodGet, baseURL+"/query?"+vals.Encode(), nil, nil)
			if err != nil || status != http.StatusOK {
				return protocol.ImportResourceStateResponse{
					NewState:    json.RawMessage("null"),
					Diagnostics: []protocol.Diagnostic{{Severity: "ERROR", Summary: "Query failed"}},
				}
			}
			matches = mockSliceOfMaps(data)
		}

		filtered := make([]map[string]any, 0, len(matches))
		for _, m := range matches {
			if ident.Kind != "" && fmt.Sprint(m["kind"]) != ident.Kind {
				continue
			}
			if ident.ParentID != "" && fmt.Sprint(m["parentId"]) != ident.ParentID {
				continue
			}
			ok := true
			for k, v := range ident.Attributes {
				if fmt.Sprint(m[k]) != v {
					ok = false
					break
				}
			}
			if ok {
				filtered = append(filtered, m)
			}
		}
		if len(filtered) == 0 {
			return protocol.ImportResourceStateResponse{
				NewState:    json.RawMessage("null"),
				Diagnostics: []protocol.Diagnostic{{Severity: "ERROR", Summary: "Not found", Detail: "No object matched identity"}},
			}
		}
		if len(filtered) > 1 {
			return protocol.ImportResourceStateResponse{
				NewState: json.RawMessage("null"),
				Diagnostics: []protocol.Diagnostic{{
					Severity: "ERROR",
					Summary:  "Ambiguous import identity",
					Detail:   fmt.Sprintf("Identity matched %d objects", len(filtered)),
				}},
			}
		}
		matches = filtered
	}

	obj := matches[0]
	outJSON, _ := json.Marshal(obj)
	rs := protocol.ResourceState{
		ID:       fmt.Sprint(obj["id"]),
		ParentID: fmt.Sprint(obj["parentId"]),
		Kind:     fmt.Sprint(obj["kind"]),
		Output:   outJSON,
	}
	rsJSON, _ := json.Marshal(rs)
	resp := protocol.ImportResourceStateResponse{NewState: rsJSON}
	if enableFP {
		resp.FastPath = &protocol.FastPath{
			ReadCommand: []string{selfExe, "--mock-http", "GET", "{{settings.base_url}}{{id}}"},
		}
	}
	return resp
}

func mockHandleReadDataSource(rawReq json.RawMessage, baseURL, selfExe string, enableFP bool) protocol.ReadDataSourceResponse {
	var req protocol.ReadDataSourceRequest
	_ = json.Unmarshal(rawReq, &req)
	cfg := mockAsMap(req.Config)
	kind := fmt.Sprint(cfg["kind"])
	parentID, _ := cfg["parent_id"].(string)
	query, _ := cfg["query"].(map[string]any)

	if req.TypeName == "ai_resource" {
		if rid, ok := cfg["id"].(string); ok && rid != "" {
			status, data, err := mockHTTPJSON(http.MethodGet, baseURL+rid, nil, nil)
			if err != nil || status != http.StatusOK {
				return protocol.ReadDataSourceResponse{
					State:       json.RawMessage("null"),
					Diagnostics: []protocol.Diagnostic{{Severity: "ERROR", Summary: fmt.Sprintf("Data source read failed (%d)", status)}},
				}
			}
			outMap, _ := data.(map[string]any)
			outJSON, _ := json.Marshal(outMap)
			stJSON, _ := json.Marshal(protocol.DataSourceState{
				ID:       fmt.Sprint(outMap["id"]),
				ParentID: parentID,
				Kind:     kind,
				Output:   outJSON,
			})
			resp := protocol.ReadDataSourceResponse{State: stJSON}
			if enableFP {
				resp.FastPath = &protocol.FastPath{
					ReadCommand: []string{selfExe, "--mock-http", "GET", "{{settings.base_url}}{{id}}"},
					IDPath:      "id",
				}
			}
			return resp
		}
	}

	vals := url.Values{"kind": {kind}}
	if parentID != "" {
		vals.Set("parent_id", parentID)
	}
	for k, v := range query {
		vals.Set(k, fmt.Sprint(v))
	}
	status, data, err := mockHTTPJSON(http.MethodGet, baseURL+"/query?"+vals.Encode(), nil, nil)
	if err != nil || status != http.StatusOK {
		return protocol.ReadDataSourceResponse{
			State:       json.RawMessage("null"),
			Diagnostics: []protocol.Diagnostic{{Severity: "ERROR", Summary: fmt.Sprintf("Query failed (%d)", status)}},
		}
	}
	matches := mockSliceOfMaps(data)

	if req.TypeName == "ai_resources" {
		arrJSON, _ := json.Marshal(matches)
		stJSON, _ := json.Marshal(protocol.DataSourceListState{
			ParentID: parentID,
			Kind:     kind,
			Output:   arrJSON,
		})
		resp := protocol.ReadDataSourceResponse{State: stJSON}
		if enableFP {
			parts := []string{"kind={{kind}}"}
			if parentID != "" {
				parts = append(parts, "parent_id={{parent_id}}")
			}
			qKeys := make([]string, 0, len(query))
			for k := range query {
				qKeys = append(qKeys, k)
			}
			slices.Sort(qKeys)
			for _, k := range qKeys {
				parts = append(parts, fmt.Sprintf("%s={{query.%s}}", k, k))
			}
			resp.FastPath = &protocol.FastPath{
				ReadCommand: []string{selfExe, "--mock-http", "GET", "{{settings.base_url}}/query?" + strings.Join(parts, "&")},
			}
		}
		return resp
	}

	if len(matches) == 0 {
		return protocol.ReadDataSourceResponse{
			State:       json.RawMessage("null"),
			Diagnostics: []protocol.Diagnostic{{Severity: "ERROR", Summary: "No matching object"}},
		}
	}
	if len(matches) > 1 {
		return protocol.ReadDataSourceResponse{
			State:       json.RawMessage("null"),
			Diagnostics: []protocol.Diagnostic{{Severity: "ERROR", Summary: "Ambiguous data source query", Detail: fmt.Sprintf("%d objects matched", len(matches))}},
		}
	}
	obj := matches[0]
	outJSON, _ := json.Marshal(obj)
	stJSON, _ := json.Marshal(protocol.DataSourceState{
		ID:       fmt.Sprint(obj["id"]),
		ParentID: parentID,
		Kind:     kind,
		Output:   outJSON,
	})
	return protocol.ReadDataSourceResponse{State: stJSON}
}

func mockHandleInvokeAction(rawReq json.RawMessage, baseURL, selfExe string, enableFP bool) protocol.InvokeActionResponse {
	var req protocol.InvokeActionRequest
	_ = json.Unmarshal(rawReq, &req)
	cfg := mockAsMap(req.Config)
	actionName := fmt.Sprint(cfg["action"])
	targetID, _ := cfg["target_id"].(string)
	params, _ := cfg["parameters"].(map[string]any)
	if params == nil {
		params = map[string]any{}
	}

	targetURL := fmt.Sprintf("%s/actions/%s", baseURL, url.PathEscape(actionName))
	if targetID != "" {
		targetURL = fmt.Sprintf("%s%s/actions/%s", baseURL, targetID, url.PathEscape(actionName))
	}
	status, data, err := mockHTTPJSON(http.MethodPost, targetURL, params, nil)
	if err != nil || status != http.StatusOK {
		return protocol.InvokeActionResponse{
			Diagnostics: []protocol.Diagnostic{{
				Severity: "ERROR",
				Summary:  fmt.Sprintf("Action '%s' failed (%d)", actionName, status),
				Detail:   fmt.Sprintf("%v %v", err, data),
			}},
		}
	}
	outJSON, _ := json.Marshal(data)
	resp := protocol.InvokeActionResponse{
		Message: fmt.Sprintf("Action %s succeeded", actionName),
		Output:  outJSON,
	}
	if enableFP {
		resp.FastPath = &protocol.FastPath{Notes: "POST action endpoint"}
	}
	return resp
}

func mockSliceOfMaps(v any) []map[string]any {
	rawSlice, ok := v.([]any)
	if !ok {
		return []map[string]any{}
	}
	out := make([]map[string]any, 0, len(rawSlice))
	for _, item := range rawSlice {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func mockFoldCase(v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, child := range v {
			out[k] = mockFoldCase(child)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, child := range v {
			out[i] = mockFoldCase(child)
		}
		return out
	case string:
		return strings.ToLower(v)
	}
	return v
}

// mockPrintSloppyResponse prints the response the way models sometimes do.
// With sloppy, it is wrapped in prose and a code fence, with unknown keys
// added at the top level and inside new_state. With a misspell marker, the
// first create (while the marker file is absent) also gets a misspelled
// "diagnostic" key, after the object was really created.
func mockPrintSloppyResponse(env mockAgentEnvelope, out any, sloppy bool, misspellMarker string) int {
	raw, _ := json.Marshal(out)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if sloppy {
		m["fast_path_hint"] = nil
		if ns, ok := m["new_state"].(map[string]any); ok {
			ns["diagnostics_note"] = "verified against the live object"
		}
	}
	if misspellMarker != "" && env.Method == protocol.MethodApplyResourceChange {
		var req struct {
			PriorState   json.RawMessage `json:"prior_state"`
			PlannedState json.RawMessage `json:"planned_state"`
		}
		_ = json.Unmarshal(env.Request, &req)
		isCreate := protocol.IsExplicitNull(req.PriorState) && !protocol.IsExplicitNull(req.PlannedState)
		if _, err := os.Stat(misspellMarker); isCreate && os.IsNotExist(err) {
			_ = os.WriteFile(misspellMarker, nil, 0o600)
			m["diagnostic"] = []any{}
		}
	}
	raw, _ = json.MarshalIndent(m, "", "  ")
	if sloppy {
		fmt.Printf("I completed the operation.\n\n```json\n%s\n```\n\nLet me know if you need anything else.\n", raw)
	} else {
		fmt.Printf("%s\n", raw)
	}
	return 0
}
