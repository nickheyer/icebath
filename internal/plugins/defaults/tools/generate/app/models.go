package app

import (
	"cmp"
	"strconv"
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"
	"go.yaml.in/yaml/v3"

	generatev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/generate/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/generate/v1/generatev1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

// Titles of the models of each service as last read, by the kind of model, the service and the model, so a row says a model by name; and
// the model each value held as YAML names, read once for each value, since a row says its model each time it is drawn
type titles struct {
	mu   sync.Mutex
	seen map[string]string
	read map[string]string
}

// Most values whose model is kept as read, past which they are all read again as they come
const readKept = 64

func newTitles() *titles {
	return &titles{seen: map[string]string{}, read: map[string]string{}}
}

// Model the value held as YAML names, empty for none, read once while it is kept
func (t *titles) model(value string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if model, ok := t.read[value]; ok {
		return model
	}
	if len(t.read) >= readKept {
		clear(t.read)
	}
	model := modelOf(value)
	t.read[value] = model
	return model
}

// Keeps the titles of the models a service listed
func (t *titles) keep(kind, service string, response *generatev1.ModelsResponse) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, m := range response.GetModels() {
		if m.GetTitle() != "" {
			t.seen[kind+"\x00"+service+"\x00"+m.GetId()] = m.GetTitle()
		}
	}
}

// Title of a model, empty while none was read
func (t *titles) of(kind, service, model string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.seen[kind+"\x00"+service+"\x00"+model]
}

// Mark of the choice that types a model in place of picking one
const typeOwn = "\x00"

// Picker of the model of a service of the kind, the service named after the kind in the setting's Picks: the models the service lists with
// what each is good at, its default tagged as such, and a row that types a model the list lacks. The model picked is the one kept
func modelPicker(service generatev1connect.GenerateServiceClient, k kind, names *titles) tui.Picker {
	return tui.Picker{
		Open: func(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
			return pickModel(kit, hub, service, k, names, ask)
		},
		Shown: func(ask tui.Ask) string {
			return names.of(k.models, ask.Of, names.model(ask.Values[ask.Key]))
		},
	}
}

// Model the asked setting holds, empty for none
func held(ask tui.Ask) string {
	return modelOf(ask.Values[ask.Key])
}

// Model a value held as YAML names, empty for none
func modelOf(value string) string {
	var model string
	if yaml.Unmarshal([]byte(value), &model) != nil {
		return ""
	}
	return strings.TrimSpace(model)
}

// pickModel lists the asked service's models for picking, reading them when the list opens
func pickModel(kit *tui.Kit, hub *cards.Hub, service generatev1connect.GenerateServiceClient, k kind, names *titles, ask tui.Ask) tea.Cmd {
	hub.Busy("Reading the models...")
	return tui.Async(func() func() tea.Cmd {
		response, err := service.Models(kit.Env.Ctx, &generatev1.ModelsRequest{Profile: ask.Profile, Kind: k.proto, Service: ask.Of})
		return func() tea.Cmd {
			hub.Quiet()
			if err == nil {
				names.keep(k.models, ask.Of, response)
			}
			keep := func(model string) tea.Cmd {
				return ask.Done(map[string]string{ask.Key: strconv.Quote(strings.TrimSpace(model))})
			}
			// The model in force is marked: the one held, otherwise the one the service runs when none is. Only a model held can be emptied
			current := cmp.Or(held(ask), response.GetDefault())
			if held(ask) == "" {
				ask.Empty = nil
			}
			var choices []tui.Choice
			for _, m := range response.GetModels() {
				var facts []string
				if m.GetId() == response.GetDefault() {
					facts = append(facts, "Default")
				}
				choices = append(choices, tui.Choice{ID: m.GetId(), Title: cmp.Or(m.GetTitle(), m.GetId()),
					Detail: strings.Join(filled(append(facts, m.GetStrengths(), m.GetSpeed(), m.GetPrice())...), " · ")})
			}
			// A failed read raises its reason as a toast, and the picker still offers a model typed by hand
			var failed tea.Cmd
			why := ""
			switch {
			case err != nil:
				failed = hub.Fail(tui.Reason(err))
			case len(choices) == 0:
				why = "The service has no models listed now"
			}
			choices = append(choices, tui.Choice{ID: typeOwn, Title: "Other model", Detail: why})
			return tea.Batch(failed, kit.PickAsked(hub, ask, ask.Title, ask.Intro, "choose", choices, current, func(choice tui.Choice) tea.Cmd {
				if choice.ID != typeOwn {
					return keep(choice.ID)
				}
				field := cards.Field{Label: "Model", Value: held(ask), Select: true, Help: "The service's name for the model."}
				return kit.Ask(hub, ask.Title, field, "Save", keep)
			}))
		}
	})
}

// Texts that are not empty
func filled(texts ...string) []string {
	var out []string
	for _, text := range texts {
		if text = strings.TrimSpace(text); text != "" {
			out = append(out, text)
		}
	}
	return out
}
