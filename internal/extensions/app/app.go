// Package app draws the extensions screens in the terminal app: the installed extensions page with a page for each extension, the install
// flow that adds an extension from the catalog or an address after the user reviews its permissions, and the widgets and styles that
// extensions add.
package app

import (
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/doctor/v1/doctorv1connect"
	extensionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1/extensionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
)

// Screen is the ID for the extensions screen
const Screen = "extensions"

// extensionsContext is the keymap context for the extensions pages
const extensionsContext = "extensions"

var actions = []keys.Action{
	{ID: "extensions.toggle", Context: extensionsContext, Label: "toggle", Doc: "Turn the highlighted extension on or off", Default: []string{"t"}},
	{ID: "extensions.update", Context: extensionsContext, Label: "update", Doc: "Update the highlighted extension, or check all extensions for updates",
		Default: []string{"u"}},
	{ID: "extensions.verify", Context: extensionsContext, Label: "verify", Doc: "Check the extension's files against the installed version",
		Default: []string{"v"}},
	{ID: "extensions.restart", Context: extensionsContext, Label: "restart", Doc: "Start the extension's code again", Default: []string{"r"}},
}

// screens registers the extensions screens and the ambient widgets around the transcript in the visible window. It keeps one widget shelf
// for each connection. The screens and the ambient view for a connection share that shelf.
type screens struct {
	mu      sync.Mutex
	shelves map[*connect.Client]*widgets
}

func Register(host *app.App, views *toolsapp.Views) {
	s := &screens{shelves: map[*connect.Client]*widgets{}}
	host.Register(s)
	views.Register(s)
}

// shelf returns the widget shelf for the connection, and creates the shelf on the first call for that connection
func (s *screens) shelf(conn *connect.Client) *widgets {
	s.mu.Lock()
	defer s.mu.Unlock()
	if shelf, ok := s.shelves[conn]; ok {
		return shelf
	}
	shelf := newWidgets(extensionsv1connect.NewExtensionServiceClient(conn))
	s.shelves[conn] = shelf
	return shelf
}

func (*screens) Views() []toolsapp.View { return nil }

func (s *screens) Ambient(conn *connect.Client) toolsapp.Ambient { return s.shelf(conn) }

func (s *screens) Screens(conn *connect.Client) []tui.Screen {
	shelf := s.shelf(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	checks := doctorv1connect.NewDoctorServiceClient(conn)
	return []tui.Screen{
		{
			ID:      Screen,
			Group:   tui.GroupAbilities,
			Order:   35,
			Title:   "Extensions",
			Short:   "Find, install and manage extensions",
			Slash:   []string{"extensions"},
			Aliases: []string{"extension", "plugins"},
			Usage:   "[@profile] [install <source>|updates|packs|pack <source>|validate <path>|doctor|projects|<extension>]",
			Area:    extensionsconfig.Key,
			Actions: actions,
			Where:   map[string]string{extensionsContext: "Extensions pages"},
			Pages:   func(kit *tui.Kit, name string) []tui.Page { return pages(kit, shelf.service, name) },
			Open: func(kit *tui.Kit, argument string) tea.Cmd {
				name, rest := profile.Split(argument)
				return (&extensions{kit: kit, service: shelf.service, settings: settings, doctor: checks, profile: name, shelf: shelf}).open(rest)
			},
		},
		shelf.screen(),
	}
}

// pages returns the profile's installed extensions as pages a Settings search finds, each with its extension's settings.
func pages(kit *tui.Kit, service extensionsv1connect.ExtensionServiceClient, name string) []tui.Page {
	response, err := service.List(kit.Env.Ctx, &extensionsv1.ListRequest{Profile: name})
	if err != nil {
		return nil
	}
	var out []tui.Page
	for _, e := range response.GetExtensions() {
		out = append(out, tui.Page{Title: e.GetTitle(), About: strs.Line(e.GetDescription()),
			Words: strings.Join(append([]string{e.GetName()}, e.GetTags()...), " "), Argument: e.GetName(),
			Keys: []string{extensionsconfig.Section(e.GetName()) + "."}})
	}
	return out
}
