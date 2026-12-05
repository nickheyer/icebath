package prompt

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Automatic tool guidance follows the session's record: on while the model has not replied, on after it announced an action without the
// tool call, and off for a model that only made its calls. A toggle or a word decides for every model, and a list of model ids decides for
// only the listed models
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

// The coding brief offers the patch format when the model's listing states it edits that way, and exact replacement to every other model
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
