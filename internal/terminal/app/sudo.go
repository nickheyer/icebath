package app

import (
	"maps"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"

	terminalv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// relisten is the delay before reconnecting to the sudo prompt stream after disconnect.
const relisten = 3 * time.Second

// listenSudo subscribes to sudo password prompts for the active profile and displays an overlay form for each prompt.
func listenSudo(kit *tui.Kit, service terminalv1connect.SudoServiceClient) tea.Cmd {
	// shown maps prompt IDs to open form hubs on the UI goroutine.
	shown := map[string]*cards.Hub{}
	return func() tea.Msg {
		ctx := kit.Env.Ctx
		go func() {
			// heard tracks open prompt IDs on the stream reader goroutine.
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

// promptSudo displays an overlay password prompt for ask, dismissing on submit or cancel.
func promptSudo(kit *tui.Kit, service terminalv1connect.SudoServiceClient, shown map[string]*cards.Hub, ask *terminalv1.SudoAsk) tea.Cmd {
	id := ask.GetId()
	if _, open := shown[id]; open {
		return nil
	}
	// Skip prompts owned by another terminal holding the session.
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
					return kit.WM.Toast("Failed to send sudo password to icebath. "+strs.Full(lang.Reason(err)), wm.Error, wm.DefaultToastTTL)
				case response.GetGone() && password != "":
					return kit.WM.Toast("Sudo prompt expired or was answered in another terminal.", wm.Warn,
						wm.DefaultToastTTL)
				}
				return nil
			}
		})
	}
	// Sanitize command text to strip terminal escapes and bidirectional controls that could obscure it.
	intro := []string{"icebath requires your sudo password to run this command as root:",
		term.StripToolMetadata(term.SanitizeDisplay(ask.GetCommand()))}
	// Notify via toast when re-prompting after an incorrect password.
	var refused tea.Cmd
	if ask.GetAgain() {
		refused = wm.Notify("Sudo rejected the password. Try again.", wm.Warn)
	}
	var hub *cards.Hub
	form := cards.NewForm(kit.Env, cards.FormSpec{
		Title: "Sudo password",
		Intro: intro,
		Fields: []cards.Field{{ID: "password", Label: "Password", Kind: cards.FieldSecret, Required: true,
			Help: "Your sudo password on this host. Kept in memory until icebath exits, never written to disk."}},
		Submit: "Run",
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			return tea.Batch(kit.WM.DismissCard(hub), answer(values["password"]))
		},
		Cancel: func(*cards.Form) tea.Cmd {
			return tea.Batch(kit.WM.DismissCard(hub), answer(""))
		},
	})
	hub = kit.Hub("sudo:"+id, form)
	// Keep the prompt open across focus changes and discard buffered keystrokes while it appears.
	hub.Prompted()
	shown[id] = hub
	return tea.Batch(refused, kit.WM.ShowOverlay(hub))
}
