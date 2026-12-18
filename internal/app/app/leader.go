package app

import (
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
)

// leaderKeys returns the leader-prefixed shortcuts handled by the shortcuts screen.
func leaderKeys() []keys.Action {
	return []keys.Action{keys.Leading("", "open.keys", "help", "List all shortcuts, including leader sequences", "?")}
}

// spelled formats a shortcut chord, prepending the leader key for leader-context actions.
func spelled(bound *keys.Map, action keys.Action, chord string) string {
	if action.Context != keys.Leader {
		return keys.Format(chord)
	}
	return strings.TrimSpace(bound.Display(keys.LeaderID) + " " + keys.Format(chord))
}

// leaderWait parses the YAML leader timeout duration, returning 0 (wait indefinitely) on invalid input.
func leaderWait(value string) time.Duration {
	var held any
	yaml.Unmarshal([]byte(value), &held)
	wait, ok := config.Length(held, time.Millisecond)
	if !ok {
		return 0
	}
	return wait
}
