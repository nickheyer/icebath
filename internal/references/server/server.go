package server

import (
	"cmp"
	"context"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/references"
	referencesconfig "github.com/nickheyer/icebath/v2/internal/references/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	referencesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/references/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/references/v1/referencesv1connect"
)

// Default maximum number of completion offers when Limit is unset.
const offered = 30

type service struct {
	config     *config.Config
	references *references.References
	// Session store providing working directory and surface metadata.
	sessions *sessions.Sessions
}

func Register(host *server.Server, cfg *config.Config, rf *references.References, s *sessions.Sessions) {
	host.Register(&service{config: cfg, references: rf, sessions: s})
}

func (s *service) Mount(services *connect.Server) {
	referencesv1connect.RegisterReferencesServiceHandler(services, s)
}

// here reports whether the caller is a local process running under this user account (server.Local).
// Password-authenticated clients and web frontends may connect from remote machines.
func here(ctx context.Context) bool {
	return server.Local(ctx)
}

// Complete returns @ reference completions for the session's working directory.
func (s *service) Complete(ctx context.Context, request *referencesv1.CompleteRequest) (*referencesv1.CompleteResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	local := here(ctx) && !tools.HostedProfile(cfg)
	ask := references.Ask{Config: cfg, Session: request.GetSessionId(), Chat: !local}
	if local {
		ask.Folder = request.GetDirectory()
	}
	if id := request.GetSessionId(); id != "" {
		if store, err := s.sessions.Of(cfg); err == nil {
			if session, err := store.Get(ctx, id); err == nil && session.GetProfile() == cfg.Profile() {
				if !tools.HostedProfile(cfg) {
					ask.Folder = cmp.Or(session.GetDirectory(), ask.Folder)
				}
				ask.Surface = sessions.Surface(session)
			}
		}
	}
	response := &referencesv1.CompleteResponse{}
	for _, offer := range s.references.Complete(ctx, ask, request.GetWord(), cmp.Or(int(request.GetLimit()), offered)) {
		response.Offers = append(response.Offers, &referencesv1.Offer{Text: offer.Text, Display: offer.Display, Meta: offer.Meta})
	}
	return response, nil
}

func (s *service) Prefixes(ctx context.Context, request *referencesv1.PrefixesRequest) (*referencesv1.PrefixesResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &referencesv1.PrefixesResponse{Enabled: cfg.GetBool(referencesconfig.Enabled)}
	for _, prefix := range s.references.Known(cfg) {
		response.Prefixes = append(response.Prefixes, &referencesv1.Prefix{Name: prefix.Name, About: prefix.About, Written: prefix.Written(),
			Bare: prefix.Bare, From: prefix.From})
	}
	return response, nil
}
