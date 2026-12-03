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

// The profiles /profile switches to, the one in use said so
func profiles(_ context.Context, ask slash.Ask) []slash.Value {
	names, err := profile.Names(ask.Config)
	if err != nil {
		return nil
	}
	out := make([]slash.Value, len(names))
	for i, name := range names {
		out[i] = slash.Value{Text: name, About: "a profile"}
		if name == ask.Config.Profile() {
			out[i].About = "the profile in use"
		}
	}
	return out
}

// The personalities /personality chooses from, each with what it is
func personalities(_ context.Context, ask slash.Ask) []slash.Value {
	var out []slash.Value
	for _, personality := range agentprompt.Personalities(ask.Config) {
		out = append(out, slash.Value{Text: personality.Name, About: strs.Clip(personality.About(), 50)})
	}
	return out
}

// How hard the model may think, for the level of /reasoning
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

// The models of the provider the session runs on, the providers of the profile after --provider, the accounts after --account and how
// hard the model thinks after --reasoning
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

// Where subagents may run, for /delegation
func (c commands) places(ctx context.Context, ask slash.Ask) []slash.Value {
	return c.agent.Choices(ctx, ask.Config, ask.Session, server.ChoiceDelegation)
}

// Holes of a usage that name a path
var pathHoles = []string{"file", "filename", "folder", "path"}

// The hole of a path that takes a folder alone
const folderHole = "folder"

// What fills the holes of every command's usage that name a path as a person completes a line
type paths struct{}

func (paths) Commands(*config.Config) []slash.Command { return nil }

// The entries of the folder the word typed names whose names start as its last part does: from the folder the session works in, from the
// home with ~, or whole; folders first, each ending with a slash so taking one lists it next, and folders alone for a hole of a folder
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
