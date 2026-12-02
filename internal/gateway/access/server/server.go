// Connect service of who may write to the chat apps of a profile, through which the People screen reaches the pairing codes that wait,
// the people let in and those shut out, and approves, denies, adds, revokes and blocks them
package server

import (
	"context"
	"errors"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	"github.com/nickheyer/icebath/v2/internal/server"
	accessv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/gateway/access/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/gateway/access/v1/accessv1connect"
)

type service struct {
	config *config.Config
	access *access.Access
}

func Register(host *server.Server, cfg *config.Config, engine *access.Access) {
	host.Register(&service{config: cfg, access: engine})
}

func (s *service) Mount(services *connect.Server) {
	accessv1connect.RegisterAccessServiceHandler(services, s)
}

// What the engine refuses is the person's to put right, said as the engine words it
func invalid(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*connect.Error](err); ok {
		return err
	}
	return connect.NewError(connect.CodeInvalidArgument, err.Error())
}

// A person as the screens show them
func person(p access.Person, origin accessv1.Origin) *accessv1.Person {
	out := &accessv1.Person{Platform: p.Platform, User: p.User, Name: p.Name, Aliases: p.Aliases, Origin: origin}
	if !p.At.IsZero() {
		out.At = timestamppb.New(p.At)
	}
	return out
}

// A pairing request as the screens show it, never with what proves its code, running out the lifetime of a code after it was asked
func pairing(asking access.Asking, lifetime time.Duration) *accessv1.Pairing {
	return &accessv1.Pairing{Id: asking.ID, Platform: asking.Platform, User: asking.User, Name: asking.Name, Aliases: asking.Aliases,
		Asked: timestamppb.New(asking.At), Expires: timestamppb.New(asking.At.Add(lifetime))}
}

func (s *service) List(ctx context.Context, request *accessv1.ListRequest) (*accessv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	pending, err := s.access.Pending(cfg)
	if err != nil {
		return nil, err
	}
	approved, blocked, err := s.access.People(cfg)
	if err != nil {
		return nil, err
	}
	lifetime := s.access.Lifetime(cfg)
	response := &accessv1.ListResponse{Lifetime: int64(lifetime.Seconds())}
	// Every app the profile has, then those that only the people kept name, such as an app whose plugin went, each titled from the one
	// listing of the apps
	apps := s.access.Apps(cfg)
	title := access.Titles(apps)
	named := map[string]bool{}
	add := func(name string, on bool) {
		if name != "" && !named[name] {
			named[name] = true
			response.Apps = append(response.Apps, &accessv1.App{Name: name, Title: title(name), Summary: s.access.Summary(cfg, name), On: on})
		}
	}
	for _, app := range apps {
		add(app.Name, app.On)
	}
	for _, asking := range pending {
		add(asking.Platform, false)
		response.Pending = append(response.Pending, pairing(asking, lifetime))
	}
	for _, p := range approved {
		add(p.Platform, false)
		response.Approved = append(response.Approved, person(p, accessv1.Origin_ORIGIN_APPROVED))
	}
	for _, p := range blocked {
		add(p.Platform, false)
		response.Blocked = append(response.Blocked, person(p, accessv1.Origin_ORIGIN_UNSPECIFIED))
	}
	// The people the settings list, each once: those of an app's own lists under the app, those of the shared list under no app
	for _, app := range response.GetApps() {
		for _, entry := range s.access.Listed(cfg, app.GetName()) {
			listed := access.Person{Platform: app.GetName(), User: entry}
			response.Approved = append(response.Approved, person(listed, accessv1.Origin_ORIGIN_LISTED))
		}
	}
	for _, entry := range s.access.Shared(cfg) {
		response.Approved = append(response.Approved, person(access.Person{User: entry}, accessv1.Origin_ORIGIN_SHARED))
	}
	return response, nil
}

func (s *service) Approve(ctx context.Context, request *accessv1.ApproveRequest) (*accessv1.PersonResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	var approved access.Person
	if code := strings.TrimSpace(request.GetCode()); code != "" {
		approved, err = s.access.Redeem(ctx, cfg, code)
	} else {
		approved, err = s.access.Approve(ctx, cfg, request.GetPlatform(), request.GetId())
	}
	if err != nil {
		return nil, invalid(err)
	}
	return &accessv1.PersonResponse{Person: person(approved, accessv1.Origin_ORIGIN_APPROVED)}, nil
}

func (s *service) Deny(ctx context.Context, request *accessv1.DenyRequest) (*accessv1.DenyResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	denied, err := s.access.Deny(ctx, cfg, request.GetPlatform(), request.GetId(), request.GetBlock())
	if err != nil {
		return nil, invalid(err)
	}
	return &accessv1.DenyResponse{Pairing: pairing(denied, s.access.Lifetime(cfg))}, nil
}

func (s *service) Add(ctx context.Context, request *accessv1.PersonRequest) (*accessv1.PersonResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	added, err := s.access.Add(ctx, cfg, request.GetPlatform(), request.GetUser(), request.GetName())
	if err != nil {
		return nil, invalid(err)
	}
	return &accessv1.PersonResponse{Person: person(added, accessv1.Origin_ORIGIN_APPROVED)}, nil
}

func (s *service) Revoke(ctx context.Context, request *accessv1.PersonRequest) (*accessv1.RevokeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	revoked, err := s.access.Revoke(ctx, cfg, request.GetPlatform(), request.GetUser())
	if err != nil {
		return nil, invalid(err)
	}
	return &accessv1.RevokeResponse{Person: person(revoked.Person, accessv1.Origin_ORIGIN_APPROVED), Settings: revoked.Settings,
		Still: revoked.Still}, nil
}

func (s *service) Block(ctx context.Context, request *accessv1.PersonRequest) (*accessv1.PersonResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	blocked, err := s.access.Block(ctx, cfg, request.GetPlatform(), request.GetUser(), request.GetName())
	if err != nil {
		return nil, invalid(err)
	}
	return &accessv1.PersonResponse{Person: person(blocked, accessv1.Origin_ORIGIN_UNSPECIFIED)}, nil
}

func (s *service) Unblock(ctx context.Context, request *accessv1.PersonRequest) (*accessv1.PersonResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	unblocked, err := s.access.Unblock(ctx, cfg, request.GetPlatform(), request.GetUser())
	if err != nil {
		return nil, invalid(err)
	}
	return &accessv1.PersonResponse{Person: person(unblocked, accessv1.Origin_ORIGIN_UNSPECIFIED)}, nil
}

func (s *service) Clear(ctx context.Context, request *accessv1.ClearRequest) (*accessv1.ClearResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	cleared, err := s.access.Clear(ctx, cfg, request.GetPlatform())
	if err != nil {
		return nil, invalid(err)
	}
	return &accessv1.ClearResponse{Cleared: int32(cleared)}, nil
}
