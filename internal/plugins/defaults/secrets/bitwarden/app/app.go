// The Bitwarden store on the Secret stores page: a setup job that asks for the access token, the region and a project that the token can
// see, a step that replaces the token, and the offline copy section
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

// eu is the Bitwarden cloud address in the European Union
const eu = "https://vault.bitwarden.eu"

// tokenHelp describes the access token and where the user creates it
const tokenHelp = "A machine account access token, made in the Bitwarden web app under Secrets Manager › Machine accounts › Access tokens."

// us and own are the region IDs that the region step uses for the US cloud and for a self-hosted server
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

// region returns the region ID for a server address: us for an empty address, eu for the EU cloud and own for any other address
func region(server string) string {
	switch server {
	case "":
		return us
	case eu:
		return "eu"
	}
	return own
}

// addressCheck returns why the typed server address is not valid, or an empty string when it is valid. A valid address starts with https://
// or http://. Text that refers to a variable as ${NAME} also passes, because icebath saves the text verbatim and expands the variable on
// each fetch
func addressCheck(typed string) string {
	typed = strings.TrimSpace(typed)
	if !strings.HasPrefix(typed, "https://") && !strings.HasPrefix(typed, "http://") && !config.Referencing(typed) {
		return "An address starts with https://."
	}
	return ""
}

// setup reads the Bitwarden state, then sets Bitwarden up in steps: the access token, the region, the address for a self-hosted server,
// and then a project that the token can see. The region and project pickers start on the values in use. icebath fetches the project
// secrets once before it saves anything
func (b *bitwarden) setup(p *secretsapp.Page, source *secretsv1.Source) tea.Cmd {
	// The steps open over the view that asked for them, unless the user left that view while Bitwarden was read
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

// steps runs the setup steps from the current Bitwarden state: the token, the region, a self-hosted server address when needed, and the
// project
func (b *bitwarden) steps(p *secretsapp.Page, source *secretsv1.Source, state *bitwardenv1.StateResponse) tea.Cmd {
	f := p.Kit.Flow(p.Hub, "Set up Bitwarden")
	field := cards.Field{ID: "token", Label: "Token", Kind: cards.FieldSecret, Required: !source.GetTokenSet(),
		Help: tokenHelp + " It is kept in your keys file as " + source.GetTokenEnv() + "."}
	return f.Ask("", []cards.Field{field}, "", func(values map[string]string) tea.Cmd {
		token := strings.TrimSpace(values["token"])
		current := region(state.GetServerUrl())
		regions := []tui.Choice{
			{ID: us, Title: "US cloud", Detail: "vault.bitwarden.com"},
			{ID: "eu", Title: "EU cloud", Detail: "vault.bitwarden.eu"},
			{ID: own, Title: "Self-hosted", Detail: "A Bitwarden server you run"},
		}
		return f.Pick("Where your Bitwarden account is.", regions, current, func(choice tui.Choice) tea.Cmd {
			switch choice.ID {
			case us:
				return b.projects(p, f, state, token, "")
			case "eu":
				return b.projects(p, f, state, token, eu)
			}
			// The field starts with the self-hosted address in use, verbatim from the settings
			address := cards.Field{ID: "server", Label: "Address", Required: true,
				Help:  "Your Bitwarden server address, or ${NAME} for a variable with the address.",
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

// projects asks Bitwarden which projects the token can see on the server, then asks the user which project to load. When Bitwarden refuses,
// the job shows the error and stays on its step
func (b *bitwarden) projects(p *secretsapp.Page, f *tui.Flow, state *bitwardenv1.StateResponse, token, server string) tea.Cmd {
	// The project list opens as the next job step, unless the user left the job while Bitwarden answered
	asking := p.Hub.Top()
	p.Hub.Busy("Asking Bitwarden which projects the token sees...")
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
		return f.PickVerb("Which project Bitwarden loads its secrets from.", choices, state.GetProjectId(), "Set up", func(choice tui.Choice) tea.Cmd {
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
				return tea.Batch(f.End(), p.Done("Bitwarden is on. It fills "+strs.Count(set, "variable")+" from "+choice.Title+"."))
			})
		})
	})
}

// Asks for a new access token, kept once Bitwarden takes it
func (b *bitwarden) token(p *secretsapp.Page, source *secretsv1.Source) tea.Cmd {
	field := cards.Field{Label: "Token", Kind: cards.FieldSecret,
		Help: tokenHelp + " Replaces the token in " + source.GetTokenEnv() + " after Bitwarden verifies it."}
	return p.Kit.Ask(p.Hub, "Replace token", field, "Replace", func(token string) tea.Cmd {
		p.Hub.Busy("Checking the token with Bitwarden...")
		return tui.Call(p.Hub, func() (*bitwardenv1.TokenResponse, error) {
			return b.service.Token(p.Kit.Env.Ctx, &bitwardenv1.TokenRequest{Profile: p.Profile, Token: token, Verify: true})
		}, func(rotated *bitwardenv1.TokenResponse) tea.Cmd {
			switch {
			case rotated.GetBinaryMissing():
				return p.Hub.Fail("bws could not be installed to check the token, so nothing changed. Install it in /programs.")
			case rotated.GetFailure() != nil:
				return p.Hub.Fail("Bitwarden refused the token, so nothing changed. " + strs.Full(rotated.GetFailure().GetText()))
			case rotated.GetHiddenProject() != "":
				return p.Hub.Fail("Bitwarden took the new token, but it can't see the project in use. Set up again to pick one it sees.")
			case rotated.GetDisabled():
				return p.Done("Kept the new token. Bitwarden is off, so it is used once you turn it on.")
			}
			return p.Done("Bitwarden uses the new token.")
		})
	})
}
