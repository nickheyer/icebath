// Package server implements the Connect RPC service for managing shell hooks, hook folders, and outbound webhooks.
package server

import (
	"context"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	shellhooks "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/hooks"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	hooksv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/hooks/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/hooks/v1/hooksv1connect"
)

type service struct {
	config *config.Config
	verbs  *Verbs
	// Answers of the requests that carried a request ID, kept per RPC so a request sent again gets its first answer
	adds, edits, removals                      server.Receipts[*hooksv1.ChangeResponse]
	webhookAdds, webhookEdits, webhookRemovals server.Receipts[*hooksv1.ChangeResponse]
	tests, folderTests                         server.Receipts[*hooksv1.TestResponse]
	checks                                     server.Receipts[*hooksv1.CheckResponse]
	webhookTests                               server.Receipts[*hooksv1.TestWebhookResponse]
}

// scoped names whose request a request ID belongs to and what the request acts on: the profile and the objects it names.
func scoped(profile string, names ...string) string {
	return strings.Join(append([]string{profile}, names...), "\x00")
}

// detached returns the context the work of a request runs under: when the request carries a request ID, one the caller's leaving does
// not end, so the first request finishes what it started and a repeat reads its answer, and ctx itself when it carries none.
func detached(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithoutCancel(ctx)
}

// Register mounts HooksService and returns the verbs it shares with /hooks. host is the hook host whose fire sites describe each event.
func Register(registry *server.Registry, cfg *config.Config, shell *shellhooks.Registrant, host *hooks.Hooks, catalog *tools.Registry) *Verbs {
	shell.Guard(cfg)
	verbs := &Verbs{config: cfg, shell: shell, hooks: host, catalog: catalog}
	registry.Register(&service{config: cfg, verbs: verbs})
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	hooksv1connect.RegisterHooksServiceHandler(services, s)
}

// Guards keeps to the user, as writing the hook settings through ConfigService.Set is, what lets a command run or agent events leave
// this computer: adding and editing hooks and webhooks, approving hooks and hook folders, turning a folder on, and running a hook or a
// folder on demand whether or not it is approved (Test, TestFolder). An agent process never calls them, and a program nothing shows to be
// the user's waits for the user's word. Listing, watching and matching only read, removing and revoking only take away, and Check runs
// only the hooks already approved, as an event would and as CronService runs a job now, so they are not guarded.
func (s *service) Guards() map[string]string {
	return map[string]string{
		hooksv1connect.HooksServiceAddProcedure:          server.CanLower,
		hooksv1connect.HooksServiceEditProcedure:         server.CanLower,
		hooksv1connect.HooksServiceAllowProcedure:        server.CanLower,
		hooksv1connect.HooksServiceAcceptProcedure:       server.CanLower,
		hooksv1connect.HooksServiceTestProcedure:         server.CanLower,
		hooksv1connect.HooksServiceAddWebhookProcedure:   server.CanLower,
		hooksv1connect.HooksServiceEditWebhookProcedure:  server.CanLower,
		hooksv1connect.HooksServiceAllowFolderProcedure:  server.CanLower,
		hooksv1connect.HooksServiceSwitchFolderProcedure: server.CanLower,
		hooksv1connect.HooksServiceTestFolderProcedure:   server.CanLower,
	}
}

// Reads opens to an agent process the procedures that only read what the hook settings, the allowlist and the hook folders already
// hold for the user's account: listing, watching and checking a tool matcher.
func (s *service) Reads() []string {
	return []string{hooksv1connect.HooksServiceListProcedure, hooksv1connect.HooksServiceWatchProcedure,
		hooksv1connect.HooksServiceMatchProcedure}
}

// profile resolves the settings of the profile a request names, or of the caller's when it names none.
func (s *service) profile(ctx context.Context, name string) (*config.Config, error) {
	return server.Profile(ctx, s.config, name)
}

func (s *service) List(ctx context.Context, request *hooksv1.ListRequest) (*hooksv1.ListResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.List(cfg)
}

// Watch streams the listing of the profile on subscribe and again each time it changes, until the client disconnects.
func (s *service) Watch(ctx context.Context, request *hooksv1.ListRequest, out hooksv1connect.HooksServiceWatchServerStream) error {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return err
	}
	return s.verbs.Watch(ctx, cfg, out.Send)
}

// Add adds a shell hook once per request ID.
func (s *service) Add(ctx context.Context, request *hooksv1.AddRequest) (*hooksv1.ChangeResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.adds.Once(ctx, scoped(cfg.Profile(), request.GetEvent()), request.GetRequestId(), func() (*hooksv1.ChangeResponse, error) {
		return s.verbs.Add(cfg, request)
	})
}

// Edit changes or moves a shell hook once per request ID.
func (s *service) Edit(ctx context.Context, request *hooksv1.EditRequest) (*hooksv1.ChangeResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.edits.Once(ctx, scoped(cfg.Profile(), request.GetEvent()), request.GetRequestId(), func() (*hooksv1.ChangeResponse, error) {
		return s.verbs.Edit(cfg, request)
	})
}

// Remove removes a shell hook once per request ID.
func (s *service) Remove(ctx context.Context, request *hooksv1.RemoveRequest) (*hooksv1.ChangeResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.removals.Once(ctx, scoped(cfg.Profile(), request.GetEvent()), request.GetRequestId(), func() (*hooksv1.ChangeResponse, error) {
		return s.verbs.Remove(cfg, request)
	})
}

func (s *service) Allow(ctx context.Context, request *hooksv1.AllowRequest) (*hooksv1.ChangeResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.Allow(cfg, request)
}

func (s *service) Revoke(ctx context.Context, request *hooksv1.RevokeRequest) (*hooksv1.ChangeResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.Revoke(cfg, request)
}

// Test runs the hooks of an event against a sample once per request ID.
func (s *service) Test(ctx context.Context, request *hooksv1.TestRequest) (*hooksv1.TestResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.tests.Once(ctx, scoped(cfg.Profile(), request.GetEvent()), id, func() (*hooksv1.TestResponse, error) {
		return s.verbs.Test(detached(ctx, id), cfg, request)
	})
}

// Check checks hooks and runs the approved ones against a sample once per request ID.
func (s *service) Check(ctx context.Context, request *hooksv1.CheckRequest) (*hooksv1.CheckResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.checks.Once(ctx, scoped(cfg.Profile(), request.GetEvent()), id, func() (*hooksv1.CheckResponse, error) {
		return s.verbs.Check(detached(ctx, id), cfg, request)
	})
}

func (s *service) Accept(ctx context.Context, request *hooksv1.AcceptRequest) (*hooksv1.AcceptResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.Accept(ctx, cfg)
}

func (s *service) Match(ctx context.Context, request *hooksv1.MatchRequest) (*hooksv1.MatchResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.Match(cfg, request)
}

// AddWebhook adds an outbound webhook once per request ID.
func (s *service) AddWebhook(ctx context.Context, request *hooksv1.AddWebhookRequest) (*hooksv1.ChangeResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.webhookAdds.Once(ctx, scoped(cfg.Profile()), request.GetRequestId(), func() (*hooksv1.ChangeResponse, error) {
		return s.verbs.AddWebhook(cfg, request)
	})
}

// EditWebhook changes an outbound webhook once per request ID.
func (s *service) EditWebhook(ctx context.Context, request *hooksv1.EditWebhookRequest) (*hooksv1.ChangeResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.webhookEdits.Once(ctx, scoped(cfg.Profile(), request.GetKey()), id, func() (*hooksv1.ChangeResponse, error) {
		return s.verbs.EditWebhook(cfg, request)
	})
}

// RemoveWebhook removes an outbound webhook once per request ID.
func (s *service) RemoveWebhook(ctx context.Context, request *hooksv1.RemoveWebhookRequest) (*hooksv1.ChangeResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.webhookRemovals.Once(ctx, scoped(cfg.Profile(), request.GetKey()), id, func() (*hooksv1.ChangeResponse, error) {
		return s.verbs.RemoveWebhook(cfg, request)
	})
}

// TestWebhook posts a sample event to a webhook once per request ID.
func (s *service) TestWebhook(ctx context.Context, request *hooksv1.TestWebhookRequest) (*hooksv1.TestWebhookResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.webhookTests.Once(ctx, scoped(cfg.Profile(), request.GetKey()), id, func() (*hooksv1.TestWebhookResponse, error) {
		return s.verbs.TestWebhook(detached(ctx, id), cfg, request)
	})
}

func (s *service) AllowFolder(ctx context.Context, request *hooksv1.FolderRequest) (*hooksv1.ChangeResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.AllowFolder(cfg, request)
}

func (s *service) RevokeFolder(ctx context.Context, request *hooksv1.FolderRequest) (*hooksv1.ChangeResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.RevokeFolder(cfg, request)
}

func (s *service) SwitchFolder(ctx context.Context, request *hooksv1.SwitchFolderRequest) (*hooksv1.ChangeResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.SwitchFolder(cfg, request)
}

// TestFolder runs a hook folder against a sample once per request ID.
func (s *service) TestFolder(ctx context.Context, request *hooksv1.TestFolderRequest) (*hooksv1.TestResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.folderTests.Once(ctx, scoped(cfg.Profile(), request.GetName()), id, func() (*hooksv1.TestResponse, error) {
		return s.verbs.TestFolder(detached(ctx, id), cfg, request)
	})
}
