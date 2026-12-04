package server

import (
	"context"
	"slices"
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
}

func Register(host *server.Server, cfg *config.Config, s *slash.Slash) {
	host.Register(&service{config: cfg, slash: s})
}

func (s *service) Mount(services *connect.Server) {
	slashv1connect.RegisterSlashServiceHandler(services, s)
}

func (s *service) List(ctx context.Context, request *slashv1.ListRequest) (*slashv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &slashv1.ListResponse{}
	// The help of each command in the language of the request, by its structural name, otherwise by its English
	said := lang.Of(ctx)
	for _, command := range s.slash.Commands(cfg) {
		if surface := request.GetSurface(); surface != "" && slices.Contains(command.Off, surface) || !command.Of(request.GetFolder()) {
			continue
		}
		response.Commands = append(response.Commands, &slashv1.Command{
			Name:    command.Name,
			Aliases: command.Aliases,
			Usage:   said.Copy("slash:"+command.Name+":usage", command.Usage),
			Help:    said.Copy("slash:"+command.Name+":help", command.Help),
			Skill:   command.Skill,
			Bundle:  command.Bundle,
			Bundled: command.Bundled,
			Uses:    command.Uses,
			Extra:   command.Item().Kind == slashmatch.Extra,
			Group:   command.Group(),
		})
	}
	return response, nil
}

// What the line offers as it is typed, in the session, folder and app the request names. The help of each command in the language of the
// request
func (s *service) Complete(ctx context.Context, request *slashv1.CompleteRequest) (*slashv1.CompleteResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	completion := s.slash.Complete(ctx, cfg, request.GetLine(), slash.Where{Session: request.GetSession(), Folder: request.GetFolder(),
		Platform: request.GetSurface(), Usage: request.GetUsage()})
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
