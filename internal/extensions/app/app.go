// The extensions screens of the terminal app: the page of the installed extensions with each one's own page, installing one from the
// catalog or an address after a review of what it may do, and the widgets and styles the extensions bring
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

// Screen of the extensions
const Screen = "extensions"

// Keymap context of the extensions pages
const extensionsContext = "extensions"

var actions = []keys.Action{
	{ID: "extensions.toggle", Context: extensionsContext, Label: "turn on/off", Doc: "Turn the highlighted extension on or off", Default: []string{"t"}},
	{ID: "extensions.update", Context: extensionsContext, Label: "update", Doc: "Update the highlighted extension, or check every one for updates",
		Default: []string{"u"}},
	{ID: "extensions.verify", Context: extensionsContext, Label: "verify", Doc: "Check the extension's files against those it was installed with",
		Default: []string{"v"}},
	{ID: "extensions.restart", Context: extensionsContext, Label: "restart", Doc: "Start the extension's code again", Default: []string{"r"}},
}

// The screens of the extensions, and the widgets the window in view shows around its transcript: one shelf of widgets and styles for each
// connection, which both sides of that connection share
type screens struct {
	mu      sync.Mutex
	shelves map[*connect.Client]*widgets
}

func Register(host *app.App, views *toolsapp.Views) {
	s := &screens{shelves: map[*connect.Client]*widgets{}}
	host.Register(s)
	views.Register(s)
}

// Shelf of the widgets and styles read through the connection, made the first time either side asks for it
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

// Pages of the installed extensions of the profile as a search of Settings finds them, each holding the settings of its extension
func pages(kit *tui.Kit, service extensionsv1connect.ExtensionServiceClient, name string) []tui.Page {
	response, err := service.List(kit.Env.Ctx, &extensionsv1.ListRequest{Profile: name})
	if err != nil {
		return nil
	}
	var out []tui.Page
	for _, e := range response.GetExtensions() {
		out = append(out, tui.Page{Title: e.GetTitle(), About: strs.Opening(e.GetDescription()),
			Words: strings.Join(append([]string{e.GetName()}, e.GetTags()...), " "), Argument: e.GetName(),
			Keys: []string{extensionsconfig.Section(e.GetName()) + "."}})
	}
	return out
}
