package slash

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/slash"
)

// The holes of a command's usage that name a profile: written with its @, and bare, as /export [profile] writes it
const (
	hole     = "@profile"
	bareHole = "profile"
)

type filler struct{}

// Registers what fills the holes @profile and profile of every command's usage as a person completes a line: the profiles of this
// icebath, each with its @ where the hole has one
func Register(host *slash.Slash) {
	host.Register(filler{})
}

func (filler) Commands(*config.Config) []slash.Command { return nil }

// The profiles of the settings folder, the one the line is typed on said so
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
		values[i] = slash.Value{Text: mark + name, About: "a profile"}
		if name == ask.Config.Profile() {
			values[i].About = "the profile in use"
		}
	}
	return values, true
}
