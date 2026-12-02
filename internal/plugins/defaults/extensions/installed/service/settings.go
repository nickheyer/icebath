package service

import (
	"cmp"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Sections of what the voices and recognizers of a profile's extensions speak and hear with, under the settings of each extension that has
// any to pick: a section of each voice holding the voice and the model a person picked, and of each recognizer holding its model and
// language. They are made while settings are read, so only the extensions running already are asked
type settings struct {
	host *extensions.Extensions
}

func (s settings) Sections(values *config.Config) []config.Section {
	var out []config.Section
	for _, guest := range s.host.Running(values.Profile()) {
		out = append(out, voiceSections(guest)...)
		out = append(out, recognizerSections(guest)...)
	}
	return out
}

// Sections of what the voices of the guest's extension speak with, none when it has none to pick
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
				Zero: "Its default"})
		}
		if models := spec.GetModels(); len(models) > 0 {
			section.Settings = append(section.Settings, config.Setting{Key: key + "." + pickedModel, Title: "Model",
				About: "The model " + title + " speaks with.", Default: "", Zero: "Its default", Options: modelOptions(models)})
		}
		voices = append(voices, section)
	}
	if len(voices) == 0 {
		return nil
	}
	return append([]config.Section{{Key: voicesSection(e.Name), Parent: extensionsconfig.Section(e.Name), Title: "Voices",
		About: "What the voices of " + e.Title() + " speak with", Into: extensionsconfig.Key}}, voices...)
}

// Sections of what the recognizers of the guest's extension hear with, none when it has none to pick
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
				About: "The model " + r.title + " hears with.", Default: "", Zero: "Its default", Options: modelOptions(models)})
		}
		if len(languages) > 0 {
			options := []config.Option{{Value: "", Title: "Same as Speech to text", About: "The language set for every recognizer"}}
			for _, language := range languages {
				options = append(options, config.Option{Value: language, Title: language})
			}
			section.Settings = append(section.Settings, config.Setting{Key: key + "." + pickedLanguage, Title: "Language",
				About: "The language " + r.title + " hears.", Default: "", Zero: "Same as Speech to text",
				Options: func() []config.Option { return options }})
		}
		recognizers = append(recognizers, section)
	}
	if len(recognizers) == 0 {
		return nil
	}
	return append([]config.Section{{Key: recognizersSection(e.Name), Parent: extensionsconfig.Section(e.Name), Title: "Recognizers",
		About: "What the recognizers of " + e.Title() + " hear with", Into: extensionsconfig.Key}}, recognizers...)
}

// Models of a voice or recognizer as the options of its setting, its own default first
func modelOptions(models []*protocolv1.SpeechModel) func() []config.Option {
	options := []config.Option{{Value: "", Title: "Its default", About: "The model it picks itself"}}
	for _, pick := range modelPicks(models) {
		options = append(options, config.Option{Value: pick.Value, Title: pick.Title, About: pick.About})
	}
	return func() []config.Option { return options }
}
