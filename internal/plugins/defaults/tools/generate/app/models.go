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

// titles caches model display titles per service and parsed YAML model IDs across redraws.
type titles struct {
	mu   sync.Mutex
	seen map[string]string
	read map[string]string
}

// Maximum cached YAML-to-model-ID entries before clearing.
const readKept = 64

func newTitles() *titles {
	return &titles{seen: map[string]string{}, read: map[string]string{}}
}

// model parses and caches the model ID from a YAML setting value.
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

// keep caches display titles from a ModelsResponse.
func (t *titles) keep(kind, service string, response *generatev1.ModelsResponse) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, m := range response.GetModels() {
		if m.GetTitle() != "" {
			t.seen[kind+"\x00"+service+"\x00"+m.GetId()] = m.GetTitle()
		}
	}
}

// of returns the cached display title for a model, or "" if unknown.
func (t *titles) of(kind, service, model string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.seen[kind+"\x00"+service+"\x00"+model]
}

// Sentinel choice ID for entering a custom model name manually.
const typeOwn = "\x00"

// modelPicker returns a tui.Picker that lists available models for the configured service.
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

// held returns the parsed model ID from ask's current value.
func held(ask tui.Ask) string {
	return modelOf(ask.Values[ask.Key])
}

// modelOf unmarshals a YAML string model ID, returning "" if invalid or blank.
func modelOf(value string) string {
	var model string
	if yaml.Unmarshal([]byte(value), &model) != nil {
		return ""
	}
	return strings.TrimSpace(model)
}

// pickModel fetches models for the target service and opens the selection picker.
func pickModel(kit *tui.Kit, hub *cards.Hub, service generatev1connect.GenerateServiceClient, k kind, names *titles, ask tui.Ask) tea.Cmd {
	hub.Busy("Loading models...")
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
			// Highlight the saved model or service default; only explicit overrides can be cleared.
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
			// Show fetch errors via toast while still allowing manual model entry.
			var failed tea.Cmd
			why := ""
			switch {
			case err != nil:
				failed = hub.Fail(lang.Reason(err))
			case len(choices) == 0:
				why = "No models listed by this service"
			}
			choices = append(choices, tui.Choice{ID: typeOwn, Title: "Other model", Detail: why})
			return tea.Batch(failed, kit.PickAsked(hub, ask, ask.Title, ask.Intro, "choose", choices, current, func(choice tui.Choice) tea.Cmd {
				if choice.ID != typeOwn {
					return keep(choice.ID)
				}
				field := cards.Field{Label: "Model", Value: held(ask), Select: true, Help: "Model ID recognized by the service."}
				return kit.Ask(hub, ask.Title, field, "Save", keep)
			}))
		}
	})
}

// made summarizes supported input modalities, or "" if unspecified.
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

// lengths formats a video model's supported duration range in seconds.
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

// filled returns all non-blank trimmed strings.
func filled(texts ...string) []string {
	var out []string
	for _, text := range texts {
		if text = strings.TrimSpace(text); text != "" {
			out = append(out, text)
		}
	}
	return out
}
