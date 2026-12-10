package slash

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type commands struct {
	gateway *gateway.Gateway
}

func Register(registry *slash.Slash, gw *gateway.Gateway) {
	registry.Register(commands{gateway: gw})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "handoff", Usage: "<app>", Help: "Continue this session in a chat app's home chat", Run: c.handoff, Values: c.apps},
		{Name: "resume", Aliases: []string{"sessions"}, Usage: "[number|title|all]",
			Help: "List or switch to earlier sessions in the current chat", Run: c.resume, Values: c.sessions},
		{Name: "voice", Usage: "[on|off|tts|status|join|leave]", Help: "Manage voice replies or room membership in a chat app",
			Run: c.voice},
		{Name: "sethome", Help: "Set the current chat as the home chat for this app", Run: c.sethome},
		{Name: "verbose", Help: "Cycle tool progress verbosity in a chat app", Run: c.verbose},
		{Name: "footer", Usage: "[on|off|status]", Help: "Toggle model and context usage footers on replies in a chat app",
			Run: c.footer},
	}
}

func (c commands) handoff(ctx context.Context, call *slash.Call) (string, error) {
	return c.gateway.Handoff(ctx, call.Config, call.SessionID, strings.TrimSpace(call.Argument))
}

// apps returns autocomplete choices for configured, enabled chat apps and their home chats.
func (c commands) apps(_ context.Context, ask slash.Ask) []slash.Value {
	var out []slash.Value
	for _, app := range c.gateway.Access(ask.Config) {
		if !app.On {
			continue
		}
		about := app.Title + " (no home chat configured)"
		if home := strings.TrimSpace(ask.Config.GetString(gatewayconfig.Home(app.Name))); home != "" {
			about = app.Title + ", home chat " + home
		}
		out = append(out, slash.Value{Text: app.Name, About: about})
	}
	return out
}

// sessions returns autocomplete choices for resumable sessions ordered by most recent activity.
func (c commands) sessions(ctx context.Context, ask slash.Ask) []slash.Value {
	listed, err := c.gateway.Resumable(ctx, ask.Config, ask.Session)
	if err != nil {
		return nil
	}
	var out []slash.Value
	for _, session := range listed {
		switch strings.ToLower(ask.Hole) {
		case "id", "title":
			out = append(out, slash.Value{Text: session.ID, About: session.Title + ", " + strs.Count(session.Messages, "message")})
		case "words to search":
			out = append(out, slash.Value{Text: session.Title, About: strs.Count(session.Messages, "message")})
		}
	}
	return out
}

// resume writes its response directly to the chat.
func (c commands) resume(ctx context.Context, call *slash.Call) (string, error) {
	return "", c.gateway.Resume(ctx, call.Config, call.SessionID, call.Argument)
}

// voice writes its response directly to the chat.
func (c commands) voice(ctx context.Context, call *slash.Call) (string, error) {
	return "", c.gateway.Voice(ctx, call.Config, call.SessionID, call.Argument)
}

func (c commands) sethome(ctx context.Context, call *slash.Call) (string, error) {
	return c.gateway.SetHome(ctx, call.Config, call.SessionID)
}

func (c commands) verbose(ctx context.Context, call *slash.Call) (string, error) {
	return c.gateway.Verbose(ctx, call.Config, call.SessionID)
}

func (c commands) footer(ctx context.Context, call *slash.Call) (string, error) {
	return c.gateway.Footer(ctx, call.Config, call.SessionID, call.Argument)
}
