package server

import (
	"cmp"
	"context"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/references"
	referencesconfig "github.com/lotekrelay/icebath/v2/internal/references/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	referencesv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/references/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/references/v1/referencesv1connect"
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

// Complete returns @ reference completions for the session's working directory.
func (s *service) Complete(ctx context.Context, request *referencesv1.CompleteRequest) (*referencesv1.CompleteResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	hosted := tools.HostedProfile(cfg)
	ask := references.Ask{Config: cfg, Session: request.GetSessionId()}
	if !hosted {
		ask.Folder = request.GetDirectory()
	}
	if id := request.GetSessionId(); id != "" {
		if store, err := s.sessions.Of(cfg); err == nil {
			if session, err := store.Get(ctx, id); err == nil && session.GetProfile() == cfg.Profile() {
				surface := sessions.Surface(session)
				ask.Surface = surface
				ask.Chat = surface != "" && !authority.LocalSource(surface)
				if !hosted {
					if ask.Chat {
						ask.Folder = session.GetDirectory()
					} else {
						ask.Folder = cmp.Or(session.GetDirectory(), ask.Folder)
					}
				}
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

// Reference writes a path as the reference that attaches it, quoted as Parse reads it back.
func (s *service) Reference(_ context.Context, request *referencesv1.ReferenceRequest) (*referencesv1.ReferenceResponse, error) {
	path := request.GetPath()
	if strings.TrimSpace(path) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "A path is required.")
	}
	prefix := "@file:"
	if request.GetFolder() {
		prefix, path = "@folder:", strings.TrimSuffix(path, "/")+"/"
	}
	return &referencesv1.ReferenceResponse{Text: references.Written(prefix, path)}, nil
}
