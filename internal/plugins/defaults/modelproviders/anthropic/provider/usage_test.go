package provider

import (
	"slices"
	"testing"
)

func TestEveryWeekTheUsageReplyStatesIsShown(t *testing.T) {
	payload := map[string]any{"five_hour": map[string]any{}, "seven_day": map[string]any{}, "seven_day_family_b": map[string]any{},
		"seven_day_family_a": map[string]any{}, "extra_usage": map[string]any{}}
	got := limitWindows(payload)
	want := [][2]string{{"five_hour", "Current session"}, {"seven_day", "Current week"}, {"seven_day_family_a", "Family A week"},
		{"seven_day_family_b", "Family B week"}}
	if !slices.Equal(got, want) {
		t.Errorf("got windows %v, want %v", got, want)
	}
}
