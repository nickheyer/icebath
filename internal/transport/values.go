package transport

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Text returns v as a string, or empty if v is not a string.
func Text(v any) string {
	s, _ := v.(string)
	return s
}

// DeepCopy returns an independent deep clone of JSON-shaped data, round-tripping other Go types through JSON.
func DeepCopy(v any) any {
	switch t := v.(type) {
	case nil, string, bool, float64, float32, int, int64, int32, uint, uint64, uint32, json.Number:
		return t
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, value := range t {
			out[k] = DeepCopy(value)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, value := range t {
			out[i] = DeepCopy(value)
		}
		return out
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	if json.Unmarshal(raw, &out) != nil {
		return v
	}
	return out
}

// Carried decodes a message carrier value under key into T, returning the zero value if absent or invalid.
func Carried[T any](m *sessionsv1.Message, key string) T {
	var kept T
	if raw := m.GetCarriers()[key]; len(raw) > 0 {
		_ = Exact(raw, &kept)
	}
	return kept
}

// Endpoint appends path to base while preserving query parameters (such as an api-version parameter) and stripping fragments.
func Endpoint(base, path string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(base))
	if err != nil {
		return "", fmt.Errorf("invalid Base URL %s: %w", base, err)
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return "", fmt.Errorf("Base URL %s must include a scheme and host (such as https://host/v1).", base)
	}
	parsed.Fragment = ""
	parsed.Path = strings.TrimRight(parsed.Path, "/") + path
	return parsed.String(), nil
}
