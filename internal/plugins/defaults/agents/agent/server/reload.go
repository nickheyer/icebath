package server

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Reload reports the profile's currently loaded .env variable names.
func (a *Agent) Reload(_ context.Context, id string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	settings := a.settings(r)
	path := settings.EnvPath()
	values := settings.Dotenv()
	if len(values) == 0 {
		return "The profile's .env at `" + path + "` has no variables. icebath reloads it whenever it changes.", nil
	}
	names := slices.Sorted(maps.Keys(values))
	return "The profile's .env at `" + path + "` sets " + strs.Count(len(names), "variable") + ": `" + strings.Join(names, "`, `") + "`. icebath " +
		"reloads it whenever it changes, so the next command or tool call uses the updated values.", nil
}
