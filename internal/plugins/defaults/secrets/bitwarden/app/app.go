// Package app implements the Bitwarden secret store UI flow for token setup, region selection, project selection, and offline caching.
package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	bitwardenconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/bitwarden/config"
	secretsapp "github.com/nickheyer/icebath/v2/internal/secrets/app"
	bitwardenv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/bitwarden/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/bitwarden/v1/bitwardenv1connect"
	secretsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/secrets/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

// eu is the Bitwarden EU cloud URL.
const eu = "https://vault.bitwarden.eu"

// tokenHelp explains where to create a Bitwarden machine account access token.
const tokenHelp = "A machine account access token, created in the Bitwarden web app under Secrets Manager › Machine accounts › Access tokens."

// us and own are region picker IDs for the US cloud and self-hosted servers.
const (
	us  = "us"
	own = "own"
)

type stores struct{}

func Register(registry *secretsapp.Registry) {
	registry.Register(stores{})
}

func (stores) Stores(conn *connect.Client) []secretsapp.Store {
	b := &bitwarden{service: bitwardenv1connect.NewBitwardenServiceClient(conn)}
	return []secretsapp.Store{{Source: bitwardenconfig.Name, Setup: b.setup, Token: b.token,
		Parts: []secretsapp.Part{{Section: bitwardenconfig.Encrypted, Title: bitwardenconfig.EncryptedTitle}}}}
}

type bitwarden struct {
	service bitwardenv1connect.BitwardenServiceClient
}

// region maps a configured Bitwarden server URL to its region picker ID.
func region(server string) string {
	switch server {
	case "":
		return us
	case eu:
		return "eu"
	}
	return own
}

// addressCheck validates a self-hosted server URL, allowing https://, http://, or ${VAR} references expanded on fetch.
func addressCheck(typed string) string {
	typed = strings.TrimSpace(typed)
	if !strings.HasPrefix(typed, "https://") && !strings.HasPrefix(typed, "http://") && !config.Referencing(typed) {
		return "Server URL must start with https:// or http://."
	}
	return ""
}

// setup loads current Bitwarden settings and launches the multi-step configuration flow.
func (b *bitwarden) setup(p *secretsapp.Page, source *secretsv1.Source) tea.Cmd {
	// Open the setup flow over the current view unless the user navigated away while loading.
	asking := p.Hub.Top()
	p.Hub.Busy("Reading Bitwarden...")
	return tui.Call(p.Hub, func() (*bitwardenv1.StateResponse, error) {
		return b.service.State(p.Kit.Env.Ctx, &bitwardenv1.StateRequest{Profile: p.Profile})
	}, func(state *bitwardenv1.StateResponse) tea.Cmd {
		if p.Hub.Waiting() {
			p.Hub.Quiet()
		}
		if p.Hub.Top() != asking {
			return nil
		}
		return b.steps(p, source, state)
	})
}

// steps prompts for the access token, region, optional self-hosted URL, and project.
func (b *bitwarden) steps(p *secretsapp.Page, source *secretsv1.Source, state *bitwardenv1.StateResponse) tea.Cmd {
	f := p.Kit.Flow(p.Hub, "Set up Bitwarden")
	field := cards.Field{ID: "token", Label: "Token", Kind: cards.FieldSecret, Required: !source.GetTokenSet(),
		Help: tokenHelp + " Stored in your keys file as " + source.GetTokenEnv() + "."}
	return f.Ask("", []cards.Field{field}, "", func(values map[string]string) tea.Cmd {
		token := strings.TrimSpace(values["token"])
		current := region(state.GetServerUrl())
		regions := []tui.Choice{
			{ID: us, Title: "US cloud", Detail: "vault.bitwarden.com"},
			{ID: "eu", Title: "EU cloud", Detail: "vault.bitwarden.eu"},
			{ID: own, Title: "Self-hosted", Detail: "A Bitwarden server you run"},
		}
		return f.Pick("Select your Bitwarden region.", regions, current, func(choice tui.Choice) tea.Cmd {
			switch choice.ID {
			case us:
				return b.projects(p, f, state, token, "")
			case "eu":
				return b.projects(p, f, state, token, eu)
			}
			// Pre-fill the existing self-hosted URL verbatim from config.
			address := cards.Field{ID: "server", Label: "Address", Required: true,
				Help:  "Your Bitwarden server URL, or ${NAME} for an environment variable reference.",
				Check: addressCheck}
			if current == own {
				address.Value = state.GetServerUrl()
			}
			return f.Ask("", []cards.Field{address}, "", func(values map[string]string) tea.Cmd {
				return b.projects(p, f, state, token, strings.TrimRight(strings.TrimSpace(values["server"]), "/"))
			})
		})
	})
}

// projects fetches accessible Bitwarden projects and prompts the user to select a project before saving configuration.
func (b *bitwarden) projects(p *secretsapp.Page, f *tui.Flow, state *bitwardenv1.StateResponse, token, server string) tea.Cmd {
	// Open the project picker unless the user navigated away while loading.
	asking := p.Hub.Top()
	p.Hub.Busy("Listing Bitwarden projects...")
	return tui.Call(p.Hub, func() (*bitwardenv1.ProjectsResponse, error) {
		return b.service.Projects(p.Kit.Env.Ctx, &bitwardenv1.ProjectsRequest{Profile: p.Profile, Token: token, ServerUrl: server})
	}, func(listed *bitwardenv1.ProjectsResponse) tea.Cmd {
		switch failure := listed.GetFailure(); {
		case failure != nil && failure.GetCause() == "region":
			return p.Hub.Fail(strs.Full(failure.GetText()) + " The token may belong to another region.")
		case failure != nil:
			return p.Hub.Fail(strs.Full(failure.GetText()))
		case len(listed.GetProjects()) == 0:
			return p.Hub.Fail("This token cannot see any project. Give its machine account a project in the Bitwarden web app.")
		}
		if p.Hub.Waiting() {
			p.Hub.Quiet()
		}
		if p.Hub.Top() != asking {
			return nil
		}
		choices := make([]tui.Choice, len(listed.GetProjects()))
		for i, project := range listed.GetProjects() {
			choices[i] = tui.Choice{ID: project.GetId(), Title: project.GetName()}
		}
		return f.PickVerb("Select the Bitwarden project to load secrets from.", choices, state.GetProjectId(), "Set up", func(choice tui.Choice) tea.Cmd {
			p.Hub.Busy("Fetching secrets from " + choice.Title + "...")
			return tui.Call(p.Hub, func() (*bitwardenv1.Preview, error) {
				return b.service.Setup(p.Kit.Env.Ctx, &bitwardenv1.SetupRequest{Profile: p.Profile, Token: token, ServerUrl: server, ProjectId: choice.ID})
			}, func(preview *bitwardenv1.Preview) tea.Cmd {
				set := 0
				for _, row := range preview.GetRows() {
					if row.GetAction() == "export" || row.GetAction() == "override" {
						set++
					}
				}
				return tea.Batch(f.End(), p.Done("Bitwarden is enabled. It sets "+strs.Count(set, "variable")+" from "+choice.Title+"."))
			})
		})
	})
}

// token prompts for a new access token, verifies it with Bitwarden, and saves it.
func (b *bitwarden) token(p *secretsapp.Page, source *secretsv1.Source) tea.Cmd {
	field := cards.Field{Label: "Token", Kind: cards.FieldSecret,
		Help: tokenHelp + " Replaces the token in " + source.GetTokenEnv() + " after Bitwarden verifies it."}
	return p.Kit.Ask(p.Hub, "Replace token", field, "Replace", func(token string) tea.Cmd {
		p.Hub.Busy("Verifying token with Bitwarden...")
		return tui.Call(p.Hub, func() (*bitwardenv1.TokenResponse, error) {
			return b.service.Token(p.Kit.Env.Ctx, &bitwardenv1.TokenRequest{Profile: p.Profile, Token: token, Verify: true})
		}, func(rotated *bitwardenv1.TokenResponse) tea.Cmd {
			switch {
			case rotated.GetBinaryMissing():
				return p.Hub.Fail("Failed to install bws to verify the token. Nothing changed. Install it in /programs.")
			case rotated.GetFailure() != nil:
				return p.Hub.Fail("Bitwarden rejected the token. Nothing changed. " + strs.Full(rotated.GetFailure().GetText()))
			case rotated.GetHiddenProject() != "":
				return p.Hub.Fail("Bitwarden accepted the new token, but it cannot access the configured project. Run setup again to choose a visible project.")
			case rotated.GetDisabled():
				return p.Done("Saved the new token. Bitwarden is disabled, so it will take effect when enabled.")
			}
			return p.Done("Bitwarden token updated.")
		})
	})
}
