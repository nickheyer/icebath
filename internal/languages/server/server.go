package server

import (
	"context"
	"sync"

	"connectrpc.com/connect/v2"
	"golang.org/x/text/feature/plural"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/languages"
	"github.com/lotekrelay/icebath/v2/internal/server"
	languagesv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/languages/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/languages/v1/languagesv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// Bounds of one carry: the languages it holds catalogs of, and the bytes of its keys and translations together.
const (
	carriedMost = 256
	carryMost   = 16 << 20
)

// service serves LanguageService and remembers the client name each window carried catalogs under, so it drops the catalogs of a client
// once no window that carried them is left.
type service struct {
	config    *config.Config
	languages *languages.Languages
	windows   *server.Windows
	mu        sync.Mutex
	// carriers maps each window that carried catalogs to the client name it carried them under
	carriers map[string]string
}

// Register serves LanguageService on host.
func Register(host *server.Server, cfg *config.Config, l *languages.Languages) {
	host.Register(serve(host, cfg, l))
}

// serve returns the language service of host, which drops the catalogs a client carried once no window that carried them is left.
func serve(host *server.Server, cfg *config.Config, l *languages.Languages) *service {
	s := &service{config: cfg, languages: l, windows: host.Windows, carriers: map[string]string{}}
	host.Windows.OnGone(s.gone)
	return s
}

func (s *service) Mount(services *connect.Server) {
	languagesv1connect.RegisterLanguageServiceHandler(services, s)
}

// view returns what the calling window sees of the languages: the catalogs its client carried and never those of another client, or
// those of every client for a window that declared no client name.
func (s *service) view(ctx context.Context) languages.View {
	label, _ := s.windows.Label(server.WindowID(ctx))
	return s.languages.Of(label.Name)
}

// List returns all available languages for the profile with translation coverage.
func (s *service) List(ctx context.Context, request *languagesv1.ListRequest) (*languagesv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	view := s.view(ctx)
	reference := view.Reference(cfg)
	response := &languagesv1.ListResponse{Chosen: view.Chosen(cfg), Speaking: lang.Of(ctx).ID()}
	for _, id := range view.Ids(cfg) {
		response.Languages = append(response.Languages, described(ctx, cfg, view, id, reference))
	}
	return response, nil
}

// described builds the protobuf Language summary using the caller's locale for source labels.
func described(ctx context.Context, cfg *config.Config, view languages.View, id string, reference map[string]bool) *languagesv1.Language {
	known := view.Language(cfg, id).Known()
	out := &languagesv1.Language{Id: id, Endonym: known.Endonym, English: known.English, Rtl: known.RTL,
		Said: int32(view.Said(cfg, id, reference)), Texts: int32(len(reference))}
	for _, source := range view.Sources(cfg, id) {
		out.Sources = append(out.Sources, lang.Of(ctx).Say(source))
	}
	return out
}

// Catalog returns all merged translation entries for a profile language.
func (s *service) Catalog(ctx context.Context, request *languagesv1.CatalogRequest) (*languagesv1.CatalogResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	view := s.view(ctx)
	id, ok := view.Resolve(cfg, request.GetLanguage())
	if !ok {
		return nil, server.Refuse(connect.CodeNotFound, lang.Errorf("%s is not a language in this profile.", request.GetLanguage()))
	}
	response := &languagesv1.CatalogResponse{Language: described(ctx, cfg, view, id, view.Reference(cfg))}
	for key, entry := range view.Entries(cfg, id) {
		message := &languagesv1.Entry{Key: key, Text: entry.Text}
		if entry.Plural() {
			message.Forms = map[string]string{}
			for form, words := range entry.Forms {
				message.Forms[lang.FormName(form)] = words
			}
		}
		response.Entries = append(response.Entries, message)
	}
	return response, nil
}

// Resolve maps a language name, tag, or locale to its canonical profile language ID.
func (s *service) Resolve(ctx context.Context, request *languagesv1.ResolveRequest) (*languagesv1.ResolveResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id, _ := s.view(ctx).Resolve(cfg, request.GetValue())
	return &languagesv1.ResolveResponse{Id: id}, nil
}

// Pick returns the language a client window speaks: its own choice, the profile's language, a language of its computer, or English.
func (s *service) Pick(ctx context.Context, request *languagesv1.PickRequest) (*languagesv1.PickResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	view := s.view(ctx)
	id, by := view.Pick(cfg, request.GetOwn(), request.GetComputer())
	return &languagesv1.PickResponse{Id: id, By: by, Language: described(ctx, cfg, view, id, view.Reference(cfg))}, nil
}

// Carry holds the catalogs the calling client carries for its own words under the client name its window declared.
func (s *service) Carry(ctx context.Context, request *languagesv1.CarryRequest) (*languagesv1.CarryResponse, error) {
	window := server.WindowID(ctx)
	label, ok := s.windows.Label(window)
	if window == "" || !ok {
		return nil, server.Refuse(connect.CodeFailedPrecondition,
			lang.Errorf("Only a window that declared its client name in Hello can carry catalogs."))
	}
	if len(request.GetLanguages()) > carriedMost {
		return nil, server.Refuse(connect.CodeInvalidArgument, lang.Errorf("A client can carry catalogs of at most %d languages.",
			carriedMost))
	}
	if size(request) > carryMost {
		return nil, server.Refuse(connect.CodeInvalidArgument, lang.Errorf("The catalogs are larger than the %s a client can carry.",
			lang.Size(carryMost)))
	}
	spoken, texts, problems := carried(request)
	held := s.languages.Carry(label.Name, spoken, texts)
	s.mu.Lock()
	before, had := s.carriers[window]
	if held.Texts == 0 {
		delete(s.carriers, window)
	} else {
		s.carriers[window] = label.Name
	}
	orphaned := had && before != label.Name && !s.carrying(before)
	s.mu.Unlock()
	if orphaned {
		s.languages.Drop(before)
	}
	said := lang.Of(ctx)
	response := &languagesv1.CarryResponse{Languages: int32(held.Languages), Texts: int32(held.Texts)}
	for _, problem := range append(problems, held.Problems...) {
		response.Problems = append(response.Problems, said.T("%s catalog: %s", problem.Language, said.Say(problem.Text)))
	}
	return response, nil
}

// carried turns the catalogs of a carry into the host's, with the texts the client says no catalog translates, the keys of entries with
// no translation among them, and the entries that name a plural form no language has among the problems.
func carried(request *languagesv1.CarryRequest) ([]languages.Spoken, []string, []languages.Problem) {
	var spoken []languages.Spoken
	var texts []string
	var problems []languages.Problem
	for _, text := range request.GetTexts() {
		if text != "" {
			texts = append(texts, text)
		}
	}
	for _, language := range request.GetLanguages() {
		catalog := lang.Catalog{}
		for _, entry := range language.GetEntries() {
			key := entry.GetKey()
			if key == "" {
				continue
			}
			translated, problem := translation(entry)
			switch {
			case !problem.Empty():
				problems = append(problems, languages.Problem{Language: language.GetLanguage(), Text: problem})
				texts = append(texts, key)
			case translated.Text == "" && len(translated.Forms) == 0:
				texts = append(texts, key)
			default:
				catalog[key] = translated
			}
		}
		spoken = append(spoken, languages.Spoken{Language: language.GetLanguage(), Endonym: language.GetEndonym(), RTL: language.GetRtl(),
			Catalog: catalog})
	}
	return spoken, texts, problems
}

// translation returns the catalog entry of a carried entry: its plural forms when it gives any, else its text. A form whose name is no
// plural form name is a problem.
func translation(entry *languagesv1.Entry) (lang.Entry, lang.Text) {
	var out lang.Entry
	for name, words := range entry.GetForms() {
		form, ok := lang.FormOf(name)
		if !ok {
			return lang.Entry{}, lang.T("%[1]q gives a plural form named %[2]q, which is none of zero, one, two, few, many and other.",
				entry.GetKey(), name)
		}
		if words == "" {
			continue
		}
		if out.Forms == nil {
			out.Forms = map[plural.Form]string{}
		}
		out.Forms[form] = words
	}
	if out.Forms == nil {
		out.Text = entry.GetText()
	}
	return out, lang.Text{}
}

// size returns the bytes of the keys, translations and language names of a carry together.
func size(request *languagesv1.CarryRequest) int {
	total := 0
	for _, text := range request.GetTexts() {
		total += len(text)
	}
	for _, language := range request.GetLanguages() {
		total += len(language.GetLanguage()) + len(language.GetEndonym())
		for _, entry := range language.GetEntries() {
			total += len(entry.GetKey()) + len(entry.GetText())
			for name, words := range entry.GetForms() {
				total += len(name) + len(words)
			}
		}
	}
	return total
}

// carrying reports whether a window still holds catalogs under the client name. s.mu is held.
func (s *service) carrying(name string) bool {
	for _, held := range s.carriers {
		if held == name {
			return true
		}
	}
	return false
}

// gone drops the catalogs a window carried once no other window carries catalogs under the same client name.
func (s *service) gone(window string) {
	s.mu.Lock()
	name, had := s.carriers[window]
	delete(s.carriers, window)
	left := had && s.carrying(name)
	s.mu.Unlock()
	if had && !left {
		s.languages.Drop(name)
	}
}

// Export writes untranslated keys for a profile language to the profile's locales directory.
func (s *service) Export(ctx context.Context, request *languagesv1.ExportRequest) (*languagesv1.ExportResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	view := s.view(ctx)
	id, ok := view.Resolve(cfg, request.GetLanguage())
	if !ok {
		return nil, server.Refuse(connect.CodeNotFound, lang.Errorf("%s is not a language in this profile.", request.GetLanguage()))
	}
	if id == "en" {
		return nil, server.Refuse(connect.CodeInvalidArgument, lang.Errorf("English is icebath's source language, so nothing is missing."))
	}
	path, texts, err := view.Export(cfg, id)
	if err != nil {
		return nil, err
	}
	return &languagesv1.ExportResponse{Path: path, Texts: int32(texts)}, nil
}
