package server

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	bitwardenconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/bitwarden/config"
	bitwardensecrets "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/bitwarden/secrets"
	"github.com/lotekrelay/icebath/v2/internal/secrets"
	"github.com/lotekrelay/icebath/v2/internal/server"
	bitwardenv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/bitwarden/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/bitwarden/v1/bitwardenv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type service struct {
	config *config.Config
	store  *bitwardensecrets.Store
}

// Verbs is what BitwardenService and /bitwarden do: each RPC of the service, which /bitwarden calls with the profile it acts on.
type Verbs struct {
	service
}

// Register adds BitwardenService to registry and returns its verbs, which /bitwarden runs too.
func Register(registry *server.Registry, cfg *config.Config, store *bitwardensecrets.Store) *Verbs {
	verbs := &Verbs{service{config: cfg, store: store}}
	registry.Register(&verbs.service)
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	bitwardenv1connect.RegisterBitwardenServiceHandler(services, s)
}

// Guards keeps to the user what writing the Bitwarden settings and keys file through ConfigService keeps to the user: setting it up,
// which turns it on and chooses the project and the server the access token is sent to, and saving an access token. An agent process
// never calls them, and a program nothing shows to be the user's waits for the user's word.
func (s *service) Guards() map[string]string {
	return map[string]string{
		bitwardenv1connect.BitwardenServiceSetupProcedure: server.CanLower,
		bitwardenv1connect.BitwardenServiceTokenProcedure: server.CanLower,
	}
}

// Error message returned when an access token is missing from both the request and saved config.
const needsToken = "Bitwarden requires an access token. Create one in the Bitwarden web app under Secrets Manager › Machine accounts › " +
	"Access tokens, and save it from your icebath client."

// oddToken warns about a token that does not look like a Secrets Manager access token.
const oddToken = "The token does not start with 0., so it may not be a Bitwarden Secrets Manager access token."

// Remedies of the failure causes bitwardensecrets recognizes, and of a token that sees no project.
const (
	regionRemedy = "This usually means the token is for another Bitwarden region. Set up Bitwarden again and choose that region."
	tokenRemedy  = "The access token is wrong or was revoked. Check it in the Bitwarden web app."
	noProject    = "This token cannot see any project. Give its machine account a project in the Bitwarden web app."
)

// refuse returns a FailedPrecondition Connect error for invalid input or Bitwarden rejections.
func refuse(text string) error {
	return connect.NewError(connect.CodeFailedPrecondition, text)
}

// address trims a server URL the way it is saved and refuses one bws cannot reach with CodeInvalidArgument.
func address(text string) (string, error) {
	trimmed := bitwardensecrets.Address(text)
	if err := bitwardensecrets.CheckAddress(trimmed); err != nil {
		return "", connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	return trimmed, nil
}

// written returns the raw configured value for key, preserving unexpanded ${VAR} references.
func written(cfg *config.Config, key string) string {
	return strings.TrimSpace(cast.ToString(cfg.Written(key)))
}

// regions returns the regions a client offers when it sets Bitwarden up.
func regions() []*bitwardenv1.Region {
	var out []*bitwardenv1.Region
	for _, region := range bitwardensecrets.Regions() {
		out = append(out, &bitwardenv1.Region{Id: region.ID, Title: region.Title, Detail: region.Detail, ServerUrl: region.URL})
	}
	return out
}

// settings builds the Bitwarden state response, preserving unexpanded ${VAR} references so setup round-trips leave them intact. The
// server bws uses is the written one, else the profile's BWS_SERVER_URL, else the US cloud.
func (s *service) settings(cfg *config.Config) *bitwardenv1.StateResponse {
	env := s.store.Host().Existing(cfg)
	state := &bitwardenv1.StateResponse{Enabled: cfg.GetBool(bitwardenconfig.Enabled), TokenEnv: s.store.WrittenTokenEnv(cfg),
		TokenSet: strings.TrimSpace(env[s.store.TokenEnv(cfg)]) != "", ProjectId: written(cfg, bitwardenconfig.ProjectID),
		ServerUrl: written(cfg, bitwardenconfig.ServerURL), Override: cfg.GetBool(bitwardenconfig.Override),
		CacheTtl: int64(cfg.GetDuration(bitwardenconfig.CacheTTL) / time.Second), AutoInstall: cfg.GetBool(bitwardenconfig.AutoInstall),
		EnvPath: cfg.EnvPath(), Regions: regions(), TokenHelp: bitwardenconfig.TokenHelp}
	if state.ServerUrl == "" {
		state.EnvServerUrl = strings.TrimSpace(env[bitwardenconfig.ServerURLEnv])
	}
	state.Region = bitwardensecrets.RegionOf(cmp.Or(secrets.Expand(cfg, state.ServerUrl), state.EnvServerUrl))
	return state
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

// failure converts a refusal of bws into its wire form with the remedy of its cause.
func failure(refusal *bitwardensecrets.Refusal) *bitwardenv1.Failure {
	if refusal == nil {
		return nil
	}
	remedy := ""
	switch refusal.Cause {
	case "region":
		remedy = regionRemedy
	case "token":
		remedy = tokenRemedy
	}
	return &bitwardenv1.Failure{Text: refusal.Text, Cause: refusal.Cause, Remedy: remedy}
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
		return &bitwardenv1.ValidateResponse{Skipped: "Bitwarden is off."}, nil
	case token == "":
		return &bitwardenv1.ValidateResponse{Skipped: "No access token is set."}, nil
	case binary == "":
		return &bitwardenv1.ValidateResponse{Skipped: "bws is not installed."}, nil
	}
	response := &bitwardenv1.ValidateResponse{OddToken: odd(token)}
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

// binary locates bws or installs it if missing.
func (s *service) binary(ctx context.Context, cfg *config.Config) (string, error) {
	if binary := s.store.Find(ctx, cfg, false); binary != "" {
		return binary, nil
	}
	binary, err := s.store.Install(ctx, cfg)
	if err != nil {
		return "", uninstalled(err)
	}
	return binary, nil
}

// uninstalled refuses a call that needs bws when installing it failed with err, and says where to download it by hand.
func uninstalled(err error) error {
	return refuse("Failed to install bws. " + strs.Full(err.Error()) + " Download it from " + bitwardensecrets.ManualDownload + ".")
}

// odd reports whether token does not start with "0.", so it may not be a Secrets Manager access token.
func odd(token string) bool {
	return !strings.HasPrefix(token, "0.")
}

func (s *service) Projects(ctx context.Context, request *bitwardenv1.ProjectsRequest) (*bitwardenv1.ProjectsResponse, error) {
	cfg, err := server.ProfileHere(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	target, err := address(request.GetServerUrl())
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
	projects, refusal := s.store.Projects(ctx, binary, token, secrets.Expand(cfg, target), env)
	return listed(cfg, projects, refusal), nil
}

// listed formats accessible projects, preserving any unexpanded ${VAR} reference for the currently configured project ID, and says what
// to do when the token sees none.
func listed(cfg *config.Config, projects []bitwardensecrets.Project, refusal *bitwardensecrets.Refusal) *bitwardenv1.ProjectsResponse {
	response := &bitwardenv1.ProjectsResponse{Failure: failure(refusal)}
	if refusal == nil && len(projects) == 0 {
		response.Remedy = noProject
	}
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
		action, said := secrets.ActionOf(judge(name))
		preview.Rows = append(preview.Rows, &bitwardenv1.Row{Name: name, Action: action, Said: said})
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
	token, project := strings.TrimSpace(request.GetToken()), strings.TrimSpace(request.GetProjectId())
	if token == "" {
		token = stored
	}
	switch {
	case token == "":
		return nil, refuse(needsToken)
	case project == "":
		return nil, refuse("Select the Bitwarden project to load secrets from.")
	}
	target, err := address(request.GetServerUrl())
	if err != nil {
		return nil, err
	}
	binary, err := s.binary(ctx, cfg)
	if err != nil {
		return nil, err
	}
	// Expand ${VAR} references for bws while preserving raw values when saving config.
	pulled, warnings, err := s.store.Pull(ctx, cfg, bitwardensecrets.Pull{Token: token, Project: secrets.Expand(cfg, project),
		Server: secrets.Expand(cfg, target), Binary: binary, Dir: cfg.ProfileDir(cfg.Profile()), Env: env})
	if err != nil {
		return nil, refuse(err.Error())
	}
	if odd(token) {
		warnings = append(warnings, oddToken)
	}
	// Persist token and config before resetting the secrets host once.
	saved := token != stored
	if saved {
		if _, err := s.save(cfg, token); err != nil {
			return nil, err
		}
	}
	if err := chosen(cfg, project, target); err != nil {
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

// chosen enables Bitwarden and saves the project ID and server URL verbatim (an empty url clears ServerURL back to US cloud).
func chosen(cfg *config.Config, project, url string) error {
	var saved any
	if url != "" {
		saved = url
	}
	return secrets.Save(cfg, secrets.Saved{Key: bitwardenconfig.Enabled, Value: true},
		secrets.Saved{Key: bitwardenconfig.ProjectID, Value: project}, secrets.Saved{Key: bitwardenconfig.ServerURL, Value: saved})
}

// tokenNext says what to do after a token call: install bws, give the token a project it sees, or turn the store on.
func tokenNext(response *bitwardenv1.TokenResponse) string {
	switch {
	case response.GetBinaryMissing():
		return "bws could not be installed, so the token was not verified and nothing changed. Install bws with /programs install bws, download it " +
			"from " + bitwardensecrets.ManualDownload + ", or save the token without verifying it."
	case response.GetFailure() != nil:
		return strs.Filled(response.GetFailure().GetRemedy(), "Bitwarden refused the token, so nothing changed. Check it in the Bitwarden web app.")
	case response.GetHiddenProject() != "":
		return "The token cannot see project " + response.GetHiddenProject() + ". Give its machine account that project in the Bitwarden " +
			"web app, or set up Bitwarden again to choose a project it sees."
	case response.GetDisabled():
		return "Bitwarden is off, so the token is used once you turn it on with /secrets on " + bitwardenconfig.Name + "."
	}
	return ""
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
	response := &bitwardenv1.TokenResponse{OddToken: odd(token), Disabled: !cfg.GetBool(bitwardenconfig.Enabled)}
	if request.GetVerify() {
		binary := s.store.Find(ctx, cfg, true)
		if binary == "" {
			response.BinaryMissing = true
			response.Remedy = tokenNext(response)
			return response, nil
		}
		projects, refusal := s.store.Projects(ctx, binary, token, strings.TrimSpace(cfg.GetString(bitwardenconfig.ServerURL)), s.store.Host().Existing(cfg))
		if refusal != nil {
			response.Failure = failure(refusal)
			response.Remedy = tokenNext(response)
			return response, nil
		}
		response.Projects = int32(len(projects))
		response.HiddenProject = hidden(cfg, projects)
	}
	if response.TokenEnv, err = s.keep(cfg, token); err != nil {
		return nil, err
	}
	response.EnvPath = cfg.EnvPath()
	response.Remedy = tokenNext(response)
	return response, nil
}
