package server

import (
	"context"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/languages"
	"github.com/nickheyer/icebath/v2/internal/server"
	languagesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/languages/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/languages/v1/languagesv1connect"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

type service struct {
	config    *config.Config
	languages *languages.Languages
}

func Register(host *server.Server, cfg *config.Config, l *languages.Languages) {
	host.Register(&service{config: cfg, languages: l})
}

func (s *service) Mount(services *connect.Server) {
	languagesv1connect.RegisterLanguageServiceHandler(services, s)
}

// Every language of the profile, English first, each with how much of what icebath says it says in its own words
func (s *service) List(ctx context.Context, request *languagesv1.ListRequest) (*languagesv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	reference := s.languages.Reference(cfg)
	response := &languagesv1.ListResponse{Chosen: s.languages.Chosen(cfg), Speaking: lang.Of(ctx).ID()}
	for _, id := range s.languages.Ids(cfg) {
		response.Languages = append(response.Languages, s.described(ctx, cfg, id, reference))
	}
	return response, nil
}

// The language of the profile as a window lists it, where its words come from said in the language of the request
func (s *service) described(ctx context.Context, cfg *config.Config, id string, reference map[string]bool) *languagesv1.Language {
	known := s.languages.Language(cfg, id).Known()
	out := &languagesv1.Language{Id: id, Endonym: known.Endonym, English: known.English, Rtl: known.RTL,
		Said: int32(s.languages.Said(cfg, id, reference)), Texts: int32(len(reference))}
	for _, source := range s.languages.Sources(cfg, id) {
		out.Sources = append(out.Sources, lang.Of(ctx).Say(source))
	}
	return out
}

// Every entry of a language of the profile from all its layers, which a window speaks it with
func (s *service) Catalog(ctx context.Context, request *languagesv1.CatalogRequest) (*languagesv1.CatalogResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id, ok := s.languages.Resolve(cfg, request.GetLanguage())
	if !ok {
		return nil, server.Refuse(connect.CodeNotFound, lang.Errorf("%s is not a language in this profile.", request.GetLanguage()))
	}
	response := &languagesv1.CatalogResponse{Language: s.described(ctx, cfg, id, s.languages.Reference(cfg))}
	for key, entry := range s.languages.Entries(cfg, id) {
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

// The language of the profile a value stands for
func (s *service) Resolve(ctx context.Context, request *languagesv1.ResolveRequest) (*languagesv1.ResolveResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id, _ := s.languages.Resolve(cfg, request.GetValue())
	return &languagesv1.ResolveResponse{Id: id}, nil
}

// Writes the texts a language of the profile lacks into the profile's own catalogs for a translator
func (s *service) Export(ctx context.Context, request *languagesv1.ExportRequest) (*languagesv1.ExportResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id, ok := s.languages.Resolve(cfg, request.GetLanguage())
	if !ok {
		return nil, server.Refuse(connect.CodeNotFound, lang.Errorf("%s is not a language in this profile.", request.GetLanguage()))
	}
	if id == "en" {
		return nil, server.Refuse(connect.CodeInvalidArgument, lang.Errorf("English is icebath's source language, so nothing is missing."))
	}
	path, texts, err := s.languages.Export(cfg, id)
	if err != nil {
		return nil, err
	}
	return &languagesv1.ExportResponse{Path: path, Texts: int32(texts)}, nil
}
