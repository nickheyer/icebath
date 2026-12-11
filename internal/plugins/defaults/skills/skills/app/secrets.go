package app

import (
	"maps"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"

	skillsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1/skillsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// relistenSecrets is the delay before reconnecting to the skill secret prompt stream after it ends.
const relistenSecrets = 3 * time.Second

// listenSecrets subscribes to skill secret prompts for the active profile and shows a masked form for each one, so a skill loaded
// outside an interactive session can still ask for the credentials it needs.
func listenSecrets(kit *tui.Kit, service skillsv1connect.SkillsServiceClient) tea.Cmd {
	// shown maps prompt IDs to open form hubs on the UI goroutine.
	shown := map[string]*cards.Hub{}
	return func() tea.Msg {
		ctx := kit.Env.Ctx
		go func() {
			// heard tracks open prompt IDs on the stream reader goroutine.
			heard := map[string]bool{}
			for ctx.Err() == nil {
				request := &skillsv1.SecretsRequest{Scope: &skillsv1.Scope{}, Shown: slices.Collect(maps.Keys(heard))}
				if stream, err := service.Secrets(ctx, request); err == nil {
					for {
						event, err := stream.Receive()
						if err != nil {
							break
						}
						if ask := event.GetAsk(); ask != nil {
							heard[ask.GetId()] = true
							kit.Apply(func() tea.Cmd { return promptSecret(kit, service, shown, ask) })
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
				case <-time.After(relistenSecrets):
				}
			}
		}()
		return nil
	}
}

// promptSecret shows a masked form for ask and sends the entered value, or an empty value when cancelled, as its answer.
func promptSecret(kit *tui.Kit, service skillsv1connect.SkillsServiceClient, shown map[string]*cards.Hub, ask *skillsv1.SecretAsk) tea.Cmd {
	id := ask.GetId()
	if _, open := shown[id]; open {
		return nil
	}
	// Another terminal holding the session answers its prompts.
	if session := ask.GetSession(); session != "" && kit.HeldElsewhere(session) {
		return nil
	}
	scope := &skillsv1.Scope{Profile: ask.GetProfile()}
	answer := func(value string) tea.Cmd {
		delete(shown, id)
		return tui.Async(func() func() tea.Cmd {
			response, err := service.AnswerSecret(kit.Env.Ctx, &skillsv1.AnswerSecretRequest{Scope: scope, Id: id, Value: value})
			return func() tea.Cmd {
				switch {
				case err != nil:
					return kit.WM.Toast("Failed to send the skill secret to icebath. "+strs.Full(lang.Reason(err)), wm.Error, wm.DefaultToastTTL)
				case response.GetGone() && value != "":
					return kit.WM.Toast("The skill secret prompt expired or was answered elsewhere.", wm.Warn, wm.DefaultToastTTL)
				}
				return nil
			}
		})
	}
	clean := func(text string) string { return term.StripToolMetadata(term.SanitizeDisplay(text)) }
	skill, variable := clean(ask.GetSkill()), clean(ask.GetVariable())
	intro := []string{"The " + skill + " skill needs " + variable + "."}
	if prompt := clean(ask.GetPrompt()); prompt != "" {
		intro = append(intro, strs.Sentence(prompt))
	}
	if needed := clean(ask.GetRequiredFor()); needed != "" {
		intro = append(intro, "It is needed for "+strs.Sentence(needed))
	}
	help := "Saved in this profile's skill secrets and never shown to the model. Leave it empty to skip."
	if more := clean(ask.GetHelp()); more != "" {
		help = strs.Sentence(more) + " " + help
	}
	var hub *cards.Hub
	form := cards.NewForm(kit.Env, cards.FormSpec{
		Title:  "Skill secret",
		Intro:  intro,
		Fields: []cards.Field{{ID: "value", Label: variable, Kind: cards.FieldSecret, Help: help}},
		Submit: "Save",
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			return tea.Batch(kit.WM.DismissCard(hub), answer(values["value"]))
		},
		Cancel: func(*cards.Form) tea.Cmd {
			return tea.Batch(kit.WM.DismissCard(hub), answer(""))
		},
	})
	hub = kit.Hub("skill-secret:"+id, form)
	// Keep the prompt open across focus changes and discard buffered keystrokes while it appears.
	hub.Prompted()
	shown[id] = hub
	return kit.WM.ShowOverlay(hub)
}
