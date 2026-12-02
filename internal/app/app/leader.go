package app

import (
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
)

// Keys after the leader the shortcuts answer: the list of every key, as alpha's help after the leader is
var leaderKeys = []keys.Action{
	keys.Leading("", "open.keys", "help", "List every key, the keys after the leader among them", "?"),
}

// Keys of a shortcut as a person presses them: the leader's key and then the chord for a key after the leader, the chord alone for any
// other
func spelled(bound *keys.Map, action keys.Action, chord string) string {
	if action.Context != keys.Leader {
		return keys.Format(chord)
	}
	return strings.TrimSpace(bound.Display(keys.LeaderID) + " " + keys.Format(chord))
}

// How long the keys after the leader wait, as a value of Leader wait reads as YAML: zero, which keeps them until a key, for one that does
// not read as a length of time
func leaderWait(value string) time.Duration {
	var held any
	yaml.Unmarshal([]byte(value), &held)
	wait, ok := config.Length(held, time.Millisecond)
	if !ok {
		return 0
	}
	return wait
}
