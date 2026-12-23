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

	"github.com/lotekrelay/icebath/v2/internal/config"
	modalconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/modal/config"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal/sandbox"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/logx"
)

// Modal application name used for sandboxes.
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
		Readies: "Builds the sandbox image on Modal so the first command runs without waiting.",
		Image:   modalconfig.Image,
		Create: func(ctx context.Context, spec *terminal.Spec) (terminal.Environment, error) {
			return create(ctx, spec, r.skills)
		},
	}}
}

// configFile returns the Modal config path from MODAL_CONFIG_PATH or ~/.modal.toml.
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

// entry represents a profile section in ~/.modal.toml.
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

// fileEntry returns the active or MODAL_PROFILE entry from the profile's Modal config file.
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
		log.Warn().Str("file", path).Err(err).Msg("Failed to parse Modal config file; ignoring its accounts")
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

// account stores resolved Modal credentials and client settings for a profile.
type account struct {
	// Token pair from settings or the Modal config file.
	id, secret string
	// OAuth client credentials when token pair is absent.
	oauth *modal.OAuthCredentialsParams
	// Target Modal environment, or empty to use the account default.
	environment string
	// Maximum throttle wait duration, or nil for unlimited.
	throttle *time.Duration
	// Modal API server URL and image builder version.
	server, builder string
	// Optional override for Modal Sandbox v2.
	sandboxV2 *bool
}

// accountOf resolves Modal credentials and client configuration from the profile.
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

// signed reports whether token or OAuth credentials are configured.
func (a account) signed() bool {
	return (a.id != "" && a.secret != "") || a.oauth != nil
}

// credentialed reports whether the profile has valid Modal credentials.
func credentialed(cfg *config.Config) bool {
	return accountOf(cfg).signed()
}

// newClient builds a Modal client from profile credentials and routes logs through logx.Slog.
func newClient(cfg *config.Config) (*modal.Client, error) {
	a := accountOf(cfg)
	if !a.signed() {
		return nil, errors.New("No Modal token is set and none was found in the Modal config file.")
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

// clientConfig constructs an unexported Config map via reflection so the Modal client reads profile settings instead of process-wide env vars.
func clientConfig(a account) reflect.Value {
	field, ok := reflect.TypeFor[modal.ClientParams]().FieldByName("Config")
	if !ok || field.Type.Kind() != reflect.Pointer || field.Type.Elem().Kind() != reflect.Map || field.Type.Elem().Key().Kind() != reflect.String {
		log.Debug().Msg("Modal client Config field has an unexpected type, falling back to default config loading")
		return reflect.Value{}
	}
	files := field.Type.Elem()
	kept := reflect.New(files.Elem()).Elem()
	if kept.Kind() != reflect.Struct {
		log.Debug().Msg("Modal client Config field has an unexpected type, falling back to default config loading")
		return reflect.Value{}
	}
	for name, value := range map[string]any{"ServerURL": a.server, "ImageBuilderVersion": a.builder, "SandboxV2": a.sandboxV2, "Active": true} {
		target := kept.FieldByName(name)
		given := reflect.ValueOf(value)
		if !target.IsValid() || !target.CanSet() || target.Type() != given.Type() {
			log.Debug().Str("field", name).Msg("Modal client Config field has an unexpected type, falling back to default config loading")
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

// image returns the configured Modal image.
func image(cfg *config.Config) string {
	return strings.TrimSpace(cfg.GetString(modalconfig.Image))
}

// imageShown returns the unexpanded image config expression.
func imageShown(cfg *config.Config) string {
	return terminal.Written(cfg, modalconfig.Image)
}

// Error returned when Modal credentials are missing.
const unavailable = "Modal backend selected but no direct Modal credentials/config was found."

// shownFile returns the Modal config path formatted with ~ for display.
func shownFile(cfg *config.Config) string {
	if path := configFile(cfg); path != "" {
		return fsx.Tilde(path)
	}
	return "~/.modal.toml"
}

func check(cfg *config.Config) error {
	return unready(cfg, credentialed(cfg))
}

// unready validates Modal credentials and sandbox resource limits.
func unready(cfg *config.Config, signed bool) error {
	if !signed {
		return fmt.Errorf("No Modal token is set and none was found in %s. Set ID and Secret in the Modal settings of /sandbox, or choose another "+
			"place to run commands.", shownFile(cfg))
	}
	_, err := terminal.SandboxResources(cfg)
	return err
}

// doctor reports Modal account and persistence status checks.
func doctor(cfg *config.Config, _ string, _ bool) ([]terminal.Check, error) {
	signed := credentialed(cfg)
	checks := []terminal.Check{{OK: true, Label: "Account", State: "Ready", Detail: "Sandboxes run on your own Modal account."}}
	if strings.TrimSpace(cfg.GetString(modalconfig.TokenID)) == "" || strings.TrimSpace(cfg.GetString(modalconfig.TokenSecret)) == "" {
		checks[0].Detail = "Sandboxes run on the Modal account from " + shownFile(cfg) + "."
		if !signed {
			checks[0] = terminal.Check{Label: "Account", State: "No token", Detail: "No Modal token is set in settings or in " + shownFile(cfg) +
				".", Fix: "Get a token ID and secret at modal.com/settings and set ID and Secret, or sign in with the modal program.",
				Setting: modalconfig.TokenID}
		}
	}
	if cfg.GetBool(terminalconfig.ContainerPersistent) {
		checks = append(checks, terminal.Check{OK: true, Label: "Files", State: "Kept", Detail: "Session files are saved when the " +
			"sandbox stops and restored on return."})
	} else {
		checks = append(checks, terminal.Check{OK: true, Label: "Files", State: "Not kept", Detail: "Each session gets its own sandbox " +
			"and files are deleted when it ends."})
	}
	return checks, unready(cfg, signed)
}

// prepare builds the configured sandbox image on Modal.
func prepare(ctx context.Context, cfg *config.Config, _ string, say func(string)) error {
	if err := check(cfg); err != nil {
		return err
	}
	client, err := newClient(cfg)
	if err != nil {
		return fmt.Errorf("Could not set up the Modal client: %w", err)
	}
	defer client.Close()
	say("Looking up the " + app + " app on Modal...")
	application, err := client.Apps.FromName(ctx, app, &modal.AppFromNameParams{CreateIfMissing: true})
	if err != nil {
		return fmt.Errorf("Modal did not open the %s app: %w", app, err)
	}
	spec, shown := image(cfg), imageShown(cfg)
	resolved, err := resolveImage(ctx, client, spec)
	if err != nil {
		return fmt.Errorf("Modal could not find the image %s: %w", shown, err)
	}
	say("Building the sandbox image " + shown + " on Modal. The first build takes a while...")
	built, err := resolved.Build(ctx, application, nil)
	if err != nil {
		return fmt.Errorf("Modal could not build the image %s: %w", shown, err)
	}
	say("The sandbox image is ready on Modal as " + built.ImageID + ".")
	return nil
}

// resolveImage loads an im- ID, builds the default sandbox Dockerfile, or ensures pip/Python on registry images.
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
