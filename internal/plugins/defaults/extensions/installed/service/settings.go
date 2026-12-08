package service

import (
	"cmp"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// settings provides the pick sections for a profile's extension voices and recognizers, under each extension's settings when it has
// something to pick: a section for each voice with the user's voice and model picks, and for each recognizer with its model and language
// picks. They are created while settings are read, so only the running extensions are asked.
type settings struct {
	host *extensions.Extensions
}

func (settings) Prefixes() []string {
	return []string{extensionsconfig.Key}
}

func (s settings) Sections(values *config.Config) []config.Section {
	var out []config.Section
	for _, guest := range s.host.Running(values.Profile()) {
		out = append(out, voiceSections(guest)...)
		out = append(out, recognizerSections(guest)...)
	}
	return out
}

// voiceSections returns the pick sections for the guest extension's voices. It returns nil when the voices do not have any picks.
func voiceSections(guest *extensions.Guest) []config.Section {
	e := guest.Extension()
	var voices []config.Section
	for _, item := range extensions.Specs[protocolv1.Voice](guest) {
		spec, name := item.Spec, serviceName(item.Spec.GetName(), item.Key)
		if !config.Named(name) || !spec.GetLists() && len(spec.GetModels()) == 0 {
			continue
		}
		title := cmp.Or(strings.TrimSpace(spec.GetTitle()), name)
		key := voicesSection(e.Name) + "." + name
		section := config.Section{Key: key, Parent: voicesSection(e.Name), Title: title, About: "What " + title + " speaks with",
			Order: (len(voices) + 1) * 10, Into: extensionsconfig.Key}
		if spec.GetLists() {
			section.Settings = append(section.Settings, config.Setting{Key: key + "." + pickedVoice, Title: "Voice",
				About: "The voice " + title + " speaks with.", Help: "Its page in Voice lists the voices it has.", Default: "",
				Empty: true})
		}
		if models := spec.GetModels(); len(models) > 0 {
			section.Settings = append(section.Settings, config.Setting{Key: key + "." + pickedModel, Title: "Model",
				About: "The model " + title + " speaks with.", Default: "", Empty: true, Options: modelOptions(models)})
		}
		voices = append(voices, section)
	}
	if len(voices) == 0 {
		return nil
	}
	return append([]config.Section{{Key: voicesSection(e.Name), Parent: extensionsconfig.Section(e.Name), Title: "Voices",
		About: "Voice and model choices for " + e.Title() + " voices", Into: extensionsconfig.Key}}, voices...)
}

// recognizerSections returns the pick sections for the guest extension's recognizers. It returns nil when the recognizers do not have any
// picks.
func recognizerSections(guest *extensions.Guest) []config.Section {
	e := guest.Extension()
	var recognizers []config.Section
	for _, item := range extensions.Specs[protocolv1.Recognizer](guest) {
		spec, name := item.Spec, serviceName(item.Spec.GetName(), item.Key)
		r := recognizer{guest: guest, key: item.Key, spec: spec, name: name, title: cmp.Or(strings.TrimSpace(spec.GetTitle()), name)}
		languages := r.languages()
		if !config.Named(name) || len(languages) == 0 && len(spec.GetModels()) == 0 {
			continue
		}
		key := recognizersSection(e.Name) + "." + name
		section := config.Section{Key: key, Parent: recognizersSection(e.Name), Title: r.title, About: "What " + r.title + " hears with",
			Order: (len(recognizers) + 1) * 10, Into: extensionsconfig.Key}
		if models := spec.GetModels(); len(models) > 0 {
			section.Settings = append(section.Settings, config.Setting{Key: key + "." + pickedModel, Title: "Model",
				About: "The model " + r.title + " hears with.", Default: "", Empty: true, Options: modelOptions(models)})
		}
		if len(languages) > 0 {
			var options []config.Option
			for _, language := range languages {
				options = append(options, config.Option{Value: language, Title: language})
			}
			section.Settings = append(section.Settings, config.Setting{Key: key + "." + pickedLanguage, Title: "Language",
				About: "The language " + r.title + " hears.", Default: "", Follows: speechconfig.Language, Empty: true,
				Options: func() []config.Option { return options }})
		}
		recognizers = append(recognizers, section)
	}
	if len(recognizers) == 0 {
		return nil
	}
	return append([]config.Section{{Key: recognizersSection(e.Name), Parent: extensionsconfig.Section(e.Name), Title: "Recognizers",
		About: "Model and language choices for " + e.Title() + " recognizers", Into: extensionsconfig.Key}}, recognizers...)
}

// modelOptions returns the models a voice or recognizer offers as options.
// An empty setting leaves the model to the extension, so no option stands for it.
func modelOptions(models []*protocolv1.SpeechModel) func() []config.Option {
	var options []config.Option
	for _, pick := range modelPicks(models) {
		options = append(options, config.Option{Value: pick.Value, Title: pick.Title, About: pick.About})
	}
	return func() []config.Option { return options }
}
