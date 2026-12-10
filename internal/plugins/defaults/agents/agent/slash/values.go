package slash

import (
	"context"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentprompt "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	agentreferences "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/references"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/server"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/slashmatch"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Completes profile names for /profile, marking the active profile.
func profiles(_ context.Context, ask slash.Ask) []slash.Value {
	names, err := profile.Names(ask.Config)
	if err != nil {
		return nil
	}
	out := make([]slash.Value, len(names))
	for i, name := range names {
		out[i] = slash.Value{Text: name, About: "profile"}
		if name == ask.Config.Profile() {
			out[i].About = "active profile"
		}
	}
	return out
}

// Completes personality names for /personality.
func personalities(_ context.Context, ask slash.Ask) []slash.Value {
	var out []slash.Value
	for _, personality := range agentprompt.Personalities(ask.Config) {
		out = append(out, slash.Value{Text: personality.Name, About: personality.About()})
	}
	return out
}

// Completes reasoning effort levels for /reasoning.
func (c commands) efforts(_ context.Context, ask slash.Ask) []slash.Value {
	if ask.Hole != "level" {
		return nil
	}
	var out []slash.Value
	for _, option := range provider.LadderOptions() {
		if option.Value != "" {
			out = append(out, slash.Value{Text: option.Value, About: option.Title})
		}
	}
	return out
}

// Completes models, providers, accounts, and reasoning levels for /model.
func (c commands) models(ctx context.Context, ask slash.Ask) []slash.Value {
	kind := ""
	switch {
	case ask.Hole == "model":
		kind = server.ChoiceModel
	case ask.Hole == "level":
		return c.efforts(ctx, ask)
	case ask.Hole == "name" && len(ask.Words) > 0 && ask.Words[len(ask.Words)-1] == "--provider":
		kind = server.ChoiceProvider
	case ask.Hole == "name" && len(ask.Words) > 0 && ask.Words[len(ask.Words)-1] == "--account":
		kind = server.ChoiceAccount
	default:
		return nil
	}
	return c.agent.Choices(ctx, ask.Config, ask.Session, kind)
}

// Completes delegation targets for /delegation.
func (c commands) places(ctx context.Context, ask slash.Ask) []slash.Value {
	return c.agent.Choices(ctx, ask.Config, ask.Session, server.ChoiceDelegation)
}

// Usage placeholder names that accept filesystem paths.
var pathHoles = []string{"file", "filename", "folder", "path"}

// Usage placeholder name restricted to directories.
const folderHole = "folder"

// Provides path completion for slash command arguments.
type paths struct{}

func (paths) Commands(*config.Config) []slash.Command { return nil }

// Completes files and directories for path-typed command arguments, directories first.
func (paths) Fill(_ context.Context, ask slash.Ask) ([]slash.Value, bool) {
	hole := strings.ToLower(ask.Hole)
	if !slices.Contains(pathHoles, hole) {
		return nil, false
	}
	var out []slash.Value
	for _, entry := range agentreferences.Entries(ask.Folder, ask.Typing, slashmatch.Limit, hole == folderHole) {
		about := strs.Size(float64(entry.Size))
		if entry.Folder {
			about = "folder"
		}
		out = append(out, slash.Value{Text: entry.Path, About: about})
	}
	return out, true
}
