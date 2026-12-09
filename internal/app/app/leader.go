package app

import (
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
)

// leaderKeys lists the keys after the leader that the shortcuts answer: the key that lists every shortcut, like the help key after the
// leader in alpha
var leaderKeys = []keys.Action{
	keys.Leading("", "open.keys", "help", "List all shortcuts, including leader sequences", "?"),
}

// spelled returns the keys for a shortcut in the order a user presses them: the leader key and then the chord for an action after the
// leader, or only the chord for any other action
func spelled(bound *keys.Map, action keys.Action, chord string) string {
	if action.Context != keys.Leader {
		return keys.Format(chord)
	}
	return strings.TrimSpace(bound.Display(keys.LeaderID) + " " + keys.Format(chord))
}

// leaderWait returns how long the keys after the leader wait, from a Leader timeout value read as YAML. It returns zero, which waits until
// the next key, when the value does not parse as a length of time
func leaderWait(value string) time.Duration {
	var held any
	yaml.Unmarshal([]byte(value), &held)
	wait, ok := config.Length(held, time.Millisecond)
	if !ok {
		return 0
	}
	return wait
}
