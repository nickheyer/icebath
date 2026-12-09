package app

import (
	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	mcpconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	profileconfig "github.com/nickheyer/icebath/v2/internal/profile/config"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/mcp/v1/mcpv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
)

// Screen is the screen ID for the MCP servers page
const Screen = "mcp"

// drawable returns text from an MCP server, its catalog entry, its settings or its sign-in that is safe to draw with its line breaks kept.
// term.SanitizeDisplay removes the escape sequences and control characters that could restyle the screen or hide a line behind a
// carriage return, and term.StripToolMetadata removes the bidi controls that would turn the text around and the TAG characters a terminal
// never shows, as upstream does for every line of MCP server text its picker shows.
func drawable(text string) string {
	return term.StripToolMetadata(term.SanitizeDisplay(text))
}

// plain returns such text as one line that is safe to draw, as drawable makes it, with every run of spaces and line breaks as one space.
func plain(text string) string {
	return strs.Line(drawable(text))
}

// plainAll returns each text as plain makes it
func plainAll(texts []string) []string {
	out := make([]string, len(texts))
	for i, text := range texts {
		out[i] = plain(text)
	}
	return out
}

// The keymap contexts for the servers screen, the server tools page, the sign-in page, the connection card and the event subscriptions page
const (
	serversContext    = "mcp"
	toolsContext      = "mcp.tools"
	signinContext     = "mcp.signin"
	connectionContext = "mcp.connection"
	eventsContext     = "mcp.events"
)

var actions = []keys.Action{
	{ID: "mcp.toggle", Context: serversContext, Label: "toggle", Doc: "Turn the highlighted MCP server on or off", Default: []string{"t"}},
	{ID: "mcp.test", Context: serversContext, Label: "test", Doc: "Connect to the MCP server and count its tools", Default: []string{"T"}},
	{ID: "mcp.signin", Context: serversContext, Label: "sign in", Doc: "Sign in to the MCP server in the browser on this computer", Default: []string{"s"}},
	{ID: "mcp.reload", Context: serversContext, Label: "reconnect", Doc: "Connect every MCP server again, so open sessions get your changes", Default: []string{"r"}},
	// These actions have no default keys, because a dialog gives their buttons number keys.
	{ID: "mcp.tools.all", Context: toolsContext, Label: "all", Doc: "Enable all listed tools, including only search matches when filtered"},
	{ID: "mcp.tools.none", Context: toolsContext, Label: "none", Doc: "Disable all listed tools, including only search matches when filtered"},
	{ID: "mcp.signin.open", Context: signinContext, Label: "open", Doc: "Open the sign-in link in the browser on this computer", Default: []string{"o"}},
	{ID: "mcp.signin.copy", Context: signinContext, Label: "copy", Doc: "Copy the sign-in link", Default: []string{"c"}},
	{ID: "mcp.signin.paste", Context: signinContext, Label: "paste", Doc: "Paste the address the browser ended on, if it could not reach icebath", Default: []string{"p"}},
	{ID: "mcp.connection.open", Context: connectionContext, Label: "open", Doc: "Open the connection's link in the browser on this computer", Default: []string{"o"}},
	{ID: "mcp.connection.wake", Context: connectionContext, Label: "check", Doc: "Check the connection again now", Default: []string{"w"}},
	{ID: "mcp.connection.copy", Context: connectionContext, Label: "copy", Doc: "Copy the connection's link", Default: []string{"c"}},
	{ID: "mcp.connection.paste", Context: connectionContext, Label: "paste", Doc: "Paste the address the browser ended on, if it could not reach icebath", Default: []string{"p"}},
	{ID: "mcp.connection.retry", Context: connectionContext, Label: "retry", Doc: "Try the failed connection again", Default: []string{"r"}},
	{ID: "mcp.connection.skip", Context: connectionContext, Label: "skip", Doc: "Go on without this server", Default: []string{"x"}},
	{ID: "mcp.connection.continue", Context: connectionContext, Label: "continue", Doc: "Continue with the connected servers", Default: []string{"enter"}},
}

// eventActions lists the key actions for the event subscriptions page
var eventActions = []keys.Action{
	{ID: "mcp.events.forget", Context: eventsContext, Label: "ask again", Doc: "Have the agent ask you again before it subscribes to this event", Default: []string{"a"}},
}

type screens struct{}

func Register(registry *app.Registry, views *toolsapp.Registry) {
	registry.Register(screens{})
	views.Register(&results{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := mcpv1connect.NewMcpServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	watcher := &connections{service: service, cards: map[string]*connection{}}
	return []tui.Screen{
		{
			ID:      Screen,
			Group:   tui.GroupAbilities,
			Order:   30,
			Title:   "MCP servers",
			Short:   "Add MCP servers and choose their tools",
			Slash:   []string{"mcp"},
			Usage:   "[@profile] [add|<server>]",
			Area:    mcpconfig.Key,
			Pages:   func(kit *tui.Kit, name string) []tui.Page { return serverPages(kit, service, name) },
			Actions: actions,
			Where: map[string]string{serversContext: "MCP servers page", toolsContext: "MCP server tools", signinContext: "MCP sign in",
				connectionContext: "MCP connection card"},
			Open: func(kit *tui.Kit, argument string) tea.Cmd {
				name, rest := profile.Split(argument)
				return (&servers{kit: kit, service: service, settings: settings, profile: name}).open(rest)
			},
		},
		{
			ID:      Screen + ".connections",
			Startup: true,
			// The connection cards show operations in the active window profile. When that profile changes, switched watches the new profile
			Follows: map[string]func(*tui.Kit, string) tea.Cmd{profileconfig.Active: watcher.switched},
			Open: func(kit *tui.Kit, _ string) tea.Cmd {
				watcher.kit = kit
				if watcher.stop == nil {
					watcher.watch()
				}
				return nil
			},
		},
		{
			ID:      eventsScreen,
			Group:   tui.GroupAbilities,
			Order:   35,
			Title:   "MCP events",
			Short:   "Manage MCP event subscriptions",
			Slash:   []string{"mcp-events"},
			Usage:   "[@profile]",
			Area:    mcpconfig.Key,
			Actions: eventActions,
			Where:   map[string]string{eventsContext: "MCP events page"},
			Open: func(kit *tui.Kit, argument string) tea.Cmd {
				name, _ := profile.Split(argument)
				return (&subscriptions{kit: kit, service: service, profile: name}).open()
			},
		},
		{
			ID:    Screen + ".connect",
			Group: tui.GroupAbilities,
			Order: 40,
			Title: "MCP connections",
			Short: "Show pending MCP connections",
			Slash: []string{"connections"},
			Ready: func(*tui.Kit) bool { return watcher.kit != nil },
			Open:  func(*tui.Kit, string) tea.Cmd { return watcher.reopen() },
		},
	}
}
