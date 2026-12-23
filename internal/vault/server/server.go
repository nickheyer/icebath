package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/vault"
	vaultv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/vault/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/vault/v1/vaultv1connect"
)

type service struct {
	verbs *Verbs
	// Answers of the items saved and removed with a request ID, for the same request sent again
	added   server.Receipts[*vaultv1.AddResponse]
	removed server.Receipts[*vaultv1.RemoveResponse]
}

// requested is the scope a request ID is kept under: the profile the request acts for and everything the request says, so the same ID
// sent with another request is another request.
func requested(profile string, request proto.Message) string {
	// A request a handler was given decoded from the wire marshals again without fail.
	data, _ := proto.MarshalOptions{Deterministic: true}.Marshal(request)
	sum := sha256.Sum256(data)
	return profile + "\x00" + hex.EncodeToString(sum[:])
}

// Register adds VaultService to srv and returns its verbs, which /vault runs too.
func Register(srv *server.Server, cfg *config.Config, host *vault.Vault) *Verbs {
	verbs := &Verbs{config: cfg, vault: host}
	srv.Register(&service{verbs: verbs})
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	vaultv1connect.RegisterVaultServiceHandler(services, s)
}

// Guards keeps to the user what writing the vault settings through ConfigService.Set keeps to the user: turning a password manager on
// or off as a source of website accounts, and moving the vault key between the keychain and a file. An agent process never calls them,
// and a program nothing shows to be the user's waits for the user's word.
func (s *service) Guards() map[string]string {
	return map[string]string{
		vaultv1connect.VaultServiceSetSourceProcedure: server.CanLower,
		vaultv1connect.VaultServiceMoveKeyProcedure:   server.CanLower,
	}
}

func (s *service) List(ctx context.Context, request *vaultv1.ListRequest) (*vaultv1.ListResponse, error) {
	cfg, err := s.verbs.Profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.List(ctx, cfg, request.GetBare())
}

func (s *service) Add(ctx context.Context, request *vaultv1.AddRequest) (*vaultv1.AddResponse, error) {
	cfg, err := s.verbs.Profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.added.Once(ctx, requested(cfg.Profile(), request), request.GetRequestId(), func() (*vaultv1.AddResponse, error) {
		return s.verbs.Add(cfg, request.GetKind(), request.GetLabel(), request.GetOrigin(), request.GetValues())
	})
}

func (s *service) Item(ctx context.Context, request *vaultv1.ItemRequest) (*vaultv1.ItemResponse, error) {
	cfg, err := s.verbs.Profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.Item(ctx, cfg, request.GetHandle())
}

func (s *service) Change(ctx context.Context, request *vaultv1.ChangeRequest) (*vaultv1.AddResponse, error) {
	cfg, err := s.verbs.Profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.Change(ctx, cfg, request.GetHandle(), request.GetField(), request.GetValue())
}

func (s *service) Remove(ctx context.Context, request *vaultv1.RemoveRequest) (*vaultv1.RemoveResponse, error) {
	cfg, err := s.verbs.Profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.removed.Once(ctx, requested(cfg.Profile(), request), request.GetRequestId(), func() (*vaultv1.RemoveResponse, error) {
		return s.verbs.Remove(ctx, cfg, request.GetHandle())
	})
}

func (s *service) SetSource(ctx context.Context, request *vaultv1.SetSourceRequest) (*vaultv1.SetSourceResponse, error) {
	cfg, err := s.verbs.Profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.SetSource(cfg, request.GetName(), request.GetOn())
}

func (s *service) MoveKey(ctx context.Context, request *vaultv1.MoveKeyRequest) (*vaultv1.MoveKeyResponse, error) {
	cfg, err := s.verbs.Profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.MoveKey(cfg, request.GetTo())
}

func (s *service) Unlock(ctx context.Context, request *vaultv1.UnlockRequest) (*vaultv1.UnlockResponse, error) {
	cfg, err := s.verbs.Profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.Unlock(ctx, cfg, request.GetName(), request.GetMasterPassword())
}

func (s *service) Lock(ctx context.Context, request *vaultv1.LockRequest) (*vaultv1.LockResponse, error) {
	cfg, err := s.verbs.Profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.Lock(cfg, request.GetName())
}
