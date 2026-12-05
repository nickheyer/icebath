package app

import (
	"maps"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"

	terminalv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// How long the terminal waits before it listens again for the sudo passwords asked, once the server ended the listening
const relisten = 3 * time.Second

// Listens for the sudo passwords the work of the terminal's profile asks of whoever sits at this terminal, from the start of the app to its
// end: each ask shows a form of one masked field over whatever is in front, which goes away once another terminal answered the ask or it was
// given up. A listening the server ended, such as one a restart of it cut, is taken up again a moment later, naming the asks heard and
// still open, so the prompt of one that ended meanwhile goes away too
func listenSudo(kit *tui.Kit, service terminalv1connect.SudoServiceClient) tea.Cmd {
	// The prompts shown, by the id of their ask, touched on the UI loop alone
	shown := map[string]*cards.Hub{}
	return func() tea.Msg {
		ctx := kit.Env.Ctx
		go func() {
			// The asks heard and still open, touched by this listening alone
			heard := map[string]bool{}
			for ctx.Err() == nil {
				if stream, err := service.Asks(ctx, &terminalv1.SudoAsksRequest{Shown: slices.Collect(maps.Keys(heard))}); err == nil {
					for {
						event, err := stream.Receive()
						if err != nil {
							break
						}
						if ask := event.GetAsk(); ask != nil {
							heard[ask.GetId()] = true
							kit.Apply(func() tea.Cmd { return promptSudo(kit, service, shown, ask) })
						} else if id := event.GetSettled(); id != "" {
							delete(heard, id)
							kit.Apply(func() tea.Cmd {
								hub, open := shown[id]
								delete(shown, id)
								if !open {
									return nil
								}
								return kit.WM.DismissCard(hub)
							})
						}
					}
					stream.Close()
				}
				select {
				case <-ctx.Done():
				case <-time.After(relisten):
				}
			}
		}()
		return nil
	}
}

// promptSudo shows the sudo password form over the current view, once per ask, and answers the ask with the typed password. Leaving the
// form declines the ask.
func promptSudo(kit *tui.Kit, service terminalv1connect.SudoServiceClient, shown map[string]*cards.Hub, ask *terminalv1.SudoAsk) tea.Cmd {
	id := ask.GetId()
	if _, open := shown[id]; open {
		return nil
	}
	// The terminal that holds the session answers what its work asks
	if kit.HeldElsewhere(ask.GetSession()) {
		return nil
	}
	answer := func(password string) tea.Cmd {
		delete(shown, id)
		return tui.Async(func() func() tea.Cmd {
			response, err := service.Answer(kit.Env.Ctx, &terminalv1.AnswerSudoRequest{Id: id, Password: password})
			return func() tea.Cmd {
				switch {
				case err != nil:
					return kit.WM.Toast("The sudo password did not reach icebath. "+strs.Full(tui.Reason(err)), wm.Error, wm.DefaultToastTTL)
				case response.GetGone() && password != "":
					return kit.WM.Toast("The sudo password came too late: another terminal answered, or icebath stopped waiting.", wm.Warn,
						wm.DefaultToastTTL)
				}
				return nil
			}
		})
	}
	intro := []string{"icebath needs your sudo password to run this command as root:", ask.GetCommand()}
	// A toast reports a password that sudo turned down, so the form reads the same every time it asks
	var refused tea.Cmd
	if ask.GetAgain() {
		refused = wm.Notify("Sudo turned down the password. Type it again.", wm.Warn)
	}
	var hub *cards.Hub
	form := cards.NewForm(kit.Env, cards.FormSpec{
		Title: "Sudo password",
		Intro: intro,
		Fields: []cards.Field{{ID: "password", Label: "Password", Kind: cards.FieldSecret, Required: true,
			Help: "The password you type for sudo on this computer. It is kept in memory until icebath stops, never on disk."}},
		Submit: "Run",
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			return tea.Batch(kit.WM.DismissCard(hub), answer(values["password"]))
		},
		Cancel: func(*cards.Form) tea.Cmd {
			return tea.Batch(kit.WM.DismissCard(hub), answer(""))
		},
	})
	hub = kit.Hub("sudo:"+id, form)
	// The work asked for it, not a key: it stays up through a click elsewhere until answered, and keys typed for the window under it as it
	// appears never reach its field
	hub.Prompted()
	shown[id] = hub
	return tea.Batch(refused, kit.WM.ShowOverlay(hub))
}
