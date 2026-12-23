package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/secrets"
	"github.com/lotekrelay/icebath/v2/internal/server"
	secretsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/secrets/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/secrets/v1/secretsv1connect"
)

type service struct {
	verbs *Verbs
	// Answers of the changes that carried a request ID, for the same request sent again
	bound   server.Receipts[*secretsv1.ChangeResponse]
	unbound server.Receipts[*secretsv1.ChangeResponse]
	renamed server.Receipts[*secretsv1.ChangeResponse]
	forgot  server.Receipts[*secretsv1.ChangeResponse]
}

// requested is the scope a request ID is kept under: the profile the request acts for and everything the request says, so the same ID
// sent with another request is another request.
func requested(profile string, request proto.Message) string {
	// A request a handler was given decoded from the wire marshals again without fail.
	data, _ := proto.MarshalOptions{Deterministic: true}.Marshal(request)
	sum := sha256.Sum256(data)
	return profile + "\x00" + hex.EncodeToString(sum[:])
}

// Register adds SecretService to srv and returns its verbs, which /secrets runs too.
func Register(srv *server.Server, cfg *config.Config, host *secrets.Secrets) *Verbs {
	verbs := &Verbs{config: cfg, secrets: host}
	srv.Register(&service{verbs: verbs})
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	secretsv1connect.RegisterSecretServiceHandler(services, s)
}

// Guards keeps to the user what writing the secrets settings through ConfigService.Set keeps to the user, and what loads a store's
// secrets past them: turning a store on or off, mapping or renaming a variable of a store, changing which store wins, and a preview,
// which loads from any store, enabled or not, running a command store's command, and can apply what it loaded. An agent process never
// calls them, and a program nothing shows to be the user's waits for the user's word. Unmapping a variable and forgetting a token only
// take away.
func (s *service) Guards() map[string]string {
	return map[string]string{
		secretsv1connect.SecretServiceSwitchProcedure:  server.CanLower,
		secretsv1connect.SecretServiceBindProcedure:    server.CanLower,
		secretsv1connect.SecretServiceRenameProcedure:  server.CanLower,
		secretsv1connect.SecretServiceReorderProcedure: server.CanLower,
		secretsv1connect.SecretServicePreviewProcedure: server.CanLower,
	}
}

func (s *service) Sources(ctx context.Context, request *secretsv1.SourcesRequest) (*secretsv1.SourcesResponse, error) {
	cfg, err := s.verbs.Profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.Sources(ctx, cfg, request.GetBare()), nil
}

func (s *service) Reload(ctx context.Context, request *secretsv1.ReloadRequest) (*secretsv1.SourcesResponse, error) {
	cfg, err := s.verbs.Profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.Reload(ctx, cfg), nil
}

func (s *service) Switch(ctx context.Context, request *secretsv1.SwitchRequest) (*secretsv1.ChangeResponse, error) {
	cfg, err := s.verbs.Profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	note, err := s.verbs.Switch(ctx, cfg, request.GetName(), request.GetOn())
	return changed(note, err)
}

func (s *service) Bind(ctx context.Context, request *secretsv1.BindRequest) (*secretsv1.ChangeResponse, error) {
	cfg, err := s.verbs.Profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.bound.Once(ctx, requested(cfg.Profile(), request), request.GetRequestId(), func() (*secretsv1.ChangeResponse, error) {
		return changed(s.verbs.Bind(cfg, request.GetName(), request.GetVariable(), request.GetReference(), request.GetAdd()))
	})
}

func (s *service) Unbind(ctx context.Context, request *secretsv1.UnbindRequest) (*secretsv1.ChangeResponse, error) {
	cfg, err := s.verbs.Profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.unbound.Once(ctx, requested(cfg.Profile(), request), request.GetRequestId(), func() (*secretsv1.ChangeResponse, error) {
		return changed(s.verbs.Unbind(cfg, request.GetName(), request.GetVariable()))
	})
}

func (s *service) Rename(ctx context.Context, request *secretsv1.RenameRequest) (*secretsv1.ChangeResponse, error) {
	cfg, err := s.verbs.Profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.renamed.Once(ctx, requested(cfg.Profile(), request), request.GetRequestId(), func() (*secretsv1.ChangeResponse, error) {
		return changed(s.verbs.Rename(cfg, request.GetName(), request.GetVariable(), request.GetTo()))
	})
}

func (s *service) Reorder(ctx context.Context, request *secretsv1.ReorderRequest) (*secretsv1.ChangeResponse, error) {
	cfg, err := s.verbs.Profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return changed(s.verbs.Reorder(cfg, request.GetNames()))
}

func (s *service) Forget(ctx context.Context, request *secretsv1.ForgetRequest) (*secretsv1.ChangeResponse, error) {
	cfg, err := s.verbs.Profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.forgot.Once(ctx, requested(cfg.Profile(), request), request.GetRequestId(), func() (*secretsv1.ChangeResponse, error) {
		return changed(s.verbs.Forget(cfg, request.GetName()))
	})
}

func (s *service) Preview(ctx context.Context, request *secretsv1.PreviewRequest) (*secretsv1.PreviewResponse, error) {
	cfg, err := s.verbs.Profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.Preview(ctx, cfg, request.GetName(), request.GetApply())
}

// changed answers a call that changed a store with the note its verb said, or with the verb's refusal.
func changed(note string, err error) (*secretsv1.ChangeResponse, error) {
	if err != nil {
		return nil, err
	}
	return &secretsv1.ChangeResponse{Note: note}, nil
}
