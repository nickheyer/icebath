package provider_test

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// The rule of the per-model efforts, and how an override's key names a model: its id, the id in another case, and the name after the
// last slash on either side
func TestPerModelEfforts(t *testing.T) {
	for _, value := range []any{"", "   ", "\t", "\n", "bogus", "very-high", "0", "off", "true", "default", nil, true, "thinking",
		map[string]any{"enabled": true}, map[string]any{"effort": 0}} {
		if effort, ok := provider.ParseEffort(value); ok {
			t.Errorf("%#v parsed as %q", value, effort)
		}
	}
	for value, want := range map[any]string{"none": "none", false: "none", " HIGH ": "high", "ultra": "ultra", "disabled": "none",
		"minimal": "minimal"} {
		if effort, ok := provider.ParseEffort(value); !ok || effort != want {
			t.Errorf("%#v parsed as %q, want %q", value, effort, want)
		}
	}
	if effort, ok := provider.ParseEffort(map[string]any{"enabled": true, "effort": "thinking"}); !ok || effort != "thinking" {
		t.Errorf("a tier of the provider's own was %q", effort)
	}
	if effort, ok := provider.ParseEffort(map[string]any{"enabled": false, "effort": "low"}); !ok || effort != "none" {
		t.Errorf("an entry turned off was %q", effort)
	}

	cases := []struct {
		model     string
		overrides map[string]any
		order     []string
		want      string
	}{
		{"model-a", map[string]any{"model-a": "xhigh"}, nil, "xhigh"},
		{"", map[string]any{"model-a": "low"}, nil, ""},
		{"model-a", map[string]any{"model-a": "high", "MODEL-A": "xhigh"}, nil, "high"},
		{"Model-A", map[string]any{"model-a": "low"}, nil, "low"},
		{"vendor/model-b", map[string]any{"model-b": "max"}, nil, "max"},
		{"model-b", map[string]any{"router/vendor/model-b": "max"}, nil, "max"},
		{"model-a:large", map[string]any{"local/model-a:large": "low"}, nil, "low"},
		{"model-a:small", map[string]any{"local/model-a:large": "low"}, nil, ""},
		{"model-b", map[string]any{"b-relay/model-b": "low", "a-relay/model-b": "high"}, []string{"b-relay/model-b", "a-relay/model-b"}, "low"},
		{"model-b", map[string]any{"b-relay/model-b": "bogus", "a-relay/model-b": "high"}, []string{"b-relay/model-b", "a-relay/model-b"}, "high"},
		{"model-a", map[string]any{"model-a": "turbo-max"}, nil, ""},
		{"relay/model-c", map[string]any{"model-c": map[string]any{"enabled": true, "effort": "fast"}}, nil, "fast"},
		{"model-a", map[string]any{"model-c": "xhigh"}, nil, ""},
		{"model-a", map[string]any{"model-a": "xhigh", "model-c": "medium"}, nil, "xhigh"},
		{"model-c", map[string]any{"model-a": "xhigh", "model-c": "medium"}, nil, "medium"},
		// An id is matched as it is written: a date after it or a dot for a dash makes another id
		{"model-a-20250101", map[string]any{"model-a": "low"}, nil, ""},
		{"model-1.5", map[string]any{"model-1-5": "low"}, nil, ""},
	}
	for _, c := range cases {
		effort, ok := provider.Overridden(c.model, c.overrides, c.order)
		if effort != c.want || ok != (c.want != "") {
			t.Errorf("%q over %v = %q %v, want %q", c.model, c.overrides, effort, ok, c.want)
		}
	}
}
