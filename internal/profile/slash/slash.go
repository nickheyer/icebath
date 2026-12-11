package slash

import (
	"cmp"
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

type filler struct {
	profiles *profile.Profiles
}

// Register adds completions for @profile and profile slash command arguments.
func Register(host *slash.Slash, profiles *profile.Profiles) {
	host.Register(filler{profiles: profiles})
}

func (filler) Commands(*config.Config) []slash.Command { return nil }

// Fill returns configured profile names with their descriptions, marking the active profile and leaving out profiles an isolated server
// does not list.
func (f filler) Fill(_ context.Context, ask slash.Ask) ([]slash.Value, bool) {
	named := strings.ToLower(ask.Hole)
	if named != hole && named != bareHole || ask.Config == nil {
		return nil, false
	}
	names, err := profile.Names(ask.Config)
	if err != nil {
		return nil, false
	}
	names = f.profiles.Scoped(names)
	mark := ""
	if named == hole {
		mark = "@"
	}
	values := make([]slash.Value, len(names))
	for i, name := range names {
		// The description says what each profile is good at, which is what someone routing a message to it needs to see.
		described := profile.ReadMeta(ask.Config.ProfileDir(name)).Description
		about := cmp.Or(described, "profile")
		if name == ask.Config.Profile() {
			about = "active profile"
			if described != "" {
				about += ": " + described
			}
		}
		values[i] = slash.Value{Text: mark + name, About: about}
	}
	return values, true
}
