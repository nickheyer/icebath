package slash

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/status"
)

// Slash command argument placeholders for profiles, with or without a leading @.
const (
	hole     = "@profile"
	bareHole = "profile"
)

type filler struct {
	profiles *profile.Profiles
}

// Register adds /profiles, /export, /launchers, and completions for @profile and profile slash command arguments. told is the profiles
// host's own status, which /profiles ends with.
func Register(host *slash.Slash, profiles *profile.Profiles, told status.Registrant) {
	host.Register(filler{profiles: profiles})
	host.Register(commands{profiles: profiles, told: told})
}

func (filler) Commands(*config.Config) []slash.Command { return nil }

// Fill returns configured profile names with their descriptions, marking the active profile and leaving out profiles an isolated server
// does not list and profiles the connection's ticket does not reach, as ProfileService.List leaves them out.
func (f filler) Fill(ctx context.Context, ask slash.Ask) ([]slash.Value, bool) {
	named := strings.ToLower(ask.Hole)
	if named != hole && named != bareHole || ask.Config == nil {
		return nil, false
	}
	names, err := profile.Names(ask.Config)
	if err != nil {
		return nil, false
	}
	names = slices.DeleteFunc(f.profiles.Scoped(names), func(name string) bool { return !server.Reaches(ctx, name) })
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
