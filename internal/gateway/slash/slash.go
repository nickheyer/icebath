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
		{Name: "handoff", Usage: "<app>", Help: "Go on with this session in the home chat of a chat app", Run: c.handoff, Values: c.apps},
		{Name: "resume", Aliases: []string{"sessions"}, Usage: "[number|title|all]",
			Help: "In a chat app, list the earlier sessions of the chat or go back to one", Run: c.resume, Values: c.sessions},
		{Name: "voice", Usage: "[on|off|tts|status|join|leave]", Help: "In a chat app, have replies read aloud or the bot join your room",
			Run: c.voice},
		{Name: "sethome", Help: "In a chat app, make this chat the one results go to", Run: c.sethome},
		{Name: "verbose", Help: "In a chat app, go on to the next of how much of the tools at work shows there", Run: c.verbose},
		{Name: "footer", Usage: "[on|off|status]", Help: "In a chat app, add a line under each answer with the model and the context used",
			Run: c.footer},
	}
}

func (c commands) handoff(ctx context.Context, call *slash.Call) (string, error) {
	return c.gateway.Handoff(ctx, call.Config, call.SessionID, strings.TrimSpace(call.Argument))
}

// The chat apps of the profile a session may be handed over to, as a person completes /handoff: those it has turned on with all they need
// to connect, each with its home chat, where the session goes on
func (c commands) apps(_ context.Context, ask slash.Ask) []slash.Value {
	var out []slash.Value
	for _, app := range c.gateway.Access(ask.Config) {
		if !app.On {
			continue
		}
		about := app.Title + ", which has no home chat yet"
		if home := strings.TrimSpace(ask.Config.GetString(gatewayconfig.Home(app.Name))); home != "" {
			about = app.Title + ", home chat " + home
		}
		out = append(out, slash.Value{Text: app.Name, About: about})
	}
	return out
}

// The sessions /resume goes back to as a person completes it, the one last written in first: by the id for a hole of an id or a title,
// which the title is said beside and found by, and by the title for words that search for one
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

// /resume and /sessions answer in the chat itself, as the chat may go on in another session
func (c commands) resume(ctx context.Context, call *slash.Call) (string, error) {
	return "", c.gateway.Resume(ctx, call.Config, call.SessionID, call.Argument)
}

// /voice answers in the chat itself, beside the room it may have the bot join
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
