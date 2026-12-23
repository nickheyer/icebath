package server

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	onepasswordconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/onepassword/config"
	onepasswordsecrets "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/onepassword/secrets"
	"github.com/lotekrelay/icebath/v2/internal/secrets"
	"github.com/lotekrelay/icebath/v2/internal/server"
	onepasswordv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/onepassword/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/onepassword/v1/onepasswordv1connect"
)

type service struct {
	config *config.Config
	store  *onepasswordsecrets.Store
}

// Verbs is what OnePasswordService and /onepassword do: each RPC of the service, which /onepassword calls with the profile it acts on.
type Verbs struct {
	service
}

// Register adds OnePasswordService to registry and returns its verbs, which /onepassword runs too.
func Register(registry *server.Registry, cfg *config.Config, store *onepasswordsecrets.Store) *Verbs {
	verbs := &Verbs{service{config: cfg, store: store}}
	registry.Register(&verbs.service)
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	onepasswordv1connect.RegisterOnePasswordServiceHandler(services, s)
}

// Guards keeps to the user what writing the 1Password settings and keys file through ConfigService keeps to the user: setting it up,
// which turns it on and chooses the account, the token variable and the op program it runs, and saving a service account token. An
// agent process never calls them, and a program nothing shows to be the user's waits for the user's word.
func (s *service) Guards() map[string]string {
	return map[string]string{
		onepasswordv1connect.OnePasswordServiceSetupProcedure: server.CanLower,
		onepasswordv1connect.OnePasswordServiceTokenProcedure: server.CanLower,
	}
}

func refuse(text string) error {
	return connect.NewError(connect.CodeFailedPrecondition, text)
}

// Remedies on the wire for what Accounts, Setup and Token find.
const (
	noAccounts    = "No 1Password accounts are known to op. Run op account add on the computer icebath runs on, or set up with a service account token."
	tokenRejected = "1Password rejected the service account token, so nothing changed. Check it at 1Password.com under Developer › Service accounts."
)

// setupNext says what to do after a setup that did not finish: install op, check the token, or sign op in to the account.
func setupNext(response *onepasswordv1.SetupResponse, token bool) string {
	switch {
	case response.GetBinaryMissing():
		return onepasswordsecrets.InstallHint
	case response.GetNotSignedIn() && token:
		return tokenRejected
	case response.GetNotSignedIn():
		return "op is not signed in to that account, so nothing changed. " + onepasswordsecrets.SignInHint + " Then set 1Password up again."
	}
	return ""
}

// tokenNext says what to do after a token call: install op, check the token, or turn the store on.
func tokenNext(response *onepasswordv1.TokenResponse) string {
	switch {
	case response.GetBinaryMissing():
		return "op is not installed, so the token was not verified and nothing changed. " + onepasswordsecrets.InstallHint +
			" Or save the token without verifying it."
	case response.GetRejected():
		return tokenRejected
	case response.GetDisabled():
		return "1Password is off, so the token is used once you turn it on with /secrets on " + onepasswordconfig.Name + "."
	}
	return ""
}

// pinned returns the expanded configured op binary path, or "" if unset.
func pinned(cfg *config.Config) string {
	read, _ := onepasswordsecrets.Pinned(cfg)
	return read
}

// account returns the configured 1Password account, or "" to use op's default.
func account(cfg *config.Config) string {
	return strings.TrimSpace(cfg.GetString(onepasswordconfig.Account))
}

// written returns the unexpanded config value for key.
func written(cfg *config.Config, key string) string {
	return strings.TrimSpace(cast.ToString(cfg.Written(key)))
}

// settings populates a StateResponse with raw configured values and token status.
func (s *service) settings(cfg *config.Config, env map[string]string) *onepasswordv1.StateResponse {
	state := &onepasswordv1.StateResponse{Enabled: cfg.GetBool(onepasswordconfig.Enabled), Account: written(cfg, onepasswordconfig.Account),
		TokenEnv: s.store.WrittenTokenEnv(cfg), TokenSet: env[s.store.TokenEnv(cfg)] != "", Override: cfg.GetBool(onepasswordconfig.Override),
		CacheTtl: int64(cfg.GetDuration(onepasswordconfig.CacheTTL) / time.Second), BinaryPath: written(cfg, onepasswordconfig.Binary),
		EnvPath: cfg.EnvPath(), TokenHelp: onepasswordconfig.TokenHelp, Docs: onepasswordconfig.Docs}
	references := onepasswordsecrets.WrittenReferences(cfg)
	for _, name := range slices.Sorted(maps.Keys(references)) {
		state.References = append(state.References, &onepasswordv1.Reference{Env: name, Reference: strings.TrimSpace(references[name])})
	}
	return state
}

func (s *service) State(ctx context.Context, request *onepasswordv1.StateRequest) (*onepasswordv1.StateResponse, error) {
	cfg, err := server.ProfileHere(ctx, s.config, request.GetProfile())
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
	cfg, err := server.ProfileHere(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	env := s.store.Host().Existing(cfg)
	binary := onepasswordsecrets.Find(pinned(cfg), onepasswordsecrets.SearchPath(env))
	if binary == "" {
		return &onepasswordv1.AccountsResponse{BinaryMissing: true, Remedy: onepasswordsecrets.InstallHint}, nil
	}
	accounts, err := onepasswordsecrets.Accounts(ctx, binary, env)
	if err != nil {
		return &onepasswordv1.AccountsResponse{Error: err.Error()}, nil
	}
	return listedAccounts(accounts), nil
}

// listedAccounts answers Accounts with the accounts op knows, and with what to do when it knows none.
func listedAccounts(accounts []onepasswordsecrets.Account) *onepasswordv1.AccountsResponse {
	response := &onepasswordv1.AccountsResponse{}
	for _, account := range accounts {
		response.Accounts = append(response.Accounts, &onepasswordv1.Account{Address: account.Address, Email: account.Email})
	}
	if len(accounts) == 0 {
		response.Remedy = noAccounts
	}
	return response
}

func (s *service) Setup(ctx context.Context, request *onepasswordv1.SetupRequest) (*onepasswordv1.SetupResponse, error) {
	cfg, err := server.ProfileHere(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	// Preserve raw unexpanded values sent by the caller while expanding them for execution.
	path := strings.TrimSpace(request.GetBinaryPath())
	if path == "" {
		path = written(cfg, onepasswordconfig.Binary)
	}
	env := s.store.Host().Existing(cfg)
	binary := onepasswordsecrets.Find(secrets.Expand(cfg, path), onepasswordsecrets.SearchPath(env))
	if binary == "" {
		response := &onepasswordv1.SetupResponse{BinaryMissing: true, BinaryPath: path}
		response.Remedy = setupNext(response, false)
		return response, nil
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
	// Service account tokens authenticate directly, so clear account when using a token.
	account := strings.TrimSpace(request.GetAccount())
	if token != "" {
		account = ""
	}
	response := &onepasswordv1.SetupResponse{Binary: binary, Version: secrets.Version(ctx, binary, nil), TokenEnv: tokenEnv, EnvPath: cfg.EnvPath(),
		EnvToken: !given && token != ""}
	identity, ok := onepasswordsecrets.Whoami(ctx, binary, secrets.Expand(cfg, account), token, env)
	if !ok {
		response.NotSignedIn = true
		response.Remedy = setupNext(response, token != "")
		return response, nil
	}
	response.Identity = identity
	// Save the token before updating config so a save failure leaves settings unchanged.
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

// chosen persists 1Password setup choices, preserving any raw variable references sent by the caller.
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
	cfg, err := server.ProfileHere(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	token := strings.TrimSpace(request.GetToken())
	if token == "" {
		return nil, refuse("1Password requires a service account token. Create a token at https://my.1password.com under Developer › Service accounts.")
	}
	tokenEnv := s.store.TokenEnv(cfg)
	response := &onepasswordv1.TokenResponse{TokenEnv: s.store.WrittenTokenEnv(cfg), EnvPath: cfg.EnvPath(),
		Disabled: !cfg.GetBool(onepasswordconfig.Enabled)}
	if request.GetVerify() {
		env := s.store.Host().Existing(cfg)
		binary := onepasswordsecrets.Find(pinned(cfg), onepasswordsecrets.SearchPath(env))
		if binary == "" {
			response.BinaryMissing, response.Rejected = true, true
			response.Remedy = tokenNext(response)
			return response, nil
		}
		identity, accepted := onepasswordsecrets.Whoami(ctx, binary, account(cfg), token, env)
		if !accepted {
			response.Rejected = true
			response.Remedy = tokenNext(response)
			return response, nil
		}
		response.Identity = identity
	}
	if err := cfg.SaveEnv(tokenEnv, token); err != nil {
		return nil, err
	}
	s.store.Clear(cfg.ProfileDir(cfg.Profile()))
	s.store.Host().Reset(cfg)
	response.Remedy = tokenNext(response)
	return response, nil
}
