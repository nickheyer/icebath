package slash

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/slash/views"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type commands struct {
	prompt *prompt.Prompt
}

// Register adds /size to registry.
func Register(registry *slash.Registry, pm *prompt.Prompt) {
	c := commands{prompt: pm}
	registry.Register(slash.Commands{views.Of("size", "", "View the session's initial context", c.size)})
}

// size builds the system prompt a new session in the caller's folder would start with and says how large each part of it is.
func (c commands) size(ctx context.Context, cfg *config.Config, call *slash.Call, _ string) (string, error) {
	env, _, err := c.prompt.Preview(ctx, cfg, call.Cwd, call.Platform)
	if err != nil {
		return "", fmt.Errorf("The prompt could not be built. %s", strs.Full(err.Error()))
	}
	sections, err := c.prompt.Sections(ctx, env)
	if err != nil {
		return "", fmt.Errorf("The prompt could not be built. %s", strs.Full(err.Error()))
	}
	sections = prompt.Sent(sections, env.Unsent)
	whole := prompt.Join(sections)
	lines := []string{fmt.Sprintf("A new session here starts with a prompt of %s, %s.", strs.Size(float64(len(whole))),
		strs.Count(utf8.RuneCountInString(whole), "character"))}
	for _, section := range sections {
		if text := strings.TrimSpace(section.Text); section.Name != "" && text != "" {
			lines = append(lines, fmt.Sprintf("- %s: %s", section.Name, strs.Size(float64(len(text)))))
		}
	}
	return strings.Join(lines, "\n"), nil
}
