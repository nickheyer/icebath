package slash

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/slash"
)

// Slash command argument placeholders for profiles, with or without a leading @.
const (
	hole     = "@profile"
	bareHole = "profile"
)

type filler struct{}

// Register adds completions for @profile and profile slash command arguments.
func Register(host *slash.Slash) {
	host.Register(filler{})
}

func (filler) Commands(*config.Config) []slash.Command { return nil }

// Fill returns configured profile names, marking the active profile.
func (filler) Fill(_ context.Context, ask slash.Ask) ([]slash.Value, bool) {
	named := strings.ToLower(ask.Hole)
	if named != hole && named != bareHole || ask.Config == nil {
		return nil, false
	}
	names, err := profile.Names(ask.Config)
	if err != nil {
		return nil, false
	}
	mark := ""
	if named == hole {
		mark = "@"
	}
	values := make([]slash.Value, len(names))
	for i, name := range names {
		values[i] = slash.Value{Text: mark + name, About: "profile"}
		if name == ask.Config.Profile() {
			values[i].About = "active profile"
		}
	}
	return values, true
}
