package slash

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/languages"
	languagesconfig "github.com/nickheyer/icebath/v2/internal/languages/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/lang"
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
	return []slash.Command{{Name: "language", Usage: "[language|auto]", Help: "Choose the language icebath speaks in this session",
		Run: c.language}}
}

// /language alone shows the session's language and the ones there are; with a language the session speaks it from then on; auto has it
// follow the profile and the person again
func (c commands) language(ctx context.Context, call *slash.Call) (string, error) {
	said, cfg := lang.Of(ctx), call.Config
	value := strings.TrimSpace(call.Argument)
	if value == "" {
		var names []string
		for _, id := range c.languages.Ids(cfg) {
			names = append(names, c.languages.Language(cfg, id).Endonym()+" "+id)
		}
		return said.T("This session speaks %s. The languages are %s. Type /language and one of them to change it, or /language auto to "+
			"follow the profile.", said.Endonym(), said.List(names...)), nil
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
		return spoken.T("This session follows the language of the profile again: %s.", spoken.Endonym()), nil
	}
	id, ok := c.languages.Resolve(cfg, value)
	if !ok {
		return "", lang.Errorf("icebath has no language %s. Type /language to see those it has.", value)
	}
	if _, err := store.Configure(ctx, call.SessionID, map[string]any{languagesconfig.Use: id}, nil, false); err != nil {
		return "", err
	}
	spoken := c.languages.Language(cfg, id)
	return spoken.T("This session speaks %s from now on.", spoken.Endonym()), nil
}
