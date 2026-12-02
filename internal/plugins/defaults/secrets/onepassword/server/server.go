package server

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	onepasswordconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/onepassword/config"
	onepasswordsecrets "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/onepassword/secrets"
	"github.com/nickheyer/icebath/v2/internal/secrets"
	"github.com/nickheyer/icebath/v2/internal/server"
	onepasswordv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/onepassword/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/onepassword/v1/onepasswordv1connect"
)

type service struct {
	config *config.Config
	store  *onepasswordsecrets.Store
}

func Register(registry *server.Registry, cfg *config.Config, store *onepasswordsecrets.Store) {
	registry.Register(&service{config: cfg, store: store})
}

func (s *service) Mount(services *connect.Server) {
	onepasswordv1connect.RegisterOnePasswordServiceHandler(services, s)
}

func refuse(text string) error {
	return connect.NewError(connect.CodeFailedPrecondition, text)
}

// The op program the profile pins as it reads, empty for none
func pinned(cfg *config.Config) string {
	read, _ := onepasswordsecrets.Pinned(cfg)
	return read
}

// The account op signs in to as it reads, empty for the one op uses by default
func account(cfg *config.Config) string {
	return strings.TrimSpace(cfg.GetString(onepasswordconfig.Account))
}

// Text of a setting of the profile as a person wrote it, every ${NAME} kept: what a person is shown of it and what is sent back to keep it
func written(cfg *config.Config, key string) string {
	return strings.TrimSpace(cast.ToString(cfg.Written(key)))
}

// What the profile's settings hold now and whether a service account token is set: the account, the variable of the token, the program
// and the references each as it is written
func (s *service) settings(cfg *config.Config, env map[string]string) *onepasswordv1.StateResponse {
	state := &onepasswordv1.StateResponse{Enabled: cfg.GetBool(onepasswordconfig.Enabled), Account: written(cfg, onepasswordconfig.Account),
		TokenEnv: s.store.WrittenTokenEnv(cfg), TokenSet: env[s.store.TokenEnv(cfg)] != "", Override: cfg.GetBool(onepasswordconfig.Override),
		CacheTtl: int64(cfg.GetDuration(onepasswordconfig.CacheTTL) / time.Second), BinaryPath: written(cfg, onepasswordconfig.Binary),
		EnvPath: cfg.EnvPath()}
	references := onepasswordsecrets.WrittenReferences(cfg)
	for _, name := range slices.Sorted(maps.Keys(references)) {
		state.References = append(state.References, &onepasswordv1.Reference{Env: name, Reference: strings.TrimSpace(references[name])})
	}
	return state
}

func (s *service) State(ctx context.Context, request *onepasswordv1.StateRequest) (*onepasswordv1.StateResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	env := s.store.Host().Existing(cfg)
	state := s.settings(cfg, env)
	if state.Binary = onepasswordsecrets.Find(pinned(cfg), onepasswordsecrets.SearchPath(env)); state.Binary != "" {
		state.Version = secrets.Version(ctx, state.Binary, nil)
		if !state.TokenSet {
			state.Session, _ = onepasswordsecrets.Whoami(ctx, state.Binary, account(cfg), "", env)
		}
	}
	return state, nil
}

func (s *service) Accounts(ctx context.Context, request *onepasswordv1.AccountsRequest) (*onepasswordv1.AccountsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	env := s.store.Host().Existing(cfg)
	binary := onepasswordsecrets.Find(pinned(cfg), onepasswordsecrets.SearchPath(env))
	if binary == "" {
		return &onepasswordv1.AccountsResponse{BinaryMissing: true}, nil
	}
	accounts, err := onepasswordsecrets.Accounts(ctx, binary, env)
	if err != nil {
		return &onepasswordv1.AccountsResponse{Error: err.Error()}, nil
	}
	response := &onepasswordv1.AccountsResponse{}
	for _, account := range accounts {
		response.Accounts = append(response.Accounts, &onepasswordv1.Account{Address: account.Address, Email: account.Email})
	}
	return response, nil
}

func (s *service) Setup(ctx context.Context, request *onepasswordv1.SetupRequest) (*onepasswordv1.SetupResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	// The program, the variable of the token and the account are sent as a person writes them, the state having said them so, and read as a
	// fetch reads them; each is kept as it was sent
	path := strings.TrimSpace(request.GetBinaryPath())
	if path == "" {
		path = written(cfg, onepasswordconfig.Binary)
	}
	env := s.store.Host().Existing(cfg)
	binary := onepasswordsecrets.Find(secrets.Expand(cfg, path), onepasswordsecrets.SearchPath(env))
	if binary == "" {
		return &onepasswordv1.SetupResponse{BinaryMissing: true, BinaryPath: path}, nil
	}
	tokenEnv := strings.TrimSpace(request.GetTokenEnv())
	if tokenEnv == "" {
		tokenEnv = s.store.WrittenTokenEnv(cfg)
	} else if err := cfg.Refused(onepasswordconfig.TokenEnv, tokenEnv); err != nil {
		return nil, refuse(err.Error())
	}
	variable := strings.TrimSpace(secrets.Expand(cfg, tokenEnv))
	token, given := strings.TrimSpace(request.GetToken()), strings.TrimSpace(request.GetToken()) != ""
	if !given {
		token = strings.TrimSpace(env[variable])
	}
	// A token signs in to its own account, so an account is kept only for the sign-in of op
	account := strings.TrimSpace(request.GetAccount())
	if token != "" {
		account = ""
	}
	response := &onepasswordv1.SetupResponse{Binary: binary, Version: secrets.Version(ctx, binary, nil), TokenEnv: tokenEnv, EnvPath: cfg.EnvPath(),
		EnvToken: !given && token != ""}
	identity, ok := onepasswordsecrets.Whoami(ctx, binary, secrets.Expand(cfg, account), token, env)
	if !ok {
		response.NotSignedIn = true
		return response, nil
	}
	response.Identity = identity
	// Kept only once op signed in, the token before the store is turned on so a token that could not be kept leaves the settings as they were
	if given {
		if err := cfg.SaveEnv(variable, token); err != nil {
			return nil, err
		}
		response.SavedToken = true
		s.store.Clear(cfg.ProfileDir(cfg.Profile()))
	}
	if err := chosen(cfg, account, strings.TrimSpace(request.GetTokenEnv()), strings.TrimSpace(request.GetBinaryPath())); err != nil {
		return nil, err
	}
	response.Account = account
	s.store.Forget()
	s.store.Host().Reset(cfg)
	return response, nil
}

// Keeps what a setup chose: 1Password on, signing in to the account, none for the one op uses by default, with the variable of the token
// and the program when a person named them, each as it was sent. One sent as the profile writes it now leaves the settings file as it is,
// a reference and all
func chosen(cfg *config.Config, account, tokenEnv, program string) error {
	var kept any
	if account != "" {
		kept = account
	}
	settings := []secrets.Saved{{Key: onepasswordconfig.Enabled, Value: true}, {Key: onepasswordconfig.Account, Value: kept}}
	if tokenEnv != "" {
		settings = append(settings, secrets.Saved{Key: onepasswordconfig.TokenEnv, Value: tokenEnv})
	}
	if program != "" {
		settings = append(settings, secrets.Saved{Key: onepasswordconfig.Binary, Value: program})
	}
	return secrets.Save(cfg, settings...)
}

func (s *service) Token(ctx context.Context, request *onepasswordv1.TokenRequest) (*onepasswordv1.TokenResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	token := strings.TrimSpace(request.GetToken())
	if token == "" {
		return nil, refuse("1Password needs a service account token. Make one at https://my.1password.com under Developer › Service accounts.")
	}
	tokenEnv := s.store.TokenEnv(cfg)
	response := &onepasswordv1.TokenResponse{TokenEnv: s.store.WrittenTokenEnv(cfg), EnvPath: cfg.EnvPath(),
		Disabled: !cfg.GetBool(onepasswordconfig.Enabled)}
	if request.GetVerify() {
		env := s.store.Host().Existing(cfg)
		binary := onepasswordsecrets.Find(pinned(cfg), onepasswordsecrets.SearchPath(env))
		if binary == "" {
			response.BinaryMissing, response.Rejected = true, true
			return response, nil
		}
		identity, accepted := onepasswordsecrets.Whoami(ctx, binary, account(cfg), token, env)
		if !accepted {
			response.Rejected = true
			return response, nil
		}
		response.Identity = identity
	}
	if err := cfg.SaveEnv(tokenEnv, token); err != nil {
		return nil, err
	}
	s.store.Clear(cfg.ProfileDir(cfg.Profile()))
	s.store.Host().Reset(cfg)
	return response, nil
}
