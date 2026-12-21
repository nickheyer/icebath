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
	bitwardenconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/bitwarden/config"
	bitwardensecrets "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/bitwarden/secrets"
	"github.com/nickheyer/icebath/v2/internal/secrets"
	"github.com/nickheyer/icebath/v2/internal/server"
	bitwardenv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/bitwarden/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/bitwarden/v1/bitwardenv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type service struct {
	config *config.Config
	store  *bitwardensecrets.Store
}

func Register(registry *server.Registry, cfg *config.Config, store *bitwardensecrets.Store) {
	registry.Register(&service{config: cfg, store: store})
}

func (s *service) Mount(services *connect.Server) {
	bitwardenv1connect.RegisterBitwardenServiceHandler(services, s)
}

// Guards keeps to the user what writing the Bitwarden settings and keys file through ConfigService keeps to the user: setting it up,
// which turns it on and chooses the project and the server the access token is sent to, and saving an access token. An agent process
// never calls them, and a program nothing shows to be the user's waits for the user's word.
func (s *service) Guards() map[string]string {
	return map[string]string{
		bitwardenv1connect.BitwardenServiceSetupProcedure:     server.CanLower,
		bitwardenv1connect.BitwardenServiceSaveTokenProcedure: server.CanLower,
		bitwardenv1connect.BitwardenServiceTokenProcedure:     server.CanLower,
	}
}

// Error message returned when an access token is missing from both the request and saved config.
const needsToken = "Bitwarden requires an access token. Create a token in the Bitwarden web app under Secrets Manager › Machine accounts › Access tokens."

// refuse returns a FailedPrecondition Connect error for invalid input or Bitwarden rejections.
func refuse(text string) error {
	return connect.NewError(connect.CodeFailedPrecondition, text)
}

// stored returns the saved Bitwarden access token from the profile .env file or process environment.
func (s *service) stored(cfg *config.Config) string {
	return strings.TrimSpace(s.store.Host().Existing(cfg)[s.store.TokenEnv(cfg)])
}

// written returns the raw configured value for key, preserving unexpanded ${VAR} references.
func written(cfg *config.Config, key string) string {
	return strings.TrimSpace(cast.ToString(cfg.Written(key)))
}

// settings builds the Bitwarden state response, preserving unexpanded ${VAR} references so setup round-trips leave them intact.
func (s *service) settings(cfg *config.Config) *bitwardenv1.StateResponse {
	return &bitwardenv1.StateResponse{Enabled: cfg.GetBool(bitwardenconfig.Enabled), TokenEnv: s.store.WrittenTokenEnv(cfg),
		TokenSet: s.stored(cfg) != "", ProjectId: written(cfg, bitwardenconfig.ProjectID), ServerUrl: written(cfg, bitwardenconfig.ServerURL),
		Override: cfg.GetBool(bitwardenconfig.Override), CacheTtl: int64(cfg.GetDuration(bitwardenconfig.CacheTTL) / time.Second),
		AutoInstall: cfg.GetBool(bitwardenconfig.AutoInstall), EnvPath: cfg.EnvPath()}
}

func (s *service) State(ctx context.Context, request *bitwardenv1.StateRequest) (*bitwardenv1.StateResponse, error) {
	cfg, err := server.ProfileHere(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	state := s.settings(cfg)
	if state.Binary = s.store.Find(ctx, cfg, false); state.Binary != "" {
		state.Version = s.store.Version(ctx, state.Binary)
	}
	return state, nil
}

func failure(refusal *bitwardensecrets.Refusal) *bitwardenv1.Failure {
	if refusal == nil {
		return nil
	}
	return &bitwardenv1.Failure{Text: refusal.Text, Cause: refusal.Cause}
}

func (s *service) Validate(ctx context.Context, request *bitwardenv1.ValidateRequest) (*bitwardenv1.ValidateResponse, error) {
	cfg, err := server.ProfileHere(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	env := s.store.Host().Existing(cfg)
	token := strings.TrimSpace(env[s.store.TokenEnv(cfg)])
	binary := s.store.Find(ctx, cfg, false)
	switch {
	case !cfg.GetBool(bitwardenconfig.Enabled):
		return &bitwardenv1.ValidateResponse{Skipped: "Bitwarden is disabled."}, nil
	case token == "":
		return &bitwardenv1.ValidateResponse{Skipped: "No access token is set."}, nil
	case binary == "":
		return &bitwardenv1.ValidateResponse{Skipped: "bws is not installed."}, nil
	}
	response := &bitwardenv1.ValidateResponse{OddToken: !strings.HasPrefix(token, "0.")}
	_, refusal := s.store.Projects(ctx, binary, token, strings.TrimSpace(cfg.GetString(bitwardenconfig.ServerURL)), env)
	response.Passed, response.Failure = refusal == nil, failure(refusal)
	return response, nil
}

// save writes the access token to the profile .env file, clears cached pulls, and returns the unexpanded token env name.
func (s *service) save(cfg *config.Config, token string) (string, error) {
	if err := cfg.SaveEnv(s.store.TokenEnv(cfg), token); err != nil {
		return "", err
	}
	s.store.Clear(cfg.ProfileDir(cfg.Profile()))
	return s.store.WrittenTokenEnv(cfg), nil
}

// keep saves the access token and resets the secrets host cache.
func (s *service) keep(cfg *config.Config, token string) (string, error) {
	tokenEnv, err := s.save(cfg, token)
	if err != nil {
		return "", err
	}
	s.store.Host().Reset(cfg)
	return tokenEnv, nil
}

func (s *service) SaveToken(ctx context.Context, request *bitwardenv1.SaveTokenRequest) (*bitwardenv1.SaveTokenResponse, error) {
	cfg, err := server.ProfileHere(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	token := strings.TrimSpace(request.GetToken())
	if token == "" {
		return nil, refuse(needsToken)
	}
	tokenEnv, err := s.keep(cfg, token)
	if err != nil {
		return nil, err
	}
	return &bitwardenv1.SaveTokenResponse{EnvPath: cfg.EnvPath(), TokenEnv: tokenEnv}, nil
}

// binary locates bws or installs it if missing.
func (s *service) binary(ctx context.Context, cfg *config.Config) (string, error) {
	if binary := s.store.Find(ctx, cfg, false); binary != "" {
		return binary, nil
	}
	binary, err := s.store.Install(ctx, cfg)
	if err != nil {
		return "", refuse("Failed to install bws: " + strs.Sentence(err.Error()))
	}
	return binary, nil
}

func (s *service) Projects(ctx context.Context, request *bitwardenv1.ProjectsRequest) (*bitwardenv1.ProjectsResponse, error) {
	cfg, err := server.ProfileHere(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	env := s.store.Host().Existing(cfg)
	token := strings.TrimSpace(request.GetToken())
	if token == "" {
		token = strings.TrimSpace(env[s.store.TokenEnv(cfg)])
	}
	if token == "" {
		return nil, refuse(needsToken)
	}
	binary, err := s.binary(ctx, cfg)
	if err != nil {
		return nil, err
	}
	projects, refusal := s.store.Projects(ctx, binary, token, secrets.Expand(cfg, strings.TrimSpace(request.GetServerUrl())), env)
	return listed(cfg, projects, refusal), nil
}

// listed formats accessible projects, preserving any unexpanded ${VAR} reference for the currently configured project ID.
func listed(cfg *config.Config, projects []bitwardensecrets.Project, refusal *bitwardensecrets.Refusal) *bitwardenv1.ProjectsResponse {
	response := &bitwardenv1.ProjectsResponse{Failure: failure(refusal)}
	inUse := written(cfg, bitwardenconfig.ProjectID)
	read := secrets.Expand(cfg, inUse)
	for _, project := range projects {
		id := project.ID
		if read != "" && id == read {
			id = inUse
		}
		response.Projects = append(response.Projects, &bitwardenv1.Project{Id: id, Name: project.Name})
	}
	return response
}

// preview computes the startup action for each pulled secret.
func (s *service) preview(cfg *config.Config, pulled map[string]string, warnings []string) *bitwardenv1.Preview {
	judge := s.store.Host().Judge(cfg.Plain(), s.store.Spec(), s.store.Host().Existing(cfg))
	preview := &bitwardenv1.Preview{Warnings: warnings}
	for _, name := range slices.Sorted(maps.Keys(pulled)) {
		preview.Rows = append(preview.Rows, &bitwardenv1.Row{Name: name, Action: judge(name)})
	}
	return preview
}

func (s *service) Setup(ctx context.Context, request *bitwardenv1.SetupRequest) (*bitwardenv1.Preview, error) {
	cfg, err := server.ProfileHere(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	env := s.store.Host().Existing(cfg)
	stored := strings.TrimSpace(env[s.store.TokenEnv(cfg)])
	token, address, project := strings.TrimSpace(request.GetToken()), strings.TrimSpace(request.GetServerUrl()), strings.TrimSpace(request.GetProjectId())
	if token == "" {
		token = stored
	}
	switch {
	case token == "":
		return nil, refuse(needsToken)
	case project == "":
		return nil, refuse("Select the Bitwarden project to load secrets from.")
	}
	binary, err := s.binary(ctx, cfg)
	if err != nil {
		return nil, err
	}
	// Expand ${VAR} references for bws while preserving raw values when saving config.
	pulled, warnings, err := s.store.Pull(ctx, cfg, bitwardensecrets.Pull{Token: token, Project: secrets.Expand(cfg, project),
		Server: secrets.Expand(cfg, address), Binary: binary, Dir: cfg.ProfileDir(cfg.Profile()), Env: env})
	if err != nil {
		return nil, refuse(err.Error())
	}
	// Persist token and config before resetting the secrets host once.
	saved := token != stored
	if saved {
		if _, err := s.save(cfg, token); err != nil {
			return nil, err
		}
	}
	if err := chosen(cfg, project, address); err != nil {
		// Reload secrets immediately if the token was saved before config update failed.
		if saved {
			s.store.Host().Reset(cfg)
		}
		return nil, err
	}
	preview := s.preview(cfg, pulled, warnings)
	s.store.Host().Reset(cfg)
	return preview, nil
}

// hidden returns the configured project ID as written if the token sees other projects but not the configured one.
func hidden(cfg *config.Config, projects []bitwardensecrets.Project) string {
	project := written(cfg, bitwardenconfig.ProjectID)
	read := secrets.Expand(cfg, project)
	if project == "" || len(projects) == 0 || slices.ContainsFunc(projects, func(p bitwardensecrets.Project) bool { return p.ID == read }) {
		return ""
	}
	return project
}

// chosen enables Bitwarden and saves the project ID and server URL verbatim (empty address clears ServerURL back to US cloud).
func chosen(cfg *config.Config, project, address string) error {
	var server any
	if address != "" {
		server = address
	}
	return secrets.Save(cfg, secrets.Saved{Key: bitwardenconfig.Enabled, Value: true},
		secrets.Saved{Key: bitwardenconfig.ProjectID, Value: project}, secrets.Saved{Key: bitwardenconfig.ServerURL, Value: server})
}

func (s *service) Token(ctx context.Context, request *bitwardenv1.TokenRequest) (*bitwardenv1.TokenResponse, error) {
	cfg, err := server.ProfileHere(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	token := strings.TrimSpace(request.GetToken())
	if token == "" {
		return nil, refuse(needsToken)
	}
	response := &bitwardenv1.TokenResponse{OddToken: !strings.HasPrefix(token, "0."), Disabled: !cfg.GetBool(bitwardenconfig.Enabled)}
	if request.GetVerify() {
		binary := s.store.Find(ctx, cfg, true)
		if binary == "" {
			response.BinaryMissing = true
			return response, nil
		}
		projects, refusal := s.store.Projects(ctx, binary, token, strings.TrimSpace(cfg.GetString(bitwardenconfig.ServerURL)), s.store.Host().Existing(cfg))
		if refusal != nil {
			response.Failure = failure(refusal)
			return response, nil
		}
		response.Projects = int32(len(projects))
		response.HiddenProject = hidden(cfg, projects)
	}
	if response.TokenEnv, err = s.keep(cfg, token); err != nil {
		return nil, err
	}
	response.EnvPath = cfg.EnvPath()
	return response, nil
}
