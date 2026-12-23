package terminal

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/daytona/clients/sdk-go/pkg/daytona"
	"github.com/daytona/clients/sdk-go/pkg/types"

	"github.com/lotekrelay/icebath/v2/internal/config"
	daytonaconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/daytona/config"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal/sandbox"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

type registrant struct {
	skills *skills.Registry
}

func Register(registry *terminal.Registry, skillset *skills.Registry) {
	registry.Register(registrant{skills: skillset})
}

func (r registrant) Backends() []terminal.Backend {
	return []terminal.Backend{{
		Name:      "daytona",
		Title:     "Daytona",
		About:     "A cloud sandbox on your Daytona account",
		Where:     "a Daytona workspace (Linux)",
		Remote:    true,
		Container: true,
		Isolated:  true,
		Home:      "~/.icebath",
		Secrets:   []string{"DAYTONA_API_KEY", "DAYTONA_JWT_TOKEN"},
		Check:     check,
		Doctor:    doctor,
		Prepare:   prepare,
		Readies:   "Checks the API key with Daytona.",
		Image:     daytonaconfig.Image,
		Create: func(ctx context.Context, spec *terminal.Spec) (terminal.Environment, error) {
			return create(ctx, spec, r.skills)
		},
	}}
}

// Daytona credentials resolved from profile settings and environment.
type account struct {
	key, jwt, organization string
}

func accountOf(cfg *config.Config) account {
	return account{key: strings.TrimSpace(cfg.GetString(daytonaconfig.APIKey)), jwt: strings.TrimSpace(cfg.Getenv("DAYTONA_JWT_TOKEN")),
		organization: strings.TrimSpace(cfg.Getenv("DAYTONA_ORGANIZATION_ID"))}
}

// signed reports whether API key or JWT credentials are present.
func (a account) signed() bool {
	return a.key != "" || (a.jwt != "" && a.organization != "")
}

// newClient builds a Daytona client using only profile-scoped settings and HTTP configuration.
// It enables polling behind custom proxies or CAs because WebSocket state streaming bypasses Go HTTP client transport settings.
func newClient(cfg *config.Config) (*daytona.Client, error) {
	a := accountOf(cfg)
	if !a.signed() {
		return nil, errors.New(missing)
	}
	env := httpx.Env(cfg.Getenv)
	polling := cfg.Getenv("DAYTONA_USE_DEPRECATED_POLLING") == "true" || httpx.Proxied(env) || httpx.Roots(env) != nil
	return daytona.NewClientWithConfig(&types.DaytonaConfig{
		APIKey:               a.key,
		JWTToken:             a.jwt,
		OrganizationID:       a.organization,
		APIUrl:               strings.TrimSpace(cfg.GetString(daytonaconfig.APIURL)),
		Target:               strings.TrimSpace(cfg.GetString(daytonaconfig.Target)),
		UseDeprecatedPolling: &polling,
		HTTPClient:           httpx.Client(env, requestTimeout),
	})
}

// Default Daytona API request timeout.
const requestTimeout = 60 * time.Second

// image returns the base Dockerfile for the default sandbox image or the configured image name.
func image(cfg *config.Config) any {
	name := strings.TrimSpace(cfg.GetString(daytonaconfig.Image))
	if sandbox.Default(name) {
		return daytona.FromDockerfile(sandbox.Dockerfile)
	}
	return name
}

// Error returned when Daytona credentials are missing.
const missing = "the 'daytona' backend is missing its API key or SDK"

func check(cfg *config.Config) error {
	return unready(cfg, accountOf(cfg).signed())
}

// unready validates Daytona credentials and sandbox resource limits.
func unready(cfg *config.Config, signed bool) error {
	if !signed {
		return errors.New("No Daytona API key is set. Set Key in the Daytona settings of /sandbox, or export DAYTONA_API_KEY, or DAYTONA_JWT_TOKEN " +
			"with DAYTONA_ORGANIZATION_ID.")
	}
	_, err := terminal.SandboxResources(cfg)
	return err
}

// doctor reports Daytona account, disk limit, and persistence checks.
func doctor(cfg *config.Config, _ string, _ bool) ([]terminal.Check, error) {
	signed := accountOf(cfg).signed()
	checks := []terminal.Check{{OK: true, Label: "Account", State: "Ready", Detail: "Each session gets its own sandbox on your Daytona account."}}
	if !signed {
		checks[0] = terminal.Check{Label: "Account", State: "No API key", Detail: "No Daytona API key is set.",
			Fix:     "Sign up at daytona.io and set Key, or export DAYTONA_API_KEY, or DAYTONA_JWT_TOKEN with DAYTONA_ORGANIZATION_ID.",
			Setting: daytonaconfig.APIKey}
	}
	checks = append(checks, terminal.Check{OK: true, Label: "Disk", State: "Up to 10 GB", Detail: "Daytona disks are capped at 10 GB " +
		"regardless of the Disk setting."})
	if cfg.GetBool(terminalconfig.ContainerPersistent) {
		checks = append(checks, terminal.Check{OK: true, Label: "Files", State: "Kept", Detail: "The sandbox stops when a session ends " +
			"and resumes on return."})
	} else {
		checks = append(checks, terminal.Check{OK: true, Label: "Files", State: "Not kept", Detail: "The sandbox is deleted when the " +
			"session ends."})
	}
	return checks, unready(cfg, signed)
}

// prepare verifies the Daytona API key by listing one sandbox.
func prepare(ctx context.Context, cfg *config.Config, _ string, say func(string)) error {
	if err := check(cfg); err != nil {
		return err
	}
	client, err := newClient(cfg)
	if err != nil {
		return fmt.Errorf("Could not set up the Daytona client: %w", err)
	}
	defer client.Close(context.Background())
	say("Checking Daytona API key...")
	limit := 1
	sandboxes := client.List(ctx, &daytona.ListSandboxesQuery{Limit: &limit})
	sandboxes.Next()
	if err := sandboxes.Err(); err != nil {
		return fmt.Errorf("Daytona rejected the API key: %w", err)
	}
	say("Daytona API key verified.")
	return nil
}
