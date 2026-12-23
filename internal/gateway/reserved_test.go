package gateway

import (
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// namedPlatforms is a registrant offering chat platforms by name alone, the way an extension's chat apps are offered.
type namedPlatforms []string

func (n namedPlatforms) Platforms(*config.Config) []Platform {
	out := make([]Platform, len(n))
	for i, name := range n {
		out[i] = Platform{Name: name, Title: name}
	}
	return out
}

// TestPlatformsLeaveOutSurfaceNames verifies that a chat platform named like a surface that is no chat platform is never registered,
// so a remote chat can never pass for a local client, the command line or a code editor.
func TestPlatformsLeaveOutSurfaceNames(t *testing.T) {
	r := &Registry{}
	r.Register(namedPlatforms{"tui", "telegram", "cli", "web", "mobile", "acp", "subagent", "cron", "a2a"})
	var got []string
	for _, platform := range r.Platforms(nil) {
		got = append(got, platform.Name)
	}
	if want := []string{"telegram", "a2a"}; !slices.Equal(got, want) {
		t.Errorf("Platforms = %v, want %v", got, want)
	}
	if _, ok := r.Platform(nil, "TUI"); ok {
		t.Error("a chat platform named tui is found by name")
	}
}
