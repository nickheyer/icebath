package app

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"
	"go.yaml.in/yaml/v3"

	generatev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/generate/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/generate/v1/generatev1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
)

// Model titles for each service as last read, keyed by model kind, service and model, so a row can show a model by name. It also caches
// the model name parsed from each YAML value, read once per value, since a row shows its model each time it is drawn
type titles struct {
	mu   sync.Mutex
	seen map[string]string
	read map[string]string
}

// The most values with a cached model, after which the cache is cleared and each value is parsed again when it comes
const readKept = 64

func newTitles() *titles {
	return &titles{seen: map[string]string{}, read: map[string]string{}}
}

// The model name in a YAML value, or empty when there is no model, parsed once while the cache keeps it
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

// The ID for the choice that types a model in place of picking one
const typeOwn = "\x00"

// The model picker for a kind, for the service named after the kind in the setting's Picks. It lists the models that service offers with
// each model's strengths, tags the default, and adds a row that types a model the list lacks. The picked model is kept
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

// The model name in the asked setting value, or empty when there is no model
func held(ask tui.Ask) string {
	return modelOf(ask.Values[ask.Key])
}

// The model name in a YAML value, or empty when the value does not parse as a string or is blank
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
			// The current model is marked: the saved model, otherwise the service's default. Only a saved model can be cleared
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
				facts = append(facts, made(k, m.GetModalities()), lengths(m.GetMinDuration(), m.GetMaxDuration()), m.GetStrengths(), m.GetSpeed(),
					m.GetPrice())
				choices = append(choices, tui.Choice{ID: m.GetId(), Title: cmp.Or(m.GetTitle(), m.GetId()), Detail: strings.Join(filled(facts...), " · ")})
			}
			// A failed read raises its reason as a toast, and the picker still offers a model typed by hand
			var failed tea.Cmd
			why := ""
			switch {
			case err != nil:
				failed = hub.Fail(lang.Reason(err))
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

// made describes a model's input types from the service's listing. It is empty when the listing does not state them.
func made(k kind, modalities []string) string {
	text, image := slices.Contains(modalities, "text"), slices.Contains(modalities, "image")
	switch {
	case k.proto == generatev1.Kind_KIND_VIDEO && text && image:
		return "From text or an image"
	case k.proto == generatev1.Kind_KIND_VIDEO && image:
		return "From an image"
	case k.proto == generatev1.Kind_KIND_VIDEO && text:
		return "From text"
	case text && image:
		return "Draws and edits"
	case image:
		return "Edits images"
	}
	return ""
}

// lengths words the lengths a video model makes, in seconds. Empty when they are not known.
func lengths(least, most int32) string {
	switch {
	case most <= 0:
		return ""
	case least <= 0:
		return "Up to " + strconv.Itoa(int(most)) + " seconds"
	case least == most:
		return strconv.Itoa(int(most)) + " seconds"
	}
	return strconv.Itoa(int(least)) + " to " + strconv.Itoa(int(most)) + " seconds"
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
