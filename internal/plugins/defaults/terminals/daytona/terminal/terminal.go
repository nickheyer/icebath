package terminal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/daytona/clients/sdk-go/pkg/daytona"
	"github.com/daytona/clients/sdk-go/pkg/types"

	"github.com/nickheyer/icebath/v2/internal/config"
	daytonaconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/daytona/config"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/terminal/sandbox"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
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

// Address of the Daytona API when neither the setting nor the profile's environment names one
const standardURL = "https://app.daytona.io/api"

// Daytona account of a profile, from its own settings and environment: its API key, else a JWT with the organization it acts for
type account struct {
	key, jwt, organization string
}

func accountOf(cfg *config.Config) account {
	return account{key: strings.TrimSpace(cfg.GetString(daytonaconfig.APIKey)), jwt: strings.TrimSpace(cfg.Getenv("DAYTONA_JWT_TOKEN")),
		organization: strings.TrimSpace(cfg.Getenv("DAYTONA_ORGANIZATION_ID"))}
}

// Whether the account has a way to sign in
func (a account) signed() bool {
	return a.key != "" || (a.jwt != "" && a.organization != "")
}

// Daytona client of the profile's account, address and region, every setting given from the profile so the client reads none of this
// process's, its requests through the profile's proxy with the authorities it trusts. Behind a proxy or authorities of the profile's own
// the client polls for the states of sandboxes rather than streaming them over a WebSocket, which would reach Daytona around them. Its
// tracing stays off: the exporters it would start read their endpoint, headers and proxy from this process alone and set the propagator
// of the whole process
func newClient(cfg *config.Config) (*daytona.Client, error) {
	a := accountOf(cfg)
	if !a.signed() {
		return nil, errors.New(missing)
	}
	env := httpx.Env(cfg.Getenv)
	polling := cfg.Getenv("DAYTONA_USE_DEPRECATED_POLLING") == "true" || httpx.Proxied(env) || httpx.Roots(env) != nil
	return daytona.NewClientWithConfig(&types.DaytonaConfig{
		APIKey:         a.key,
		JWTToken:       a.jwt,
		OrganizationID: a.organization,
		APIUrl: cmp.Or(strings.TrimSpace(cfg.GetString(daytonaconfig.APIURL)), strings.TrimSpace(cfg.Getenv("DAYTONA_SERVER_URL")),
			standardURL),
		Target:               strings.TrimSpace(cfg.GetString(daytonaconfig.Target)),
		UseDeprecatedPolling: &polling,
		HTTPClient:           httpx.Client(env, requestTimeout),
	})
}

// Longest one request to Daytona may take, as its client gives requests by default
const requestTimeout = 60 * time.Second

// Image a sandbox is made from: icebath's own sandbox as a Dockerfile Daytona builds, any other name as it is
func image(cfg *config.Config) any {
	name := cmp.Or(strings.TrimSpace(cfg.GetString(daytonaconfig.Image)), sandbox.Image)
	if sandbox.Default(name) {
		return daytona.FromDockerfile(sandbox.Dockerfile)
	}
	return name
}

// Why a sandbox can't be made, as the agent is told it
const missing = "the 'daytona' backend is missing its API key or SDK"

func check(cfg *config.Config) error {
	return unready(cfg, accountOf(cfg).signed())
}

// Why a sandbox can't be made for the profile, whether its account has a way to sign in as given: no key, or sizes of a sandbox that are
// wrong
func unready(cfg *config.Config, signed bool) error {
	if !signed {
		return errors.New("No Daytona API key is set. Set Key on the Daytona page of /sandbox, or export DAYTONA_API_KEY, or DAYTONA_JWT_TOKEN " +
			"with DAYTONA_ORGANIZATION_ID.")
	}
	_, err := terminal.SandboxResources(cfg)
	return err
}

// The API key, the size of a disk, and whether sandbox files are kept; and why Daytona can't run as check says it, from the same look at
// the account
func doctor(cfg *config.Config, _ string, _ bool) ([]terminal.Check, error) {
	signed := accountOf(cfg).signed()
	checks := []terminal.Check{{OK: true, Label: "Account", State: "Ready", Detail: "Each session gets a sandbox of its own on your Daytona account."}}
	if !signed {
		checks[0] = terminal.Check{Label: "Account", State: "No API key", Detail: "No Daytona API key is set.",
			Fix:     "Sign up at daytona.io and set Key, or export DAYTONA_API_KEY, or DAYTONA_JWT_TOKEN with DAYTONA_ORGANIZATION_ID.",
			Setting: daytonaconfig.APIKey}
	}
	checks = append(checks, terminal.Check{OK: true, Label: "Disk", State: "Up to 10 GB", Detail: "Daytona disks hold at most 10 GB, whatever " +
		"Disk asks for."})
	if cfg.GetBool(terminalconfig.ContainerPersistent) {
		checks = append(checks, terminal.Check{OK: true, Label: "Files", State: "Kept", Detail: "A session's sandbox stops when the " +
			"session ends and starts again when the session comes back."})
	} else {
		checks = append(checks, terminal.Check{OK: true, Label: "Files", State: "Not kept", Detail: "A session's sandbox is deleted when the " +
			"session ends."})
	}
	return checks, unready(cfg, signed)
}

// Checks the key with Daytona by listing a sandbox
func prepare(ctx context.Context, cfg *config.Config, _ string, say func(string)) error {
	if err := check(cfg); err != nil {
		return err
	}
	client, err := newClient(cfg)
	if err != nil {
		return fmt.Errorf("Could not set up the Daytona client: %w", err)
	}
	defer client.Close(context.Background())
	say("Checking the Daytona API key…")
	limit := 1
	sandboxes := client.List(ctx, &daytona.ListSandboxesQuery{Limit: &limit})
	sandboxes.Next()
	if err := sandboxes.Err(); err != nil {
		return fmt.Errorf("Daytona did not accept the API key: %w", err)
	}
	say("Daytona accepted the API key, so sandboxes can be made there.")
	return nil
}
