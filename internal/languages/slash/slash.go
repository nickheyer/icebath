package slash

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/languages"
	languagesconfig "github.com/lotekrelay/icebath/v2/internal/languages/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

type commands struct {
	config    *config.Config
	languages *languages.Languages
	sessions  *sessions.Sessions
}

func Register(registry *slash.Slash, cfg *config.Config, l *languages.Languages, s *sessions.Sessions) {
	registry.Register(commands{config: cfg, languages: l, sessions: s})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "language", UiAction: slash.OpenView("language"), Usage: "[language|auto]", Help: "Choose the language icebath speaks in this session",
		Run: c.language}}
}

// language shows available languages or sets the session language ("auto" resets to the profile default).
func (c commands) language(ctx context.Context, call *slash.Call) (string, error) {
	said, cfg := lang.Of(ctx), call.Config
	value := strings.TrimSpace(call.Argument)
	if value == "" {
		var names []string
		for _, id := range c.languages.Ids(cfg) {
			names = append(names, c.languages.Language(cfg, id).Endonym()+" "+id)
		}
		return said.T("Session language: %s. Available: %s. Use /language <id> to switch, or /language auto to follow the profile.",
			said.Endonym(), said.List(names...)), nil
	}
	store, err := c.sessions.Current()
	if err != nil {
		return "", err
	}
	session, err := store.Get(ctx, call.SessionID)
	if err != nil {
		return "", err
	}
	if strings.EqualFold(value, "auto") || strings.EqualFold(value, "automatic") {
		if _, err := store.Configure(ctx, call.SessionID, map[string]any{languagesconfig.Use: nil}, nil, false); err != nil {
			return "", err
		}
		spoken := c.languages.For(c.config.In(session.GetProfile()))
		return spoken.T("Session reset to profile language: %s.", spoken.Endonym()), nil
	}
	id, ok := c.languages.Resolve(cfg, value)
	if !ok {
		return "", lang.Errorf("Unknown language %s. Run /language to list available languages.", value)
	}
	if _, err := store.Configure(ctx, call.SessionID, map[string]any{languagesconfig.Use: id}, nil, false); err != nil {
		return "", err
	}
	spoken := c.languages.Language(cfg, id)
	return spoken.T("Session language set to %s.", spoken.Endonym()), nil
}
