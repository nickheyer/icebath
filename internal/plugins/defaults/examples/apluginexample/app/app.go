package app

import (
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	apluginexamplev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/apluginexample/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/apluginexample/v1/apluginexamplev1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

type screens struct{}

func Register(registry *app.Registry) {
	registry.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := apluginexamplev1connect.NewExampleServiceClient(conn)
	return []tui.Screen{{
		ID:    "apluginexample",
		Title: "Example plugin",
		Short: "Show the example plugin's greeting",
		Slash: []string{"apluginexample"},
		Open: func(kit *tui.Kit, _ string) tea.Cmd {
			// The greeting, or why it did not come, and when it was asked for, the spinner beside the question turning until it is answered
			var text string
			var failure error
			asked, answered := time.Now(), false
			page := cards.NewPage(kit.Env, cards.PageSpec{
				Title: lang.T("Example plugin"),
				Key:   "apluginexample",
				Lines: func(w int) []string {
					t := kit.Env.Theme
					switch {
					case !answered:
						return []string{cards.Spinning(lang.T("Asking the example plugin for its greeting..."), asked, t)}
					case failure != nil:
						said := lang.T("The example plugin did not answer. %s", lang.Error(failure))
						return strings.Split(render.Wrap(render.Bad(said, t), max(w, 1)), "\n")
					}
					return strings.Split(render.Wrap(text, max(w, 1)), "\n")
				},
				Frame: func() (int, bool) {
					if answered {
						return -1, false
					}
					return cards.SpinFrame(asked), true
				},
			})
			return tea.Batch(kit.WM.OpenHere(page), tui.Async(func() func() tea.Cmd {
				response, err := service.Greet(kit.Env.Ctx, &apluginexamplev1.GreetRequest{})
				return func() tea.Cmd {
					text, failure, answered = response.GetGreeting(), err, true
					return nil
				}
			}))
		},
	}}
}
