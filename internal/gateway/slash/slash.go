package slash

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type commands struct {
	gateway *gateway.Gateway
}

func Register(registry *slash.Slash, gw *gateway.Gateway) {
	registry.Register(commands{gateway: gw})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "handoff", Usage: "<app>", Help: "Continue this session in a chat app's home chat", Run: c.handoff, Values: c.apps,
			Busy: slash.BusyIdle},
		// A client lists and opens sessions before it has one, so the command runs without a session.
		{Name: "resume", Aliases: []string{"sessions", "switch", "session"}, Usage: "[number|title|id|all]",
			Help: "List earlier sessions or switch to one", Run: c.resume, Values: c.sessions, UiAction: slash.OpenView("resume"),
			Sessionless: true},
		{Name: "sethome", Help: "Set the current chat as the home chat for this app", Run: c.sethome},
		{Name: "footer", Usage: "[on|off|status]", Help: "Toggle model and context usage footers on replies in a chat app",
			Run: c.footer},
		{Name: "mute", Usage: "[30m|2h|1d|off|status]",
			Help: "Mute or unmute this chat: messages are ignored without a reply while slash commands still work", Run: c.mute},
		{Name: "platforms", Aliases: []string{"platform"}, Usage: "[list | pause <app> | resume <app>]",
			Help: "List chat app connections, or pause or resume reconnecting a failed one", Run: c.platforms, Values: c.apps,
			Sessionless: true},
		{Name: "restart", Usage: "[now|cancel]", Help: "Restart the icebath server once work in progress finishes, at once with now, or " +
			"cancel a waiting restart", Run: c.restart},
		{Name: "branch", Aliases: []string{"fork"}, Usage: "[here] [title]", Steers: true,
			Help: "Copy this session into a branch, in a new thread where the chat app allows, or here with here", Run: c.branch},
		{Name: "save", Usage: "<format> [filename] [redact]", Help: "Export this session as a file and post it in this chat",
			Run: c.save, Values: c.formats},
		{Name: "login", Usage: "[provider|cancel]", Help: "Sign in to a provider with a link and a code from a direct chat",
			Run: c.login},
	}
}

// branch posts its replies itself in a chat, because the chat may switch sessions.
func (c commands) branch(ctx context.Context, call *slash.Call) (string, error) {
	said, branch, err := c.gateway.Branch(ctx, call.Config, call.SessionID, call.Argument)
	// A caller no chat is linked to stays on its session, so its client is told which session the branch is, to open it.
	if err == nil && branch != "" {
		call.Open(slash.OpenView("resume").WithArgument(branch))
	}
	return said, err
}

func (c commands) save(ctx context.Context, call *slash.Call) (string, error) {
	return c.gateway.Save(ctx, call.Config, call.SessionID, call.Argument)
}

// formats returns completion choices for the /save format.
func (c commands) formats(_ context.Context, ask slash.Ask) []slash.Value {
	if !strings.EqualFold(ask.Hole, "format") {
		return nil
	}
	return []slash.Value{{Text: "json", About: "The full session as JSON lines"}, {Text: "md", About: "A readable Markdown transcript"},
		{Text: "qmd", About: "Markdown with Quarto front matter"}, {Text: "html", About: "A standalone page to share"}}
}

func (c commands) mute(ctx context.Context, call *slash.Call) (string, error) {
	return c.gateway.MuteChat(ctx, call.Config, call.SessionID, call.Argument)
}

// platforms lists connections, or pauses or resumes reconnecting the named app.
func (c commands) platforms(ctx context.Context, call *slash.Call) (string, error) {
	fields := strings.Fields(strings.ToLower(call.Argument))
	verb := "list"
	if len(fields) > 0 {
		verb = fields[0]
	}
	switch {
	case verb == "list" && len(fields) <= 1:
		// A webhook address may hold a secret path token, so a chat sender is never shown one.
		return c.gateway.PlatformsSaid(call.Config, access.Local(call.Platform)), nil
	case (verb == "pause" || verb == "resume") && len(fields) == 2:
		return c.gateway.PauseApp(call.Config.Profile(), fields[1], slash.By(ctx), verb == "pause")
	case verb == "pause" || verb == "resume":
		return "", fmt.Errorf("Name the chat app to %s, such as /platforms %s telegram.", verb, verb)
	}
	return "", errors.New("Send /platforms to list chat apps, or /platforms pause <app> or /platforms resume <app>.")
}

func (c commands) restart(ctx context.Context, call *slash.Call) (string, error) {
	// A restart stops the server of every profile, held as UpdateService.RestartServer holds it: a connection a ticket authenticated
	// needs the server's computer and every profile, and one nothing proves the user started waits for /confirm.
	if _, ticketed := server.Granted(ctx); ticketed && !server.Here(ctx) {
		return "", errors.New("This connection cannot restart the icebath server, which serves every profile. Send /restart from an " +
			"icebath client on the server's computer that is connected for every profile.")
	}
	if err := server.Demand(ctx, server.CanLower, "/restart"); err != nil {
		return "", err
	}
	return c.gateway.RestartWith(ctx, call.Config, call.SessionID, call.Argument)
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
	// An icebath client has no chat to switch. It gets the sessions listed, or the one it named for the client to open.
	if surface.IsLocal(call.Platform) {
		said, found, err := c.gateway.ResumeApart(ctx, call.Config, call.SessionID, call.Argument)
		if err == nil && found != "" {
			call.Open(slash.OpenView("resume").WithArgument(found))
		}
		return said, err
	}
	return "", c.gateway.Resume(ctx, call.Config, call.SessionID, call.Argument)
}

func (c commands) sethome(ctx context.Context, call *slash.Call) (string, error) {
	return c.gateway.SetHome(ctx, call.Config, call.SessionID)
}

func (c commands) footer(ctx context.Context, call *slash.Call) (string, error) {
	return c.gateway.Footer(ctx, call.Config, call.SessionID, call.Argument)
}

func (c commands) login(ctx context.Context, call *slash.Call) (string, error) {
	return c.gateway.Login(ctx, call.Config, call.SessionID, call.Argument)
}
