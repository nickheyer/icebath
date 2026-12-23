package server

import (
	"cmp"
	"context"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	slashv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/slash/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/slash/v1/slashv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/slashmatch"
)

type service struct {
	config *config.Config
	slash  *slash.Slash
	// host knows what each window declared about its client, which decides the commands a caller is offered.
	host *server.Server
}

func Register(host *server.Server, cfg *config.Config, s *slash.Slash) {
	host.Register(&service{config: cfg, slash: s, host: host})
}

func (s *service) Mount(services *connect.Server) {
	slashv1connect.RegisterSlashServiceHandler(services, s)
}

// Offers names the client feature of every client action a command may ask for, so a client knows what it may be asked to do and
// declares the ones it performs (slash.ActionFeature).
func (s *service) Offers() server.Offers {
	return server.Offers{Features: slash.ActionFeatures()}
}

// caller returns who the request in ctx comes from, on the surface named: what its window declared and the connection it came over.
func (s *service) caller(ctx context.Context, named string) slash.Caller {
	return slash.Caller{Client: s.host.Caller(ctx, named), Link: slash.LinkOf(ctx)}
}

// List returns the commands offered to the caller in the requested folder, with usage and help in the caller's language.
func (s *service) List(ctx context.Context, request *slashv1.ListRequest) (*slashv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &slashv1.ListResponse{}
	// Localize each command's usage and help text for the request locale.
	said := lang.Of(ctx)
	caller := s.caller(ctx, request.GetSurface())
	for _, command := range s.slash.Offering(cfg, caller, request.GetFolder()) {
		response.Commands = append(response.Commands, entry(command, caller, said))
	}
	return response, nil
}

// entry returns command as SlashService.List gives it to caller, with usage and help in said's language.
func entry(command slash.Command, caller slash.Caller, said *lang.Language) *slashv1.Command {
	listed := &slashv1.Command{
		Name:             command.Name,
		Aliases:          command.Aliases,
		Usage:            said.Copy("slash:"+command.Name+":usage", command.Usage),
		Help:             said.Copy("slash:"+command.Name+":help", command.Help),
		Skill:            command.Skill,
		Bundle:           command.Bundle,
		Bundled:          command.Bundled,
		Uses:             command.Uses,
		Extra:            command.Item().Kind == slashmatch.Extra,
		Group:            command.Group(),
		ArgumentMode:     command.ArgumentMode(),
		Busy:             command.Policy(),
		LocalOnly:        command.LocalOnly,
		UiAction:         command.UiAction.For(caller).Proto(),
		NeedsSession:     !command.Sessionless,
		Needs:            command.Needs,
		ArgumentRequired: command.ArgumentRequired(),
		Who:              command.Rule("").Proto(),
		ReadOnly:         command.ReadOnly,
	}
	for _, form := range command.Forms {
		// Several forms can share a permission name, so the copy is keyed by what selects the form too.
		listed.Forms = append(listed.Forms, &slashv1.Form{Key: form.Key, Usage: form.Usage,
			Help: said.Copy("slash:"+command.Name+":form:"+form.Key+":"+strings.TrimPrefix(cmp.Or(form.Lead, form.Flag), "--"), form.Help)})
	}
	for _, verb := range command.Verbs(caller) {
		listed.Verbs = append(listed.Verbs, &slashv1.Verb{Word: verb.Word, Who: verb.Who.Proto()})
	}
	return listed
}

// where returns the completion context of a request: its session, folder and usage, and who it comes from.
func (s *service) where(ctx context.Context, session, folder, surface, usage string) slash.Where {
	caller := s.caller(ctx, surface)
	return slash.Where{Session: session, Folder: folder, Platform: surface, Usage: usage, Client: caller.Client, Link: caller.Link}
}

// Complete returns completion offers for the input line in the requested session, directory, and surface, with localized help text.
func (s *service) Complete(ctx context.Context, request *slashv1.CompleteRequest) (*slashv1.CompleteResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	completion := s.slash.Complete(ctx, cfg, request.GetLine(), s.where(ctx, request.GetSession(), request.GetFolder(),
		request.GetSurface(), request.GetUsage()))
	said := lang.Of(ctx)
	help := map[string]string{}
	for _, command := range s.slash.Commands(cfg) {
		help["/"+command.Name] = command.Help
	}
	response := &slashv1.CompleteResponse{From: int32(completion.From)}
	for _, offer := range completion.Offers {
		about := offer.About
		if known, ok := help[offer.Shown]; ok && known == about {
			about = said.Copy("slash:"+strings.TrimPrefix(offer.Shown, "/")+":help", about)
		}
		response.Offers = append(response.Offers, &slashv1.Offer{Text: offer.Text, Shown: offer.Shown, About: about, Group: offer.Group})
	}
	return response, nil
}

// Suggest returns the single best continuation of the input line in the requested session, directory, and surface.
func (s *service) Suggest(ctx context.Context, request *slashv1.SuggestRequest) (*slashv1.SuggestResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	suggestion := s.slash.Suggest(ctx, cfg, request.GetLine(), s.where(ctx, request.GetSession(), request.GetFolder(),
		request.GetSurface(), request.GetUsage()))
	return &slashv1.SuggestResponse{Suffix: suggestion.Suffix, Source: suggestion.Source}, nil
}
