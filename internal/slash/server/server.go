package server

import (
	"cmp"
	"context"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/slash"
	slashv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/slash/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/slash/v1/slashv1connect"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/slashmatch"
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

// List returns the commands offered to the caller in the requested folder, with usage and help in the caller's language.
func (s *service) List(ctx context.Context, request *slashv1.ListRequest) (*slashv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &slashv1.ListResponse{}
	// Localize each command's usage and help text for the request locale.
	said := lang.Of(ctx)
	for _, command := range s.slash.Offered(cfg, s.host.Caller(ctx, request.GetSurface()), request.GetFolder()) {
		response.Commands = append(response.Commands, entry(command, command.Clients(cfg), said))
	}
	return response, nil
}

// entry returns command as SlashService.List gives it, with usage and help in said's language. kinds are the client kinds the
// command is for.
func entry(command slash.Command, kinds []string, said *lang.Language) *slashv1.Command {
	listed := &slashv1.Command{
		Name:         command.Name,
		Aliases:      command.Aliases,
		Usage:        said.Copy("slash:"+command.Name+":usage", command.Usage),
		Help:         said.Copy("slash:"+command.Name+":help", command.Help),
		Skill:        command.Skill,
		Bundle:       command.Bundle,
		Bundled:      command.Bundled,
		Uses:         command.Uses,
		Extra:        command.Item().Kind == slashmatch.Extra,
		Group:        command.Group(),
		ArgumentMode: command.ArgumentMode(),
		Busy:         command.Policy(),
		LocalOnly:    command.LocalOnly,
		UiAction:     command.UiAction.Proto(),
		NeedsSession: !command.Sessionless,
		Clients:      kinds,
		Needs:        command.Needs,
	}
	for _, form := range command.Forms {
		// Several forms can share a permission name, so the copy is keyed by what selects the form too.
		listed.Forms = append(listed.Forms, &slashv1.Form{Key: form.Key, Usage: form.Usage,
			Help: said.Copy("slash:"+command.Name+":form:"+form.Key+":"+strings.TrimPrefix(cmp.Or(form.Lead, form.Flag), "--"), form.Help)})
	}
	return listed
}

// Complete returns completion offers for the input line in the requested session, directory, and surface, with localized help text.
func (s *service) Complete(ctx context.Context, request *slashv1.CompleteRequest) (*slashv1.CompleteResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	completion := s.slash.Complete(ctx, cfg, request.GetLine(), slash.Where{Session: request.GetSession(), Folder: request.GetFolder(),
		Platform: request.GetSurface(), Usage: request.GetUsage(), Client: s.host.Caller(ctx, request.GetSurface())})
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
	suggestion := s.slash.Suggest(ctx, cfg, request.GetLine(), slash.Where{Session: request.GetSession(), Folder: request.GetFolder(),
		Platform: request.GetSurface(), Usage: request.GetUsage(), Client: s.host.Caller(ctx, request.GetSurface())})
	return &slashv1.SuggestResponse{Suffix: suggestion.Suffix, Source: suggestion.Source}, nil
}
