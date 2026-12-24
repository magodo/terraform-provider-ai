package protocol

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// DecodeObject decodes the JSON object raw into out, a pointer to a struct.
// Agents sometimes add harmless keys of their own, so unknown keys are
// ignored and returned. A key that looks like a misspelled known key is an
// error instead: ignoring it could silently drop e.g. a diagnostic.
func DecodeObject(raw []byte, out any) (ignored []string, err error) {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		return nil, err
	}
	known := FieldNames(out)
	for k := range keys {
		if slices.Contains(known, k) {
			continue
		}
		if near := misspelledKey(k, known); near != "" {
			return nil, fmt.Errorf("unknown field %q, which looks like a misspelling of %q", k, near)
		}
		ignored = append(ignored, k)
	}
	slices.Sort(ignored)
	return ignored, json.Unmarshal(raw, out)
}

// FieldNames returns the JSON keys of the struct v points to.
func FieldNames(v any) []string {
	t := reflect.TypeOf(v)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	var names []string
	for i := range t.NumField() {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		if name != "" && name != "-" {
			names = append(names, name)
		}
	}
	return names
}

// misspelledKey returns the known key that k is likely a misspelling of:
// equal ignoring case, "_" and "-", or within a small edit distance.
func misspelledKey(k string, known []string) string {
	nk := normalizeKey(k)
	for _, kn := range known {
		n := normalizeKey(kn)
		limit := 2
		if len(n) <= 4 {
			limit = 1
		}
		if nk == n || editDistance(nk, n) <= limit {
			return kn
		}
	}
	return ""
}

func normalizeKey(s string) string {
	return strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(s))
}

func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}
