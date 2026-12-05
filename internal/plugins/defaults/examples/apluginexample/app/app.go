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
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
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
			// The page shows a spinner beside the question until the greeting arrives. A failed greeting raises its reason as a toast, and the
			// page shows the kit's static failed text.
			var text string
			var failure error
			asked, answered := time.Now(), false
			page := cards.NewPage(kit.Env, cards.PageSpec{
				Title: lang.T("Example plugin"),
				Key:   "apluginexample",
				Lines: func(int) []string {
					t := kit.Env.Theme
					switch {
					case !answered:
						return []string{cards.Spinning(lang.T("Asking the example plugin for its greeting..."), asked, t)}
					case failure != nil:
						return []string{render.Dim(tui.Waiting(true, failure, ""), t)}
					}
					return strings.Split(text, "\n")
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
					if err != nil {
						return kit.WM.Toast(lang.T("The example plugin did not answer. %s", lang.Error(err)), wm.Warn, wm.DefaultToastTTL)
					}
					return nil
				}
			}))
		},
	}}
}
