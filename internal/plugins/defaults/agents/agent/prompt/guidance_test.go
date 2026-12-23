package prompt

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Verifies automatic guidance follows session conduct, while toggles, words, and model ID lists override it.
func TestGuidanceFollowsTheRecord(t *testing.T) {
	fresh, clean, narrating := prompt.Conduct{}, prompt.Conduct{Replies: 4}, prompt.Conduct{Replies: 4, Announced: 1}
	for _, c := range []struct {
		setting any
		model   string
		conduct prompt.Conduct
		want    bool
	}{
		{"auto", "model-a", fresh, true}, {"auto", "model-a", clean, false}, {"auto", "model-a", narrating, true},
		{nil, "model-a", clean, false}, {"always", "model-a", clean, true}, {"never", "model-a", narrating, false},
		{true, "model-a", clean, true}, {false, "model-a", fresh, false},
		{[]any{"Vendor/Model-B"}, "vendor/model-b", clean, true}, {[]string{"model-b"}, "vendor/model-b", narrating, false},
		{[]any{"model-b"}, "", fresh, false},
	} {
		if got := gate(c.setting, c.model, c.conduct); got != c.want {
			t.Errorf("gate(%v, %q, %+v) = %v, want %v", c.setting, c.model, c.conduct, got, c.want)
		}
	}
}

// Verifies editFormat selects patch mode when specified in model facts, and replace mode otherwise.
func TestEditFormatComesFromTheListing(t *testing.T) {
	for _, c := range []struct {
		extra map[string]any
		want  string
	}{
		{nil, replaceFormatLine},
		{map[string]any{EditFormat: EditPatch}, patchFormatLine},
		{map[string]any{EditFormat: " Patch "}, patchFormatLine},
		{map[string]any{EditFormat: EditReplace}, replaceFormatLine},
		{map[string]any{EditFormat: 1}, replaceFormatLine},
	} {
		if got := editFormat(provider.Facts{ID: "model-a", Extra: c.extra}); got != c.want {
			t.Errorf("editFormat(%v) = %q, want %q", c.extra, got, c.want)
		}
	}
}

// Verifies every word toggle turns guidance on or off under any conduct, and other words fall back to the conduct.
func TestGateWordsTurnGuidanceOnAndOff(t *testing.T) {
	narrating := prompt.Conduct{Replies: 4, Announced: 1}
	for word, want := range map[string]bool{"true": true, "always": true, "yes": true, "on": true, " ON ": true, "false": false,
		"never": false, "no": false, "off": false, "Off": false} {
		if got := gate(word, "model-a", narrating); got != want {
			t.Errorf("gate(%q) while narrating = %v, want %v", word, got, want)
		}
		if got := gate(word, "model-a", prompt.Conduct{Replies: 4}); got != want {
			t.Errorf("gate(%q) with clean replies = %v, want %v", word, got, want)
		}
	}
	if !gate("sometimes", "model-a", narrating) || gate("sometimes", "model-a", prompt.Conduct{Replies: 4}) {
		t.Errorf("an unknown word did not follow the conduct")
	}
}
