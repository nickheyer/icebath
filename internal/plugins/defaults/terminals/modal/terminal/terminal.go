package terminal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	modal "github.com/modal-labs/modal-client/go"
	"github.com/pelletier/go-toml/v2"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	modalconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/modal/config"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/terminal/sandbox"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/logx"
)

// App the sandboxes run under on Modal
const app = "icebath-agent"

type registrant struct {
	skills *skills.Registry
}

func Register(registry *terminal.Registry, skillset *skills.Registry) {
	registry.Register(registrant{skills: skillset})
}

func (r registrant) Backends() []terminal.Backend {
	return []terminal.Backend{{
		Name:      "modal",
		Title:     "Modal",
		About:     "A cloud sandbox on your Modal account",
		Where:     "a Modal sandbox (Linux)",
		Remote:    true,
		Container: true,
		Isolated:  true,
		Home:      terminal.SandboxProfile,
		Secrets: []string{"MODAL_TOKEN_ID", "MODAL_TOKEN_SECRET", "MODAL_OAUTH_REFRESH_TOKEN", "MODAL_OAUTH_CLIENT_SECRET",
			"MODAL_OAUTH_JWT_KEY"},
		Check:   check,
		Doctor:  doctor,
		Prepare: prepare,
		Readies: "Builds the sandbox image on Modal, so the first command waits for no build.",
		Image:   modalconfig.Image,
		Create: func(ctx context.Context, spec *terminal.Spec) (terminal.Environment, error) {
			return create(ctx, spec, r.skills)
		},
	}}
}

// Modal config file of the profile: the one its MODAL_CONFIG_PATH names, else ~/.modal.toml
func configFile(cfg *config.Config) string {
	if path := strings.TrimSpace(cfg.Getenv("MODAL_CONFIG_PATH")); path != "" {
		return fsx.ExpandHome(path)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".modal.toml")
}

// Entry of a Modal config file, as the modal program writes it
type entry struct {
	TokenID           string `toml:"token_id"`
	TokenSecret       string `toml:"token_secret"`
	OAuthRefreshToken string `toml:"oauth_refresh_token"`
	OAuthClientID     string `toml:"oauth_client_id"`
	OAuthClientSecret string `toml:"oauth_client_secret"`
	OAuthJWTKey       string `toml:"oauth_jwt_key"`
	Environment       string `toml:"environment"`
	ServerURL         string `toml:"server_url"`
	Builder           string `toml:"image_builder_version"`
	SandboxV2         *bool  `toml:"sandbox_v2"`
	Active            bool   `toml:"active"`
}

// Entry of the profile's Modal config file it signs in with: the one its MODAL_PROFILE names, else the active one; empty when the file
// is missing or holds none
func fileEntry(cfg *config.Config) entry {
	path := configFile(cfg)
	if path == "" {
		return entry{}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return entry{}
	}
	var file map[string]entry
	if err := toml.Unmarshal(data, &file); err != nil {
		log.Warn().Str("file", path).Err(err).Msg("The Modal config file could not be read, so its accounts are left out")
		return entry{}
	}
	name := strings.TrimSpace(cfg.Getenv("MODAL_PROFILE"))
	if name == "" {
		for key, candidate := range file {
			if candidate.Active {
				name = key
				break
			}
		}
	}
	return file[name]
}

// Account a profile reaches Modal with and the settings of its client, each from the profile's own environment and Modal config file,
// never from this process's
type account struct {
	// Token pair the settings hold, else the config file's
	id, secret string
	// OAuth client the environment or the config file sets, nil when the token pair signs in
	oauth *modal.OAuthCredentialsParams
	// Modal environment sandboxes are made in, empty for the account's default
	environment string
	// Longest Modal may ask the client to wait out its throttling, nil for no limit
	throttle *time.Duration
	// Address of Modal's API, empty for the standard one, and the version of its image builder, empty for the account's
	server, builder string
	// Whether sandboxes are of Modal's second kind, nil for the client's default
	sandboxV2 *bool
}

// Account of the profile, as the Modal client would read it from the profile's environment and config file
func accountOf(cfg *config.Config) account {
	file := fileEntry(cfg)
	get := func(name, fallback string) string { return cmp.Or(strings.TrimSpace(cfg.Getenv(name)), fallback) }
	a := account{id: cmp.Or(strings.TrimSpace(cfg.GetString(modalconfig.TokenID)), file.TokenID),
		secret:      cmp.Or(strings.TrimSpace(cfg.GetString(modalconfig.TokenSecret)), file.TokenSecret),
		environment: get("MODAL_ENVIRONMENT", file.Environment), server: get("MODAL_SERVER_URL", file.ServerURL),
		builder: get("MODAL_IMAGE_BUILDER_VERSION", file.Builder), sandboxV2: file.SandboxV2}
	if value := strings.TrimSpace(cfg.Getenv("MODAL_SANDBOX_V2")); value != "" {
		v2 := !slices.Contains([]string{"0", "false"}, strings.ToLower(value))
		a.sandboxV2 = &v2
	}
	if wait := strings.TrimSpace(cfg.Getenv("MODAL_MAX_THROTTLE_WAIT")); wait != "" {
		if seconds, err := strconv.ParseInt(wait, 10, 64); err == nil && seconds >= 0 {
			limit := time.Duration(seconds) * time.Second
			a.throttle = &limit
		}
	}
	if a.id != "" || a.secret != "" {
		return a
	}
	oauth := &modal.OAuthCredentialsParams{RefreshToken: get("MODAL_OAUTH_REFRESH_TOKEN", file.OAuthRefreshToken),
		ClientID: get("MODAL_OAUTH_CLIENT_ID", file.OAuthClientID), ClientSecret: file.OAuthClientSecret, JWTKey: file.OAuthJWTKey}
	secret, key := strings.TrimSpace(cfg.Getenv("MODAL_OAUTH_CLIENT_SECRET")), strings.TrimSpace(cfg.Getenv("MODAL_OAUTH_JWT_KEY"))
	if secret != "" || key != "" {
		oauth.ClientSecret, oauth.JWTKey = secret, key
	}
	if oauth.RefreshToken != "" || oauth.ClientID != "" || oauth.ClientSecret != "" || oauth.JWTKey != "" {
		a.oauth = oauth
	}
	return a
}

// Whether the account has a way to sign in: a whole token pair, or an OAuth client
func (a account) signed() bool {
	return (a.id != "" && a.secret != "") || a.oauth != nil
}

// Whether a Modal token pair is set or the profile's Modal config file holds an account
func credentialed(cfg *config.Config) bool {
	return accountOf(cfg).signed()
}

// Modal client of the profile's account, every credential and setting given from the profile so the client never signs in with those of
// this process nor reads the config file this process's home holds, and its lines in icebath's log rather than on the screen
func newClient(cfg *config.Config) (*modal.Client, error) {
	a := accountOf(cfg)
	if !a.signed() {
		return nil, errors.New("No Modal token is set and the Modal config file holds none.")
	}
	params := &modal.ClientParams{Environment: a.environment, MaxThrottleWait: a.throttle, Logger: logx.Slog()}
	if a.oauth != nil {
		params.OAuthCredentials = a.oauth
	} else {
		params.TokenID, params.TokenSecret = a.id, a.secret
	}
	if file := clientConfig(a); file.IsValid() {
		reflect.ValueOf(params).Elem().FieldByName("Config").Set(file)
	}
	return modal.NewClientWithOptions(params)
}

// Config the Modal client reads in place of its own file, which it would find through this process's MODAL_CONFIG_PATH and home: one
// active entry with the profile's address, image builder and kind of sandbox, under the name the client looks an entry up by, which it
// reads from this process's MODAL_PROFILE. The client takes it in a field of a type it does not export, so it is made by reflection;
// invalid when that type no longer has the shape this knows, which leaves the client reading its own file
func clientConfig(a account) reflect.Value {
	field, ok := reflect.TypeFor[modal.ClientParams]().FieldByName("Config")
	if !ok || field.Type.Kind() != reflect.Pointer || field.Type.Elem().Kind() != reflect.Map || field.Type.Elem().Key().Kind() != reflect.String {
		log.Debug().Msg("The Modal client takes its config in another form, so it reads its own file")
		return reflect.Value{}
	}
	files := field.Type.Elem()
	kept := reflect.New(files.Elem()).Elem()
	if kept.Kind() != reflect.Struct {
		log.Debug().Msg("The Modal client takes its config in another form, so it reads its own file")
		return reflect.Value{}
	}
	for name, value := range map[string]any{"ServerURL": a.server, "ImageBuilderVersion": a.builder, "SandboxV2": a.sandboxV2, "Active": true} {
		target := kept.FieldByName(name)
		given := reflect.ValueOf(value)
		if !target.IsValid() || !target.CanSet() || target.Type() != given.Type() {
			log.Debug().Str("field", name).Msg("The Modal client takes its config in another form, so it reads its own file")
			return reflect.Value{}
		}
		target.Set(given)
	}
	file := reflect.MakeMap(files)
	file.SetMapIndex(reflect.ValueOf(cmp.Or(os.Getenv("MODAL_PROFILE"), "icebath")).Convert(files.Key()), kept)
	pointer := reflect.New(files)
	pointer.Elem().Set(file)
	return pointer
}

// Image setting, icebath's own sandbox when unset
func image(cfg *config.Config) string {
	return cmp.Or(strings.TrimSpace(cfg.GetString(modalconfig.Image)), sandbox.Image)
}

// Image setting as a person is told it, as the settings write it, every ${NAME} kept; icebath's own sandbox when unset
func imageShown(cfg *config.Config) string {
	return cmp.Or(terminal.Written(cfg, modalconfig.Image), sandbox.Image)
}

// Why a sandbox can't be made, as the agent is told it
const unavailable = "Modal backend selected but no direct Modal credentials/config was found."

// Path of the profile's Modal config file as a person reads it, with ~ for the home folder
func shownFile(cfg *config.Config) string {
	if path := configFile(cfg); path != "" {
		return fsx.Tilde(path)
	}
	return "~/.modal.toml"
}

func check(cfg *config.Config) error {
	return unready(cfg, credentialed(cfg))
}

// Why a sandbox can't be made for the profile, whether it has a way to sign in as given: no token, or sizes of a sandbox that are wrong
func unready(cfg *config.Config, signed bool) error {
	if !signed {
		return fmt.Errorf("No Modal token is set and %s holds none. Set ID and Secret on the Modal page of /sandbox, or choose another "+
			"place to run commands there.", shownFile(cfg))
	}
	_, err := terminal.SandboxResources(cfg)
	return err
}

// The token Modal is reached with, and whether sandbox files are kept; and why Modal can't run as check says it, from the same read of
// the Modal config file
func doctor(cfg *config.Config, _ string, _ bool) ([]terminal.Check, error) {
	signed := credentialed(cfg)
	checks := []terminal.Check{{OK: true, Label: "Account", State: "Ready", Detail: "Sandboxes run on your own Modal account."}}
	if strings.TrimSpace(cfg.GetString(modalconfig.TokenID)) == "" || strings.TrimSpace(cfg.GetString(modalconfig.TokenSecret)) == "" {
		checks[0].Detail = "Sandboxes run on the Modal account of " + shownFile(cfg) + "."
		if !signed {
			checks[0] = terminal.Check{Label: "Account", State: "No token", Detail: "No Modal token is set, and " + shownFile(cfg) +
				" holds none.", Fix: "Get a token ID and secret at modal.com/settings and set ID and Secret, or sign in with the modal program.",
				Setting: modalconfig.TokenID}
		}
	}
	if cfg.GetBool(terminalconfig.ContainerPersistent) {
		checks = append(checks, terminal.Check{OK: true, Label: "Files", State: "Kept", Detail: "A session's files are saved when its " +
			"sandbox stops and brought back when the session returns."})
	} else {
		checks = append(checks, terminal.Check{OK: true, Label: "Files", State: "Not kept", Detail: "Each session gets a container of its " +
			"own, and its files go with it."})
	}
	return checks, unready(cfg, signed)
}

// Builds the sandbox image on Modal, so the first command waits for no build
func prepare(ctx context.Context, cfg *config.Config, _ string, say func(string)) error {
	if err := check(cfg); err != nil {
		return err
	}
	client, err := newClient(cfg)
	if err != nil {
		return fmt.Errorf("Could not set up the Modal client: %w", err)
	}
	defer client.Close()
	say("Finding the " + app + " app on Modal…")
	application, err := client.Apps.FromName(ctx, app, &modal.AppFromNameParams{CreateIfMissing: true})
	if err != nil {
		return fmt.Errorf("Modal did not open the %s app: %w", app, err)
	}
	spec, shown := image(cfg), imageShown(cfg)
	resolved, err := resolveImage(ctx, client, spec)
	if err != nil {
		return fmt.Errorf("Modal could not find the image %s: %w", shown, err)
	}
	say("Building the sandbox image " + shown + " on Modal. The first build takes a while…")
	built, err := resolved.Build(ctx, application, nil)
	if err != nil {
		return fmt.Errorf("Modal could not build the image %s: %w", shown, err)
	}
	say("The sandbox image is ready on Modal as " + built.ImageID + ".")
	return nil
}

// Image of a setting: an im- id loads by id, icebath's own sandbox builds on Modal from its Dockerfile, and a registry reference gets pip
// repaired first, Python too on Debian and Ubuntu
func resolveImage(ctx context.Context, client *modal.Client, spec string) (*modal.Image, error) {
	if strings.HasPrefix(spec, "im-") {
		return client.Images.FromID(ctx, spec, nil)
	}
	if sandbox.Default(spec) {
		base, commands, err := sandbox.Recipe()
		if err != nil {
			return nil, err
		}
		return client.Images.FromRegistry(base, nil).DockerfileCommands(commands, nil), nil
	}
	setup := []string{"RUN rm -rf /usr/local/lib/python*/site-packages/pip* 2>/dev/null; python -m ensurepip --upgrade --default-pip 2>/dev/null || true"}
	if lower := strings.ToLower(spec); strings.Contains(lower, "ubuntu") || strings.Contains(lower, "debian") {
		setup = append([]string{"RUN apt-get update -qq && apt-get install -y -qq python3 python3-venv > /dev/null 2>&1 || true"}, setup...)
	}
	return client.Images.FromRegistry(spec, nil).DockerfileCommands(setup, nil), nil
}
