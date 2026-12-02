package server

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Answer of /reload: the profile's .env as it reads now, which icebath reads again whenever the file changes, with the variables it sets by
// name, their values left out
func (a *Agent) Reload(_ context.Context, id string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	settings := a.settings(r)
	path := settings.EnvPath()
	values := settings.Dotenv()
	if len(values) == 0 {
		return "The profile's .env at `" + path + "` sets no variables. icebath reads it again whenever it changes.", nil
	}
	names := slices.Sorted(maps.Keys(values))
	return "The profile's .env at `" + path + "` sets " + strs.Count(len(names), "variable") + ": `" + strings.Join(names, "`, `") + "`. icebath " +
		"reads it again whenever it changes, so the next command or tool call uses what it sets now.", nil
}
